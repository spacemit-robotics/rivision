/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    prompts_sys.go
 * @Brief     :    Multi-industry CLIP prompt management with hot-reload support.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

const (
	// ConfigDir is the default configuration directory for prompt files.
	ConfigDir = "config/prompts"
	// DefaultIndustry is the default industry identifier when none is configured.
	DefaultIndustry = "security"
	// MaxTextLength is the maximum length of generated CLIP text.
	MaxTextLength = 50
)

// IndustryConfig describes a single industry's CLIP prompt configuration.
type IndustryConfig struct {
	// 基础信息
	ID          string `json:"id"`          // 唯一标识
	Name        string `json:"name"`        // 显示名称
	Description string `json:"description"`  // 描述
	IsDefault   bool   `json:"is_default"`  // 是否默认
	Version     int64  `json:"version"`     // 版本号
	UpdatedAt   int64  `json:"updated_at"`  // 更新时间

	// 词汇映射
	ObjectMappings   map[string][]string `json:"object_mappings"`   // 物体类型映射
	ColorMappings   map[string]string   `json:"color_mappings"`   // 颜色映射
	BrandNames      []string            `json:"brand_names"`      // 品牌列表
	ActionKeywords  []string            `json:"action_keywords"`  // 动作关键词
	LocationKeywords []string           `json:"location_keywords"` // 位置关键词

	// Prompt 配置
	PromptTemplate string          `json:"prompt_template"` // Prompt 模板
	Examples       []PromptExample `json:"examples"`       // 示例

	// ★ P0 FIX (2026-10-10, refactor #intent-prompt-merge):
	//   意图解析的 prompt 与 CLIP 文本生成 prompt 是两个独立 LLM 调用,
	//   共用 PromptTemplate 会语义冲突 (一个要 %s 占位, 一个要 Few-shot 拼接).
	//   现在拆为 IntentPrompt sub-section, 独立维护.
	//   - IntentPrompt.SystemTemplate: 意图解析的 system 提示
	//   - IntentPrompt.Examples:        意图解析的 Few-shot examples
	//   - IntentPrompt.MaxExamples:     拼 prompt 时选 top-N (按 weight)
	IntentPrompt *IntentPromptConfig `json:"intent_prompt,omitempty"`

	// 元数据
	Metadata map[string]interface{} `json:"metadata,omitempty"` // 扩展元数据
}

// IntentPromptConfig 描述一个行业的意图解析 prompt 配置.
//
// 与 IndustryConfig.Examples + PromptTemplate 独立, 互不冲突.
//
// GetIntentPrompt() 优先使用此字段; 为空时回退硬编码 fallback.
type IntentPromptConfig struct {
	SystemTemplate string          `json:"system_template"`          // system prompt
	Examples       []PromptExample `json:"examples"`                 // Few-shot examples
	MaxExamples    int             `json:"max_examples,omitempty"`   // top-N, 0=默认 8
	// 用户可指定 token 上限, 避免超出 llama.cpp 上下文窗口
	MaxPromptTokens int `json:"max_prompt_tokens,omitempty"`
}

// PromptExample represents a single input/output example for prompt guidance.
type PromptExample struct {
	Input    string `json:"input"`  // 输入
	Output   string `json:"output"` // 期望输出
	Scene    string `json:"scene,omitempty"` // 场景描述
	Weight   int    `json:"weight,omitempty"` // 权重
}

// =============================================================================
// 提示词管理器
// =============================================================================

// PromptManager loads, switches, hot-reloads and exposes CLIP prompt
// configurations for multiple industries.
type PromptManager struct {
	mu sync.RWMutex

	// 行业配置
	currentIndustry string
	industries      map[string]*IndustryConfig
	defaultIndustry string
	version         int64

	// LLM 客户端
	llmClient *llm.Client

	// 热更新配置
	hotReloadEnabled bool
	configPath       string
	watcher         *fsnotify.Watcher
	reloadInterval   time.Duration
	reloadDebounce   time.Duration // 防抖间隔
	lastReloadTime  time.Time

	// 回调
	onConfigChange func(oldCfg, newCfg *IndustryConfig)
	onReload       func(count int)
}

