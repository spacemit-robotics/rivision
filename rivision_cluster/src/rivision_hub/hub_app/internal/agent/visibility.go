/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    visibility.go
 * @Brief     :    P0: Role-based agent visibility filter.
 *                  Aligns with DSH "core/scope" library (per-agent isolated registration).
 *                  Maps user role -> visible agent list.
 * @History   :
 *    2026-10-13 Initial: P0 visibility filter (post-discussion 2026-10-13)
 *------------------------------------------------------------------------------
 */

package agent

// Role constants (mirrored from internal/storage/auth.go Role.ID)
const (
	RoleAdmin    = "admin"
	RoleOperator = "operator"
	RoleViewer   = "viewer"
	RoleAPI      = "api" // API token authenticated (treat as operator for now)
)

// defaultVisibility defines the default agent allow-list per role.
//
// Design notes:
//   - admin: "*" means all agents (17 业务 + 2 管理).
//   - operator: business agents (17), EXCLUDING manage_agents and manage_users (P1).
//   - viewer: read-only subset (search_events, summarize_events).
//
// ★ 2026-11-05: 本表已与「实际可用」的 Agent 集合对齐.
//
//	这是本表的**第二个**作用 (第一个是角色可见性): 关闭的 Agent 必须从这里
//	移除, 否则 operator 角色仍能在 LLM 工具列表里看到它们 —— LLM 会主动
//	调用一个后端根本不存在的 Agent, 用户只看到一句莫名其妙的失败.
//
//	已关闭 (config/hub_app.toml enabled=false, 依据实测):
//	  customer_insight / sales_coach  (零售库无数据)
//	  fall_detection / daily_life      (语义不成立)
//	  frigate_bridge                   (未接入 Frigate)
//	  media_search / video_edit        (无媒体库 / 无转码后端)
//	保留可用 (工业知识库已加载):
//	  sop_monitor / analyze_efficiency
//
//	★ 白名单是"注册了才可见"的交集 (VisibleAgentNames 里会过滤未注册的),
//	  所以关闭的 Agent 即便留在表里也不会暴露给 LLM —— 但显式移除能避免
//	  将来有人重新开启配置时, 那些"语义不成立"的 Agent 悄悄复活.
//	This is a role-based default. Per-user overrides (P2: user_agent_access table) are
// applied by ChatRouter after this filter.
var defaultVisibility = map[string][]string{
	RoleAdmin: {"*"},
	RoleOperator: {
		"search_events", "summarize_events", "analyze_trend",
		"generate_advice", "generate_report",
		"manage_alert", "manage_camera", "security_audit",
		"sop_monitor", "analyze_efficiency",
		// ★ 2026-11-05: 已移除 customer_insight / sales_coach / fall_detection /
		//	daily_life / frigate_bridge / media_search / video_edit (见上方说明).
		//
		// ★ execute_goal (2026-10-30): 对话 → 编排 的桥接.
		//
		//	★ 为什么必须显式列出:
		//	  可见性是**白名单** (defaultVisibility), admin 的 "*" 只是通配.
		//	  ⇒ 不显式加入 ⇒ operator 永远看不到 ⇒ 桥接形同虚设.
		//	  (这是白名单机制的固有约束, 不是 bug.)
		//
		//	★ 为什么不给 viewer:
		//	  execute_goal 会**真的建任务、跑步骤、可能触发人工确认** ⇒ 有副作用.
		//	  viewer 是只读角色 ⇒ 不可.
		//
		//	★ 为什么 operator 可以:
		//	  编排 recipe 本身已含 human 步骤 (HITL) ⇒ 关键动作本就要人工确认.
		//	  operator 本就是"可操作"角色 (可确认告警/管理摄像头).
		"execute_goal",
	},
	RoleViewer: {
		"search_events", "summarize_events",
		// ★ P0 FIX (2026-10-16, bug #report-no-permission):
		//   viewer 角色之前不能用 generate_report, 导致前端 @生成报告 时
		//   报 "agent not visible to role", 然后 SSE 提前关闭抛
		//   "TypeError: Error in input stream".
		//   修复: 把 generate_report / generate_advice 也开放给 viewer
		//   (报告只读展示, 不会修改数据).
		"generate_advice", "generate_report",
	},
	// API token: treated as operator. Override via per-token role if needed.
	RoleAPI: {
		"search_events", "summarize_events", "analyze_trend",
		"generate_advice", "generate_report",
		"manage_alert", "manage_camera", "security_audit",
		"sop_monitor", "analyze_efficiency",
		// ★ 2026-11-05: 同 RoleOperator, 已移除 7 个不可用的 Agent.
		//
		// ★ execute_goal: API token 视同 operator ⇒ 与 operator 一致.
		"execute_goal",
	},
}

