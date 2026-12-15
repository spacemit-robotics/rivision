/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    helpers.go
 * @Brief     :    Shared helper functions for agents.
 *                  Provides type-safe argument extraction and event helpers.
 * @History   :
 *    2026-10-10 Initial: Week 7 refactor - extract shared helpers
 *------------------------------------------------------------------------------
 */

package agentcommon

import (
	"fmt"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// =============================================================================
// Type-Safe Argument Extraction Functions
// =============================================================================

// GetString extracts a string from args map.
//
// ★ P0 FIX (2026-11-05, bug #empty-action-unknown-action):
//
//	历史实现只在**键缺失**时回落默认值:
//
//		if v, ok := args[key].(string); ok { return v }
//		return defaultVal
//
//	⇒ 键**存在但值为空串**时, 原样返回 "" 而**不**回落默认值.
//
//	为什么这是 bug (而非"设计如此"):
//	  - 空串在这里的含义是"调用方明确表示'没有值'" (见 forced_args.go:
//	    枚举型必填参数无安全默认值 ⇒ args[key] = "").
//	  - 但 agent 侧读到的却是"一个值为空的合法字符串", 于是
//	    `GetString(args, "action", "list")` 拿到 "" 而不是 "list"
//	    ⇒ switch 落到 default 分支 ⇒ 用户看到 `unknown action: ` (动作为空).
//	  - 旧版 router 的兜底只传 {query}, `action` 键**缺失** ⇒ GetString 正常
//	    回落 "list" ⇒ 一切正常. 引入 schema-aware 兜底 (forced_args.go) 后,
//	    键从"缺失"变成"存在但为空" ⇒ 静默回归.
//
//	⇒ 语义修正: **空串 == 缺失**, 一律回落默认值.
//
//	★ 为什么这是正确的 (而不是"掩盖问题"):
//	  调用方表达"没有值"的唯一手段就是空串 (JSON 里没有 undefined),
//	  回落默认值是唯一自洽的解释. 若某个 Agent 真的需要区分
//	"显式空串"与"缺失", 它应该用 `v, ok := args[key].(string)` 直接读 ——
//	那种写法本来就存在 (如 manage_users.go 读 enabled/role), 语义不受影响.
//
//	★ 兼容性: defaultVal == "" 时行为完全不变 (回落值仍是 "").
//	  现有测试 TestGetString 的三个用例 (string_val/missing/"" 默认) 全部不受影响.
func GetString(args map[string]any, key, defaultVal string) string {
	if v, ok := args[key].(string); ok && v != "" {
		return v
	}
	return defaultVal
}

// GetInt64 extracts an int64 from args map.
func GetInt64(args map[string]any, key string) int64 {
	if v, ok := args[key].(float64); ok {
		return int64(v)
	}
	if v, ok := args[key].(int); ok {
		return int64(v)
	}
	if v, ok := args[key].(int64); ok {
		return v
	}
	return 0
}

// GetInt extracts an int from args map with default value.
func GetInt(args map[string]any, key string, defaultVal int) int {
	if v, ok := args[key].(float64); ok {
		return int(v)
	}
	if v, ok := args[key].(int); ok {
		return v
	}
	if v, ok := args[key].(int64); ok {
		return int(v)
	}
	return defaultVal
}

// GetFloat64 extracts a float64 from args map.
func GetFloat64(args map[string]any, key string, defaultVal float64) float64 {
	if v, ok := args[key].(float64); ok {
		return v
	}
	if v, ok := args[key].(int); ok {
		return float64(v)
	}
	if v, ok := args[key].(int64); ok {
		return float64(v)
	}
	return defaultVal
}

// GetBool extracts a bool from args map.
func GetBool(args map[string]any, key string, defaultVal bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return defaultVal
}

// GetStringSlice extracts a string slice from args map.
func GetStringSlice(args map[string]any, key string) []string {
	if v, ok := args[key].([]any); ok {
		result := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	}
	// Handle []string directly
	if v, ok := args[key].([]string); ok {
		result := make([]string, len(v))
		copy(result, v)
		return result
	}
	return nil
}

// GetInt64Slice extracts an int64 slice from args map.
func GetInt64Slice(args map[string]any, key string) []int64 {
	if v, ok := args[key].([]any); ok {
		result := make([]int64, 0, len(v))
		for _, item := range v {
			if f, ok := item.(float64); ok {
				result = append(result, int64(f))
			} else if i, ok := item.(int); ok {
				result = append(result, int64(i))
			} else if i64, ok := item.(int64); ok {
				result = append(result, i64)
			}
		}
		return result
	}
	return nil
}

// GetStringMap extracts a string->any map from args.
func GetStringMap(args map[string]any, key string) map[string]any {
	if v, ok := args[key].(map[string]any); ok {
		return v
	}
	return nil
}

// GetInt64FromMap extracts int64 from a map (convenience function for nested objects).
func GetInt64FromMap(m map[string]any, key string) int64 {
	if v, ok := m[key].(float64); ok {
		return int64(v)
	}
	if v, ok := m[key].(int); ok {
		return int64(v)
	}
	if v, ok := m[key].(int64); ok {
		return v
	}
	return 0
}

// =============================================================================
// Timestamp Formatting
// =============================================================================

// FormatTimestamp formats a Unix timestamp to human-readable string.
func FormatTimestamp(ts int64) string {
	if ts == 0 {
		return ""
	}
	t := time.Unix(ts, 0)
	return t.Format("2006-01-02 15:04:05")
}

// FormatTimestampShort formats a Unix timestamp to short date string.
func FormatTimestampShort(ts int64) string {
	if ts == 0 {
		return ""
	}
	t := time.Unix(ts, 0)
	return t.Format("01-02 15:04")
}

// =============================================================================
// Defensive Helpers
// =============================================================================

// SafeArgs returns a defensive copy of args to prevent concurrent map access issues.
func SafeArgs(args map[string]any) map[string]any {
	if args == nil {
		return make(map[string]any)
	}
	result := make(map[string]any, len(args))
	for k, v := range args {
		result[k] = v
	}
	return result
}

// =============================================================================
// Time Range Normalization
// =============================================================================
//
// ★ P0 根治 (2026-10-21, bug #time-range-hour-vs-unix):
//
//	根因不在解析函数, 而在**契约层**: tool schema 里 time_range.start/end 只有
//	"integer", 没声明单位, LLM 只能猜. 观察到 LLM 心智模型是 "end=24 表示过去
//	24 小时", 而代码把任何整数当 Unix 秒 → SQL `WHERE timestamp <= 24`
//	命中 0 行 → 前端 alert_list 永远空数组 → 用户只看到 markdown 摘要.
//
//	根治方案 (三层):
//	  1. 契约层: schema 明确要求 Unix 秒, 并提供 time_unit_hint 作为逃生阀.
//	  2. 归一层: 单一入口 ResolveTimeRange, 所有 agent 统一走它 (不再有
//	     顶层 time_start 绕过归一化的路径).
//	  3. 兜底层: 即便 LLM 仍写小时数, 也按"相对小时"语义正确翻译, 而不是
//	     让非法值污染 SQL.
//
//	单位判定 (唯一权威实现, 见 normalizeUnixSeconds):
//	  2026 年 Unix 秒 ≈ 1.79e9 (10 位数), 因此:
//	    [0,  1e9)  → 相对量 ("过去 N 小时", N 通常 1~10000)
//	    [1e9, 1e12) → 合法 Unix 秒 (1e9 = 2001-09-09, 1e12 = 年 33658)
//	    [1e12, ∞ ) → Unix **毫秒** (LLM 偶发), 自动除以 1000
//
//	⚠️ 阈值踩过的坑: 最初写的是 1e10 (对应 2286 年), 但 2026 年的 Unix 秒
//	只有 1.79e9 < 1e10, 结果**所有合法时间戳都被当成小时数**, 翻译出负数
//	(如 now - 1792562866*3600 = -6.45e12 ≈ 公元 -204 年) → 查询恒 0 行.
//	该 bug 由 time_range_test.go 的 TestResolveTimeRange_合法Unix秒不受影响 钉死.
const (
	// unixSecondsMin: 1e9 秒 = 2001-09-09. 早于此认为不是"时间点".
	unixSecondsMin int64 = 1e9
	// unixMillisMin: 1e12 = 年 33658. 不小于此认为是毫秒时间戳.
	unixMillisMin  int64 = 1e12
	secondsPerHour int64 = 3600

	// defaultWindowHours: LLM 只给了区间一端且无法反推跨度时的回溯窗口.
	// 与 alert.go query 默认窗口 (1h) 保持一致.
	defaultWindowHours int64 = 1

	// minWindowSeconds: 窗口长度下限 (60s). 低于此视为退化/无效区间, 会被拉宽.
	minWindowSeconds int64 = 60
)

// TimeUnitHint 显式单位声明 (LLM 可选填写).
const (
	TimeUnitUnixSeconds = "unix_seconds" // 严格按 Unix 秒
	TimeUnitHoursAgo    = "hours_ago"    // 按"过去 N 小时"解读
)

// ResolveTimeRange 是**唯一**的时间窗口入口 (P0 根治).
//
// 参数:
//
//	args         - agent 收到的原始参数
//	sessionStart - 会话上下文起始 (可为 0)
//	sessionEnd   - 会话上下文结束 (可为 0)
//
// 返回 Unix 秒; (0, 0) 表示"未指定", 由 caller 决定默认窗口.
//
// 支持两种传参形态 (都会归一化, 不再有绕过路径):
//  1. 嵌套: {"time_range": {"start": N, "end": N}}
//  2. 顶层: {"time_start": N, "time_end": N}          ← 历史 agent (summarize/search/trend) 用这个
//
// 优先级: 嵌套 time_range > 顶层 time_start/time_end > session 上下文.
func ResolveTimeRange(args map[string]any, sessionStart, sessionEnd int64) (start, end int64) {
	hint := GetString(args, "time_unit_hint", "")

	// 收集原始值 (归一化前的), 用于"只给一端"时推断另一端.
	// 关键场景: LLM 表达"过去 N 小时"时最常写 {"start":0,"end":N},
	// 此时 end=N 是"窗口跨度", start 必须反推为 now-N*3600, 不能填 now.
	var rawStart, rawEnd int64

	// --- 1) 嵌套 time_range (首选) ---
	if tr, ok := args["time_range"].(map[string]any); ok {
		rawStart = GetInt64FromMap(tr, "start")
		rawEnd = GetInt64FromMap(tr, "end")
	}

	// --- 2) 顶层 time_start / time_end (历史形态, 同样归一化) ---
	if rawStart == 0 {
		rawStart = GetInt64(args, "time_start")
	}
	if rawEnd == 0 {
		rawEnd = GetInt64(args, "time_end")
	}

	start = normalizeTimeValue(rawStart, true /* isStart */, hint)
	end = normalizeTimeValue(rawEnd, false /* isStart */, hint)

	// --- 3) "只给一端"时反推另一端 ---
	//
	// 语义: {"start":0,"end":N} 是 LLM 表达"过去 N 小时"的标准写法.
	// 此时 end=N (相对量) 已被归一化为 now, 但 start 缺失 —— 必须用 N 反推,
	// 否则会得到 start=end=now 的零长度窗口 → 永远 0 行.
	now := time.Now().Unix()
	if start == 0 && end > 0 {
		if hours := relativeHours(rawEnd); hours > 0 {
			// end 是相对小时数 → start = now - N*3600
			start = now - hours*secondsPerHour
		} else {
			// ⚠️ end 是绝对时间戳 (如 1792560000), 没有任何信息能推出 start.
			//   绝不能 start=end —— 那是零长度窗口, SQL 必然 0 行 (2026-10-21 线上实证).
			//   语义上 end=绝对时间戳最可能是"到现在", 故按默认窗口回溯.
			start = now - defaultWindowHours*secondsPerHour
		}
	}
	if end == 0 && start > 0 {
		// start 有值 → 结束于"现在" (LLM 只给起点, 语义必然是"从某时刻到现在")
		end = now
	}

	// --- 4) session 上下文 fallback (仅当上面完全没解析出区间) ---
	if start == 0 && end == 0 {
		if sessionStart > 0 {
			start = sessionStart
		}
		if sessionEnd > 0 {
			end = sessionEnd
		}
		if start > 0 && end == 0 {
			end = now
		}
		// session 区间是**权威上下文**, 不该被下面的守卫改写.
		// (2026-10-21 探针发现: 守卫会把 2021~2022 的 session 区间拉宽成
		//  now-1h ~ now, 完全丢失会话语义.)
		return
	}

	// 防御: LLM 可能写反 (start > end). 交换而不是返回空区间, 否则查询必然 0 行.
	if start > 0 && end > 0 && start > end {
		start, end = end, start
	}

	// ⚠️ 守卫 1: 未来窗口. LLM 偶尔算出 now+X (时钟漂移/算错), 未来没有数据 → 0 行.
	//   把 end 夹到 now (start 若也未来则整段丢弃, 交给 caller 默认窗口).
	if end > now {
		end = now
		if start > now {
			return 0, 0 // 整段在未来, 无任何数据可查
		}
	}

	// ⚠️ 守卫 2: 零/负长度窗口必然查不到数据 (SQL `timestamp BETWEEN a AND a` 空).
	//   这是 2026-10-21 线上真实踩到的坑 (LLM 传 {"start":0,"end":<绝对时间戳>}).
	//
	//   一律以 now 为右端向左展开默认窗口.
	//   注意: 不能写 "widened < start 就取 start" —— 那会让窗口原样保留,
	//   10 秒窗口依然 10 秒, 守卫形同虚设.
	if start > 0 && end-start < minWindowSeconds {
		end = now
		start = now - defaultWindowHours*secondsPerHour
	}

	return
}

// relativeHours 判断原始值是否为"相对小时数", 是则返回小时数, 否则返回 0.
//
// 判定与 normalizeTimeValue 共用同一套阈值 (unixSecondsMin),
// 保证"识别为小时数"和"反推窗口跨度"永远一致.
func relativeHours(v int64) int64 {
	abs := absInt64(v)
	if abs == 0 {
		return 0
	}
	if abs >= unixSecondsMin {
		return 0 // 绝对时间戳, 不是相对量
	}
	return abs
}

// normalizeTimeValue 把 LLM 传来的时间值归一化为 Unix 秒.
//
// hint 语义 (显式优先于自动识别):
//
//	TimeUnitUnixSeconds → 严格 Unix 秒; 但若值明显是相对量仍按相对量兜底,
//	                      避免一次 LLM 失误就返回空卡片.
//	TimeUnitHoursAgo    → 强制按"过去 N 小时"解读, 忽略自动识别.
//	"" (未声明)        → 自动识别 (见 unixSecondsMin / unixMillisMin).
func normalizeTimeValue(v int64, isStart bool, hint string) int64 {
	if v == 0 {
		return 0 // caller 决定 fallback
	}

	// ⚠️ 显式声明 hours_ago 但值明显是绝对时间戳 (LLM 自相矛盾):
	//   2026-10-21 探针发现: 无条件按小时翻译会得到 08-20 ~ 10-21 (50 天垃圾窗口).
	//   绝对值优先 —— 因为绝对时间戳至少是**有信息的**, 猜错单位会丢失整个语义.
	//   (探针证据: hint=hours_ago + start=Unix(now-2h) → 原实现产出 50 天窗口)
	if v >= unixMillisMin {
		return v / 1000 // Unix 毫秒 → 秒
	}
	if v >= unixSecondsMin {
		return v // 合法 Unix 秒
	}

	// 显式声明 hours_ago: 按相对小时解读
	if hint == TimeUnitHoursAgo {
		now := time.Now().Unix()
		abs := absInt64(v)
		if isStart {
			return now - abs*secondsPerHour
		}
		// end="N 小时" 语义上就是"现在" (LLM 心智: 过去 N 小时以内)
		return now
	}

	// < unixSecondsMin → LLM 写的是"小时数", 按相对语义翻译
	// (负值取绝对值: LLM 传 -24 想表达"昨天", 应译为 now-24h 而非 now+24h)
	now := time.Now().Unix()
	if isStart {
		return now - absInt64(v)*secondsPerHour
	}
	return now
}

// absInt64 安全取绝对值 (避开 math.Abs 的 float64 转换与 MinInt64 溢出).
func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// ParseTimeRange 保留旧签名 (只读嵌套 time_range), 内部委托 ResolveTimeRange.
//
// 兼容 12 个历史调用点. 新代码请直接用 ResolveTimeRange.
func ParseTimeRange(args map[string]any) (start, end int64) {
	return ResolveTimeRange(args, 0, 0)
}

// GetTimeRange (P0 根治: 已改为走 ResolveTimeRange, 顶层字段不再绕过归一化).
func GetTimeRange(args map[string]any, sessionStart, sessionEnd int64) (start, end int64) {
	return ResolveTimeRange(args, sessionStart, sessionEnd)
}

// =============================================================================
// Event Emission Helpers
// =============================================================================

// EmitTextDelta emits a text delta event.
func EmitTextDelta(events chan<- *agent.AgentEvent, agentName, text string) {
	select {
	case events <- agent.NewTextDelta(agentName, text):
	default:
	}
}

// EmitProgress emits a progress event.
func EmitProgress(events chan<- *agent.AgentEvent, agentName string, percent int, message string) {
	select {
	case events <- agent.NewProgressEvent(agentName, percent, message):
	default:
	}
}

// EmitError emits an error event.
func EmitError(events chan<- *agent.AgentEvent, agentName string, err error) {
	if err != nil {
		select {
		case events <- agent.NewAgentError(agentName, err):
		default:
		}
	}
}

// EmitData emits a data event.
func EmitData(events chan<- *agent.AgentEvent, agentName, dataType string, data any) {
	select {
	case events <- agent.NewDataEvent(agentName, dataType, data):
	default:
	}
}

// EmitAction emits an action event.
func EmitAction(events chan<- *agent.AgentEvent, agentName, label, actionType string, payload map[string]any) {
	select {
	case events <- agent.NewActionEvent(agentName, label, actionType, payload):
	default:
	}
}

// EmitAgentStart emits an agent start event.
func EmitAgentStart(events chan<- *agent.AgentEvent, agentName string, args map[string]any) {
	select {
	case events <- agent.NewAgentStart(agentName, args):
	default:
	}
}

// EmitAgentEnd emits an agent end event.
func EmitAgentEnd(events chan<- *agent.AgentEvent, agentName string) {
	select {
	case events <- agent.NewAgentEnd(agentName):
	default:
	}
}

// =============================================================================
// String Utilities
// =============================================================================

// ContainsString checks if a string slice contains a substring.
func ContainsString(slice []string, substr string) bool {
	for _, s := range slice {
		if len(s) >= len(substr) && (s == substr || ContainsSubstring(s, substr)) {
			return true
		}
	}
	return false
}

// containsSubstring checks if s contains substr.
func ContainsSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// TruncateString truncates a string to maxLen characters.
func TruncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// JoinStrings joins a string slice with a separator.
func JoinStrings(slice []string, sep string) string {
	if len(slice) == 0 {
		return ""
	}
	result := slice[0]
	for _, s := range slice[1:] {
		result += sep + s
	}
	return result
}

// FormatCount formats a count with Chinese units.
func FormatCount(n int) string {
	if n >= 10000 {
		return fmt.Sprintf("%.1f万", float64(n)/10000)
	}
	return fmt.Sprintf("%d", n)
}
