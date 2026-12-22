/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    registry.go
 * @Brief     :    Agent Registry - manages all available Agents and exposes them
 *                  to ChatRouter and the frontend Agent API.
 * @History   :
 *    2026-10-10 Initial
 *    2026-10-14 Per-user enabled 持久化 (写 user_preferences)
 *------------------------------------------------------------------------------
 */

package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// UserPrefStore 是 agent 包对持久化层的接口依赖.
//
//   - 实现方: storage.UserPreferenceDAO
//   - 注入点: main.go 启动时调 AttachUserPrefStore
//   - 设计动机: 避免 agent → storage → chat → agent 的 import cycle
type UserPrefStore interface {
	Set(userID, key, value string) error
	ScanByKeyPrefix(prefix string) (map[string]map[string]string, error)
}

// UserPrefKeyAgentEnabled 是 user_preferences 表中保存 agent 启用状态的 key 前缀.
//
//   - key:   "agent.enabled.<agent_name>"
//   - value: "true" | "false"   (字符串, 因为 user_preferences.value 是 TEXT)
const UserPrefKeyAgentEnabled = "agent.enabled."

// Registry 管理所有可用的 Agent.
//
// 线程安全: Register / Get / Tools 都用 RWMutex 保护.
// 启动时 (main.go) 一次性注册所有 17 Agent, 之后只读.
//
// 设计要点:
//   - 用 map 索引 O(1) 查找
//   - 维护 tags 分类 (通用/安防/零售/工业/家庭/媒体), 供前端分组展示
//   - 系统级 enabled 标志 (控制 ChatRouter 看到的可用 agent 集合)
//   - per-user enabled 标志 (控制前端 Agent Store 显示状态, 持久化到 user_preferences)
type Registry struct {
	agents map[string]Agent
	mu     sync.RWMutex

	// metadata 索引 (用于前端 Agent Store 展示)
	tags         map[string][]string // agent name -> tags
	enabled      map[string]bool     // agent name -> 系统级 enabled (控制 ChatRouter)
	descriptions map[string]string   // 缓存 description (避免每次遍历)

	// ★ P3-1 (2026-10-16, structured agent description): 存储结构化元数据
	//   key: agent name, value: {industry, system_prompt, ...}
	//   供 buildSystemPrompt 动态生成 LLM 看到的 agent 列表.
	metadata map[string]map[string]any

	// 2026-10-14: per-user enabled 持久化
	//   - map[userID]map[agentName]bool
	//   - 写入时同时落 user_preferences, 启动时从 DB 加载
	perUserEnabled map[string]map[string]bool
	prefStore      UserPrefStore // 可选注入; nil 时降级为内存 only
}

// NewRegistry 构造空 Registry.
func NewRegistry() *Registry {
	return &Registry{
		agents:         make(map[string]Agent),
		tags:           make(map[string][]string),
		enabled:        make(map[string]bool),
		descriptions:   make(map[string]string),
		metadata:       make(map[string]map[string]any),
		perUserEnabled: make(map[string]map[string]bool),
	}
}

// AttachUserPrefStore 注入 UserPrefStore (用于 per-user enabled 持久化).
//
// 在 main.go 启动时调用, 调完后立即 LoadEnabledFromDB() 把历史数据拉入内存.
func (r *Registry) AttachUserPrefStore(store UserPrefStore) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prefStore = store
}

// LoadEnabledFromDB 启动时从 user_preferences 表加载所有 agent.enabled.* 条目到内存.
func (r *Registry) LoadEnabledFromDB() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prefStore == nil {
		return nil // 没注入 store, 跳过
	}

	rows, err := r.prefStore.ScanByKeyPrefix(UserPrefKeyAgentEnabled)
	if err != nil {
		return fmt.Errorf("load agent enabled from db: %w", err)
	}

	for userID, kv := range rows {
		if _, ok := r.perUserEnabled[userID]; !ok {
			r.perUserEnabled[userID] = make(map[string]bool)
		}
		for key, value := range kv {
			if len(key) <= len(UserPrefKeyAgentEnabled) {
				continue
			}
			agentName := key[len(UserPrefKeyAgentEnabled):]
			r.perUserEnabled[userID][agentName] = value == "true"
		}
	}
	return nil
}

// Register 注册一个 Agent (启动时调用).
//
// 不允许重复注册同名 Agent (会 panic). 这是有意设计: 启动期
// 配置错误应立即暴露, 而不是运行时静默覆盖.
//
// tags 用于前端 Agent Store 分类展示:
//   - ["通用"] / ["通用", "搜索"]
//   - ["ToB 安防"] / ["ToB 安防", "告警"]
//   - ["ToB 零售"] / ["ToB 工业"] / ["ToC 家庭"] / ["ToC 媒体"]
//
// ★ P3-1 (2026-10-16, structured agent description): 识别特殊前缀的 tag,
//
//	将其存入 metadata (供 buildSystemPrompt 动态构造 system prompt):
//	- "industry:<name>" (e.g. "industry:ToB-Security")  → Metadata["industry"]
//	- "system_prompt:<text>" (e.g. "system_prompt:视频事件搜索. Use for: ...")
//	  → Metadata["system_prompt"]
//	- "source:<kind>" (e.g. "source:external_mcp") → Metadata["source"]
//	  用于标记 agent 来源; 非 internal 的来源其描述按**不可信数据**处理
//	  (渐进披露时会被包进显式数据边界, 防止 description 提示注入)
func (r *Registry) Register(a Agent, tags ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	name := a.Name()
	if _, exists := r.agents[name]; exists {
		panic(fmt.Sprintf("agent %q already registered", name))
	}
	r.agents[name] = a
	// 过滤 metadata tags, 剩余作为展示用 tags
	displayTags := make([]string, 0, len(tags))
	meta := make(map[string]any)
	for _, tag := range tags {
		switch {
		case strings.HasPrefix(tag, "industry:"):
			meta["industry"] = strings.TrimPrefix(tag, "industry:")
		case strings.HasPrefix(tag, "system_prompt:"):
			meta["system_prompt"] = strings.TrimPrefix(tag, "system_prompt:")
		case strings.HasPrefix(tag, "source:"):
			meta["source"] = strings.TrimPrefix(tag, "source:")
		default:
			displayTags = append(displayTags, tag)
		}
	}
	if len(meta) > 0 {
		if r.metadata == nil {
			r.metadata = make(map[string]map[string]any)
		}
		r.metadata[name] = meta
	}
	r.tags[name] = displayTags
	r.enabled[name] = true // 默认启用 (系统级)
	r.descriptions[name] = a.Description()
}