// PromptManagerConfig configures a new PromptManager instance.
type PromptManagerConfig struct {
	// 配置路径 (支持文件和目录)
	ConfigPath string
	// 默认行业 ID
	DefaultIndustry string
	// 是否启用热更新
	HotReload bool
	// 热更新间隔
	ReloadInterval time.Duration
	// LLM 客户端
	LLMClient *llm.Client
	// 加载内置配置
	LoadBuiltIn bool
	// 加载回调
	OnConfigChange func(oldCfg, newCfg *IndustryConfig)
	OnReload      func(count int)
}

// NewPromptManager creates a PromptManager from the given configuration.
//
// It loads built-in industries (when cfg.LoadBuiltIn is true) and any
// external prompts from cfg.ConfigPath, then starts the hot-reload watcher
// if both cfg.HotReload and cfg.ConfigPath are set.
func NewPromptManager(cfg PromptManagerConfig) (*PromptManager, error) {
	pm := &PromptManager{
		industries:      make(map[string]*IndustryConfig),
		currentIndustry: cfg.DefaultIndustry,
		defaultIndustry: cfg.DefaultIndustry,
		hotReloadEnabled: cfg.HotReload,
		configPath:       cfg.ConfigPath,
		reloadInterval:    cfg.ReloadInterval,
		reloadDebounce:   500 * time.Millisecond, // 默认 500ms 防抖
		llmClient:        cfg.LLMClient,
		onConfigChange:   cfg.OnConfigChange,
		onReload:         cfg.OnReload,
	}

	// 加载内置配置
	if cfg.LoadBuiltIn {
		pm.loadBuiltInIndustries()
	}

	// 加载配置文件
	if cfg.ConfigPath != "" {
		if err := pm.loadConfigs(); err != nil {
			log.Printf("[PromptManager] Warning: load configs failed: %v", err)
		}
	}

	// 设置默认行业
	if pm.defaultIndustry == "" {
		if pm.defaultIndustry = pm.findDefaultIndustry(); pm.defaultIndustry == "" {
			for id := range pm.industries {
				pm.defaultIndustry = id
				break
			}
		}
		pm.currentIndustry = pm.defaultIndustry
	}

	// 启动热更新监控
	if cfg.HotReload && cfg.ConfigPath != "" {
		if err := pm.startWatcher(); err != nil {
			log.Printf("[PromptManager] Warning: start watcher failed: %v", err)
		}
	}

	log.Printf("[PromptManager] initialized: %d industries, default: %s",
		len(pm.industries), pm.defaultIndustry)

	return pm, nil
}

// =============================================================================
// 行业配置管理
// =============================================================================

// GetCurrentIndustry returns the ID of the currently active industry.
func (pm *PromptManager) GetCurrentIndustry() string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.currentIndustry
}

// SetCurrentIndustry switches the active industry.
//
// It returns an error if the industry is not registered.
func (pm *PromptManager) SetCurrentIndustry(industryID string) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	cfg, ok := pm.industries[industryID]
	if !ok {
		return fmt.Errorf("industry not found: %s", industryID)
	}

	oldCfg := pm.industries[pm.currentIndustry]
	pm.currentIndustry = industryID
	pm.version++

	log.Printf("[PromptManager] switched to industry: %s (%s)", industryID, cfg.Name)

	if pm.onConfigChange != nil && oldCfg != nil {
		go pm.onConfigChange(oldCfg, cfg)
	}

	return nil
}

// GetIndustry returns the configuration for the given industry.
//
// It returns an error if the industry is not registered.
func (pm *PromptManager) GetIndustry(industryID string) (*IndustryConfig, error) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	cfg, ok := pm.industries[industryID]
	if !ok {
		return nil, fmt.Errorf("industry not found: %s", industryID)
	}

	return cfg, nil
}

// GetActiveConfig returns the configuration of the currently active industry.
//
// It returns nil if no industry is active.
func (pm *PromptManager) GetActiveConfig() *IndustryConfig {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.industries[pm.currentIndustry]
}

// ListIndustries returns a summary of every registered industry.
func (pm *PromptManager) ListIndustries() []IndustryInfo {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	infos := make([]IndustryInfo, 0, len(pm.industries))
	for id, cfg := range pm.industries {
		infos = append(infos, IndustryInfo{
			ID:          id,
			Name:        cfg.Name,
			Description: cfg.Description,
			IsDefault:    id == pm.defaultIndustry,
			Version:     cfg.Version,
			UpdatedAt:   cfg.UpdatedAt,
		})
	}
	return infos
}

