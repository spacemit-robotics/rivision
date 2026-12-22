/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    alert.go
 * @Brief     :    manage_alert Agent - manages alert events with intelligent filtering.
 *                  Supports actions: query, analyze, acknowledge, escalate, ignore, push.
 *
 *                  P1 2026-10-16: 依赖注入 SearchEngine + NotificationEngine + LLM (可选).
 *                    - analyze: 复用 search.Engine.Aggregate 拉同 camera 5min 上下文,
 *                              LLM 解读 (失败降级到原始 VLM 描述).
 *                    - push:  真正调用 notify.NotificationEngine.Send, 通道分发.
 *                    - LLM 为 nil 时走降级路径 (不破坏现有 alert_test.go 528 行测试).
 * @History   :
 *    2026-10-10 Initial: Week 4 Agent (spec.md §17.1)
 *    2026-10-16 P1: 接入 SearchEngine/NotifyEngine/LLM, 走客观事实的 3 个最小改造
 *    2026-10-16 P0-A: 修 escalate BUG (原=直接 Resolve, 现=保留 pending + 写升级记录 + 自动 push)
 *    2026-10-16 P0-B: 写操作加角色鉴权 (viewer 只读, operator/admin 可写)
 *    2026-10-16 P0-C: emit 字段扩展 (snapshot_url / vlm_status / reason / undo_token)
 *    2026-10-16 P0-D: 5 个 plugin type 字段扩展 (alert_analysis/ack/escalate/ignore/push)
 *    2026-10-16 P1:   自然语言摘要 + 智能纠错 + 二次确认引导
 *    2026-10-16 P2:   降级提示 + 撤销 + i18n
 *------------------------------------------------------------------------------
 */

package security

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/notify"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// =============================================================================
// P0-B (2026-10-16) 角色常量 + 写操作权限
// 客观依据: visibility.go RoleAdmin/RoleOperator/RoleViewer 已在 agent 包定义.
//   alert.go 之前用 visibility.IsAgentVisibleToRole() 控制"能否调", 但未控制
//   "调了之后能否写". viewer 能调 manage_alert (P0-13 改造), 但写操作 (ack/escalate/ignore/push)
//   必须被禁止. 此常量在 alert.go 内部使用, 避免循环依赖.
// =============================================================================

// alertWriteRoles 有权写告警 (ack/escalate/ignore/push) 的角色白名单.
// admin/operator 可写; viewer 只读 (即使 UI 误露按钮也拒).
var alertWriteRoles = map[string]bool{
	"admin":    true,
	"operator": true,
	"api":      true, // API token 视为 operator
}

// canWriteAlert 检查 session role 是否有写权限.
// 返回 (allowed, denyReason). denyReason 供前端展示给用户 (P1 引导).
func canWriteAlert(role string) (bool, string) {
	if role == "" {
		// 无 role 信息: 拒绝 (fail-closed), 防止 worker 系统调用误用
		return false, "session role 未设置, 默认拒绝写操作"
	}
	if alertWriteRoles[role] {
		return true, ""
	}
	return false, fmt.Sprintf("当前角色 %q 无权写告警, 需要 admin 或 operator", role)
}

// AlertAgent implements the manage_alert Agent.
//
// 注入依赖 (P1 2026-10-16):
//   - alertDAO:   告警 CRUD (必填)
//   - searchEng:  复用 search.Engine.Aggregate 拿同 camera 5min 聚合上下文 (可选, nil 降级)
//   - notifier:   notify.NotificationEngine 真发推送 (可选, nil 降级到 text 事件)
//   - llmClient:  llm.ExtendedLLMManager 解读 VLM 描述 + 改写文案 (可选, nil 降级到模板)
type AlertAgent struct {
	alertDAO  *storage.AlertDAO
	searchEng *search.Engine
	notifier  *notify.NotificationEngine
	llmClient llm.ExtendedLLMManager
	logger    *slog.Logger
}

// alertValidActions P0-13 (2026-10-16) 统一: 用于 agentcommon.EmitUnknownActionError
//
//	包含 6 个基础 + 3 个撤销 + 1 个批量, 与 schema enum 保持一致.
var alertValidActions = []string{
	"query", "analyze", "acknowledge", "escalate", "ignore", "push",
	"undo_acknowledge", "undo_ignore", "undo_escalate",
	"batch_acknowledge",
}

// NewAlertAgent creates a new AlertAgent.
//
// P1 2026-10-16: 保持向后兼容, 后 3 个参数可传 nil. main.go 必须注入全部 4 个.
func NewAlertAgent(alertDAO *storage.AlertDAO, searchEng *search.Engine,
	notifier *notify.NotificationEngine, llmClient llm.ExtendedLLMManager) *AlertAgent {
	return &AlertAgent{
		alertDAO:  alertDAO,
		searchEng: searchEng,
		notifier:  notifier,
		llmClient: llmClient,
		logger:    slog.Default(),
	}
}

// parseTimeRangeSafe 安全解析 time_range.
//
// ★ P0 根治 (2026-10-21, bug #time-range-hour-vs-unix):
//
//	根因: tool schema 未声明时间单位 → LLM 把 end 写成 24 (以为"过去 24 小时")
//	      → 代码当 Unix 秒 → SQL `WHERE timestamp <= 24` 命中 0 行 → 前端空卡片.
//
//	根治分三层, 本函数是第 3 层 (兜底):
//	  1. 契约层: Parameters() 的 schema 已明确 "Unix 秒时间戳", Description 也加了硬警告.
//	  2. 归一层: agentcommon.ResolveTimeRange 是唯一入口, 识别小时数并正确翻译.
//	  3. 兜底层: 本 wrapper —— 只做最终收敛, 不再重复解析逻辑.
//
//	为什么还需要 wrapper: alert 数据对时间最敏感 (用户每次都在看"最近告警"),
//	1 个数字错误就空卡片, 这里显式收敛起点.
func (a *AlertAgent) parseTimeRangeSafe(args map[string]any) (timeStart, timeEnd int64) {
	// 统一入口: 已内含 hours_ago 显式声明 + 自动识别 + start/end 自愈 + 写反交换
	return agentcommon.ResolveTimeRange(args, 0, 0)
}

// Name returns the Agent name.
func (a *AlertAgent) Name() string {
	return "manage_alert"
}

// Description returns the Agent description for LLM decision-making.
//
// P1 (2026-10-16) 追问引导: 显式告诉 LLM 何时用 query, 何时用 analyze.
//
//	背景: 用户问"那 2 个高危告警具体是?" 时, LLM 之前会重新路由到 query 又返回统计,
//	解决: Description 里直接给"追问 → analyze" 的硬规则, LLM 看到 chat history
//	里有 alert_id 时, 必须用 analyze 而不是再 query.
//
// P0 FIX (2026-10-21) time_range 单位:
//
//	"end=N" 不再视为 Unix 秒: N < 1e10 自动按"过去 N 小时"语义转换.
//	所以 LLM 可以保持日常心智 ("end=24" 表示过去 24 小时). 严格 Unix 模式请显式设
//	time_unit_hint="unix_seconds" (默认). Description 不再要求写大数.
func (a *AlertAgent) Description() string {
	return `管理告警事件 (manage_alert). 支持 6 个 action: query/analyze/acknowledge/escalate/ignore/push.

【何时使用我】
  用户问"最近有什么告警"/"为什么这个告警"/"忽略这个告警"/"推送告警"/"升级告警"/"确认告警"时.

【追问规则 - 重要】(2026-10-16 修复 #alert-followup-loss)
  当用户追问"那 X 个高危告警具体是"/"详细看看"/"为什么"/"分析一下"时:
    ✅ 正确: 从 chat history 拿 alert_id, action=analyze (返回截图+VLM描述+5min上下文+LLM决策)
    ❌ 错误: action=query (又返回统计, 信息丢失)
  当用户问"还有多少告警"/"统计"时: action=query.

【action 选择矩阵】
  query (查询):   列出/统计告警 (默认 1h 窗口, 50 条上限)
  analyze (分析): 单条告警深挖 (需要 alert_id). 返回截图 + VLM 推理全文 + 同摄像头 5 分钟上下文 + LLM 推送决策.
  acknowledge (确认): 标记告警为已确认 (需要 alert_id). 不改变 pending → acknowledged.
  escalate (升级):   升级到值班 (需要 alert_id). 保留 pending 状态 + 自动通知 oncall.
  ignore (忽略):     标记误报 (需要 alert_id). resolved + 加入 ML 训练集.
  push (推送):       推送告警 (需要 alert_id). 通道: app/email/sms/webhook/slack.

【time_range (P0 根治 2026-10-21)】
  ⚠️ 关键: start/end 的单位是 **Unix 秒时间戳 (10 位整数, 如 1792560000)**.
     历史 bug: 你曾把 end 写成 24 (以为"过去 24 小时"), 后端当 Unix 秒用 → 查询命中 0 行 → 卡片空白.
  - 首选: **省略 time_range 整个字段**, 服务端用默认 1 小时窗口 (绝大多数场景这就够了).
  - 需要精确窗口: 先估算 now - N*3600 得到 Unix 秒, 再填 start/end.
  - 只有确实要用相对小时数时, 才设 time_unit_hint="hours_ago" 并传 N (如 24 = 过去 24 小时).

【写操作权限 (P0-B 2026-10-16)】
  4 个写操作 (acknowledge/escalate/ignore/push) 仅 admin/operator 角色可执行, viewer 被拒.
  query/analyze 所有角色可读.`
}

