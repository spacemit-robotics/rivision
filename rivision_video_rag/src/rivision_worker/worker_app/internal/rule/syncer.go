// Package rule 实现 Worker 端告警规则的 CEL DSL 评估引擎.
//
// ★ Layer 2 方案 C (2026-10-10):
//   Hub 端通过 RuleCondition[] 定义告警规则, 同步到 Worker 后被转换 (buildCELFromRule)
//   为 CEL 表达式, 编译为程序 (cel.Program) 缓存. 每次 alarm.event / alarm.enriched
//   到达时, 用检测上下文 (DetectionContext) 评估表达式, 决定是否上报 Hub.
//
// 安全:
//   cel-go 默认 sandbox 模式, 仅允许白名单变量和函数, 无代码注入风险.
package rule

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/rivision/rivision_worker/worker_app/internal/serviceauth"
)

// HubRuleCondition Hub 端 RuleCondition JSON 结构
// (兼容 hub_app/internal/storage/rule.go 的 RuleCondition 定义)
type HubRuleCondition struct {
	Field    string      `json:"field"`
	Operator string      `json:"operator"`
	Value    interface{} `json:"value"`
}

// HubRuleStage Hub 端 RuleStage JSON 结构
type HubRuleStage struct {
	Type       string             `json:"type"`
	ModelID    string             `json:"model_id"`
	Conditions []HubRuleCondition `json:"conditions"`
}

// HubRule Hub 端 Rule JSON 结构 (sync 接口返回的格式)
type HubRule struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Stages    []HubRuleStage `json:"stages"`
	CameraIDs []string      `json:"camera_ids"`
	Enabled   bool          `json:"enabled"`
	Priority  int           `json:"priority"`
	UpdatedAt int64         `json:"updated_at"`
}

// HubRuleSyncResponse Hub SyncForWorker 接口的 JSON 响应
type HubRuleSyncResponse struct {
	Success   bool      `json:"success"`
	Rules     []HubRule `json:"rules"`
	Cursor    int64     `json:"cursor"`
	Count     int       `json:"count"`
	SyncedAtTs int64    `json:"synced_at_ts"`
}

// HubSyncer Worker 端从 Hub 拉取规则并编译到评估器.
//
// 工作模式: 定时 (默认 60s) 拉取 GET {HubURL}/api/v1/rules/sync/{nodeID}?since_ts={cursor},
// 解析 HubRule[] → 转换 RuleCondition[] 为 CEL 表达式 → Compile 到评估器.
type HubSyncer struct {
	hubURL    string
	nodeID    string
	evaluator *RuleEvaluator
	client    *http.Client

	// ★ Layer 2 方案 C (2026-10-10): 缓存最近一次同步的 rules 列表
	// 用于 GetEnabledClassIDs() 计算 union class_id 推 vision-taskd
	muRules     sync.RWMutex
	lastRules   []HubRule

	// cursor 上次同步游标 (max updated_at). 首次 0 = 全量.
	mu     sync.Mutex
	cursor int64

	// 间隔
	interval time.Duration

	// stopCh 用于退出循环
	stopCh chan struct{}
}

// NewHubSyncer 创建 syncer (不启动)
func NewHubSyncer(hubURL, nodeID string, evaluator *RuleEvaluator) *HubSyncer {
	return &HubSyncer{
		hubURL:    strings.TrimRight(hubURL, "/"),
		nodeID:    nodeID,
		evaluator: evaluator,
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
		interval: 60 * time.Second,
		stopCh:   make(chan struct{}),
	}
}

// SetInterval 覆盖默认同步间隔 (默认 60s).
func (s *HubSyncer) SetInterval(d time.Duration) {
	s.interval = d
}

// Start 启动后台同步循环. ctx 控制生命周期.
func (s *HubSyncer) Start(ctx context.Context) {
	go s.run(ctx)
}

func (s *HubSyncer) run(ctx context.Context) {
	// 启动先跑一次 (不等第一个 interval)
	if err := s.syncOnce(ctx); err != nil {
		log.Warn().Err(err).Msg("Hub rule syncer: initial sync failed")
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-ticker.C:
			if err := s.syncOnce(ctx); err != nil {
				log.Warn().Err(err).Msg("Hub rule syncer: sync failed")
			}
		}
	}
}

// Stop 停止同步循环
func (s *HubSyncer) Stop() {
	close(s.stopCh)
}

