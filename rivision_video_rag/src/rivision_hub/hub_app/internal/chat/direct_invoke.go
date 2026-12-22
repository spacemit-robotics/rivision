/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    direct_invoke.go
 * @Brief     :    G-17: 直调通道 (/agents/:name/invoke) 的统一门控.
 *                  让"绕过 LLM 的直调路径"与"LLM 路径"共用**同一套**安全链,
 *                  消除"直调即跳过确认"的后门.
 * @History   :
    10| *    2026-10-30 Initial: v2.0 (G-17)
 *------------------------------------------------------------------------------
*/

package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// ★★★ G-17 (2026-10-30) 的问题陈述 ★★★
//
//	`POST /api/v1/agents/:name/invoke` 之前直接 `a.Run(ctx, args, agentSess)`,
//	**完全不经过**:
//	  1. 角色可见性检查 (IsAgentVisibleToRole)
//	  2. 危险操作检查   (CheckDangerous)
//	  3. 告警 ID 真实性  (ValidateAlertIDRealness)
//	  4. 自我锁死检查   (CheckSelfLock)
//	  5. 确认票据校验   (ConfirmTicketStore)
//
//	⇒ 直调通道 = "跳过整套 waterfall 的后门".
//
//	最坏后果 (实证): `fall_detection` + `{"action":"call_emergency"}` 会**真的**
//	拨打 120, 且没有任何人工确认环节; `manage_users` + `{"action":"delete"}`
//	可删用户; `manage_alert` + `{"action":"delete_all"}` 可批量删告警.
//
//	★ 为什么不能只"照抄 router 的检查":
//	  router 的检查散落在 executeToolCall 内部, 与事件发射、LLM 循环耦合,
//	  无法被直调路径复用. 本文件把**安全判定**抽成纯函数,
//	  由 router 与直调路径**共同调用** ⇒ 两条路径的判定逻辑**同源**,
//	  不会出现"修了一条漏了另一条".
//
//	★ 设计原则 (与 waterfall.go 一致):
//	  1. **fail-closed**: 拿不到角色 → 按最低权限 (viewer) 处理, 而不是放行.
//	  2. **同一判定源**: 危险规则、角色可见性、self-lock 规则都不复制一份.
//	  3. **确认票据由服务端签发**: 客户端无法自算 (G-14 已在 chat 包内实现).
//	  4. **票据一次性**: 校验与消费原子完成 (ConfirmTicketStore.Consume).

// DirectInvokeRequest 是"直调一个 Agent"的请求参数.
//
// ★ 为什么不复用 ChatRequest:
//
//	ChatRequest 是 chat 的**对话**请求 DTO (带 query / session / attachments),
//	直调路径没有"对话"语义 —— 它就是"用这组参数执行这个 Agent 一次".
//	复用会让直调路径继承一堆无关字段, 且极易让调用方误以为可以传
//	query 让 LLM 再解释一遍 —— 而那正是"绕过确定性"的根源.
type DirectInvokeRequest struct {
	// AgentName 是要执行的 Agent 名.
	AgentName string
	// Args 是传给 Agent 的参数 (原样, 不经 LLM).
	Args map[string]any
	// SessionID 是会话 ID (可空). 用于票据绑定.
	SessionID string
	// UserID 是发起者 (来自鉴权中间件, 不可由 body 伪造).
	UserID string
	// UserRole 是发起者角色 (来自鉴权中间件).
	UserRole string
	// ConfirmKey 是用户确认票据 (仅当该操作需要确认且用户已确认时携带).
	ConfirmKey string
}

// DirectInvokeDecision 是门控判定结果.
//
// ★ 三种结果:
//
//	DirectInvokeAllow   —— 放行, 可以执行 Agent
//	DirectInvokeNeedsConfirm —— 需要人工确认 (已签发票据, 由调用方下发给前端)
//	DirectInvokeDeny     —— 拒绝 (fail-closed)
type DirectInvokeDecision int

const (
	// DirectInvokeAllow 表示可以执行.
	DirectInvokeAllow DirectInvokeDecision = iota
	// DirectInvokeNeedsConfirm 表示命中危险规则且未携带有效票据.
	DirectInvokeNeedsConfirm
	// DirectInvokeDeny 表示越权 / 参数非法 / 资源不存在, 应当拒绝.
	DirectInvokeDeny
)

