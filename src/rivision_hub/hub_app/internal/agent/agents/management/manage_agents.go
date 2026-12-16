/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    manage_agents.go
 * @Brief     :    P1: manage_agents Agent - admin-only Agent management.
 *                  Actions: list, enable, disable, stats, audit.
 *                  Wraps agent.Registry + storage.AuditDAO.
 * @History   :
 *    2026-10-13 Initial: P1
 *------------------------------------------------------------------------------
 */

package management

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// ManageAgentsAgent implements the manage_agents Agent.
//
// Admin-only. The ChatRouter pre-execute waterfall will check user role,
// so non-admin requests will be blocked before reaching Run.
type ManageAgentsAgent struct {
	registry *agent.Registry
	auditDAO *storage.AuditDAO
	logger   *slog.Logger
}

// NewManageAgentsAgent 构造 manage_agents Agent.
func NewManageAgentsAgent(reg *agent.Registry, auditDAO *storage.AuditDAO, logger *slog.Logger) *ManageAgentsAgent {
	if logger == nil {
		logger = slog.Default()
	}
	return &ManageAgentsAgent{
		registry: reg,
		auditDAO: auditDAO,
		logger:   logger,
	}
}

// Name returns the Agent name.
// manageAgentsValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var manageAgentsValidActions = []string{
	"list", "enable", "disable", "stats", "audit", "describe",
}

func (a *ManageAgentsAgent) Name() string {
	return "manage_agents"
}

// Description returns the Agent description for LLM decision-making.
func (a *ManageAgentsAgent) Description() string {
	return `管理 Agent 启用/禁用, 查询 Agent 状态, 列出所有 Agent 及其描述, 查看 Agent 调用统计和审计日志.
参数:
- action (必填): "list" | "enable" | "disable" | "stats" | "audit" | "describe"
- agent_name (enable/disable/describe 必填): 目标 Agent 名
- limit / offset (audit 可选): 分页
- user_id (audit 可选): 按 user 过滤
危险操作 (disable) 需要 confirm_token 二次确认.`
}