// IndustryInfo is a lightweight summary of an IndustryConfig, suitable for
// HTTP/API responses.
type IndustryInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	IsDefault   bool   `json:"is_default"`
	Version     int64  `json:"version"`
	UpdatedAt   int64  `json:"updated_at"`
}

func (pm *PromptManager) findDefaultIndustry() string {
	for id, cfg := range pm.industries {
		if cfg.IsDefault {
			return id
		}
	}
	return ""
}

// =============================================================================
// 热更新
// =============================================================================

// ReloadConfigs manually reloads the configurations from disk.
//
// It is safe to call while the manager is running; hot-reload and manual
// reload are serialized through the manager's mutex.
func (pm *PromptManager) ReloadConfigs() error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	return pm.reloadConfigsLocked()
}

func (pm *PromptManager) reloadConfigsLocked() error {
	oldIndustries := pm.industries
	oldVersion := pm.version

	// 重新加载
	pm.industries = make(map[string]*IndustryConfig)
	pm.loadBuiltInIndustriesLocked()
	if err := pm.loadConfigDirLocked(pm.configPath); err != nil {
		log.Printf("[PromptManager] Warning: reload configs failed: %v", err)
	}

	// 确保当前行业有效
	if _, ok := pm.industries[pm.currentIndustry]; !ok {
		pm.currentIndustry = pm.defaultIndustry
		if pm.currentIndustry == "" {
			pm.currentIndustry = pm.findDefaultIndustry()
		}
	}

	// 触发变更回调
	for id, newCfg := range pm.industries {
		if oldCfg, ok := oldIndustries[id]; ok {
			if oldCfg.Version != newCfg.Version {
				if pm.onConfigChange != nil {
					go pm.onConfigChange(oldCfg, newCfg)
				}
			}
		}
	}

	if pm.onReload != nil {
		go pm.onReload(len(pm.industries))
	}

	log.Printf("[PromptManager] reloaded: %d industries, version: %d -> %d",
		len(pm.industries), oldVersion, pm.version)

	return nil
}

// UpdateIndustry replaces the configuration for the given industry via API.
//
// It stamps the configuration with a new version and timestamp, applies
// default values, and triggers the onConfigChange callback if registered.
func (pm *PromptManager) UpdateIndustry(industryID string, cfg *IndustryConfig) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	oldCfg := pm.industries[industryID]

	cfg.Version = time.Now().UnixMilli()
	cfg.UpdatedAt = time.Now().Unix()
	pm.applyDefaults(cfg)
	pm.industries[industryID] = cfg
	pm.version++

	log.Printf("[PromptManager] industry updated via API: %s, version: %d",
		industryID, cfg.Version)

	if pm.onConfigChange != nil {
		go pm.onConfigChange(oldCfg, cfg)
	}

	return nil
}

// DeleteIndustry removes the industry with the given ID.
//
// It returns an error if the target is the default industry.
func (pm *PromptManager) DeleteIndustry(industryID string) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if industryID == pm.defaultIndustry {
		return fmt.Errorf("cannot delete default industry")
	}

	delete(pm.industries, industryID)
	pm.version++

	if pm.currentIndustry == industryID {
		pm.currentIndustry = pm.defaultIndustry
	}

	log.Printf("[PromptManager] industry deleted: %s", industryID)
	return nil
}

// ExportIndustry serializes the configuration for the given industry to JSON.
func (pm *PromptManager) ExportIndustry(industryID string) ([]byte, error) {
	cfg, err := pm.GetIndustry(industryID)
	if err != nil {
		return nil, err
	}

	return json.MarshalIndent(cfg, "", "  ")
}

// =============================================================================
// 文件监控
// =============================================================================

func (pm *PromptManager) startWatcher() error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create watcher: %w", err)
	}
	pm.watcher = watcher

	// 确保配置路径存在
	if err := os.MkdirAll(pm.configPath, 0755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	// 添加监控
	if err := watcher.Add(pm.configPath); err != nil {
		return fmt.Errorf("add watch: %w", err)
	}

	// 启动监控 goroutine
	go pm.watchLoop()

	log.Printf("[PromptManager] watcher started: %s", pm.configPath)
	return nil
}