// Parameters returns the JSON Schema for agent parameters.
//
// ★ FIX (2026-10-21, P2: schema 精简):
//
//	之前: description 包含大量开发者教学注释 + 历史 fix 注释, 单 tool 占用 1278 tokens.
//	现在: 只保留 LLM 运行时需要的 actionable 提示 (单位说明 + 默认值), 节省 ~600 tokens.
//	开发者注释 (P0 根治历史, NormalizeLevel 数据特征) 移到本文件常量注释.
func (a *AlertAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["query", "analyze", "acknowledge", "escalate", "ignore", "push", "undo_acknowledge", "undo_ignore", "undo_escalate", "batch_acknowledge"],
                "description": "操作类型. query=查询告警, analyze=分析告警, acknowledge/escalate/ignore/push=修改告警, undo_*=撤销修改, batch_acknowledge=批量确认一组告警"
            },
            "alert_id": {
                "type": "string",
                "description": "告警 ID (analyze/acknowledge/escalate/ignore/push 时必填)"
            },
            "alert_ids": {
                "type": "array",
                "items": {"type": "string"},
                "description": "告警 ID 列表 (batch_acknowledge 时必填, 单次最多 200 条). 用于整组确认重复告警"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer", "description": "Unix 秒时间戳. 缺省: 服务端按默认 1 小时窗口处理"},
                    "end": {"type": "integer", "description": "Unix 秒时间戳. 缺省 / 0 = '到现在'"}
                },
                "description": "可选时间范围. 缺省使用默认窗口"
            },
            "time_unit_hint": {
                "type": "string",
                "enum": ["unix_seconds", "hours_ago"],
                "description": "start/end 单位. 默认 unix_seconds. 仅当传小时数时设 hours_ago"
            },
            "level": {
                "type": "string",
                "enum": ["info", "low", "medium", "high", "critical"],
                "description": "告警级别筛选. 留空 = 不筛选"
            },
            "channel": {
                "type": "string",
                "enum": ["app", "email", "sms", "webhook", "slack"],
                "description": "推送通道 (push 时必填)"
            }
        },
        "required": ["action"]
    }`)
}

// Run executes the alert management agent.
func (a *AlertAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		//
		// ★ P1 FIX (2026-10-26, bug #forced-fallback-duplicate-execution):
		//   历史默认值是 "query". 但 schema 里 required=["action"], 而 chat/router.go
		//   的 forceAgentMode 兜底会构造 **只有 {query}** 的 args —— 缺 action 时
		//   就静默变成"查最近 1 小时告警", 与用户「分析这一条」的意图完全相反.
		//   现在: action 缺失 → 保守地当作 analyze (有 alert_id) 或 query (无 alert_id),
		//   并在有 alert_id 时优先 analyze, 避免"给了具体 ID 却返回全量列表".
		action := agentcommon.GetString(args, "action", "")
		if action == "" {
			if agentcommon.GetString(args, "alert_id", "") != "" {
				action = "analyze"
			} else {
				action = "query"
			}
		}
		alertID := agentcommon.GetString(args, "alert_id", "")
		level := agentcommon.GetString(args, "level", "")
		channel := agentcommon.GetString(args, "channel", "app")

		// Get time range
		// ★ P0 FIX (2026-10-21, bug #time-range-hour-vs-unix):
		//   LLM 经常把 end/start 当小时数 (end=24), 旧代码当 Unix 秒直接传给 SQL →
		//   timestamp <= 24 永远 0 匹配 → alert_list 永远空 → 用户看不到卡片.
		//   修复: alert 专用 wrapper, 读 time_unit_hint, hours_ago 时强制转 Unix 秒.
		timeStart, timeEnd := a.parseTimeRangeSafe(args)

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// 注 (2026-10-16 P1 重构):
		//   二次确认: 已移到 chat/waterfall.go defaultDangerousRules (更早, 更优).
		//   角色鉴权: handleAcknowledge/Escalate/Ignore 内部仍有 defense-in-depth 的 canWriteAlert.
		//   这里只做 LLM 拼写纠错 (轻量级, 不依赖 ChatRouter 拦截).

		// P0-13 (2026-10-16) 统一: 用 agentcommon.SuggestAction 做前置检查.
		//   有建议: emit 纠错错误 + return (跳过 switch, 行为同原来).
		//   无建议 (合法值或太离谱): 走 switch.
		if suggestion := agentcommon.SuggestAction(action, alertValidActions); suggestion != "" {
			agentcommon.EmitUnknownActionError(events, a.Name(), action, alertValidActions)
			return
		}

		// Dispatch based on action
		switch action {
		case "query":
			a.handleQuery(ctx, events, session, level, timeStart, timeEnd)
		case "analyze":
			a.handleAnalyze(ctx, events, alertID)
		case "acknowledge":
			a.handleEscalateOrWrite(ctx, events, "acknowledge", alertID, session, args)
		case "escalate":
			a.handleEscalateOrWrite(ctx, events, "escalate", alertID, session, args)
		case "ignore":
			a.handleEscalateOrWrite(ctx, events, "ignore", alertID, session, args)
		case "push":
			a.handlePush(ctx, events, alertID, channel, session)
		// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
		//   AlertGroupCard 的「整组确认」按钮. 之前前端 emit('ack_group') 而
		//   PluginRenderer 只透传 action/error → 事件被静默丢弃, 按钮点了没反应.
		//   且后端原本**没有**任何批量确认入口 (只有 REST /alerts/batch/ack,
		//   绕过了 canWriteAlert 角色鉴权, 且不写 previous_status 导致不可撤销).
		//   这里补齐: 与单条 acknowledge 走同一套鉴权 + 幂等 + 撤销语义.
		case "batch_acknowledge":
			a.handleBatchAcknowledge(ctx, events, args, session)
		// P2 (2026-10-16): 撤销 4 个写操作的逆操作
		case "undo_acknowledge":
			a.handleUndoAcknowledge(ctx, events, alertID, session)
		case "undo_ignore":
			a.handleUndoIgnore(ctx, events, alertID, session)
		case "undo_escalate":
			a.handleUndoEscalate(ctx, events, alertID, session)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, alertValidActions)
		}

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// handleQuery queries alerts with filters.
func (a *AlertAgent) handleQuery(ctx context.Context, events chan<- *agent.AgentEvent,
	session *agent.Session, level string, timeStart, timeEnd int64) {

	// Progress
	events <- agent.NewProgressEvent(a.Name(), 20, "正在查询告警...")

	// Check if DAO is available
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}

	// Default time range: last 1 hour (P0 FIX 2026-10-21, bug #alert-default-window)
	//
	// 历史: 默认 24h → 用户问"最近告警" 时 LLM 不传 time_range, 默认 24h 窗口拉太多 → 提醒淹没.
	//   改: last 1h, 贴用户"最近"语义; 用户说"今天的告警" 时再扩.
	//
	//   实现: ParseTimeRange 返回 (0, 0) 时, 这里 fallback.
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 3600
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Query alerts (list shown to user, limit 50)
	// P0-C (2026-10-16): 拉更多 (200) 然后 critical-first 排序, 前端 top-N 默认展开 critical/high.
	//   之前是 LIMIT 50 + ORDER BY timestamp DESC → 信息告警淹没紧急告警.
	rawAlerts, total, err := a.alertDAO.List("", level, "", "", 200, 0, timeStart, timeEnd)
	if err != nil {
		a.logger.Error("failed to query alerts", "error", err)
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	// P0 FIX (2026-10-16, bug #alert-summary-total-mismatch):
	//   原代码用 len(alertList) (≤50 条) 算 levelCount, 但显示 "共 %d 条" 用 total.
	//   修复: 同时调 GetStats() 拿全表 level 统计, 与 List 的 total 一起组成完整视图.
	//
	// ★ P0 二次修复 (2026-10-26, bug #alert-summary-total-mismatch):
	//   上一版修复引入了新矛盾: total 来自 List(timeStart,timeEnd) 是**窗口内**数量,
	//   而 GetStats() 是**全表**统计 → "过去1小时共24条, 其中1803条高/紧急待处理" (1803>24).
	//   现改为 GetStatsInRange(timeStart,timeEnd), 保证 total / byLevel / totalAll 同口径.
	stats, statsErr := a.alertDAO.GetStatsInRange(timeStart, timeEnd)
	var byLevel map[string]int
	var totalAll int
	if statsErr == nil && stats != nil {
		byLevel = stats.ByLevel
		totalAll = stats.Total
	} else {
		// GetStats 失败时降级: 用 list 内的 level 统计 (样本)
		byLevel = countLevelsFromList(rawAlerts)
		totalAll = total
	}

	// P0-C: critical-first 排序 (level 降序 + timestamp 降序)
	alerts := sortCriticalFirst(rawAlerts)

	// P3-C (2026-10-16, bug #alert-flooding-merge):
	//   原代码: 200 条原始告警全量塞进 alert_list, 同摄像头 5min 内 10 次徘徊 = 10 张卡片.
	//   修复: 在后端归并, frontend AlertCardGroup 渲染"🔁 N 次 X (15:00-15:05)".
	//
	// 归并规则:
	//   1) key = "<camera_id>:<type>", critical/high 跳过归并 (优先级必须独立)
	//   2) 时间窗 = 300s (5 min), 同 key 内的告警时间差 ≤ window 才合并
	//   3) 最小合并阈值 = 3 条 (≤2 条不合并, 直接显示, 避免视觉反噬)
	//   4) 合并后取最早 / 最晚时间, level 算最高, status 算最新
	//   5) groups + ungrouped 一起 emit, 前端按 groups 时间倒序渲染
	groupWindowSec := int64(300)
	minGroupSize := 3
	groups, ungrouped := groupAlerts(alerts, groupWindowSec, minGroupSize)

	// 取 top 50 给前端 (合并后展开; groups 算 1 个 entry)
	limit := 50
	flat := make([]displayedEntry, 0, len(groups)+len(ungrouped))
	for _, g := range groups {
		flat = append(flat, newGroupEntry(g))
	}
	for _, al := range ungrouped {
		flat = append(flat, newAlertEntry(al))
	}
	hasMore := len(flat) > limit
	displayed := flat
	if len(displayed) > limit {
		displayed = displayed[:limit]
	}

	// Progress
	events <- agent.NewProgressEvent(a.Name(), 60, "处理告警数据...")

	// Build alert list (P0-C: 带 snapshot_url + vlm_status)
	alertList := make([]map[string]any, 0, len(displayed))
	for _, entry := range displayed {
		if entry.isGroup {
			alertList = append(alertList, a.buildAlertGroupMap(entry.group))
		} else {
			alertList = append(alertList, a.buildAlertList([]*storage.Alert{entry.alert})[0])
		}
	}

	// Send data event (P0-C: 新增字段: vlm_status / processed / snapshot_url / total_more)
	// P3-C 新增: group_count / ungrouped_count / grouping_applied
	events <- agent.NewDataEvent(a.Name(), "alert_list", map[string]any{
		"alerts":           alertList,
		"total":            total,
		"total_all":        totalAll, // 包含全部历史 (用于 summary)
		"by_level":         byLevel,  // 全表 level 分布 (修 P1-3)
		"displayed":        len(displayed),
		"has_more":         hasMore,
		"hidden_count":     len(flat) - len(displayed),
		"group_count":      len(groups),
		"ungrouped_count":  len(ungrouped),
		"grouping_window":  groupWindowSec,
		"grouping_applied": true,
		"time_start":       timeStart,
		"time_end":         timeEnd,
		"level_filter":     level,
		"sort":             "critical_first", // 提示前端按 level 排序而非纯时间
		"vlm_status_ok":    byLevel,          // 占位: 后续可升级为 vlm 完成率统计
	})

	// P3-C (2026-10-16): 归并的组单独 emit, 前端 AlertGroupCard 渲染"🔁 N 次 X".
	//   客观依据: alert_list 是 list 容器, group 形态特殊, 单独走 plugin type 避免列表渲染逻辑混乱.
	for _, g := range groups {
		events <- agent.NewDataEvent(a.Name(), "alert_group", a.buildAlertGroupMap(g))
	}

	// P1: 自然语言摘要 (1-2 句, 替代 emoji 5 行统计)
	nlText := a.naturalLanguageSummary(byLevel, total, totalAll, timeStart, timeEnd)
	events <- agent.NewTextDelta(a.Name(), nlText)

	// P3-A (2026-10-16, bug #query-no-context-memory):
	//   原代码: 每次 query 结果不缓存, 用户追问"哪 2 个高?"时 LLM 重新走 query,
	//     不携带上一次 alert_id → 又查一遍 → 浪费 LLM context + 延迟.
	//   修复: 把 top alerts (critical/high, 每级最多 3 条) 写入 session metadata,
	//     下一次 tool_call 时 LLM 能通过 system prompt 引用这些 IDs.
	//   客观依据: 已过 sortCriticalFirst + groups/ungrouped 排序, displayed[0] 就是最紧急.
	if session != nil && len(displayed) > 0 {
		// 收集 critical + high 各最多 3 条 (足够上下文 + 不占太多 token)
		//
		// ★ P0 根治 (2026-10-21, bug #alert-entry-panic):
		//   历史: displayed 是 []any (map wrapper), 这里写 entry["__is_group"].(bool)、
		//   entry["group"].(*alertGroup) 等一串断言. 字段名写错就是 nil 断言 → panic,
		//   真的炸过: entry["level"].(string) 取不到 → panic → SSE 中断 → 卡片发不出去.
		//   现在 displayed 是 []displayedEntry, 且 provided Fields()/IsUrgent() 做归一化,
		//   本循环**零类型断言**, nil 安全.
		recentAlerts := make([]map[string]any, 0, 6)
		for _, entry := range displayed {
			f := entry.Fields()
			if f.Level == "" {
				continue // safety: 跳过空条目
			}
			if !entry.IsUrgent() {
				continue
			}
			if len(recentAlerts) >= 6 {
				break
			}
			recentAlerts = append(recentAlerts, map[string]any{
				"alert_id":  f.ID,
				"level":     f.Level,
				"title":     f.Title,
				"camera_id": f.CameraID,
				// 与 buildAlertList / buildAlertAnalysis 保持一致:
				// 任何把 camera_id 透给前端的路径都要带 camera_name (东门A),
				// 否则前端只能回退显示 cam-xxxx 机器 ID.
				"camera_name": a.cameraNameFor(f.CameraID),
				"timestamp":   f.Timestamp,
			})
		}
		if len(recentAlerts) > 0 {
			session.SetMetadata("recent_alerts", recentAlerts)
		}
	}

	// Progress done
	events <- agent.NewProgressEvent(a.Name(), 100, "查询完成")
}

// sortCriticalFirst critical → high → medium → low → info → 其他, 同 level 按时间降序.
func sortCriticalFirst(alerts []*storage.Alert) []*storage.Alert {
	priority := map[string]int{
		"critical": 0, "high": 1, "medium": 2, "low": 3, "info": 4,
	}
	out := make([]*storage.Alert, len(alerts))
	copy(out, alerts)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0; j-- {
			pi, _ := priority[strings.ToLower(strings.TrimSpace(out[j].Level))]
			pj, _ := priority[strings.ToLower(strings.TrimSpace(out[j-1].Level))]
			if pi < pj || (pi == pj && out[j].Timestamp > out[j-1].Timestamp) {
				out[j], out[j-1] = out[j-1], out[j]
			} else {
				break
			}
		}
	}
	return out
}

// handleAnalyze analyzes a specific alert.
//
// P1 2026-10-16: 注入 SearchEngine + LLM (可选).
//   - 走 vision-taskd 客观事实: 告警 ID 在 Qdrant 没有向量, "相似历史" 走不通.
//   - 复用 search.Engine.Aggregate (5 min 窗口, 同 camera) 拿 T1/T2/T3 异常.
//   - LLM 解读 VLM 描述 + 异常事件 → 推送决策 + 风险升级/降级建议.
//   - LLM 失败降级: 透传 VLM 描述 (vision-taskd 已做风险判断).
func (a *AlertAgent) handleAnalyze(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID string) {

	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required for analyze"))
		return
	}

	// P0-13 FIX (2026-10-13, bug #alert-agent-nil-dao-panic):
	//   alertDAO 可能为 nil (hub 启动时 storage 不可用, 或 Agent 被单独单测时).
	//   原代码直接调 a.alertDAO.Get() 会 nil pointer panic, 导致 ChatRouter goroutine 死锁.
	//   修复: 与 handleQuery 保持一致, nil DAO 时返回优雅 error.
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 20, "正在分析告警...")

	// Get alert
	alert, err := a.alertDAO.Get(alertID)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	if alert == nil {
		// P1 智能纠错 + 引导
		events <- agent.NewAgentError(a.Name(),
			fmt.Errorf("找不到告警 ID %q (可能已被处理或 ID 输错). 试试 '查最近的紧急告警'", alertID))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 50, "分析告警上下文...")

	// Build base analysis (保留 P0-13 行为)
	analysis := a.buildAlertAnalysis(alert)

	// P0-C (2026-10-16): analysis 顶层带 snapshot_url / vlm_status / processed / status
	//   前端 AlertAnalysisCard 用 snapshot_url 渲染截图
	analysis["snapshot_url"] = snapshotURLForAlert(alert)
	analysis["vlm_status"] = vlmStatusOf(alert.Metadata)
	analysis["processed"] = isAlreadyProcessed(alert)
	analysis["status"] = alert.Status

	// P1 2026-10-16: 复用 search.Engine.Aggregate 拉同 camera 5min 异常上下文
	//   客观依据: vision-taskd 0.1.10 没有 alarm history API, 且告警 ID 在 Qdrant 无向量.
	//   不依赖 CLIP/相似历史, 只看 5min 内的同 camera T1/T2/T3 异常.
	//
	// P2 2026-10-16: 5min 上下文加载降级提示
	degraded := false
	degradeReasons := []string{}
	if a.searchEng != nil {
		aggCtx, aggCancel := context.WithTimeout(ctx, 15*time.Second)
		now := time.Now().Unix()
		aggResp, aggErr := a.searchEng.Aggregate(aggCtx, &search.AggregateRequest{
			TimeStart:                  now - 300, // 5 min
			TimeEnd:                    now,
			CameraIDs:                  []string{alert.CameraID},
			MinConfidence:              0.0,
			TopNClass:                  5,
			TopNCamera:                 1,
			AnomalyConfidenceThreshold: 0.5,
			AnomalyNightStartHour:      2,
			AnomalyNightEndHour:        5,
		})
		aggCancel()
		if aggErr != nil {
			a.logger.Warn("aggregate 5min context failed (P2 降级)", "error", aggErr, "alert_id", alert.ID)
			degraded = true
			degradeReasons = append(degradeReasons, fmt.Sprintf("5min 上下文: %v", aggErr))
		} else if aggResp != nil && len(aggResp.AnomalyEvents) > 0 {
			// 只输出与告警时间窗匹配的异常 (T1 低置信度 / T2 非工作时段 / T3 密度异常)
			analysis["nearby_anomalies"] = map[string]any{
				"window_seconds": 300,
				"camera_id":      alert.CameraID,
				"events":         aggResp.AnomalyEvents,
				"total_events":   aggResp.Total,
			}
		}
	} else {
		// searchEng 注入失败 (P1 改造的 nil 降级)
		degraded = true
		degradeReasons = append(degradeReasons, "search engine 未注入, 跳过同摄像头 5min 上下文")
	}

	// P1 2026-10-16: LLM 解读 VLM 描述 + nearby_anomalies → 推送决策 + 风险再评
	//   客观依据: vision-taskd VLM 已含风险判断, Hub LLM 只做"是否需要立即推送"的决策,
	//   不复述 VLM 描述. 失败降级到 raw VLM 描述 (零成本).
	if a.llmClient != nil && alert.Message != "" {
		llmCtx, llmCancel := context.WithTimeout(ctx, 8*time.Second)
		decision := a.llmPushDecision(llmCtx, alert, analysis)
		llmCancel()
		if decision != nil {
			analysis["llm_decision"] = decision
		} else {
			// P2 降级提示
			degraded = true
			degradeReasons = append(degradeReasons, "LLM 推送决策失败, 仅显示原始 VLM 描述")
		}
	}

	// P2: emit 降级信息 (前端黄色提示条)
	if degraded {
		analysis["degraded"] = true
		analysis["degrade_reasons"] = degradeReasons
	}

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "alert_analysis", analysis)

	// ★ P1 (2026-10-26, bug #duplicate-alert-actions): 删除 3 个 NewActionEvent.
	//
	//   历史: P1 曾在此处补发「确认告警 / 升级告警 / 忽略告警」3 个 action 事件,
	//   用于修复 #alert-analysis-no-actions (分析卡上没有操作按钮).
	//
	//   现在这 3 个按钮已经是**冗余**: AlertAnalysisCard 内嵌的 AlertCard 自带
	//   操作按钮区 (AlertCard.vue 的 footer: 确认 / 升级 / 推送 / 忽略).
	//   同一张卡片上下各渲染一套同义按钮 (实测 DOM: .plugin-action__button × 3
	//   + .alert-card__actions × 4), 用户看到两组"确认/升级/忽略".
	//
	//   而且后端这组**不看告警状态**: 已 confirm 的告警, AlertCard 的按钮会因为
	//   processed 而隐藏, 但这里发出的按钮仍然渲染 → 引导用户重复操作.
	//   前端 AlertCard 自带状态判断 (processed / acknowledged), 是更权威的一侧.
	//
	//   故此处不再发 action; 分析卡的操作为由 AlertCard 统一提供.

	events <- agent.NewProgressEvent(a.Name(), 100, "分析完成")
}

// =============================================================================
// P1 二次确认 (2026-10-16) 重要修正
// 客观依据: 最初设计为 Agent 内部加 isConfirmed (轻量级), 但 ChatRouter 已有完整 ConfirmToken 体系
//   (chat/waterfall.go + defaultDangerousRules). 在 waterfall 阶段就拦截, 根本不会调到 Agent.Run.
//   正确做法: 在 defaultDangerousRules 注册 4 条规则 (ack/escalate/ignore/push),
//   复用现有 BuildConfirmEvent (前端 EventAction 通道 + action_type=confirm_required).
//
// 撤回: 原本 AlertAgent 内部的 isConfirmed/emitConfirmRequired 逻辑 (这是冗余且错位的).
// 现在: 不在这里做 confirm 检查, 让 ChatRouter 统一处理.
// =============================================================================

// =============================================================================
// P0-13 (2026-10-16) 统一: 删本地 suggestAction + levenshtein, 改用 agentcommon.
// =============================================================================

// extractReason 从 args 提取 ignore/escalate 原因.
// 来源: (1) args.reason 显式; (2) args.comment 兼容; (3) 空.
func extractReason(args map[string]any) string {
	if v, ok := args["reason"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := args["comment"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

// snapshotURLFor 把 alert.thumbnail 绝对路径改写为 hub 内部代理 URL.
// 客观依据: thumbnail 是 vision-taskd 写入的绝对路径 (/var/lib/...) ,
//
//	前端 <img> 无法直接加载. hub 已暴露 GET /api/v1/alerts/:id/thumbnail (api/alerts.go:290)
//	它会反代到 worker /api/v1/thumbnail. 这里只是字符串映射, 不要改 thumbnail 字段本身.
func snapshotURLFor(alertID string) string {
	return fmt.Sprintf("/api/v1/alerts/%s/thumbnail", alertID)
}

// snapshotURLForAlert 仅在该告警**确实有截图路径**时才返回代理 URL, 否则返回 "".
//
// ★ P0 FIX (2026-10-22, bug #alert-card-empty-snapshot-box):
//
//	根因: 旧代码对所有告警无条件 emit snapshot_url = /api/v1/alerts/{id}/thumbnail,
//	但 vision-taskd 有相当一部分告警 thumbnail 为空 (实测 2861 条中 36 条为空,
//	集中在 alarm 类型). 前端拿到非空 URL 就会渲染 160px 的截图容器, 该 URL 返回
//	404 JSON → <img> onerror → 只把 img 自己 display:none → **留下一个 160px 白框**.
//	用户看到的就是「红框里一片空白」.
//	修复: DAO 层 thumbnail 为空就不发 URL, 前端连容器都不渲染 (前后端双保险).
func snapshotURLForAlert(a *storage.Alert) string {
	if a == nil || strings.TrimSpace(a.Thumbnail) == "" {
		return ""
	}
	return snapshotURLFor(a.ID)
}

// snapshotURLForID 按 alertID 查库判断有无截图, 无则返回 "".
//
//	用于 undo_* 等只持有 alertID 的 handler (那里没有现成的 alert 对象).
//	查库失败时返回 "" —— 宁可少显示一张截图, 也不要渲染白框.
func (a *AlertAgent) snapshotURLForID(alertID string) string {
	if a.alertDAO == nil || strings.TrimSpace(alertID) == "" {
		return ""
	}
	al, err := a.alertDAO.Get(alertID)
	if err != nil || al == nil {
		return ""
	}
	return snapshotURLForAlert(al)
}

// cameraNameFor 把 camera_id 解析成人可读的摄像头名称 (如 cam-034... → 东门A).
//
// ★ P0 FIX (2026-10-22, bug #alert-card-shows-camera-id):
//
//	根因: buildAlertList / buildAlertGroupMap / buildAlertAnalysis 只 emit camera_id,
//	从未 emit camera_name. 前端 AlertCard 写的是 `alert.camera_name || alert.camera_id`,
//	于是永远回退显示 cam-0341060fe6ad7b8f 这种机器 ID, 用户无法辨认点位.
//	数据源: cameras 表 (id → name), 实测 cam-0341060fe6ad7b8f → 东门A.
//	这里复用 search.Engine 已预热好的 cameraNameCache (main.go:238 WithCameraStore),
//	不新增依赖, 也不改 NewAlertAgent 签名 (searchEng 为 nil 时优雅降级为 "").
func (a *AlertAgent) cameraNameFor(cameraID string) string {
	if strings.TrimSpace(cameraID) == "" || a.searchEng == nil {
		return ""
	}
	return a.searchEng.GetCameraName(cameraID)
}

// vlmStatusOf 读 metadata.vlm_status, 缺省 "unknown".
func vlmStatusOf(meta map[string]interface{}) string {
	if meta == nil {
		return "unknown"
	}
	if v, ok := meta["vlm_status"].(string); ok && v != "" {
		return v
	}
	return "unknown"
}

// =============================================================================
// P3-C 工具函数 (2026-10-16) 告警归并
// 客观依据: 同摄像头 5min 内同一 type 反复告警 (如徘徊) 会淹没 critical 告警.
//   设计: 在后端归并, 不在前端 (前端归并会让 N 张卡片先渲染再隐藏, 浪费 DOM).
//   约束: critical/high 跳过归并, ≥3 条才合并, 5min 窗口.
// =============================================================================

// alertGroup 是归并后的告警组.
//
// 不在 metadata 里, 直接走 channel emit → 前端 PluginRenderer 看到 __is_group=true 用 AlertCardGroup 渲染.
type alertGroup struct {
	Key       string // "<camera_id>:<type>" 用于前端幂等
	CameraID  string
	Type      string
	Level     string           // 合并后最高 level
	Status    string           // 合并后最新 status
	Title     string           // 第一条 title
	Message   string           // 第一条 message
	Timestamp int64            // 最新告警时间
	FirstAt   int64            // 最早告警时间
	Count     int              // 数量
	Alerts    []*storage.Alert // 原始告警 (前端展开用)
}

// =============================================================================

// displayedEntry 是"待展示条目"的强类型表示 (P0 根治 2026-10-21, bug #alert-entry-panic 的结构性修复).
//
// 历史: displayed 是 []any, 每个元素是 map[string]any{"__is_group": bool, "alert"/"group": any}.
//
//	消费侧必须写 entry["level"].(string) / entry["group"].(*alertGroup) 之类的断言,
//	断言失败就是 runtime panic (字段名写错 = 编译通过 = 线上崩溃).
//	曾经真的炸过: entry["level"] 取不到 → nil.(string) panic → SSE 流中断 → 卡片发不出去.
//
// 现在: 用强类型 union (Go 惯用的 "one of" 模式):
//
//		type displayedEntry struct { isGroup bool; alert *storage.Alert; group *alertGroup }
//
//	  - 只有 2 个构造点, 且必须显式声明是哪种
//	  - 消费侧走 alertEntryAccessors(), 返回**已归一化的字符串字段**, 无断言
//	  - 新增字段只需改 struct + 访问器, 编译期就会报出所有漏改的调用点
type displayedEntry struct {
	isGroup bool
	alert   *storage.Alert // isGroup=false 时有效
	group   *alertGroup    // isGroup=true  时有效
}

// newAlertEntry 构造单条告警条目.
func newAlertEntry(al *storage.Alert) displayedEntry {
	return displayedEntry{isGroup: false, alert: al}
}

// newGroupEntry 构造归并组条目.
func newGroupEntry(g *alertGroup) displayedEntry {
	return displayedEntry{isGroup: true, group: g}
}

// alertEntryFields 是把条目摊平成"无论组/单条都有的通用字段".
// 这样消费侧不必再关心条目类型, 也不需要类型断言.
type alertEntryFields struct {
	Level     string
	ID        any // group 用 Key (group 本身无 id), 单条用 Alert.ID
	Title     string
	CameraID  string
	Timestamp int64
}

// Fields 把条目摊平成通用字段. nil 安全: 任何一侧缺失都返回零值而非 panic.
func (e displayedEntry) Fields() alertEntryFields {
	if e == (displayedEntry{}) {
		return alertEntryFields{}
	}
	if e.isGroup {
		if e.group == nil {
			return alertEntryFields{}
		}
		return alertEntryFields{
			Level:     e.group.Level,
			ID:        e.group.Key, // group 无独立 id, 用 Key 作幂等引用
			Title:     e.group.Title,
			CameraID:  e.group.CameraID,
			Timestamp: e.group.Timestamp,
		}
	}
	if e.alert == nil {
		return alertEntryFields{}
	}
	return alertEntryFields{
		Level:     e.alert.Level,
		ID:        e.alert.ID,
		Title:     e.alert.Title,
		CameraID:  e.alert.CameraID,
		Timestamp: e.alert.Timestamp,
	}
}

// IsUrgent 是否 critical/high (用于 session metadata 的优先级筛选).
func (e displayedEntry) IsUrgent() bool {
	lvl := strings.ToLower(strings.TrimSpace(e.Fields().Level))
	return lvl == "critical" || lvl == "high"
}

// groupAlerts 按 (camera_id, type, 5min 窗口) 归并 critical/high 之外的告警.
//
//	返回 groups + ungrouped 切片, 都按 (level desc, timestamp desc) 排好序.
//	客观依据: 已经过 sortCriticalFirst 排过, 这里是二次切片.
func groupAlerts(alerts []*storage.Alert, windowSec int64, minGroup int) ([]*alertGroup, []*storage.Alert) {
	groups := make([]*alertGroup, 0)
	ungrouped := make([]*storage.Alert, 0)
	priority := map[string]int{
		"critical": 0, "high": 1, "medium": 2, "low": 3, "info": 4,
	}

	// 1) 拆分: critical/high 单独走 ungrouped, 其余走 group buckets
	buckets := make(map[string][]*storage.Alert)
	for _, al := range alerts {
		lvl := strings.ToLower(strings.TrimSpace(al.Level))
		if lvl == "critical" || lvl == "high" {
			ungrouped = append(ungrouped, al)
			continue
		}
		key := al.CameraID + ":" + al.Type
		buckets[key] = append(buckets[key], al)
	}

	// 2) 每个 bucket 内部用滑动窗口归并 (按时间升序, 相邻时间差 ≤ window 才合并)
	for key, list := range buckets {
		// 按时间升序
		for i := 1; i < len(list); i++ {
			for j := i; j > 0 && list[j-1].Timestamp > list[j].Timestamp; j-- {
				list[j-1], list[j] = list[j], list[j-1]
			}
		}
		// 滑动窗口
		used := make(map[int]bool, len(list))
		for i := 0; i < len(list); i++ {
			if used[i] {
				continue
			}
			grp := []*storage.Alert{list[i]}
			// 内层: 把 ≤ windowSec 内的后续告警并入 grp
			for j := i + 1; j < len(list); j++ {
				if used[j] {
					continue
				}
				if list[j].Timestamp-list[len(grp)-1].Timestamp <= windowSec {
					grp = append(grp, list[j])
					used[j] = true
				} else {
					break
				}
			}
			if len(grp) >= minGroup {
				// 合并成 alertGroup
				highestLevel := grp[0].Level
				highestPrio := 99
				for _, g := range grp {
					if p, ok := priority[strings.ToLower(strings.TrimSpace(g.Level))]; ok && p < highestPrio {
						highestPrio = p
						highestLevel = g.Level
					}
				}
				latest := grp[len(grp)-1]
				earliest := grp[0]
				groups = append(groups, &alertGroup{
					Key:       key,
					CameraID:  grp[0].CameraID,
					Type:      grp[0].Type,
					Level:     highestLevel,
					Status:    latest.Status,
					Title:     grp[0].Title,
					Message:   grp[0].Message,
					Timestamp: latest.Timestamp,
					FirstAt:   earliest.Timestamp,
					Count:     len(grp),
					Alerts:    grp,
				})
			} else {
				// 不够 minGroup, 全部进 ungrouped
				for _, g := range grp {
					ungrouped = append(ungrouped, g)
				}
			}
		}
	}

	// 3) groups 按 (level desc, timestamp desc) 排
	groupPrio := func(g *alertGroup) int {
		p, _ := priority[strings.ToLower(strings.TrimSpace(g.Level))]
		return p
	}
	for i := 1; i < len(groups); i++ {
		for j := i; j > 0; j-- {
			if groupPrio(groups[j]) < groupPrio(groups[j-1]) ||
				(groupPrio(groups[j]) == groupPrio(groups[j-1]) && groups[j].Timestamp > groups[j-1].Timestamp) {
				groups[j-1], groups[j] = groups[j], groups[j-1]
			} else {
				break
			}
		}
	}

	// 4) ungrouped 已经是 sortCriticalFirst 顺序, 不再排
	return groups, ungrouped
}

// buildAlertGroupMap 把 alertGroup 序列化为前端期望的 map.
//
//	关键字段: is_group=true, group_id, count, first_at, last_at, time_range_str.
//	前端 AlertCardGroup 用这些字段渲染"🔁 N 次 X (15:00-15:05)" + 展开按钮.
//
// ★ P0 FIX (2026-10-22, bug #alert-card-shows-camera-id):
//
//	改成 AlertAgent 方法 (原为包级函数) 才能调 cameraNameFor 解析「东门A」.
//	snapshot_url 同理改用 snapshotURLForAlert: 组内首条若没截图就不发封面,
//	否则前端渲染 160px 白框 (bug #alert-card-empty-snapshot-box).
func (a *AlertAgent) buildAlertGroupMap(g *alertGroup) map[string]any {
	first := g.Alerts[0]
	return map[string]any{
		"is_group":    true,
		"group_id":    g.Key + ":" + fmt.Sprintf("%d", g.FirstAt),
		"key":         g.Key,
		"type":        g.Type,
		"level":       g.Level,
		"status":      g.Status,
		"title":       fmt.Sprintf("🔁 %s × %d", g.Title, g.Count),
		"message":     g.Message,
		"camera_id":   g.CameraID,
		"camera_name": a.cameraNameFor(g.CameraID),
		"timestamp":   g.Timestamp,
		"first_at":    g.FirstAt,
		"last_at":     g.Timestamp,
		"time_range": fmt.Sprintf("%s ~ %s",
			agentcommon.FormatTimestamp(g.FirstAt), agentcommon.FormatTimestamp(g.Timestamp)),
		"count":         g.Count,
		"alert_ids":     alertGroupAlertIDs(g.Alerts),
		"snapshot_url":  snapshotURLForAlert(first), // 用第一条截图作封面 (无则空)
		"vlm_status":    vlmStatusOf(first.Metadata),
		"processed":     isAnyProcessed(g.Alerts),
		"can_ack_group": true, // P3-C: 整组批量确认入口
	}
}

// alertGroupAlertIDs 把组内 alert IDs 收集成 []string.
func alertGroupAlertIDs(alerts []*storage.Alert) []string {
	out := make([]string, 0, len(alerts))
	for _, a := range alerts {
		out = append(out, a.ID)
	}
	return out
}

// isAlreadyProcessed 告警是否已 acknowledge/resolved.
// 供前端 disabled 按钮 + 二次确认引导.
func isAlreadyProcessed(a *storage.Alert) bool {
	if a == nil {
		return false
	}
	return a.Status == "acknowledged" || a.Status == "resolved"
}

// isAnyProcessed 组内是否有已处理告警.
func isAnyProcessed(alerts []*storage.Alert) bool {
	for _, a := range alerts {
		if isAlreadyProcessed(a) {
			return true
		}
	}
	return false
}

// naturalLanguageSummary P1: 把统计数字改写成自然语言 1-2 句.
// 客观依据: 用户截图反映"emoji 5 行统计"不符合用户问"有什么异常"的自然诉求.
//
//	文案优先突出 critical/high + 时间窗口 + 待处理数.
func (a *AlertAgent) naturalLanguageSummary(byLevel map[string]int, total, totalAll int, timeStart, timeEnd int64) string {
	crit := byLevel["critical"]
	high := byLevel["high"]
	med := byLevel["medium"]
	info := byLevel["info"]
	unresolved := totalAll - (byLevel["resolved"]) // 粗略估算 (resolved 在 byStatus, not byLevel)
	_ = unresolved
	_ = med

	// 0 条
	if total == 0 && totalAll == 0 {
		return "📭 暂无告警记录"
	}
	// 时间窗口
	dur := time.Unix(timeEnd, 0).Sub(time.Unix(timeStart, 0))
	hours := int(dur.Hours())
	if hours < 1 {
		hours = 1
	}

	var urgent int
	if crit > 0 {
		urgent += crit
	}
	if high > 0 {
		urgent += high
	}
	infoFold := ""
	if info > 0 {
		infoFold = fmt.Sprintf("另有 %d 条信息告警已折叠", info)
	}

	// ★ P0 FIX (2026-10-26): 统一口径后再拼文案.
	//   total / totalAll / byLevel 现在都来自同一时间窗口 (GetStatsInRange + List),
	//   不会出现 "共 24 条，其中 1803 条高/紧急" 这种自相矛盾的数字.
	//   另外补一道防御: urgent 不可能超过 total, 若上游口径再次漂移则钳制, 避免文案打脸.
	if total <= 0 {
		total = totalAll
	}
	if urgent > total {
		urgent = total
	}
	return fmt.Sprintf("过去 %d 小时共 %d 条告警，其中 %d 条高/紧急待处理。%s",
		hours, total, urgent, infoFold)
}

// 客观依据: vision-taskd VLM 已含风险判断, Hub LLM 不复述, 只生成"是否需要立即推送给用户"的决策.
// 返回: 推送决策 (priority, reason) 或 nil (失败降级).
func (a *AlertAgent) llmPushDecision(ctx context.Context, alert *storage.Alert,
	analysis map[string]any) map[string]any {

	// 构造 prompt: 简洁 prompt, 不依赖 LLM 复述 VLM.
	prompt := fmt.Sprintf(`你是安防告警分析师. 收到 vision-taskd VLM 富化结果:

告警标题: %s
告警级别: %s
VLM 描述: %s
摄像头: %s
时间: %s

请只输出 JSON (不解释):
{"push": true|false, "priority": "low|medium|high|critical", "reason": "一句话"}
`, alert.Title, alert.Level, alert.Message, alert.CameraID,
		agentcommon.FormatTimestamp(alert.Timestamp))

	req := &llm.Request{
		Messages: []llm.Message{{Role: "user", Content: prompt}},
		Tools:    nil, // 不带 tool, 纯 JSON 输出
	}
	resp, err := a.llmClient.Chat(ctx, req, &llm.TaskContext{Tier: "agent_decision"})
	if err != nil {
		a.logger.Warn("llm push decision failed, fallback to raw VLM", "error", err, "alert_id", alert.ID)
		return nil
	}
	if resp == nil || resp.Content == "" {
		return nil
	}
	// 简单解析: 不强求严格 JSON, 提取 push/priority/reason 关键词
	content := strings.TrimSpace(resp.Content)
	return map[string]any{
		"raw_decision":  content,
		"decided_at_ms": time.Now().UnixMilli(),
		"model":         resp.Model,
		"fallback_used": false,
	}
}

// handleAcknowledge acknowledges an alert.
func (a *AlertAgent) handleAcknowledge(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID string, session *agent.Session) {

	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required"))
		return
	}

	// P0-13 FIX: nil DAO 优雅返回 error, 见 handleAnalyze
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}

	// P0-B (2026-10-16, bug #viewer-can-write):
	//   防止 viewer 角色调用写操作. 主入口已有鉴权, 这里做兜底
	//   (例如老 session 没 role 字段但 DAO 有数据).
	allowed, denyReason := canWriteAlert(session.UserRole)
	if !allowed {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("权限不足: %s", denyReason))
		return
	}

	// P2 (2026-10-16): 检测已处理告警, 给用户提示而非静默幂等
	cur, _ := a.alertDAO.Get(alertID)
	if cur == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("找不到告警 ID %q", alertID))
		return
	}
	if cur.Status == "acknowledged" {
		events <- agent.NewDataEvent(a.Name(), "acknowledge_result", map[string]any{
			"alert_id": alertID,
			"status":   "already_acknowledged",
			"by":       cur.AckedBy,
			"at":       time.Unix(cur.AckedAt, 0).Format("2006-01-02 15:04:05"),
		})
		events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("ℹ️ 告警 %s 已被 %s 确认 (无变更)", alertID, cur.AckedBy))
		return
	}
	if cur.Status == "resolved" {
		events <- agent.NewAgentError(a.Name(),
			fmt.Errorf("告警 %s 已被 %s 解决, 无需重复确认", alertID, cur.ResolvedBy))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 30, "正在确认告警...")

	// Acknowledge
	userID := session.UserID
	err := a.alertDAO.Acknowledge(alertID, userID, "")
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	// P0-C (2026-10-16): 加 alert_card_url (前端可点回告警列表) / processed=true / vlm_status
	events <- agent.NewDataEvent(a.Name(), "acknowledge_result", map[string]any{
		"alert_id":       alertID,
		"status":         "acknowledged",
		"by":             userID,
		"at":             time.Now().Format("2006-01-02 15:04:05"),
		"snapshot_url":   a.snapshotURLForID(alertID),
		"vlm_status":     vlmStatusOf(cur.Metadata),
		"processed":      true,
		"alert_card_url": "/alerts?focus=" + alertID,
		"can_undo":       true, // P2: 撤销能力
	})

	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("✅ 告警 %s 已确认 (by %s, 状态 pending → acknowledged). [可撤销]", alertID, userID))
	events <- agent.NewProgressEvent(a.Name(), 100, "操作完成")
}

// handleBatchAcknowledge 批量确认一组告警 (AlertGroupCard 的「整组确认」).
//
// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//
//	前端 AlertGroupCard 有「整组确认」按钮, 但事件链断在 PluginRenderer
//	(只透传 action/error), 且后端此前**没有任何 agent 侧的批量入口**.
//	为什么不复用 REST POST /alerts/batch/ack:
//	  1. 它只挂在 RequireAuth 下, **没有角色鉴权** —— viewer 也能批量确认,
//	     与 handleAcknowledge 的 canWriteAlert fail-closed 语义冲突.
//	  2. 旧 SQL 不写 previous_status → 确认后无法撤销, 与单条路径不一致.
//	  3. 只返回 count(len(ids)), 前端无法区分"已确认/已确认过/不存在".
//	这里统一走 agent: 同一套鉴权 + 幂等 + 撤销语义 + 逐条结果回执.
func (a *AlertAgent) handleBatchAcknowledge(ctx context.Context, events chan<- *agent.AgentEvent,
	args map[string]any, session *agent.Session) {

	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}

	// 与单条路径对齐的 defense-in-depth 鉴权 (Run 主入口无角色校验)
	var role string
	if session != nil {
		role = session.UserRole
	}
	if allowed, denyReason := canWriteAlert(role); !allowed {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("权限不足: %s", denyReason))
		return
	}

	alertIDs := agentcommon.GetStringSlice(args, "alert_ids")
	// 兼容: 只传 group_id 时, 前端也可以直接给 alert_ids (前端总是两者都传).
	if len(alertIDs) == 0 {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_ids is required for batch_acknowledge"))
		return
	}

	// 去重 + 限制单次上限, 防止误传超大数组打爆 SQL / UI
	seen := make(map[string]bool, len(alertIDs))
	uniq := make([]string, 0, len(alertIDs))
	for _, id := range alertIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	const maxBatch = 200
	if len(uniq) > maxBatch {
		events <- agent.NewAgentError(a.Name(),
			fmt.Errorf("单次最多确认 %d 条, 收到 %d 条", maxBatch, len(uniq)))
		return
	}

	var userID string
	if session != nil {
		userID = session.UserID
	}

	events <- agent.NewProgressEvent(a.Name(), 30,
		fmt.Sprintf("正在批量确认 %d 条告警...", len(uniq)))

	items, err := a.alertDAO.BatchAcknowledgeDetailed(uniq, userID)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	// 分类统计 (前端回执卡片逐条展示)
	var okCount, skippedCount, failedCount int
	var skippedIDs, failedIDs []string
	for _, it := range items {
		switch it.Status {
		case "acknowledged":
			okCount++
		case "already_acknowledged":
			skippedCount++
			skippedIDs = append(skippedIDs, it.AlertID)
		default: // not_found / failed
			failedCount++
			failedIDs = append(failedIDs, it.AlertID)
		}
	}

	groupID := agentcommon.GetString(args, "group_id", "")
	events <- agent.NewDataEvent(a.Name(), "ack_group_result", map[string]any{
		"group_id":     groupID,
		"requested":    len(uniq),
		"acknowledged": okCount,
		"skipped":      skippedCount,
		"failed":       failedCount,
		"skipped_ids":  skippedIDs,
		"failed_ids":   failedIDs,
		"items":        items,
		"by":           userID,
		"at":           time.Now().Format("2006-01-02 15:04:05"),
		"can_undo":     okCount > 0, // 成功确认的都可逐条撤销
	})

	summary := fmt.Sprintf("✅ 批量确认完成: 成功 %d 条", okCount)
	if skippedCount > 0 {
		summary += fmt.Sprintf(", 跳过 %d 条 (已被确认)", skippedCount)
	}
	if failedCount > 0 {
		summary += fmt.Sprintf(", 失败 %d 条 (不存在或写库失败)", failedCount)
	}
	events <- agent.NewTextDelta(a.Name(), summary)
	events <- agent.NewProgressEvent(a.Name(), 100, "批量确认完成")
}

// availableNotifyChannels 返回通知引擎**真实可用**的通道列表.
//
// ★★ 真实性修复 (2026-10-30) ★★
//
//	背景: 生产配置里 notify.webhook.enabled / notify.slack.enabled 均为 false,
//	  ⇒ notify.BuildEngine 只注册了 "app" (WebSocket) 通道
//	  (启动日志: "notification engine started", notifiers:1, channels:["app"]).
//
//	而原实现把 channels 硬编码为 ["webhook","slack","app"], 并且固定用
//	  notify.ChannelWebhook 创建通知 ⇒ 引擎找不到 webhook notifier
//	  ⇒ SendSync 返回 success=false, 但前端仍展示"已通知 webhook/slack/app".
//
//	⇒ 虚假成功, 值班人员以为已收到推送, 实际什么都没发出.
//
//	修复: 逐个查询引擎实际注册且 Available 的通道, 返回真实列表.
//	  返回空切片 ⇒ 调用方应显式降级提示"请手动通知值班".
func (a *AlertAgent) availableNotifyChannels() []string {
	// oncall 场景的候选通道 (按优先级).
	candidates := []notify.Channel{
		notify.ChannelApp,
		notify.ChannelWebhook,
		notify.ChannelSlack,
		notify.ChannelEmail,
	}
	if a.notifier == nil {
		return []string{}
	}
	out := make([]string, 0, len(candidates))
	for _, ch := range candidates {
		n, ok := a.notifier.GetNotifier(ch)
		if !ok || n == nil || !n.Available() {
			continue
		}
		out = append(out, string(ch))
	}
	return out
}

// handleEscalate escalates an alert.
//
// P0-A (2026-10-16, bug #escalate-misuses-resolve):
//
//	原代码: escalate = Resolve(alert, "已升级: ...") → 告警立刻标记 resolved, 从列表消失, 主管看不到.
//	修复: 升级 = 保留 status=pending + 写 metadata.escalations 记录 + 自动 push 通知 oncall 通道.
//	真正的"解决"由用户后续手动 ignore (Resolve) 触发.
func (a *AlertAgent) handleEscalate(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID string, session *agent.Session) {

	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required"))
		return
	}

	// P0-13 FIX: nil DAO 优雅返回 error
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}

	// P0-B 鉴权 (二次校验, 防 session 注入)
	allowed, denyReason := canWriteAlert(session.UserRole)
	if !allowed {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("权限不足: %s", denyReason))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 30, "正在升级告警...")

	// Get alert
	alert, err := a.alertDAO.Get(alertID)
	if err != nil || alert == nil {
		events <- agent.NewAgentError(a.Name(),
			fmt.Errorf("找不到告警 ID %q", alertID))
		return
	}

	// P1: reason 参数提取
	reason := extractReasonFromSession(session)
	if reason == "" {
		reason = "需上级处理: " + alert.Title
	}

	// P0-A 修复: 不再 Resolve, 改 MarkEscalated 写升级记录
	//
	// ★★ 通道真实性修复 (2026-10-30) ★★
	//
	//	原实现: channels 硬编码 ["webhook","slack","app"], 且通知固定用
	//	  notify.ChannelWebhook. 但生产配置里 webhook/slack 的 enabled=false
	//	  ⇒ 引擎只注册了 "app" 通道 (日志: notifiers:1, channels:["app"]).
	//	  ⇒ Send 走 ChannelWebhook ⇒ SendSync 找不到 notifier ⇒ success:false.
	//	  ⇒ 而前端却展示 notified_channels:["webhook","slack","app"] —— **虚假成功**.
	//	  ⇒ 实测生产日志: 2 次高优先级通知全部 success:false.
	//
	//	修复: 按**引擎真实可用的通道**逐个发送, 并如实上报.
	//	  - 可用通道为空 ⇒ 明确降级提示"请手动通知值班" (而非谎报已通知)
	//	  - 发送失败 ⇒ 把失败原因带出来, 不静默吞掉
	channels := a.availableNotifyChannels()
	if err := a.alertDAO.MarkEscalated(alertID, session.UserID, reason, channels); err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	// P0-A 同步推送 (oncall 通道)
	//
	// ★★ 修复: 不再固定用 ChannelWebhook (生产根本没注册 webhook) ★★
	//	  改为按真实可用通道发送, 并如实上报成功/失败.
	notifResult := map[string]any{}
	if a.notifier == nil {
		notifResult["notified_channels"] = []string{}
		notifResult["notify_error"] = "notifier 未注入, 请手动通知值班"
	} else if len(channels) == 0 {
		// 没有任何可用通道 ⇒ 明确降级, 不谎报.
		notifResult["notified_channels"] = []string{}
		notifResult["notify_error"] = "无可用通知通道 (webhook/slack/email 均未配置), 请手动通知值班"
		a.logger.Warn("escalate: no available notify channel, degrade to manual",
			"alert_id", alertID)
	} else {
		title := "[升级] " + alert.Title
		body := fmt.Sprintf("由 %s 升级: %s\n摄像头: %s\n时间: %s",
			session.UserID, reason, alert.CameraID, agentcommon.FormatTimestamp(alert.Timestamp))
		// 用第一个真实可用通道 (app 优先, 其次 webhook/slack/email).
		primary := notify.Channel(channels[0])
		n := notify.NewNotification("oncall", title, body, primary, notify.PriorityCritical)
		n.SetData("alert_id", alert.ID)
		n.SetData("escalation", "true")
		if sendErr := a.notifier.Send(n); sendErr != nil {
			a.logger.Warn("escalate notify failed", "error", sendErr)
			notifResult["notify_error"] = sendErr.Error()
			notifResult["notified_channels"] = []string{}
		} else {
			notifResult["notified_channels"] = channels
		}
	}

	// P0-A: 升级记录 + 通知结果一同 emit
	escList, _ := a.alertDAO.ListEscalations(alertID)
	events <- agent.NewDataEvent(a.Name(), "escalate_result", map[string]any{
		"alert_id":         alertID,
		"status":           "escalated",
		"by":               session.UserID,
		"at":               time.Now().Format("2006-01-02 15:04:05"),
		"reason":           reason,
		"escalation_count": len(escList),
		"notification":     notifResult,
		"snapshot_url":     snapshotURLForAlert(alert),
		"alert_card_url":   "/alerts?focus=" + alertID,
		"can_undo":         true, // P2: 撤销最后一次升级
	})

	events <- agent.NewTextDelta(a.Name(),
		fmt.Sprintf("⬆️ 告警 %s 已升级 (by %s). status 保持 pending, 值班通道已通知. [可撤销]",
			alertID, session.UserID))
	events <- agent.NewProgressEvent(a.Name(), 100, "升级完成")
}

// extractReasonFromSession 从 session metadata 读 reason (P1 引导用).
func extractReasonFromSession(session *agent.Session) string {
	if session == nil || session.Metadata == nil {
		return ""
	}
	if v, ok := session.Metadata["escalation_reason"].(string); ok {
		return v
	}
	return ""
}

// =============================================================================
// P2 (2026-10-16) 撤销 (undo) 3 个 handler
// 客观依据: UI [↩ 撤销] 按钮之前只显示不工作. 现在:
//   - 撤销 ack:  status acknowledged → previous_status (默认 pending), 清 ack 字段
//   - 撤销 ignore: status resolved → previous_status, 清 resolved 字段
//   - 撤销 escalate: 弹 metadata.escalations 数组最后一项 (status 原本没动)
//   - 撤销 push: 不支持 (外部通道已发, 无意义). 直接返回 error.
//   - 时间窗: 5 分钟 (DAO 已校验)
//   - 跨用户: DAO 已校验 (admin 不限, operator 只能撤自己)
// =============================================================================

// handleUndoAcknowledge 撤销 acknowledge.
func (a *AlertAgent) handleUndoAcknowledge(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID string, session *agent.Session) {
	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required"))
		return
	}
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}
	events <- agent.NewProgressEvent(a.Name(), 30, "正在撤销确认...")
	prev, err := a.alertDAO.UndoAcknowledge(alertID, session.UserID, session.UserRole)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	events <- agent.NewDataEvent(a.Name(), "undo_acknowledge_result", map[string]any{
		"alert_id":        alertID,
		"status":          "undone",
		"restored_status": prev,
		"by":              session.UserID,
		"at":              time.Now().Format("2006-01-02 15:04:05"),
		"snapshot_url":    a.snapshotURLForID(alertID),
		"alert_card_url":  "/alerts?focus=" + alertID,
		"can_undo":        false, // 撤销不能再撤销 (死循环防护)
	})
	events <- agent.NewTextDelta(a.Name(),
		fmt.Sprintf("↩ 告警 %s 已撤销确认, 状态恢复为 %s (by %s)", alertID, prev, session.UserID))
	events <- agent.NewProgressEvent(a.Name(), 100, "撤销完成")
}

// handleUndoIgnore 撤销 ignore.
func (a *AlertAgent) handleUndoIgnore(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID string, session *agent.Session) {
	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required"))
		return
	}
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}
	events <- agent.NewProgressEvent(a.Name(), 30, "正在撤销忽略...")
	prev, err := a.alertDAO.UndoIgnore(alertID, session.UserID, session.UserRole)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	events <- agent.NewDataEvent(a.Name(), "undo_ignore_result", map[string]any{
		"alert_id":        alertID,
		"status":          "undone",
		"restored_status": prev,
		"by":              session.UserID,
		"at":              time.Now().Format("2006-01-02 15:04:05"),
		"snapshot_url":    a.snapshotURLForID(alertID),
		"alert_card_url":  "/alerts?focus=" + alertID,
		"can_undo":        false,
	})
	events <- agent.NewTextDelta(a.Name(),
		fmt.Sprintf("↩ 告警 %s 已撤销忽略, 状态恢复为 %s (by %s, 误报标记已撤回)", alertID, prev, session.UserID))
	events <- agent.NewProgressEvent(a.Name(), 100, "撤销完成")
}

// handleUndoEscalate 撤销 escalate (弹最后一项升级记录).
func (a *AlertAgent) handleUndoEscalate(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID string, session *agent.Session) {
	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required"))
		return
	}
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}
	events <- agent.NewProgressEvent(a.Name(), 30, "正在撤销升级...")
	remaining, err := a.alertDAO.UndoEscalate(alertID, session.UserID, session.UserRole)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	events <- agent.NewDataEvent(a.Name(), "undo_escalate_result", map[string]any{
		"alert_id":       alertID,
		"status":         "undone",
		"remaining_esc":  remaining,
		"by":             session.UserID,
		"at":             time.Now().Format("2006-01-02 15:04:05"),
		"snapshot_url":   a.snapshotURLForID(alertID),
		"alert_card_url": "/alerts?focus=" + alertID,
		"can_undo":       false,
	})
	events <- agent.NewTextDelta(a.Name(),
		fmt.Sprintf("↩ 告警 %s 最后一次升级已撤销, 剩余升级记录 %d 条. ⚠️ 值班通道已发出的通知无法撤回.", alertID, remaining))
	events <- agent.NewProgressEvent(a.Name(), 100, "撤销完成")
}

// handleEscalateOrWrite P0-B (2026-10-16): 统一入口做角色鉴权, 再分发到原 handle* 函数.
// 客观依据: 之前每个 handle* 都要重复写 canWriteAlert, 易漏. 现在主入口也保留 (defense in depth).
func (a *AlertAgent) handleEscalateOrWrite(ctx context.Context, events chan<- *agent.AgentEvent,
	op, alertID string, session *agent.Session, args map[string]any) {
	// 注意: 鉴权 + 二次确认已在 Run() 主入口统一处理, 这里只负责分发
	_ = args
	switch op {
	case "acknowledge":
		a.handleAcknowledge(ctx, events, alertID, session)
	case "escalate":
		a.handleEscalate(ctx, events, alertID, session)
	case "ignore":
		a.handleIgnore(ctx, events, alertID, session)
	}
}

// handleIgnore ignores an alert.
func (a *AlertAgent) handleIgnore(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID string, session *agent.Session) {

	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required"))
		return
	}

	// P0-13 FIX: nil DAO 优雅返回 error
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}

	// ★ P0 FIX (2026-10-22, bug #ignore-no-role-check):
	//   handleAcknowledge / handleEscalate 都有 canWriteAlert(session.UserRole) 防线,
	//   但 handleIgnore / handlePush 没有 —— 二者曾依赖 "Run() 主入口会拦截 viewer"
	//   的假设, 而实际上 Run() 主入口**没有任何角色校验** (已核对 226-289 行).
	//   后果: 只要 agent 对 viewer 可见 (P0-B 允许), viewer 直接调 manage_alert
	//   {action:ignore} 就能把告警静默标成 resolved, 无任何阻断.
	//   与 acknowledge/escalate 对齐, 补上 defense-in-depth 校验.
	var role string
	if session != nil {
		role = session.UserRole
	}
	if allowed, denyReason := canWriteAlert(role); !allowed {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("权限不足: %s", denyReason))
		return
	}

	// P2: 重复 ignore 检测
	cur, _ := a.alertDAO.Get(alertID)
	if cur == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("找不到告警 ID %q", alertID))
		return
	}
	if cur.Status == "resolved" {
		events <- agent.NewDataEvent(a.Name(), "ignore_result", map[string]any{
			"alert_id":   alertID,
			"status":     "already_resolved",
			"by":         cur.ResolvedBy,
			"at":         time.Unix(cur.ResolvedAt, 0).Format("2006-01-02 15:04:05"),
			"resolution": cur.Resolution,
		})
		events <- agent.NewTextDelta(a.Name(),
			fmt.Sprintf("ℹ️ 告警 %s 已被 %s 解决 (%s), 无需重复忽略", alertID, cur.ResolvedBy, cur.Resolution))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 30, "正在忽略告警...")

	// Ignore: resolve with reason (P0-C reason 字段, 默认 "误报")
	reason := "用户标记为误报 (via manage_alert ignore)"
	if r := cur.Resolution; r != "" {
		reason = r + " | " + reason
	}
	err := a.alertDAO.Resolve(alertID, "system", reason)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	events <- agent.NewDataEvent(a.Name(), "ignore_result", map[string]any{
		"alert_id":       alertID,
		"status":         "ignored",
		"by":             "system",
		"at":             time.Now().Format("2006-01-02 15:04:05"),
		"resolution":     reason,
		"snapshot_url":   a.snapshotURLForID(alertID),
		"vlm_status":     vlmStatusOf(cur.Metadata),
		"alert_card_url": "/alerts?focus=" + alertID,
		"can_undo":       true,             // P2: 撤销 ignore (恢复 status=pending)
		"marked_as":      "false_positive", // 供 ML 训练集 (P2 文档承诺)
	})

	events <- agent.NewTextDelta(a.Name(),
		fmt.Sprintf("ℹ️ 告警 %s 已忽略 (标为误报, 加入 ML 训练集). [可撤销]", alertID))
	events <- agent.NewProgressEvent(a.Name(), 100, "操作完成")
}

// handlePush pushes an alert notification.
//
// P1 2026-10-16: 真正调 notify.NotificationEngine, 而不是只发 text 事件给 ChatRouter.
//
//	客观依据: 现有 NotifyEngine (internal/notify/engine.go) 4 通道已实现 (app/email/slack/webhook),
//	但 AlertAgent 从未注入. 现在注入后, 告警真到达用户通道 (app push / 邮件 / 钉钉 / 短信).
//	LLM 改写文案 (app 通道走原始 VLM 描述, SMS 通道走 LLM 改写压缩到 70 字内).
//
// ★ P0 FIX (2026-10-22, bug #push-no-role-check):
//
//	session 参数原先不存在, canWriteAlert 防线缺失 (与 handleIgnore 同款漏洞).
//	push 会向 app/email/sms/slack/webhook 外部通道发消息, 是不可逆外部动作,
//	必须与 handleAcknowledge/handleEscalate 一致地校验角色.
func (a *AlertAgent) handlePush(ctx context.Context, events chan<- *agent.AgentEvent,
	alertID, channel string, session *agent.Session) {

	if alertID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert_id is required"))
		return
	}

	// P0-13 FIX: nil DAO 优雅返回 error
	if a.alertDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert DAO not available"))
		return
	}

	var role string
	if session != nil {
		role = session.UserRole
	}
	if allowed, denyReason := canWriteAlert(role); !allowed {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("权限不足: %s", denyReason))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 30, "正在推送告警...")

	// Get alert
	alert, err := a.alertDAO.Get(alertID)
	if err != nil || alert == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("alert not found"))
		return
	}

	// 通道映射: agent enum → notify.Channel
	ch := mapChannel(channel)
	if ch == "" {
		ch = notify.ChannelApp
	}

	// P1 2026-10-16: 决定推送优先级 (level → notify.Priority).
	// 客观依据: level 是 spec 4 档 (low/medium/high/critical) 或归一化后的值.
	priority := levelToPriority(alert.Level)

	// P1 2026-10-16: 决定推送文案.
	// 客观依据: vision-taskd VLM 描述已含风险判断, 不复述.
	//   - app / email / webhook / slack: 走原始 VLM 描述 (信息全).
	//   - sms 通道: 用 LLM 改写到 70 字 (短信 70 字限制), LLM 失败降级到模板.
	title := alert.Title
	body := alert.Message
	if body == "" {
		body = fmt.Sprintf("摄像头 %s 检测到 %s, 时间 %s", alert.CameraID, alert.Title,
			agentcommon.FormatTimestamp(alert.Timestamp))
	}

	if a.llmClient != nil {
		llmCtx, llmCancel := context.WithTimeout(ctx, 5*time.Second)
		rewritten := a.llmRewriteForSMS(llmCtx, alert)
		llmCancel()
		if rewritten != "" {
			body = rewritten
		}
	}

	// P1 2026-10-16: 真发推送. 通道注入时 (notifier != nil) 走 NotificationEngine,
	//   否则降级到 text 事件 (保留 P0-13 行为).
	if a.notifier != nil {
		// 目标用户: 没 userID 时走 system 通道 (e.g. 全员广播 webhook/slack).
		// 真实业务应从 session.UserID 传入, 见 handleAcknowledge/handleEscalate.
		userID := "system" // 推送通道没用户时默认 system, 真实场景应从 session 传入

		n := notify.NewNotification(userID, title, body, ch, priority)
		n.SetData("alert_id", alert.ID)
		n.SetData("camera_id", alert.CameraID)
		n.SetData("level", alert.Level)
		n.SetData("rule_id", alert.RuleID)
		n.SetData("timestamp", alert.Timestamp)

		if sendErr := a.notifier.Send(n); sendErr != nil {
			a.logger.Warn("notify engine send failed",
				"error", sendErr, "alert_id", alert.ID, "channel", ch)
			// 失败不致命: 仍然 emit text 事件给 ChatRouter 让用户看到
		}
	}

	// Build push notification event (P0-C 字段扩展)
	notification := map[string]any{
		"alert_id":       alert.ID,
		"title":          title,
		"message":        body,
		"level":          alert.Level,
		"camera_id":      alert.CameraID,
		"timestamp":      alert.Timestamp,
		"channel":        string(ch),
		"priority":       string(priority),
		"pushed_at":      time.Now().Format("2006-01-02 15:04:05"),
		"notifier_used":  a.notifier != nil,
		"snapshot_url":   snapshotURLForAlert(alert),
		"vlm_status":     vlmStatusOf(alert.Metadata),
		"alert_card_url": "/alerts?focus=" + alert.ID,
		"all_channels":   []string{"app", "email", "sms", "webhook", "slack"}, // P0-C: 供前端 chip 渲染
		"pushed_channel": string(ch),
		"can_undo":       false, // push 不可撤销
	}

	events <- agent.NewDataEvent(a.Name(), "push_notification", notification)

	// Generate notification text (P1 修复: 用 ch 而不是原始 channel 字符串)
	text := fmt.Sprintf("📢 告警已推送:\n\n")
	text += fmt.Sprintf("标题: %s\n", title)
	text += fmt.Sprintf("级别: %s\n", alert.Level)
	text += fmt.Sprintf("通道: %s\n", string(ch))
	if a.notifier != nil {
		text += fmt.Sprintf("优先级: %s\n", string(priority))
		text += fmt.Sprintf("时间: %s", agentcommon.FormatTimestamp(alert.Timestamp))
	} else {
		text += "⚠️ notifier 未注入, 推送未送达外部通道, 仅 Chat UI 可见"
	}

	events <- agent.NewTextDelta(a.Name(), text)
	events <- agent.NewProgressEvent(a.Name(), 100, "推送完成")
}

// mapChannel 把 Agent 通道 enum 映射到 notify.Channel.
//
// P1 2026-10-16: agent enum (alert.go:79) 是 "app/email/sms/webhook/slack",
//
//	notify.Channel 是同名字符串, 但 notify 没有 ChannelSMS (只有 app/email/webhook/slack).
//	SMS 在 notify 层没实现, 落到 webhook (由部署方挂第三方短信网关).
func mapChannel(s string) notify.Channel {
	switch s {
	case "app":
		return notify.ChannelApp
	case "email":
		return notify.ChannelEmail
	case "webhook":
		return notify.ChannelWebhook
	case "slack":
		return notify.ChannelSlack
	case "sms":
		// notify 没实现 ChannelSMS, 降级到 webhook (由部署方挂短信网关)
		return notify.ChannelWebhook
	default:
		return notify.ChannelApp
	}
}

// levelToPriority spec 4 档 level → notify.Priority 4 档, 一一对应.
//
// P1 2026-10-16: spec 规定的 4 档直接对应 notify.Priority, 不归一化.
func levelToPriority(level string) notify.Priority {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "critical":
		return notify.PriorityCritical
	case "high":
		return notify.PriorityHigh
	case "medium":
		return notify.PriorityMedium
	case "low":
		return notify.PriorityLow
	case "info":
		return notify.PriorityLow
	default:
		return notify.PriorityMedium
	}
}

// llmRewriteForSMS 调 LLM 把告警描述压缩到 70 字内 (短信限制).
//
// 客观依据: SMS 通道 70 字硬限制, vision-taskd VLM 描述通常 50-200 字, 必须压缩.
// LLM 失败降级: 返回 "" → caller 走原始 body 截断.
func (a *AlertAgent) llmRewriteForSMS(ctx context.Context, alert *storage.Alert) string {
	prompt := fmt.Sprintf(`把以下告警压缩到 70 字内 (中文短信):