// Parameters returns the JSON schema for the Agent's parameters.
func (a *ManageAgentsAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["list", "enable", "disable", "stats", "audit", "describe"],
      "description": "操作类型: list=列出所有, enable=启用, disable=禁用, stats=统计, audit=审计, describe=详情"
    },
    "agent_name": {
      "type": "string",
      "description": "目标 Agent 名 (enable/disable/describe 必填)"
    },
    "limit": {"type": "integer", "description": "分页大小 (audit)"},
    "offset": {"type": "integer", "description": "分页偏移 (audit)"},
    "user_id": {"type": "string", "description": "按 user 过滤 (audit)"}
  },
  "required": ["action"]
}`)
}

// Run executes the manage_agents Agent.
func (a *ManageAgentsAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// P1: self-check admin (defense-in-depth, ChatRouter also checks via visibility)
		if session != nil && session.UserRole != "" && session.UserRole != agent.RoleAdmin {
			events <- agent.NewAgentError(a.Name(),
				fmt.Errorf("admin role required (current: %s)", session.UserRole))
			events <- agent.NewAgentEnd(a.Name())
			return
		}

		// ★ P0 FIX (2026-11-05, bug #empty-action-unknown-action):
		//   历史默认是 "" ⇒ 缺 action 时落到 default 分支 ⇒ `unknown action: `
		//   (动作名为空, 用户完全看不懂). 改为 enum 首个成员 "list" (只读),
		//   与"用户没指定要做什么 ⇒ 先看看列表"的兜底语义一致.
		action := agentcommon.GetString(args, "action", "list")
		agentName := agentcommon.GetString(args, "agent_name", "")

		events <- agent.NewAgentStart(a.Name(), args)

		switch action {
		case "list":
			a.handleList(events, session)
		case "enable":
			a.handleEnable(events, agentName, session)
		case "disable":
			a.handleDisable(events, agentName, session)
		case "stats":
			a.handleStats(events)
		case "audit":
			limit := int(agentcommon.GetInt(args, "limit", 50))
			offset := int(agentcommon.GetInt(args, "offset", 0))
			userID := agentcommon.GetString(args, "user_id", "")
			a.handleAudit(events, limit, offset, userID)
		case "describe":
			a.handleDescribe(events, agentName)
		default:
			// ★ P0 FIX (2026-11-05): 统一错误格式 + 拼写纠错建议
			//   (历史裸 `unknown action: %s`, action 为空时输出不可读).
			agentcommon.EmitUnknownActionError(events, a.Name(), action, manageAgentsValidActions)
		}

		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// handleList 列出所有 Agent.
func (a *ManageAgentsAgent) handleList(events chan<- *agent.AgentEvent, session *agent.Session) {
	all := a.registry.AllAgentNames()
	visible := a.registry.VisibleAgentNames(session.UserRole)

	visibleSet := make(map[string]bool, len(visible))
	for _, n := range visible {
		visibleSet[n] = true
	}

	type agentInfo struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Enabled     bool   `json:"enabled"`
		Visible     bool   `json:"visible_to_role"`
		Category    string `json:"category,omitempty"`
	}

	items := make([]agentInfo, 0, len(all))
	for _, name := range all {
		// 用 reflection 简单取 description, 拿不到就空
		desc := ""
		cat := ""
		// 简化: 不依赖 category 字段, 略
		_ = desc
		_ = cat
		items = append(items, agentInfo{
			Name:        name,
			Description: desc,
			Enabled:     a.registry.IsEnabled(name),
			Visible:     visibleSet[name],
		})
	}

	events <- agent.NewDataEvent(a.Name(), "agent_list", map[string]any{
		"agents":        items,
		"total":         len(items),
		"visible_count": len(visible),
		"role":          session.UserRole,
	})

	// text_delta 总结
	enabled := 0
	for _, it := range items {
		if it.Enabled {
			enabled++
		}
	}
	summary := fmt.Sprintf("📋 当前注册 %d 个 Agent, 启用 %d 个, 你 (role=%s) 可见 %d 个",
		len(items), enabled, session.UserRole, len(visible))
	events <- agent.NewTextDelta(a.Name(), summary)
}

// handleEnable 启用一个 Agent.
func (a *ManageAgentsAgent) handleEnable(events chan<- *agent.AgentEvent, name string, session *agent.Session) {
	if name == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("agent_name required"))
		return
	}
	if _, ok := a.registry.Get(name); !ok {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("agent not found: %s", name))
		return
	}
	a.registry.SetEnabled(name, true)

	// 写审计
	a.writeAudit(session, "manage_agents.enable", name, "success", "")

	events <- agent.NewDataEvent(a.Name(), "agent_status", map[string]any{
		"agent":   name,
		"enabled": true,
	})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("✅ 已启用 Agent: %s", name))
}

// handleDisable 禁用一个 Agent.
//
// 注意: P0 pre-execute waterfall 已要求 confirm_token, 所以到达这里说明已确认.
func (a *ManageAgentsAgent) handleDisable(events chan<- *agent.AgentEvent, name string, session *agent.Session) {
	if name == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("agent_name required"))
		return
	}
	if _, ok := a.registry.Get(name); !ok {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("agent not found: %s", name))
		return
	}
	// 防御: 禁止禁用 manage_agents 自身 (会锁死)
	if name == "manage_agents" {
		a.writeAudit(session, "manage_agents.disable", name, "blocked", "self-disable")
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("不能禁用 manage_agents 自身, 会锁死系统"))
		return
	}
	a.registry.SetEnabled(name, false)

	a.writeAudit(session, "manage_agents.disable", name, "success", "")

	events <- agent.NewDataEvent(a.Name(), "agent_status", map[string]any{
		"agent":   name,
		"enabled": false,
	})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("⛔ 已禁用 Agent: %s", name))
}

// handleStats 列出统计信息.
func (a *ManageAgentsAgent) handleStats(events chan<- *agent.AgentEvent) {
	all := a.registry.AllAgentNames()
	enabledCount := 0
	categories := map[string]int{}
	for _, name := range all {
		if a.registry.IsEnabled(name) {
			enabledCount++
		}
		// 用前缀猜测 category: search_events→通用, manage_alert→ToB 安防
		parts := strings.Split(name, "_")
		if len(parts) > 0 {
			categories[parts[0]]++
		}
	}
	events <- agent.NewDataEvent(a.Name(), "agent_stats", map[string]any{
		"total":      len(all),
		"enabled":    enabledCount,
		"disabled":   len(all) - enabledCount,
		"by_prefix":  categories,
		"checked_at": time.Now().UTC().Format(time.RFC3339),
	})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("📊 Agent 统计: 总数 %d, 启用 %d, 禁用 %d",
		len(all), enabledCount, len(all)-enabledCount))
}

// handleAudit 显示最近审计日志.
func (a *ManageAgentsAgent) handleAudit(events chan<- *agent.AgentEvent, limit, offset int, userID string) {
	if a.auditDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("audit DAO not configured"))
		return
	}
	var entries []*storage.AuditEntry
	var err error
	if userID != "" {
		entries, err = a.auditDAO.ListByUser(userID, limit, offset)
	} else {
		entries, err = a.auditDAO.ListAll(limit, offset)
	}
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	events <- agent.NewDataEvent(a.Name(), "audit_log", map[string]any{
		"entries": entries,
		"count":   len(entries),
	})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("📜 最近 %d 条审计日志", len(entries)))
}

// handleDescribe 显示单个 Agent 的详细信息.
func (a *ManageAgentsAgent) handleDescribe(events chan<- *agent.AgentEvent, name string) {
	if name == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("agent_name required"))
		return
	}
	a2, ok := a.registry.Get(name)
	if !ok {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("agent not found: %s", name))
		return
	}
	events <- agent.NewDataEvent(a.Name(), "agent_detail", map[string]any{
		"name":        a2.Name(),
		"description": a2.Description(),
		"enabled":     a.registry.IsEnabled(name),
		"params":      string(a2.Parameters()),
	})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("🔍 Agent %s: %s", a2.Name(), a2.Description()))
}

// writeAudit 写审计日志.
func (a *ManageAgentsAgent) writeAudit(session *agent.Session, action, targetID, result, errMsg string) {
	if a.auditDAO == nil || session == nil {
		return
	}
	entry := &storage.AuditEntry{
		UserID:     session.UserID,
		Action:     action,
		TargetType: "agent",
		TargetID:   targetID,
		Result:     result,
		ErrorMsg:   errMsg,
		Timestamp:  time.Now().UTC(),
	}
	if err := a.auditDAO.Insert(entry); err != nil {
		a.logger.Error("audit insert failed", "error", err, "action", action)
	}
}