func (pm *PromptManager) watchLoop() {
	for {
		select {
		case event, ok := <-pm.watcher.Events:
			if !ok {
				return
			}

			// 只处理写入和创建事件
			if event.Op&(fsnotify.Write|fsnotify.Create) == 0 {
				continue
			}

			// 防抖
			if time.Since(pm.lastReloadTime) < pm.reloadDebounce {
				continue
			}
			pm.lastReloadTime = time.Now()

			// 检查文件类型
			ext := filepath.Ext(event.Name)
			if ext != ".json" && ext != ".yaml" && ext != ".yml" {
				continue
			}

			log.Printf("[PromptManager] config changed: %s", event.Name)
			pm.TriggerReload()

		case err, ok := <-pm.watcher.Errors:
			if !ok {
				return
			}
			log.Printf("[PromptManager] watcher error: %v", err)
		}
	}
}

// TriggerReload schedules a debounced configuration reload.
//
// Safe to call from any goroutine.
func (pm *PromptManager) TriggerReload() {
	go func() {
		pm.mu.RLock()
		debounce := pm.reloadDebounce
		pm.mu.RUnlock()

		time.Sleep(debounce)
		if err := pm.ReloadConfigs(); err != nil {
			log.Printf("[PromptManager] reload failed: %v", err)
		}
	}()
}

// Close shuts down the manager, including the file system watcher.
func (pm *PromptManager) Close() error {
	if pm.watcher != nil {
		return pm.watcher.Close()
	}
	return nil
}

// =============================================================================
// 配置加载
// =============================================================================

func (pm *PromptManager) loadConfigs() error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.loadConfigDirLocked(pm.configPath)
}

func (pm *PromptManager) loadConfigDirLocked(dir string) error {
	if dir == "" {
		return nil
	}

	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("stat config path: %w", err)
	}

	if info.IsDir() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("read dir: %w", err)
		}
		for _, entry := range entries {
			subPath := filepath.Join(dir, entry.Name())
			if err := pm.loadConfigDirLocked(subPath); err != nil {
				return err
			}
		}
		return nil
	}

	return pm.loadConfigFileLocked(dir)
}

func (pm *PromptManager) loadConfigFileLocked(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}

	// 支持 YAML 和 JSON
	ext := filepath.Ext(path)
	if ext == ".yaml" || ext == ".yml" {
		// YAML 解析 (简化版，复杂情况可使用 gopkg.in/yaml.v3)
		return pm.parseYAML(data, path)
	}

	var cfg IndustryConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse JSON: %w", err)
	}

	pm.applyDefaults(&cfg)
	pm.industries[cfg.ID] = &cfg
	log.Printf("[PromptManager] loaded: %s (%s) from %s", cfg.ID, cfg.Name, path)

	return nil
}

func (pm *PromptManager) parseYAML(data []byte, path string) error {
	// 简化实现：直接当作 JSON 处理
	// 实际生产环境建议使用 gopkg.in/yaml.v3
	var cfg IndustryConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse YAML as JSON: %w", err)
	}

	pm.applyDefaults(&cfg)
	pm.industries[cfg.ID] = &cfg
	return nil
}

func (pm *PromptManager) applyDefaults(cfg *IndustryConfig) {
	if cfg.ID == "" {
		return
	}

	if cfg.Version == 0 {
		cfg.Version = 1
	}
	if cfg.UpdatedAt == 0 {
		cfg.UpdatedAt = time.Now().Unix()
	}
	if cfg.PromptTemplate == "" {
		cfg.PromptTemplate = getDefaultPromptTemplate()
	}

	// 默认颜色映射
	if len(cfg.ColorMappings) == 0 {
		cfg.ColorMappings = map[string]string{
			"black":  "黑色",
			"white":  "白色",
			"red":    "红色",
			"blue":   "蓝色",
			"gray":   "灰色",
			"yellow": "黄色",
			"green":  "绿色",
			"silver": "银色",
			"golden": "金色",
		}
	}
}

// =============================================================================
// CLIP 文本生成
// =============================================================================

// GenerateClipText produces CLIP retrieval text for the given intent.
//
// It uses the active industry's configuration and prefers LLM generation,
// falling back to rule-based generation if the LLM is unavailable or fails.
//
// ★ G-16 (2026-10-28): this method reads the process-global "active industry".
// It MUST NOT be used on a per-request code path, otherwise concurrent
// requests share (and overwrite) the same industry state.
// Request paths must use GenerateClipTextForIndustry instead.
func (pm *PromptManager) GenerateClipText(intent *ParsedIntent) string {
	cfg := pm.GetActiveConfig()
	if cfg == nil {
		return ""
	}
	return pm.generateClipText(cfg, intent)
}