// DirectInvokeResult 是门控判定的完整结果.
type DirectInvokeResult struct {
	// Decision 是判定结果.
	Decision DirectInvokeDecision
	// Rule 是命中的危险规则 (NeedsConfirm 时非 nil).
	Rule *DangerousRule
	// Ticket 是服务端签发的确认票据 (NeedsConfirm 时非空).
	//
	// ★ 必须由**服务端**生成且不可预测 —— 客户端自算的 key 公开可预测,
	//   等于没有确认环节 (审计断点 F6).
	Ticket string
	// Err 是拒绝原因 (Deny 时非 nil).
	Err error
	// Code 是稳定的 error_code (Deny 时给前端做差异化 UI).
	Code string
	// Message 是用户可读文案 (Deny 时给前端展示).
	Message string
}

// 直调门控所需的依赖.
//
// ★ 为什么要显式声明依赖而不是直接依赖 Registry:
//
//	与 AlertResolver / LocationResolver 同构 —— "可选注入 + nil 时行为不变",
//	保证老构造链 (测试 / 其它入口) 不受影响.
type DirectInvokeGate struct {
	// Registry 是 Agent 注册表 (必需, 用于可见性检查与取 Agent).
	Registry *agent.Registry
	// Tickets 是确认票据存储 (必需).
	//
	// ★ nil 时**降级为拒绝所有危险操作** (fail-closed), 不是放行.
	//
	// ★ G-19: 类型为接口 —— 内存版与 SQLite 持久化版可互换.
	Tickets TicketStore
	// AlertResolver 用于告警 ID 真实性前置校验 (可选, nil 时跳过).
	AlertResolver AlertResolver
	// SessionEnsurer 保证签票前 session 已落库 (可选, nil 时跳过).
	//
	// ★ G-19 配套修复 (2026-10-30, bug #confirm-ticket-dangling-after-restart):
	//
	//	票据绑定 sessionID (防重放). 而**直调路径**从不持久化 session
	//	⇒ 票据落库了, 但它指向的 session 重启后消失
	//	⇒ 用户确认时必然 "确认凭证不属于当前会话" ⇒ 确认 100% 失败.
	//
	//	⇒ 签票**之前**先确保 session 落库. 落库失败 ⇒ 拒绝签票 (fail-closed).
	SessionEnsurer SessionEnsurer
}

// SessionEnsurer 保证 Session 已持久化 (G-19 配套).
//
// ★ 接口而非具体类型 —— 与 AlertResolver / LocationResolver 同构:
//
//	"可选注入 + nil 时行为不变", 保证老构造链 (测试 / 其它入口) 不受影响.
type SessionEnsurer interface {
	// Get 按 ID 取 Session (不存在时返回 false).
	Get(sessionID string) (*Session, bool)
	// EnsurePersisted 返回该 session 是否已可靠落库.
	EnsurePersisted(sess *Session) bool
}