// syncOnce 执行一次拉取 + 编译
func (s *HubSyncer) syncOnce(ctx context.Context) error {
	s.mu.Lock()
	cursor := s.cursor
	s.mu.Unlock()

	// s.hubURL 已是 http://10.5.90.161:9280/api/v1 (含 /api/v1)
	// 路径直接拼 /rules/sync/{nodeID}
	url := fmt.Sprintf("%s/rules/sync/%s?since_ts=%d", s.hubURL, s.nodeID, cursor)
	log.Debug().Str("url", url).Int64("cursor", cursor).Msg("Hub rule syncer: fetching")

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return fmt.Errorf("new request: %w", err)
	}
	if s.nodeID != "" {
		req.Header.Set("X-Node-ID", s.nodeID)
	}
	// Hub 的 /rules/sync 用服务身份鉴权 (不是用户会话): 携带共享密钥.
	serviceauth.Apply(req)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("http GET: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("hub returned status %d: %s", resp.StatusCode, string(body[:min(200, len(body))]))
	}

	var syncResp HubRuleSyncResponse
	if err := json.Unmarshal(body, &syncResp); err != nil {
		return fmt.Errorf("unmarshal: %w", err)
	}
	if !syncResp.Success {
		return fmt.Errorf("hub returned success=false")
	}

	// 编译每条规则
	compiled := 0
	invalidated := 0
	for _, r := range syncResp.Rules {
		celExpr := BuildCELFromHubRule(r)
		if celExpr == "" {
			// 无效规则, invalidate
			s.evaluator.Invalidate(r.ID)
			invalidated++
			log.Info().Str("rule_id", r.ID).Str("name", r.Name).Bool("enabled", r.Enabled).
				Msg("Hub rule syncer: rule skipped (no conditions or disabled)")
			continue
		}
		if err := s.evaluator.Compile(r.ID, celExpr); err != nil {
			log.Warn().Err(err).Str("rule_id", r.ID).Str("name", r.Name).Str("expr", celExpr).
				Msg("Hub rule syncer: CEL compile failed")
			continue
		}
		compiled++
		log.Info().Str("rule_id", r.ID).Str("name", r.Name).Str("cel", celExpr).
			Msg("Hub rule syncer: rule compiled")
	}

	// ★ Layer 2 方案 C (2026-10-10): 缓存 rules 用于 GetEnabledClassIDs
	s.muRules.Lock()
	s.lastRules = syncResp.Rules
	s.muRules.Unlock()

	// 更新 cursor
	s.mu.Lock()
	newCursor := cursor
	for _, r := range syncResp.Rules {
		if r.UpdatedAt > newCursor {
			newCursor = r.UpdatedAt
		}
	}
	if newCursor > s.cursor {
		s.cursor = newCursor
	}
	s.mu.Unlock()

	log.Info().Int("compiled", compiled).Int("invalidated", invalidated).
		Int("total", len(syncResp.Rules)).
		Int64("cursor", newCursor).
		Msg("Hub rule syncer: sync complete")
	return nil
}

// GetCursor 获取当前 cursor (调试用)
func (s *HubSyncer) GetCursor() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursor
}