// GenerateClipTextForIndustry produces CLIP retrieval text using the
// configuration of the given industry.
//
// ★ G-16 (2026-10-28): request-scoped counterpart of GenerateClipText.
// It resolves the industry configuration for this single call and never
// mutates any shared state, so concurrent requests cannot contaminate
// each other's CLIP prompt.
func (pm *PromptManager) GenerateClipTextForIndustry(
	industry string,
	intent *ParsedIntent,
) string {
	pm.mu.RLock()
	cfg, _ := pm.resolveIndustryConfigLocked(industry)
	pm.mu.RUnlock()

	if cfg == nil {
		return ""
	}
	return pm.generateClipText(cfg, intent)
}

// generateClipText renders CLIP text for an explicit industry configuration.
//
// The caller owns cfg, so no shared state is touched here.
func (pm *PromptManager) generateClipText(
	cfg *IndustryConfig,
	intent *ParsedIntent,
) string {
	// 优先使用 LLM
	if pm.llmClient != nil {
		text, err := pm.generateWithLLM(cfg, intent)
		if err == nil && text != "" {
			return text
		}
		log.Printf("[PromptManager] LLM generation failed: %v", err)
	}

	// 降级到规则
	return pm.generateWithRules(cfg, intent)
}

// resolveIndustryConfigLocked resolves the industry configuration to use for
// the given industry, using a deterministic fallback chain:
//
//  1. the exact (trimmed) industry id, if registered;
//  2. the built-in DefaultIndustry, if registered;
//  3. the manager's default industry, if registered;
//  4. the lexicographically smallest registered industry id.
//
// Steps 2-4 make the resolution deterministic: previously an unknown industry
// silently fell back to an *arbitrary* map entry, so the same request could
// receive a different industry's prompt on every call.
//
// The caller must hold pm.mu (read or write).
func (pm *PromptManager) resolveIndustryConfigLocked(
	industry string,
) (*IndustryConfig, string) {
	industry = strings.TrimSpace(industry)
	if industry != "" {
		if cfg, ok := pm.industries[industry]; ok && cfg != nil {
			return cfg, industry
		}
	}

	if cfg, ok := pm.industries[DefaultIndustry]; ok && cfg != nil {
		return cfg, DefaultIndustry
	}

	if pm.defaultIndustry != "" {
		if cfg, ok := pm.industries[pm.defaultIndustry]; ok && cfg != nil {
			return cfg, pm.defaultIndustry
		}
	}

	ids := make([]string, 0, len(pm.industries))
	for id, cfg := range pm.industries {
		if cfg != nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, ""
	}
	sort.Strings(ids)
	return pm.industries[ids[0]], ids[0]
}