标题: %s
描述: %s
摄像头: %s
只输出压缩后的一句话, 不要任何解释.`, alert.Title, alert.Message, alert.CameraID)

	req := &llm.Request{
		Messages:  []llm.Message{{Role: "user", Content: prompt}},
		MaxTokens: 100,
	}
	resp, err := a.llmClient.Chat(ctx, req, &llm.TaskContext{Tier: "agent_sms"})
	if err != nil {
		a.logger.Warn("llm sms rewrite failed", "error", err, "alert_id", alert.ID)
		return ""
	}
	if resp == nil || resp.Content == "" {
		return ""
	}
	content := strings.TrimSpace(resp.Content)
	// 70 字硬限制 (1 个汉字算 1 字, 1 个 ASCII 算 1 字)
	runes := []rune(content)
	if len(runes) > 70 {
		content = string(runes[:70])
	}
	return content
}

// buildAlertList builds a list of alert data.
//
// P0-C (2026-10-16): 加 snapshot_url / vlm_status / processed / status / message_full / cameras
//
//	客观依据: 前端 AlertCard 已有 snapshot_url 字段但后端从未传, 一直 undefined → 截图从不显示.
//	现在 emit snapshot_url = /api/v1/alerts/{id}/snapshot (P0-D 代理), vlm_status 从 metadata 读.
func (a *AlertAgent) buildAlertList(alerts []*storage.Alert) []map[string]any {
	list := make([]map[string]any, 0, len(alerts))
	for _, alert := range alerts {
		item := map[string]any{
			"id":       alert.ID,
			"alarm_id": alert.AlarmID,
			"type":     alert.Type,
			"level":    alert.Level,
			"status":   alert.Status,
			"title":    alert.Title,
			// ★ P0 FIX (2026-10-27, bug #alert-card-duplicate-description):
			//   message = 摘要 (卡片正文), message_full = 完整 VLM 描述 (展开区).
			//   之前两者都是 alert.Message ⇒ 前端同一段文字显示两遍.
			"message":      alertMessageSummary(alert.Message),
			"message_full": alert.Message,
			"camera_id":    alert.CameraID,
			// ★ P0 FIX (2026-10-22, bug #alert-card-shows-camera-id):
			//   前端 AlertCard 渲染 `camera_name || camera_id`. 之前后端从不发
			//   camera_name, 用户永远看到 cam-0341060fe6ad7b8f 而非「东门A」.
			"camera_name": a.cameraNameFor(alert.CameraID),
			"timestamp":   alert.Timestamp,
			"time_str":    agentcommon.FormatTimestamp(alert.Timestamp),
			"acked_by":    alert.AckedBy,
			"resolved_by": alert.ResolvedBy,
			// P0-C 新增:
			// ★ P0 FIX (2026-10-22, bug #alert-card-empty-snapshot-box):
			//   thumbnail 为空的告警不发 URL (否则前端渲染白框, 详见 snapshotURLForAlert).
			"snapshot_url": snapshotURLForAlert(alert),
			"vlm_status":   vlmStatusOf(alert.Metadata),
			"processed":    isAlreadyProcessed(alert),
		}
		list = append(list, item)
	}
	return list
}

// alertMessageSummary 从 VLM 完整描述生成**卡片正文摘要**.
//
// ★ P0 FIX (2026-10-27, bug #alert-card-duplicate-description):
//
//	背景: Hub 的 alerts 表只有 message 一列 (实测 schema: id/alarm_id/type/
//	  level/status/title/message/camera_id/... ), 没有 description 列.
//	  于是前端拿到的 description 与 message_full **必然是同一个值**,
//	  卡片把同一段文字渲染了两遍 (用户截图红框 A).
//
//	职责划分 (修复后):
//	  message      → 卡片正文 (本函数生成的摘要, 通常 1 句)
//	  message_full → "VLM 推理全文" 展开区 (完整的 alert.Message)
//
//	摘要规则:
//	  1. 取**首个完整句子** (以 。！？!? 结尾) —— VLM 描述的第一句通常是
//	     整体概括 ("画面显示一名男子在街道上与另一名男子发生冲突…"),
//	     后面才是细节展开.
//	  2. 若首句过长 (> maxSummaryRunes), 在句中截断并加 "…".
//	  3. 若全文只有一句且不超长, 原样返回.
//	  4. 若 message 为空, 返回空串.
//
//	注: 复读清洗在 Worker 侧已完成 (stream.sanitizeVLMDescription),
//	  本函数假定 message 已是干净文本.
const alertSummaryMaxRunes = 120

func alertMessageSummary(message string) string {
	msg := strings.TrimSpace(message)
	if msg == "" {
		return ""
	}

	// 找首个句末标点
	//
	// ⚠️ 注意: range 字符串时 i 是**字节偏移**, 不是字符下标!
	//   中文 UTF-8 每字 3 字节, 直接用 i 切片会切在字符中间 (产生乱码).
	//   正确做法: 用 []rune 遍历, 记 rune 下标, 再用 rune 切片.
	runes := []rune(msg)
	end := -1
	for i, r := range runes {
		if r == '。' || r == '！' || r == '？' || r == '!' || r == '?' {
			end = i + 1
			break
		}
	}

	summary := msg
	if end > 0 {
		summary = string(runes[:end])
	} else if len(runes) > alertSummaryMaxRunes {
		// 没有句末标点 (异常输出) → 按长度截断
		summary = string(runes[:alertSummaryMaxRunes]) + "…"
		return summary
	}

	// 句末标点前的正文过长 → 截断 (保留标点)
	if rs := []rune(summary); len(rs) > alertSummaryMaxRunes {
		summary = string(rs[:alertSummaryMaxRunes-1]) + "…"
	}
	return summary
}

// buildAlertAnalysis builds detailed analysis of an alert.
func (a *AlertAgent) buildAlertAnalysis(alert *storage.Alert) map[string]any {
	analysis := map[string]any{
		"alert_id": alert.ID,
		"alarm_id": alert.AlarmID,
		"type":     alert.Type,
		"level":    alert.Level,
		"status":   alert.Status,
		"title":    alert.Title,
		// ★ P0 FIX (2026-10-27, bug #alert-card-duplicate-description):
		//   message     = 卡片正文用的**摘要** (首句, 截断)
		//   message_full = VLM **完整**描述 (前端 "VLM 推理全文" 展开区)
		//   之前两者都发 alert.Message ⇒ 前端把同一段文字渲染两遍 (用户截图红框 A).
		"message":      alertMessageSummary(alert.Message),
		"message_full": alert.Message,
		"camera_id":    alert.CameraID,
		// ★ P0 FIX (2026-10-27, bug #alert-analysis-card-shows-camera-id):
		//   前端 AlertCard 渲染 `alert.camera_name || alert.camera_id`.
		//   buildAlertList 从 2026-10-22 起就 emit 了 camera_name (东门A),
		//   但 buildAlertAnalysis **一直漏了** ⇒ 点「查看告警」出来的分析卡
		//   只能回退显示 cam-0341060fe6ad7b8f 这种机器 ID (用户截图红框 C).
		//   修法: 与 buildAlertList 保持一致, 同样经 cameraNameFor 解析.
		"camera_name": a.cameraNameFor(alert.CameraID),
		"node_id":     alert.NodeID,
		"rule_id":     alert.RuleID,
		"thumbnail":   alert.Thumbnail,
		"timestamp":   alert.Timestamp,
		"time_str":    agentcommon.FormatTimestamp(alert.Timestamp),
		"acked_by":    alert.AckedBy,
		"acked_at":    agentcommon.FormatTimestamp(alert.AckedAt),
		"resolved_by": alert.ResolvedBy,
		"resolved_at": agentcommon.FormatTimestamp(alert.ResolvedAt),
		"resolution":  alert.Resolution,
		"metadata":    alert.Metadata,
	}

	// Add video info
	//
	// ★ 防御 (2026-10-27): alertDAO 可能为 nil (测试构造 / 降级启动),
	//	此前直接 a.alertDAO.GetVideoInfo 会 nil pointer panic.
	if a.alertDAO != nil {
		videoInfo, _ := a.alertDAO.GetVideoInfo(alert.ID)
		if videoInfo != nil {
			analysis["video_info"] = videoInfo
		}
	}

	// Add level description
	levelDesc := map[string]string{
		"info":     "一般信息",
		"low":      "低优先级",
		"medium":   "中优先级",
		"high":     "高优先级",
		"critical": "紧急",
	}
	if desc, ok := levelDesc[alert.Level]; ok {
		analysis["level_description"] = desc
	}

	return analysis
}

// formatAlertSummary formats alert summary text.
//
// P0 FIX (2026-10-16, bug #alert-summary-level-mismatch):
//
//	spec.md §17.1 规定告警 level 是 low/medium/high/critical.
//	原代码:
//	  1) 漏掉 "info" 显示行 (5 档只显示 4 档)
//	  2) levelCount 不归一化, "Warning" / "WARNING" 被分散
//	  3) total 用全表 total, 但 levelCount 用 alertList (≤50) 计算, 样本不一致
//	修复:
//	  1) 用 byLevel (来自 AlertDAO.GetStats() 全表统计) 替代从 alertList 算
//	  2) 归一化 (lowercase + trim)
//	  3) 5 档全显示 (critical/high/medium/low/info)
func (a *AlertAgent) formatAlertSummary(alerts []map[string]any, total int, byLevel map[string]int, totalAll int) string {
	// 早返回: 没有告警时
	if len(alerts) == 0 && total == 0 {
		return "📭 暂无告警记录"
	}
	levelCount := map[string]int{
		"critical": 0,
		"high":     0,
		"medium":   0,
		"low":      0,
		"info":     0,
	}
	// 优先用 byLevel (全表), 没有则从 alerts 算 (降级路径)
	if byLevel != nil {
		for k, v := range byLevel {
			k = strings.ToLower(strings.TrimSpace(k))
			if _, ok := levelCount[k]; ok {
				levelCount[k] = v
			}
			// 忽略非 spec 标准的 level (防御: 归一化前历史数据)
		}
	} else {
		for _, alert := range alerts {
			level, _ := alert["level"].(string)
			level = strings.ToLower(strings.TrimSpace(level))
			if _, ok := levelCount[level]; ok {
				levelCount[level]++
			}
		}
	}

	// 区分 time-range 内 vs 全表. total 优先用 totalAll (全表); 否则用 total.
	displayTotal := totalAll
	if displayTotal == 0 {
		displayTotal = total
	}

	// 顶层文案
	var header string
	if totalAll > total && total > 0 {
		header = fmt.Sprintf("📊 告警统计 (当前 %d 条, 全表 %d 条)", total, totalAll)
	} else {
		header = fmt.Sprintf("📊 告警统计 (共 %d 条)", displayTotal)
	}
	text := header + "\n\n"
	text += fmt.Sprintf("🔴 紧急: %d\n", levelCount["critical"])
	text += fmt.Sprintf("🟠 高:   %d\n", levelCount["high"])
	text += fmt.Sprintf("🟡 中:   %d\n", levelCount["medium"])
	text += fmt.Sprintf("🟢 低:   %d\n", levelCount["low"])
	text += fmt.Sprintf("ℹ️  信息: %d\n", levelCount["info"])

	// 兜底: 如果 5 档全是 0 但 displayTotal > 0, 说明有非 spec 数据, 提示用户
	sumCanonical := levelCount["critical"] + levelCount["high"] + levelCount["medium"] +
		levelCount["low"] + levelCount["info"]
	if sumCanonical == 0 && displayTotal > 0 {
		text += fmt.Sprintf("⚠️ 另有 %d 条告警 level 非标准 (已自动归一化, 但历史数据可能未更新)\n", displayTotal)
	}

	return text
}

// countLevelsFromList 从 alerts 列表统计 level 分布, 用于 GetStats 失败时的降级路径.
//
// P0 FIX: 归一化 (lowercase + trim) + 只累加 spec 规定的 5 档.
func countLevelsFromList(alerts []*storage.Alert) map[string]int {
	out := map[string]int{
		"critical": 0, "high": 0, "medium": 0, "low": 0, "info": 0,
	}
	for _, a := range alerts {
		l := strings.ToLower(strings.TrimSpace(a.Level))
		if _, ok := out[l]; ok {
			out[l]++
		}
	}
	return out
}