// GetEnabledClassIDs 返回启用规则涉及的 COCO class_id 集合 (用于 vision-taskd union rule)
//
// Layer 2 方案 C (2026-10-10): 计算逻辑
//   1. 遍历已启用的 Hub 规则
//   2. 如果规则通过 CameraIDs 指定摄像头, 仅当 cameraID 匹配时计入
//   3. 提取每条规则 stages[*].conditions[*].field == "class_name" 的 value
//      把 COCO 英文类名映射成 class_id
//
// 参数 cameraID: 当前要创建 task 的摄像头 ID, 空字符串 = 所有摄像头
// 返回: 涉及的 class_id 列表 (去重)
func (s *HubSyncer) GetEnabledClassIDs(cameraID string) []int {
	s.muRules.RLock()
	rules := s.lastRules
	s.muRules.RUnlock()

	seen := make(map[int]bool, 8)
	out := make([]int, 0, 8)

	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		// cameraID 匹配: 规则未指定 camera (空=全部) 或包含当前 camera
		if len(r.CameraIDs) > 0 && cameraID != "" {
			matched := false
			for _, cid := range r.CameraIDs {
				if cid == cameraID {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		// 提取 class_name 字段的 value
		for _, st := range r.Stages {
			for _, cond := range st.Conditions {
				if cond.Field != "class_name" {
					continue
				}
				// value 可能是 string 或 []string
				switch v := cond.Value.(type) {
				case string:
					if id, ok := cocoClassToID[v]; ok {
						if !seen[id] {
							seen[id] = true
							out = append(out, id)
						}
					}
				case []interface{}:
					for _, item := range v {
						if s, ok := item.(string); ok {
							if id, ok := cocoClassToID[s]; ok {
								if !seen[id] {
									seen[id] = true
									out = append(out, id)
								}
							}
						}
					}
				}
			}
		}
	}
	return out
}

// cocoClassToID COCO 英文类名 → class_id 映射 (子集, 覆盖业务高频类)
var cocoClassToID = map[string]int{
	"person":      0,
	"bicycle":     1,
	"car":         2,
	"motorcycle":  3,
	"bus":         5,
	"truck":       7,
	"traffic":     9,
	"dog":         16,
	"cat":         15,
	"bird":        14,
	"horse":       17,
	"sheep":       18,
	"cow":         19,
	"backpack":    24,
	"handbag":     26,
	"suitcase":    28,
	"umbrella":    25,
	"tie":         27,
	"skateboard":  36,
	"surfboard":   37,
	"tennis":      38,
	"bottle":      39,
	"cup":         41,
	"fork":        42,
	"knife":       43,
	"spoon":       44,
	"bowl":        45,
	"banana":      46,
	"apple":       47,
	"cell phone":  67,
	"laptop":      63,
}

// min helper (Go 1.21+)
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// formatValue 把 interface{} 转为 CEL 表达式中的字面量
func formatValue(v interface{}) string {
	switch val := v.(type) {
	case string:
		return strconv.Quote(val)
	case float64:
		// JSON 数字默认 float64, 转 int 如果是整型
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case bool:
		return strconv.FormatBool(val)
	case []interface{}:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = formatValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		// fallback: marshal as JSON
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// ConditionToCEL 单个条件转 CEL 表达式片段.
func ConditionToCEL(cond HubRuleCondition) string {
	field := cond.Field
	op := cond.Operator
	val := cond.Value

	switch field {
	case "class_name", "class_zh_name":
		v := formatValue(val)
		switch op {
		case "==":
			return field + " == " + v
		case "!=":
			return field + " != " + v
		case "in":
			return field + " in " + v
		case "not_in":
			return "!(" + field + " in " + v + ")"
		case "contains":
			return field + ".contains(" + v + ")"
		}
	case "confidence":
		v := formatValue(val)
		switch op {
		case ">":
			return "confidence > " + v
		case ">=":
			return "confidence >= " + v
		case "<":
			return "confidence < " + v
		case "<=":
			return "confidence <= " + v
		case "==":
			return "confidence == " + v
		case "!=":
			return "confidence != " + v
		}
	case "camera_id", "stream_id":
		v := formatValue(val)
		switch op {
		case "==":
			return field + " == " + v
		case "!=":
			return field + " != " + v
		case "in":
			return field + " in " + v
		case "starts_with":
			return field + ".startsWith(" + v + ")"
		case "contains":
			return field + ".contains(" + v + ")"
		}
	case "vlm_description", "description":
		v := formatValue(val)
		switch op {
		case "contains":
			return "description.contains(" + v + ")"
		case "not_contains":
			return "!description.contains(" + v + ")"
		case "regex_match":
			return "description.regexMatch(" + v + ")"
		case "starts_with":
			return "description.startsWith(" + v + ")"
		}
	case "hour":
		v := formatValue(val)
		switch op {
		case ">":
			return "hour > " + v
		case ">=":
			return "hour >= " + v
		case "<":
			return "hour < " + v
		case "<=":
			return "hour <= " + v
		case "==":
			return "hour == " + v
		case "in":
			return "hour in " + v
		}
	case "count":
		v := formatValue(val)
		switch op {
		case ">":
			return "count > " + v
		case ">=":
			return "count >= " + v
		case "<":
			return "count < " + v
		case "<=":
			return "count <= " + v
		case "==":
			return "count == " + v
		}
	case "time_since_first":
		v := formatValue(val)
		switch op {
		case ">":
			return "time_since_first > " + v
		case "<":
			return "time_since_first < " + v
		case ">=":
			return "time_since_first >= " + v
		case "<=":
			return "time_since_first <= " + v
		}
	case "bbox_x1", "bbox_y1", "bbox_x2", "bbox_y2", "bbox_cx", "bbox_cy", "bbox_w", "bbox_h":
		v := formatValue(val)
		switch op {
		case ">":
			return field + " > " + v
		case ">=":
			return field + " >= " + v
		case "<":
			return field + " < " + v
		case "<=":
			return field + " <= " + v
		}
	}
	// 未知条件: 返回 false (默认不匹配, 触发告警以便人工介入)
	return "false"
}

// BuildCELFromHubRule 把 HubRule 转为 CEL 表达式.
//
// 把所有 stage 的所有 conditions 用 && 连接, 所有 stage 之间也用 && (AND).
// 返回空字符串表示无效规则.
func BuildCELFromHubRule(r HubRule) string {
	if !r.Enabled {
		return "" // 禁用规则不编译
	}
	var parts []string
	for _, stage := range r.Stages {
		for _, cond := range stage.Conditions {
			expr := ConditionToCEL(cond)
			if expr == "" {
				continue
			}
			parts = append(parts, expr)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " && ")
}