// =============================================================================
// ★ P0 FIX (2026-10-10, refactor #intent-prompt-externalize + #intent-prompt-merge):
//   意图解析的 prompt 现拆出为 IndustryConfig.IntentPrompt sub-section,
//   复用 PromptManager 的热加载能力, 改 prompt 不再需要重编 hub_app.
//
// 收益:
//   1. 改 prompt 不用重编 hub_app: 直接编辑 config/prompts/<industry>.json
//   2. fsnotify 监听文件改动 → TriggerReload → 立即生效
//   3. 不同行业用不同 prompt + 不同 examples, 提升意图分类准确率
//   4. 业务知识 (object_mappings/color_mappings/...) 与 CLIP 文本生成共用一份
//   5. 意图解析 prompt 与 CLIP 文本 prompt 语义解耦, 互不干扰
//
// 配置格式 (config/prompts/security.json 的 intent_prompt section):
//   {
//     "id": "security",
//     ...
//     "intent_prompt": {
//        "system_template": "你是一个视频监控意图解析助手。",
//        "examples": [
//          {"input": "黑色汽车", "output": "{...}", "weight": 10},
//          ...
//        ]
//     }
//   }
//
// usage:
//   prompt, err := promptManager.GetIntentPrompt("security", query)
// =============================================================================
func (pm *PromptManager) GetIntentPrompt(industry string, query string) (string, error) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	// ★ G-16 (2026-10-28): 行业解析必须是确定性的.
	//   旧实现对未注册 industry 回退到 map 中"任意一个" config,
	//   依赖 map 迭代顺序 → 同一请求每次可能拿到不同行业的 prompt.
	//   现在按: 精确匹配 → DefaultIndustry → manager 默认行业 → 排序后第一个.
	cfg, resolved := pm.resolveIndustryConfigLocked(industry)
	if cfg == nil {
		return "", fmt.Errorf(
			"no industry config available (industry=%s)",
			industry,
		)
	}
	if resolved != strings.TrimSpace(industry) {
		log.Printf(
			"[PromptManager] industry %q not registered, fallback to %q",
			industry, resolved,
		)
	}

	// ★ 优先用 IntentPrompt sub-section, 不存在则回退到旧字段 (向后兼容)
	var systemTpl string
	var examples []PromptExample
	maxN := 8

	if cfg.IntentPrompt != nil {
		systemTpl = cfg.IntentPrompt.SystemTemplate
		examples = cfg.IntentPrompt.Examples
		if cfg.IntentPrompt.MaxExamples > 0 {
			maxN = cfg.IntentPrompt.MaxExamples
		}
	} else {
		// 旧格式兼容 (cfg.PromptTemplate 充当 system + cfg.Examples 充当 few-shot)
		systemTpl = cfg.PromptTemplate
		examples = cfg.Examples
	}

	// 1. 拼接 system template + top-N examples (按 weight 排序)
	if len(examples) > maxN {
		// 按 weight 降序, 相同 weight 时保持顺序
		sorted := make([]PromptExample, len(examples))
		copy(sorted, examples)
		sort.SliceStable(sorted, func(i, j int) bool {
			return sorted[i].Weight > sorted[j].Weight
		})
		examples = sorted[:maxN]
	}

	// 2. 拼接 system prompt
	var sb strings.Builder
	if systemTpl != "" {
		sb.WriteString(systemTpl)
	} else {
		// 默认 fallback
		sb.WriteString("你是一个视频监控系统意图解析助手。")
	}

	if len(examples) > 0 {
		sb.WriteString("\n\n示例:\n\n")
		for _, ex := range examples {
			sb.WriteString(fmt.Sprintf("输入: %q\n输出: %s\n\n", ex.Input, ex.Output))
		}
	}

	// 3. 末尾的查询占位 (用 %q 保留中文引号安全)
	sb.WriteString(fmt.Sprintf("输入: %q\n输出:", query))

	return sb.String(), nil
}

func (pm *PromptManager) generateWithLLM(cfg *IndustryConfig, intent *ParsedIntent) (string, error) {
	color := intent.Color
	if color == "" {
		color = "无"
	}

	vehicleType := intent.VehicleType
	if vehicleType == "" && len(intent.ObjectTypes) > 0 {
		vehicleType = intent.ObjectTypes[0]
	}
	if vehicleType == "" {
		vehicleType = "无"
	}

	location := intent.Location
	if location == "" {
		location = "无"
	}

	activity := intent.Activity
	// ★ P1 FIX (2026-09-02): 不再用 intent.Intent 作为 activity
	// Bug: "宝马" → Intent="vehicle_search" → LLM prompt 中 activity="vehicle_search"
	//       被 PromptTemplate 替换后产生 "宝马在场景中 vehicle_search" 的怪异描述
	// 修正: activity 只取用户显式提取的 Activity 字段; 无则填 "无"
	//       让 LLM 基于其余字段(color/vehicleType/location)自由生成描述
	if activity == "" {
		activity = "无"
	}

	extraFeatures := ""
	if len(intent.ObjectTypes) > 1 {
		extraFeatures = strings.Join(intent.ObjectTypes[1:], "、")
	}
	if intent.SpatialContext != "" {
		if extraFeatures != "" {
			extraFeatures += "，"
		}
		extraFeatures += intent.SpatialContext
	}
	if extraFeatures == "" {
		extraFeatures = "无"
	}

	prompt := fmt.Sprintf(cfg.PromptTemplate, color, vehicleType, location, activity, extraFeatures)

	chatReq := &llm.ChatRequest{
		Messages: []llm.ChatMessage{
			{Role: "system", Content: "你是一个视频监控系统的高效文本检索助手，输出简洁的检索文本。"},
			{Role: "user", Content: prompt},
		},
		Temperature: 0.2,
		MaxTokens:   64,
		TopP:        0.9,
	}

	// 修复 (2026-09-03): 加 5s 兜底超时, 防止 llama-server 卡死.
	rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := pm.llmClient.ChatCompletion(rctx, chatReq)
	if err != nil {
		return "", err
	}

	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("no LLM response")
	}

	text := strings.TrimSpace(resp.Choices[0].Message.Content)
	text = strings.Trim(text, "\"'\" ")
	text = strings.TrimRight(text, "。.!?？,")
	text = compressSpacesProxy(text)

	if len(text) < 5 {
		return "", fmt.Errorf("text too short")
	}
	if len(text) > MaxTextLength {
		text = text[:MaxTextLength]
	}

	return text, nil
}