// GateDirectInvoke 对一次直调请求执行**完整的**安全门控.
//
// ★ 这是 G-17 的唯一判定入口 —— router 的 LLM 路径与 API 的直调路径
//
//	都必须经过它, 保证两条路径的安全语义**完全一致**.
//
// 判定顺序 (与 executeConfirmedCalls 的四道防线一致, 且顺序即优先级):
//  1. 参数合法性 (agent 名非空 / args 可用)
//  2. 角色可见性 (agent 必须对当前角色可见) —— 越权 → Deny
//  3. 自我锁死 (manage_users 不得对自己执行锁死类操作) —— → Deny
//  4. 告警 ID 真实性 (manage_alert 的写操作引用的告警必须存在) —— → Deny
//  5. 危险操作 (命中规则则需要确认票据)
//     5a. 携带票据 → 校验 (参数绑定 / 会话绑定 / 未过期) + **一次性消费**
//     5b. 未携带 → 签发票据 → NeedsConfirm
//
// ★ 为什么"校验"与"消费"要分开 (见 ConfirmTicketStore.Consume 的注释):
//
//	校验与消费必须在**同一个锁内**完成, 否则两个并发请求可以同时通过校验
//	⇒ 危险操作执行两次.
func (g *DirectInvokeGate) GateDirectInvoke(
	req DirectInvokeRequest,
) DirectInvokeResult {
	// ---- 防线 0: 参数合法性 ----
	agentName := strings.TrimSpace(req.AgentName)
	if agentName == "" {
		return g.deny(CodeInvalidArgs, "缺少 Agent 名称。")
	}
	if g == nil || g.Registry == nil {
		// ★ fail-closed: 没有注册表 ⇒ 无法做可见性检查 ⇒ 拒绝.
		//   (放行 = 把"无法验证"当成"已授权")
		return g.deny(CodeAgentFailed, "服务未就绪, 请稍后重试。")
	}

	// args 归一化: nil 视为空 map (Agent 侧大多能接受空参数).
	args := req.Args
	if args == nil {
		args = map[string]any{}
	}

	// ---- 防线 1: 角色可见性 ----
	//
	// ★ fail-closed: 角色为空 ⇒ 按最低权限 (viewer) 处理.
	//   与 executeToolCall 的判定完全一致 (router.go 的 role 默认值).
	role := req.UserRole
	if role == "" {
		role = agent.RoleViewer
	}
	if !g.Registry.IsAgentVisibleToRole(agentName, role) {
		return g.deny(CodeAgentFailed,
			"你没有权限执行该操作。")
	}

	// ---- 防线 2: 自我锁死 ----
	//
	// ★ 与 executeToolCall / executeConfirmedCalls 完全同源
	//   (同一个 CheckSelfLock, 同一批 selfLockRules).
	if agentName == "manage_users" {
		if targetUserID, _ := args["user_id"].(string); targetUserID != "" {
			if block, reason := CheckSelfLock(req.UserID, targetUserID, role,
				agentName, args); block {
				return g.deny(CodeAgentFailed, reason)
			}
		}
	}

	// ---- 防线 3: 告警 ID 真实性 ----
	//
	// ★ fail-open (与 router 一致): resolver 未注入 / 查询出错 ⇒ 放行.
	//   "查不到" ≠ "不存在", 贸然拦截会误伤有效操作.
	if err := ValidateAlertIDRealness(g.AlertResolver, agentName, args); err != nil {
		code, msg := userFacingError(err)
		return g.deny(code, msg)
	}

	// ---- 防线 4: 危险操作 → 需要确认 ----
	rule := CheckDangerous(agentName, args)
	if rule == nil {
		// 非危险操作 ⇒ 无需确认, 直接放行.
		//
		// ★ 注意: 这里**不**消费票据 —— 非危险操作本来就没有票据.
		//
		// ★★ 但若调用方**带了**票据, 必须拒绝 (2026-10-30):
		//
		//	  与 LLM 路径的 VerifyConfirmedToolCall 防线 2 保持一致:
		//	    "少了这一条, 攻击者可以用一张**合法**票据去执行任意 agent".
		//
		//	  直调路径原本是"带票据 ⇒ 忽略 ⇒ 放行", 于是:
		//	    拿 manage_alert 的合法票据去跑 search_events ⇒ 静默通过,
		//	    票据既没被消费也没被校验 ⇒ "确认"可以被无声挪用.
		//	  ⇒ 非危险操作 + 带票据 ⇒ Deny (票据用错了地方).
		if strings.TrimSpace(req.ConfirmKey) != "" {
			return g.deny(CodeInvalidArgs,
				"该操作不需要确认凭证, 请移除 confirm_key 后重试。")
		}
		return DirectInvokeResult{Decision: DirectInvokeAllow}
	}

	// 危险操作: 必须有有效票据.
	if strings.TrimSpace(req.ConfirmKey) == "" {
		// ★ G-19 配套修复: 签票**之前**先确保 session 已落库.
		//
		//   票据绑定 sessionID. 若 session 重启后消失, 票据就成了"悬空票据":
		//   token 在库、session 没了 ⇒ 用户确认时必然 "确认凭证不属于当前会话".
		//   ⇒ 这里先落库, 落库失败 ⇒ 直接拒绝 (fail-closed).
		if !g.ensureSessionPersisted(req) {
			return g.deny(CodeAgentFailed,
				"无法保存会话状态, 操作已取消, 请重试。")
		}
		// 未携带票据 ⇒ 签发一张, 让前端弹确认框.
		ticket, err := g.issueTicket(req, agentName, args)
		if err != nil {
			// ★ 签发失败 ⇒ 必须**拒绝**, 不能退化成"无票据也放行".
			//   (退化成放行 = 安全防线失效)
			return g.deny(CodeAgentFailed, "无法生成确认凭证, 操作已取消, 请重试。")
		}
		return DirectInvokeResult{
			Decision: DirectInvokeNeedsConfirm,
			Rule:     rule,
			Ticket:   ticket,
		}
	}

	// 携带票据 ⇒ 校验 + **一次性消费**.
	//
	// ★ 校验与消费在同一把锁内完成 (ConfirmTicketStore.Consume), 保证
	//   两个并发请求不能同时通过.
	if err := g.consumeTicket(req, agentName, args); err != nil {
		code, msg := userFacingError(err)
		return g.deny(code, msg)
	}

	return DirectInvokeResult{Decision: DirectInvokeAllow}
}

// deny 构造一个拒绝结果.
func (g *DirectInvokeGate) deny(code, message string) DirectInvokeResult {
	return DirectInvokeResult{
		Decision: DirectInvokeDeny,
		Err:      errors.New(message),
		Code:     code,
		Message:  message,
	}
}