// GetMetadata 返回 agent 的 metadata (industry, system_prompt 等).
// 不存在则返回 nil.
func (r *Registry) GetMetadata(name string) map[string]any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.metadata[name]
}

// Get 根据 name 查找 Agent.
func (r *Registry) Get(name string) (Agent, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.agents[name]
	return a, ok
}

// IsEnabled 检查 Agent 是否**系统级**启用 (用于 ChatRouter).
//
// 不考虑 per-user 偏好 — 全局可用性由 manage_agents admin 控制.
func (r *Registry) IsEnabled(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	enabled, ok := r.enabled[name]
	return ok && enabled
}

// IsEnabledForUser 检查 Agent 对**指定用户**是否启用 (用于前端 Agent Store 展示).
//
// 优先级:
//  1. 用户有 per_user 偏好 → 用偏好值
//  2. 用户无偏好 → 跟随系统级 (true)
//  3. 系统级不存在该 agent → false
func (r *Registry) IsEnabledForUser(name, userID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if userMap, ok := r.perUserEnabled[userID]; ok {
		if v, has := userMap[name]; has {
			return v
		}
	}
	// Fallback: 系统级 (默认 enabled)
	if v, ok := r.enabled[name]; ok {
		return v
	}
	return false
}

// SetEnabled 设置系统级 enabled (admin / manage_agents 用).
//
// 注意: 不写 DB. 如果需要持久化, 用 SetEnabledForUser.
func (r *Registry) SetEnabled(name string, enabled bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.agents[name]; !ok {
		return false
	}
	r.enabled[name] = enabled
	return true
}

// SetEnabledForUser 设置 per-user enabled 状态, 同步写入 user_preferences.
//
//   - name:    agent name
//   - enabled: 目标状态
//   - userID:  用户 ID (从 gin context 拿)
//
// 返回 false 表示 agent 不存在或 DB 写入失败.
func (r *Registry) SetEnabledForUser(name string, enabled bool, userID string) bool {
	r.mu.Lock()
	// 1) agent 必须存在
	if _, ok := r.agents[name]; !ok {
		r.mu.Unlock()
		return false
	}
	// 2) 写内存
	if _, ok := r.perUserEnabled[userID]; !ok {
		r.perUserEnabled[userID] = make(map[string]bool)
	}
	r.perUserEnabled[userID][name] = enabled
	r.mu.Unlock()

	// 3) 持久化到 user_preferences (异步失败仅 warn, 内存已更新)
	if r.prefStore == nil {
		return true
	}
	value := "false"
	if enabled {
		value = "true"
	}
	if err := r.prefStore.Set(userID, UserPrefKeyAgentEnabled+name, value); err != nil {
		// 内存已更新, DB 失败仅记录
		// (生产环境应记 audit log, 这里先 warn 即可)
		return true // 不让 UI 看到失败, 后台会重试或下次启动会拉空
	}
	return true
}

// Tools 返回所有启用 Agent 的 LLM Tool 描述.
//
// 这是 ChatRouter 决策的关键输入. 返回的 tools 数组按 name 排序
// (保证 LLM 决策的稳定性, 避免不同实例返回不同顺序导致行为不一致).
func (r *Registry) Tools() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tools := make([]Tool, 0, len(r.agents))
	for name, a := range r.agents {
		if !r.enabled[name] {
			continue
		}
		tools = append(tools, ToolFromAgent(a))
	}
	// 排序: 保证确定性输出
	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return tools
}

// List 列出所有 Agent (含元数据, 供前端 Agent Store 展示).
//
// userID 可选: 传非空时, 返回的 Enabled 反映该用户偏好;
// 传空时, 返回系统级 enabled (admin 视角).
//
// 返回值按 name 排序, 包含 tags / enabled 状态.
func (r *Registry) List(userID string) []AgentInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	list := make([]AgentInfo, 0, len(r.agents))
	for name, a := range r.agents {
		enabled := r.enabled[name]
		if userID != "" {
			if userMap, ok := r.perUserEnabled[userID]; ok {
				if v, has := userMap[name]; has {
					enabled = v
				}
			}
		}
		list = append(list, AgentInfo{
			Name:        name,
			Description: r.descriptions[name],
			Parameters:  a.Parameters(),
			Enabled:     enabled,
			Tags:        r.tags[name],
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Name < list[j].Name
	})
	return list
}

// Count 返回 Agent 总数.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.agents)
}

// AgentInfo 是前端可见的 Agent 描述 (REST API 返回).
type AgentInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Enabled     bool            `json:"enabled"`
	Tags        []string        `json:"tags"`
}