func (pm *PromptManager) generateWithRules(cfg *IndustryConfig, intent *ParsedIntent) string {
	var parts []string

	objectType := pm.resolveObjectType(cfg, intent)
	if objectType == "" {
		objectType = "物体"
	}

	if intent.Color != "" {
		parts = append(parts, intent.Color+objectType)
	} else {
		parts = append(parts, objectType)
	}

	if intent.Location != "" {
		parts = append(parts, "在"+intent.Location)
	}

	if intent.Activity != "" {
		parts = append(parts, intent.Activity)
	}
	// ★ P0 FIX (2026-09-02): 不再用 intent.Intent 作为 activity
	// Bug: "宝马" → Intent="vehicle_search" → ClipText="宝马，vehicle_search"
	// 原因: intent.Intent 是内部分类标签, 不应出现在 CLIP 描述中

	result := strings.Join(parts, "，")
	if len(result) > MaxTextLength {
		result = result[:MaxTextLength]
	}
	return result
}

func (pm *PromptManager) resolveObjectType(cfg *IndustryConfig, intent *ParsedIntent) string {
	if intent.VehicleType != "" {
		for _, brand := range cfg.BrandNames {
			if intent.VehicleType == brand {
				return intent.VehicleType
			}
		}
		return intent.VehicleType
	}

	if len(intent.ObjectTypes) > 0 {
		first := intent.ObjectTypes[0]
		if candidates, ok := cfg.ObjectMappings[first]; ok {
			return candidates[0]
		}
		return first
	}

	return ""
}

// =============================================================================
// 默认 Prompt 模板
// =============================================================================

func getDefaultPromptTemplate() string {
	return `你是一个视频监控系统的文本检索助手。

## 你的任务
将用户的自然语言查询转换为 CN-CLIP 模型友好的检索文本。

## CN-CLIP 特性说明
- 基于 Transformer 的视觉-语言对比学习模型
- 训练数据是大量中文图文对（自然语言描述，非关键词）
- 对自然语言描述的匹配效果显著优于关键词列表

## 输出要求
1. 使用完整的短语或短句，描述画面中可观察的内容
2. 用中文逗号分隔各个描述部分
3. 包含视觉特征：颜色、物体、动作、位置
4. 长度控制在 15-40 字

## 输入信息
颜色: %s
物体类型: %s
位置: %s
行为/动作: %s
其他特征: %s

## 输出 (仅返回检索文本)`
}

// =============================================================================
// 内置行业配置
// =============================================================================

func (pm *PromptManager) loadBuiltInIndustries() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.loadBuiltInIndustriesLocked()
}

func (pm *PromptManager) loadBuiltInIndustriesLocked() {
	for id, cfg := range getBuiltInIndustries() {
		pm.industries[id] = cfg
	}
}

// GetBuiltInIndustries returns the built-in industry configurations.
func GetBuiltInIndustries() map[string]*IndustryConfig {
	return getBuiltInIndustries()
}