// ensureSessionPersisted 保证票据将要绑定的 session 已经可靠落库.
//
// ★ G-19 配套修复 (2026-10-30, bug #confirm-ticket-dangling-after-restart):
//
//	票据绑定 sessionID ⇒ session 必须与票据**同生共死**.
//	直调路径原本从不持久化 session ⇒ 重启后票据悬空 ⇒ 确认必然失败.
//
//	★ nil 语义 (与 AlertResolver 一致):
//	  - SessionEnsurer == nil ⇒ 没有持久层 (纯内存部署) ⇒ 放行.
//	  - SessionEnsurer != nil 但落库失败 ⇒ 返回 false (fail-closed).
func (g *DirectInvokeGate) ensureSessionPersisted(req DirectInvokeRequest) bool {
	if g.SessionEnsurer == nil {
		return true
	}
	// ★ SessionID 为空 ⇒ 票据**不绑定任何 session** ⇒ 不存在"悬空"问题.
	//
	//   票据的 session 绑定是**可选**的加固层 (防跨会话重放);
	//   没有 session 可绑定时, 票据仍绑定 user + agent + args,
	//   一次性语义与参数绑定都照常生效.
	//   ⇒ 不能因为"没有 session"就拒绝签票 (那会误伤不传 session 的调用方).
	if strings.TrimSpace(req.SessionID) == "" {
		return true
	}
	sess, ok := g.SessionEnsurer.Get(req.SessionID)
	if !ok {
		// ★ session 根本不存在 ⇒ 票据绑了一个空壳 ⇒ 悬空 ⇒ 拒绝.
		return false
	}
	return g.SessionEnsurer.EnsurePersisted(sess)
}

// issueTicket 签发确认票据 (绑定 agent + args + session + user).
func (g *DirectInvokeGate) issueTicket(
	req DirectInvokeRequest,
	agentName string,
	args map[string]any,
) (string, error) {
	if g.Tickets == nil {
		// ★ fail-closed: 没有票据存储 ⇒ 无法签发 ⇒ 危险操作必须被拒绝.
		return "", errors.New("confirm ticket store unavailable")
	}
	return g.Tickets.Issue(agentName, args, req.SessionID, req.UserID)
}

// consumeTicket 校验并**原子消费**票据.
//
// ★ 走 ConfirmTicketStore.Consume 而不是 Validate:
//
//	Consume 在同一把锁内完成"校验 + 置位已消费", 保证一次性语义.
//	校验失败**不**消费 ⇒ 用户修正后可重试.
func (g *DirectInvokeGate) consumeTicket(
	req DirectInvokeRequest,
	agentName string,
	args map[string]any,
) error {
	if g.Tickets == nil {
		return ErrTicketNotFound
	}
	return g.Tickets.Consume(req.ConfirmKey, agentName, args,
		req.SessionID, req.UserID)
}

// BuildDirectInvokeConfirmEvent 构造"等待确认"的 SSE 事件.
//
// ★ 复用 BuildConfirmEvent ⇒ 前端**同一套** ConfirmDialog 逻辑即可消费,
//
//	无需为直调路径新增前端分支.
//
// ★ payload 形状与 LLM 路径完全一致 (业务字段平铺到顶层):
//
//	前端 chat.ts 的 case 'confirm_required' 读 src.confirm_key / src.agent_name /
//	src.args —— 直调路径发同样形状 ⇒ 前端零改动即可弹框.
func BuildDirectInvokeConfirmEvent(
	agentName string,
	args map[string]any,
	rule *DangerousRule,
	ticket string,
) *ChatEvent {
	return BuildConfirmEvent("direct-invoke", agentName, args, rule, ticket)
}

// DirectInvokeToolCall 把直调请求转换成一次**确定性**的 ToolCall.
//
// ★ 存在的意义: 让直调路径复用 ChatRouter.executeToolCall 的**执行**逻辑
//
//	(agent session 构造 / 事件转发 / 审计记录 / metadata 同步),
//	而不是自己再写一份 `a.Run(...)`.
//
// ★ 这样"执行"只有一个实现, "门控"也只有一份判定 —— 二者都不可能漏.
func DirectInvokeToolCall(agentName string, args map[string]any) (llm.ToolCall, error) {
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return llm.ToolCall{}, fmt.Errorf("marshal args: %w", err)
	}
	return llm.ToolCall{
		ID:   "direct-invoke-" + agentName,
		Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{
			Name:      agentName,
			Arguments: string(argsJSON),
		},
	}, nil
}

// compile-time: 确保 context 被引用 (执行路径需要).
var _ = context.Background