// AllAgentNames returns the names of all registered agents.
//
// This is needed because admin "*" filter must expand to current registry contents.
// We can't use a static "all" list because new agents may be added (P4 dynamic mount).
func (r *Registry) AllAgentNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.agents))
	for name := range r.agents {
		names = append(names, name)
	}
	return names
}

// VisibleAgentNames returns the agent names that the given role can see.
//
// Returns empty slice for unknown role (defensive: no agents visible).
func (r *Registry) VisibleAgentNames(role string) []string {
	allow, ok := defaultVisibility[role]
	if !ok {
		return nil
	}
	// "*" wildcard: all registered agents
	if len(allow) == 1 && allow[0] == "*" {
		return r.AllAgentNames()
	}
	// Filter: only return agents that are actually registered (and enabled)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(allow))
	for _, name := range allow {
		if _, exists := r.agents[name]; exists {
			out = append(out, name)
		}
	}
	return out
}

// IsAgentVisibleToRole reports whether the given agent is visible to a role.
//
// This is used in two places:
//  1. ChatRouter.buildTools: only include visible agents in LLM tool list
//  2. Direct invoke handlers: refuse if agent not visible to caller's role
func (r *Registry) IsAgentVisibleToRole(agentName, role string) bool {
	visible := r.VisibleAgentNames(role)
	for _, n := range visible {
		if n == agentName {
			return true
		}
	}
	return false
}

// UserAccessChecker is the P2.2 contract for per-user agent access override.
// Implementations: storage.UserAgentAccessDAO
// Returns:
//   - grant=true, found=true: user is granted this agent (overrides role default)
//   - grant=false, found=true: user is revoked this agent (overrides role default)
//   - found=false: no per-user override; fall back to role default
type UserAccessChecker interface {
	GetByUserAndAgent(userID, agentName string) (override bool, found bool, err error)
}

// IsAgentVisibleToUser checks if an agent is visible to a specific user, taking
// per-user overrides (P2.2 user_agent_access) into account.
//
// Resolution order:
//  1. Check per-user override (grant/revoke) - highest priority
//  2. Fall back to role-based default visibility
//
// Returns false if the agent is not in role default AND no grant override.
func (r *Registry) IsAgentVisibleToUser(agentName, userID, role string, access UserAccessChecker) bool {
	// 1. Check per-user override
	if access != nil {
		grant, found, err := access.GetByUserAndAgent(userID, agentName)
		if err == nil && found {
			return grant // true=grant, false=revoke
		}
	}
	// 2. Fall back to role default
	return r.IsAgentVisibleToRole(agentName, role)
}

// FilterToolsByRole returns the LLM tool list filtered by role visibility.
//
// Replaces the previous buildTools() that returned all enabled agents.
func (r *Registry) FilterToolsByRole(role string) []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	visibleSet := make(map[string]bool, len(defaultVisibility[role]))
	for _, n := range r.VisibleAgentNames(role) {
		visibleSet[n] = true
	}

	tools := make([]Tool, 0, len(r.agents))
	for name, a := range r.agents {
		if !visibleSet[name] {
			continue
		}
		if !r.enabled[name] {
			continue
		}
		tools = append(tools, ToolFromAgent(a))
	}
	// Stable order
	for i := 0; i < len(tools); i++ {
		for j := i + 1; j < len(tools); j++ {
			if tools[j].Name < tools[i].Name {
				tools[i], tools[j] = tools[j], tools[i]
			}
		}
	}
	return tools
}