func getBuiltInIndustries() map[string]*IndustryConfig {
	return map[string]*IndustryConfig{
		"security": {
			ID:          "security",
			Name:        "智慧安防",
			Description: "通用智慧安防场景，支持人、车、物识别",
			IsDefault:   true,
			ObjectMappings: map[string][]string{
				"person":     {"人", "人物", "行人", "男子", "女子", "老人", "小孩"},
				"car":       {"汽车", "轿车", "车辆", "小汽车"},
				"truck":     {"卡车", "货车", "大货车"},
				"bus":       {"公交车", "大巴", "客车"},
				"motorcycle": {"摩托车", "摩托", "电动车"},
				"bicycle":   {"自行车", "单车"},
			},
			ColorMappings: map[string]string{
				"black": "黑色", "white": "白色", "red": "红色",
				"blue": "蓝色", "gray": "灰色", "yellow": "黄色",
				"green": "绿色", "silver": "银色", "golden": "金色",
			},
			BrandNames:      []string{"宝马", "奔驰", "奥迪", "大众", "丰田", "本田", "特斯拉", "比亚迪"},
			LocationKeywords: []string{"东门", "西门", "南门", "北门", "停车场", "路口"},
			ActionKeywords: []string{"行走", "站立", "奔跑", "骑行", "停放", "经过", "闯入"},
			Examples: []PromptExample{
				{Input: "穿红衣服的人", Output: "穿红色衣服的人，人物，行走"},
				{Input: "黑色宝马停在东门", Output: "黑色宝马汽车在东门，停放中"},
			},
		},
		"manufacturing": {
			ID:          "manufacturing",
			Name:        "工业制造",
			Description: "工业制造场景，支持设备、仪表、安全检测",
			ObjectMappings: map[string][]string{
				"worker":     {"工人", "作业人员", "操作员"},
				"helmet":     {"安全帽", "头盔"},
				"machine":    {"设备", "机器", "机械"},
				"gauge":      {"仪表", "表盘", "显示屏"},
				"fire":       {"火焰", "火灾", "冒烟"},
				"smoke":      {"烟雾", "烟气"},
			},
			ColorMappings: map[string]string{
				"red": "红色", "yellow": "黄色", "green": "绿色", "orange": "橙色",
			},
			LocationKeywords: []string{"车间", "生产线", "仓库", "配电室", "危化品区"},
			ActionKeywords: []string{"作业", "巡检", "维修", "违规", "异常", "正常"},
			Examples: []PromptExample{
				{Input: "车间工人没戴安全帽", Output: "工人未戴安全帽，违规，作业异常"},
				{Input: "设备仪表显示告警", Output: "设备仪表告警，异常状态"},
			},
		},
		"retail": {
			ID:          "retail",
			Name:        "零售分析",
			Description: "零售分析场景，支持客流、商品、热度分析",
			ObjectMappings: map[string][]string{
				"person":  {"顾客", "消费者", "客人"},
				"staff":   {"店员", "营业员", "导购"},
				"shelf":   {"货架", "陈列架"},
				"product": {"商品", "产品"},
				"cart":    {"购物车", "购物篮"},
			},
			LocationKeywords: []string{"入口", "出口", "收银台", "货架", "热卖区"},
			ActionKeywords: []string{"选购", "排队", "结账", "停留", "走动", "热销"},
			Examples: []PromptExample{
				{Input: "收银台排队人数多", Output: "收银台排队，人多，排队等候"},
				{Input: "货架前顾客停留", Output: "顾客在货架前选购，停留，浏览商品"},
			},
		},
		"agriculture": {
			ID:          "agriculture",
			Name:        "智慧农业",
			Description: "智慧农业场景，支持作物、病虫害、设备监控",
			ObjectMappings: map[string][]string{
				"crop":     {"作物", "庄稼", "农作物", "蔬果"},
				"person":   {"农户", "工作人员"},
				"machine":  {"农机", "拖拉机", "收割机"},
				"pest":     {"害虫", "病虫害"},
				"disease":  {"病害", "枯萎", "黄叶"},
				"equipment": {"喷灌设备", "大棚", "传感器"},
			},
			ColorMappings: map[string]string{
				"yellow": "黄叶", "brown": "枯萎", "green": "正常", "red": "病害",
			},
			LocationKeywords: []string{"大棚", "农田", "果园", "灌溉区", "仓库"},
			ActionKeywords: []string{"生长", "灌溉", "施肥", "病虫害", "成熟", "采摘"},
			Examples: []PromptExample{
				{Input: "大棚黄瓜叶片发黄", Output: "黄瓜作物黄叶，病害，生长异常"},
				{Input: "灌溉设备运行", Output: "喷灌设备运行中，正常灌溉"},
			},
		},
	}
}

// =============================================================================
// 工具函数
// =============================================================================

// compressSpacesProxy collapses runs of whitespace into a single space.
//
// It is a proxy for the equivalent helper in intent.go to avoid an import cycle.
func compressSpacesProxy(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	return s
}
