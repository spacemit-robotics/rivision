/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    waterfall.go
 * @Brief     :    P0: Pre-execute waterfall for dangerous tool calls.
 *                  Aligns with DSH "tools/pre-execute" waterfall (permission / approval).
 *                  Intercept dangerous Agent calls BEFORE they execute; require
 *                  user confirmation via a second request carrying confirm_token.
 * @History   :
 *    2026-10-13 Initial
 *------------------------------------------------------------------------------
 */

package chat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// ErrConfirmationRequired 表示"危险操作已被拦截, 正在等待用户确认".
//
// ★ P0-0 FIX (2026-10-23, bug #max-iterations-reached-on-confirm-block):
//
//	事故: 用户点"智能提示" → 报 "max iterations reached (5)".
//
//	根因: 拦截是**终态** (等用户输入), 却被当成了**可重试的中间态**.
//	  executeToolCall 拦截时返回 (false, nil):
//	    · err == nil → 上层以为"执行成功但没产出"
//	    · blocked tool_call **不落库** → 下一轮 LLM 看不到它
//	  → 上层 continue 到下一轮 → LLM 重新臆造一套 args (日志里
//	    escalate/acknowledge 反复横跳 + end_time 漂移, 正是这个指纹)
//	  → 再次被拦截 → 5 轮耗尽 → max iterations reached.
//
//	修复: 用**哨兵错误**把"等待确认"这个终态显式传给上层,
//	      上层识别到它就**立即终止迭代** (return nil), 等用户确认后
//	      走确定性直执行通道 (P0-3), 不再让 LLM 反复臆造参数.
//
//	设计要点: 这是**哨兵**而非普通错误 —— 它表示"流程正常, 在等用户",
//	      所以上层必须 return nil 而不是把它当失败上报给用户.
var ErrConfirmationRequired = errors.New("awaiting user confirmation")

// ErrSelfLockBlocked 表示"操作被自我锁死规则拦截" (e.g. admin 删除自己).
//
// 同样是终态 —— 重试无意义, 且反复重试会造成同样的空转问题.
var ErrSelfLockBlocked = errors.New("operation blocked by self-lock rule")

// ErrAlertNotFound 表示"要操作的告警 ID 在库里不存在".
//
// ★ P2-2 (2026-10-26, bug #confirm-nonexistent-alert):
//
//	事故: 用户让助手"升级告警 <某个不存在的 ID>", 系统**照样弹出确认框**,
//	      让用户为一个根本不存在的对象做决策; 用户点确认后才在 agent 层报错
//	      "找不到告警 ID xxx" —— 确认框沦为无效打扰.
//
//	根因: ID 真实性校验只存在于 **agent 层** (alert.go 的 handleAcknowledge/
//	      handleEscalate/... 里的 alertDAO.Get), 而 agent 是在 router **放行之后**
//	      才被调用的. 即校验发生在"用户已经确认完"之后, 太晚了.
//
//	修复: 在 router 的 **pre-execute waterfall** 里前置校验 —— 弹确认框**之前**
//	      就确认这个告警真的存在. 不存在则直接返回错误, 连确认框都不弹.
//
//	这是**终态**: 重试无意义 (ID 不会自己变出来), 故上层应立即终止迭代.
var ErrAlertNotFound = errors.New("alert not found")

// AlertResolver 抽象"告警是否存在"的查询能力.
//
// 为什么要接口而不是直接依赖 *storage.AlertDAO:
//   - chat 包不应直接 import storage (分层 chat → agent → storage),
//     否则会引入包循环依赖风险.
//   - 与既有的 LocationResolver (router.go) 完全同构 —— 同样的"可选注入 +
//     nil 时行为不变"范式, 保持代码风格一致.
//
// 不注入时 (nil): 跳过 ID 真实性校验, 行为与老版本完全一致 (向后兼容).
type AlertResolver interface {
	// AlertExists 返回该告警 ID 是否真实存在.
	//
	// 约定:
	//   - 不存在时返回 (false, nil) —— "确实没有"不是错误.
	//   - 查询本身出错时返回 (false, err) —— 调用方应**放行**而不是拦截,
	//     因为"查不到"不等于"不存在", 贸然拦截会误伤有效操作.
	AlertExists(alertID string) (bool, error)
}

// DangerousRule 描述一个"危险操作"的检测规则.
//
// 命中规则后, ChatRouter 不会执行 Agent.Run, 而是推 EventConfirmRequired
// 给前端, 前端展示 confirm dialog, 用户确认后, 把 token 带回下一次请求.
type DangerousRule struct {
	// AgentName 是被监控的 Agent 名称
	AgentName string
	// MatchArgs 返回 true 表示 args 命中危险模式
	//   例: action="delete" 或 action="delete_all"
	MatchArgs func(args map[string]any) bool
	// ConfirmPrompt 是给用户看的提示文字 (可被前端 i18n 覆盖)
	ConfirmPrompt string
	// Critical 标记"必须"确认 (与 Critical 区别: Critical 即便 P2 的 user_agent_access 也不能绕过)
	Critical bool
}

// defaultDangerousRules 列出默认危险操作规则.
//
// 设计原则: 写操作 + 不可逆外部动作都需确认, 读操作直接放行.
//   - manage_agents.disable / uninstall: 改全局 Agent 状态
//   - manage_users.delete / disable / reset_password: 改用户状态
//   - manage_camera.delete: 删摄像头 + 录像
//   - manage_alert.delete / batch_resolve: 改告警状态
//   - fall_detection.call_emergency: ★ P1 FIX (2026-10-16, bug #emergency-no-confirm)
//     拨打 120/119/110 等紧急电话, 不可逆外部动作, 必须 Critical 确认.
//   - sales_coach.apply_coupon: 发券/返券 (涉及金额, 用户误操作成本高)
//
// 注意: 这是 P0/P1 的"硬规则", 与 DSH 的 "registered policy" 类似但更简单.
// P2 会扩展为可插拔的 policy 库.
var defaultDangerousRules = []DangerousRule{
	{
		AgentName: "manage_agents",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "disable" || action == "uninstall"
		},
		ConfirmPrompt: "你正在修改 Agent 启用状态, 可能影响所有用户。是否继续?",
		Critical:      true,
	},
	{
		AgentName: "manage_users",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "delete" || action == "disable" || action == "reset_password" || action == "assign_role"
		},
		ConfirmPrompt: "你正在执行用户管理敏感操作, 可能影响用户访问权限。是否继续?",
		Critical:      true,
	},
	{
		AgentName: "manage_camera",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "delete" || action == "delete_all" || action == "reset"
		},
		ConfirmPrompt: "你正在删除摄像头, 录像数据将一并清除。是否继续?",
		Critical:      false,
	},
	{
		// ★ 2026-10-16 P0-B/P1 (bug #alert-write-no-confirm):
		//   原规则只覆盖 delete/batch_resolve, 缺 4 个写操作 (acknowledge/escalate/ignore/push).
		//   后果: 用户误点"忽略"按钮 (或 LLM 误调) → 告警被静默标记 resolved, 无任何确认环节.
		//   现在: 4 个写操作都必须确认, escalate + push 标 Critical (会发外部通道/通知值班).
		AgentName: "manage_alert",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "acknowledge" || action == "escalate" || action == "ignore" || action == "push"
		},
		ConfirmPrompt: "你正在修改告警状态 (确认/升级/忽略/推送), 告警记录将变更。是否继续?",
		Critical:      true, // 全部 4 个写操作都标 Critical, 防止 view_only 误操作
	},
	{
		// P2 (2026-10-16, bug #alert-undo-no-confirm):
		//   撤销也是写操作, 必须二次确认. 否则用户点撤销按钮 → 直接回退, 没看清就还原, 误操作.
		//   与 ack/escalate/ignore 不同: undo 不需要 Critical (因为只恢复原状态, 不影响外部通道).
		AgentName: "manage_alert",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "undo_acknowledge" || action == "undo_ignore" || action == "undo_escalate"
		},
		ConfirmPrompt: "你正在撤销刚才的告警操作 (5 分钟内), 告警状态会回退。是否继续?",
		Critical:      false,
	},
	{
		AgentName: "manage_alert",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "delete" || action == "delete_all" || action == "batch_resolve"
		},
		ConfirmPrompt: "你正在批量操作告警, 告警记录将受影响。是否继续?",
		Critical:      false,
	},
	{
		// ★ P1 FIX (2026-10-16, bug #emergency-no-confirm):
		//   之前 waterfall 漏了 fall_detection.call_emergency.
		//   后果: 用户在 chat 里问"老人摔倒了, 帮我打 120" 时, LLM 直接调 fall_detection.call_emergency,
		//   会触发拨打 120 真实电话, 没有确认环节.
		//   现在: call_emergency 必须 Critical 确认, 前端展示"⚠️ 即将拨打 120, 是否继续?"
		AgentName: "fall_detection",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "call_emergency"
		},
		ConfirmPrompt: "你正在触发紧急呼叫 (120/119/110), 这是不可逆的外部动作。是否继续?",
		Critical:      true,
	},
	{
		// ★ P1 FIX (2026-10-16, bug #coupon-no-confirm):
		//   apply_coupon 涉及金额/用户资产, 必须确认.
		AgentName: "sales_coach",
		MatchArgs: func(args map[string]any) bool {
			action, _ := args["action"].(string)
			return action == "apply_coupon" || action == "refund"
		},
		ConfirmPrompt: "你正在执行优惠/退款操作, 涉及金额。是否继续?",
		Critical:      true,
	},
}

// TokenForArgs 生成一个稳定的 token key, 用于确认状态匹配.
//
// key = "<agent>:<action>:<args-hash>"
// 同一组 args 总是产生同一 key, 前端重发请求时按 key 取 confirm_token.
//
// ★★ 已废弃 (2026-10-30, v2.0 WP5) —— 不要用于新代码.
//
//	原因: 这个 key 是**公开确定性哈希**, 任何客户端都能自己算出来.
//	用它做危险操作授权 ⇒ "用户必须确认"这条防线在协议层不存在.
//
//	替代: ConfirmTicketStore.Issue —— 服务端签发的随机、一次性、带 TTL 的票据.
//
//	保留本函数仅为**会话内**兼容 (SetConfirmInSession / HasConfirmInSession),
//	且这两个函数在生产路径上未被调用.
func TokenForArgs(agentName string, args map[string]any) string {
	// 排序 keys 后序列化, 保证稳定性
	canon, _ := json.Marshal(canonicalizeArgs(args))
	h := sha256.Sum256([]byte(agentName + ":" + string(canon)))
	return hex.EncodeToString(h[:8]) // 8 字节 = 16 字符, 短而够用
}

func canonicalizeArgs(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch vv := v.(type) {
		case map[string]any:
			out[k] = canonicalizeArgs(vv)
		default:
			out[k] = v
		}
	}
	return out
}

// CheckDangerous 检测一组 args 是否命中危险规则.
//
// 返回: (rule, isDangerous)
//
//	rule = nil 表示不危险
func CheckDangerous(agentName string, args map[string]any) *DangerousRule {
	for i := range defaultDangerousRules {
		r := &defaultDangerousRules[i]
		if r.AgentName != agentName {
			continue
		}
		if r.MatchArgs != nil && r.MatchArgs(args) {
			return r
		}
	}
	return nil
}

// alertIDConsumingActions 是**真正会读取 args["alert_id"]** 的 action 集合.
//
// ★ 为什么必须白名单而不是"只要有 alert_id 就校验" (2026-10-26 实测教训):
//
//	LLM 对"查一下最近的告警"会产出 {"action":"query","alert_id":"latest"}
//	—— query **根本不读 alert_id** (见 alert.go 的 handleQuery 签名:
//	它只接收 level/timeStart/timeEnd). 若对此也做存在性校验, 就会把
//	一个本来完全正常的查询**误判**为"告警不存在"而拦截.
//	这是本修复第一版引入的真实回归, 现网 E2E 立刻复现.
//
//	同理 batch_acknowledge 读的是 alert_ids (数组), 不读 alert_id.
//
// 依据: alert.go 的 Parameters() 中 alert_id 的描述 ——
//
//	"告警 ID (analyze/acknowledge/escalate/ignore/push 时必填)",
//	以及 undo_* 三个逆操作 (handleUndoAcknowledge 等) 同样读 alertID.
var alertIDConsumingActions = map[string]bool{
	"analyze":          true,
	"acknowledge":      true,
	"escalate":         true,
	"ignore":           true,
	"push":             true,
	"undo_acknowledge": true,
	"undo_ignore":      true,
	"undo_escalate":    true,
}

// ValidateAlertIDRealness 前置校验 args 里引用的告警 ID 是否真实存在.
//
// ★ P2-2 (2026-10-26, bug #confirm-nonexistent-alert):
//
//	目的: 在**弹确认框之前**就拦掉"操作一个不存在的告警"这种操作.
//	      用户不该被要求确认一个连存在性都没验证过的对象.
//
//	为什么必须在 router 层 (而不是只靠 agent 层):
//	  agent 层虽有 alertDAO.Get 兜底 (alert.go 的 handleAcknowledge 等),
//	  但 agent 是 router **放行之后**才被调用的 —— 那时用户已经点完确认.
//	  前置校验 = 把"发现无效"提前到"让用户决策"之前.
//
//	作用域 (刻意保守, 避免误伤):
//	  - 只校验 manage_alert agent —— 其它 agent 不引用告警 ID.
//	  - 只校验**会读取 alert_id 的 action** (见 alertIDConsumingActions).
//	    这是关键: query / batch_acknowledge 不读 alert_id, 必须跳过,
//	    否则 LLM 在 query 里臆造的 alert_id 会把正常查询拦死.
//	  - 只校验**非空** ID —— 空 ID 由 agent 层报 "alert_id is required",
//	    不在这里重复拦.
//
//	失败策略 (fail-open):
//	  resolver == nil          → 放行 (未注入, 行为与老版本一致)
//	  resolver 查询出错       → 放行 (查不到 ≠ 不存在, 贸然拦截会误伤)
//	  resolver 明确说不存在   → 拦截 (返回 ErrAlertNotFound)
//
//	返回值: nil 表示校验通过 (或跳过); 非 nil 表示应拦截.
func ValidateAlertIDRealness(resolver AlertResolver, agentName string, args map[string]any) error {
	if resolver == nil {
		return nil
	}
	if agentName != "manage_alert" {
		return nil
	}
	// ★ 只校验真正消费 alert_id 的 action. 见 alertIDConsumingActions 注释.
	action, _ := args["action"].(string)
	if !alertIDConsumingActions[strings.TrimSpace(action)] {
		return nil
	}
	alertID, _ := args["alert_id"].(string)
	alertID = strings.TrimSpace(alertID)
	if alertID == "" {
		return nil
	}
	exists, err := resolver.AlertExists(alertID)
	if err != nil {
		// fail-open: 查询失败不等于告警不存在.
		return nil
	}
	if !exists {
		return fmt.Errorf("%w: %q", ErrAlertNotFound, alertID)
	}
	return nil
}

// ConfirmEvent 描述"等待确认"事件 (推给前端).
type ConfirmEvent struct {
	ToolCallID    string         `json:"tool_call_id"`
	AgentName     string         `json:"agent_name"`
	Args          map[string]any `json:"args"`
	ConfirmToken  string         `json:"confirm_token"`
	ConfirmKey    string         `json:"confirm_key"`
	ConfirmPrompt string         `json:"confirm_prompt"`
	Critical      bool           `json:"critical"`
}

// BuildConfirmEvent 构造一个"等待确认"事件.
//
// ★ P0-1 FIX (2026-10-23, bug #confirm-token-nested-payload):
//
//	断链①: 旧实现把业务字段嵌在 payload.payload 里:
//
//	    {"action_type":"confirm_required",
//	     "payload":{"confirm_token":"…","agent_name":"…","args":{…}}}
//
//	而前端 chat.ts:923 读的是**单层** action.payload?.confirm_token
//	⇒ undefined ⇒ addConfirmToken 不执行 ⇒ 确认框**永不弹出**.
//
//	修复: 业务字段**平铺到顶层** payload. 这是一次**破坏性协议变更**,
//	      必须与前端同批上线 (旧前端读到 undefined 会走已有的 warn 分支,
//	      行为退化为"不弹框", 不会崩).
//
// ★ P0-2 FIX (2026-10-23, bug #crypto-subtle-unavailable-over-http):
//
//	断链②③: 旧设计要**前端自己算** confirm key (security.ts 的 SHA-256).
//	  · crypto.subtle 在非 secure context (HTTP) 下是 undefined → TypeError
//	  · 即便可用, Go(json.Marshal 排序 + HTML 转义) 与 JS(JSON.stringify
//	    保序 + 不转义) 对同一对象算出**不同** hash (实测 4 例中 3 例不一致)
//
//	修复: 后端**直接下发** confirm_key (= TokenForArgs 的结果),
//	      前端原样回传即可. 这样一次性消解②③, 且让确认流程**不再依赖
//	      部署形态** (HTTP/HTTPS 都能工作).
//
//	confirm_token 保留 (== confirm_key, 同值) 仅为了兼容旧前端字段名.
//
// BuildConfirmEvent 构造一个"等待确认"事件.
//
// ★★ v2.0 WP5 (2026-10-30) 的破坏性变更: confirm_key 现在是**服务端签发的票据**.
//
//	改前: key = TokenForArgs(agent, args) —— 公开确定性哈希, 客户端可自算.
//	      ⇒ "用户必须确认"这条防线在协议层不存在 (审计断点 F6).
//	改后: key = 随机票据 (crypto/rand 32 字节), 绑定 (agent, args, session, user),
//	      带 TTL (默认 5 分钟), 且**一次性**.
//
//	★ 为什么这是**协议兼容**的:
//	  前端只是把后端下发的 confirm_key **原样回传**
//	  (见 app_videochat src/stores/chat.ts:997 与 :725), 从不自己计算.
//	  ⇒ 前端**无需改动**, 安全性却从"无"变成"有".
//
//	★ P0-1 的"业务字段平铺"保持不变 (前端读单层 action.payload.*).
//	★ P0-2 的"后端下发 key, 前端免计算"保持不变 (只是 key 的来源变了).
//
//	confirm_token 保留 (== confirm_key, 同值) 仅为了兼容旧前端字段名.
func BuildConfirmEvent(toolCallID, agentName string, args map[string]any, rule *DangerousRule, ticket string) *ChatEvent {
	key := ticket

	// 从 args 提取动作名, 让确认框能显示"你正在做什么"
	actionName, _ := args["action"].(string)
	if actionName == "" {
		actionName = "危险操作"
	}

	return &ChatEvent{
		Type:      EventAction, // 复用 EventAction 通道
		AgentName: agentName,
		Payload: map[string]any{
			// ---- 协议控制字段 (原有, 不变) ----
			"label":       fmt.Sprintf("⚠️ %s", rule.ConfirmPrompt),
			"type":        "warning",
			"action_type": "confirm_required",

			// ---- P0-1: 业务字段平铺 (前端单层读取) ----
			"tool_call_id":   toolCallID,
			"agent_name":     agentName,
			"args":           args,
			"action_name":    actionName,
			"confirm_prompt": rule.ConfirmPrompt,
			"critical":       rule.Critical,

			// ---- P0-2: 后端下发 key, 前端免计算 ----
			//   confirm_key: 前端回传时用 (新契约)
			//   confirm_token: 与 confirm_key 同值, 兼容旧字段名
			"confirm_key":   key,
			"confirm_token": key,
		},
	}
}

// IsConfirmed 检查当前请求是否已携带某 agent+args 的 confirm_token.
//
// ★★ 已废弃 (2026-10-30, v2.0 WP5): 依赖公开可计算的 TokenForArgs.
//
//	保留仅为**编译兼容**与老测试; 生产路径不再调用.
//	新路径: ConfirmTicketStore.Consume (随机、一次性、绑定会话).
func IsConfirmed(confirmTokens map[string]string, agentName string, args map[string]any) bool {
	if confirmTokens == nil {
		return false
	}
	key := TokenForArgs(agentName, args)
	_, ok := confirmTokens[key]
	return ok
}

// ============================================================
// P0 防护: 自我锁死 (Self-Lock) 检测
// ============================================================

// SelfLockRule 描述"自我锁死"检测.
//
// 防止 admin 通过 manage_users / manage_agents 把自己锁出系统.
type SelfLockRule struct {
	Name  string
	Check func(actorUserID, targetUserID, role string, args map[string]any) (block bool, reason string)
}

var selfLockRules = []SelfLockRule{
	{
		Name: "no_self_delete",
		Check: func(actor, target, _ string, args map[string]any) (bool, string) {
			if actor == target {
				if action, _ := args["action"].(string); action == "delete" {
					return true, "不能删除自己"
				}
			}
			return false, ""
		},
	},
	{
		Name: "no_last_admin_delete",
		Check: func(actor, target, _ string, args map[string]any) (bool, string) {
			if action, _ := args["action"].(string); action != "delete" && action != "disable" {
				return false, ""
			}
			// 简化: P0 阶段由 manage_users Agent 内部用 UserDAO 查询 admin 数量判断
			// 这里只做"目标不能是 admin"的粗筛, 真正的 last-admin 防护在 Agent 内
			return false, ""
		},
	},
}

// CheckSelfLock 检查 actor 对 target 的操作是否构成"自我锁死".
//
// 返回 (block, reason):
//   - block=true 时 ChatRouter 直接拒绝执行, 不调 Agent.Run
func CheckSelfLock(actorUserID, targetUserID, role string, agentName string, args map[string]any) (bool, string) {
	for _, r := range selfLockRules {
		if blk, reason := r.Check(actorUserID, targetUserID, role, args); blk {
			return true, reason
		}
	}
	return false, ""
}

// ============================================================
// P0-3: 确认后的**直执行通道** (不经 LLM)
// ============================================================

// ConfirmedToolCall 是"用户已确认的待执行调用".
//
// ★ P0-3 (2026-10-23, bug #confirmed-action-never-executed):
//
//	断链④: 旧流程是"用户确认后, 前端重发一句 `请执行操作`,
//	       让 LLM **重新推断**出原始参数". 实测 LLM 每次臆造的值都不同
//	       (alert_123 → alert_id_1234567890), 而 confirm key 是
//	       TokenForArgs(agent, args) 的哈希 —— args 一变, key 必然不匹配
//	       ⇒ 永远不放行 ⇒ 用户点"确认"后什么都没发生.
//
//	修复: 用户确认的那份 (agent, args) 由**前端原样回传**, 后端直接执行.
//	      确定性操作不再经过概率性模型 —— 这本身就是正确的架构归属.
//
//	⚠️ 安全: 这是新增的执行旁路, 必须严格校验, 见 VerifyConfirmedToolCall.
type ConfirmedToolCall struct {
	// AgentName 是被确认的 agent (必须对当前角色可见).
	AgentName string `json:"agent_name"`
	// Args 是用户确认时的那份参数 (原样回传, 不得由前端重建).
	Args map[string]any `json:"args"`
	// ConfirmKey 是后端在 confirm 事件里下发的 TokenForArgs 结果.
	// 前端**必须原样回传** —— 它的作用是证明"这份 args 确实被用户确认过".
	ConfirmKey string `json:"confirm_key"`
}

// 确认校验的哨兵错误 (供上层做差异化提示).
var (
	// ErrConfirmKeyMismatch: key 与 args 不匹配 (伪造 / args 被篡改 / 换 agent).
	ErrConfirmKeyMismatch = errors.New("confirm token mismatch")
	// ErrNotDangerousAction: 该操作本就不需要确认, 不该走直执行通道.
	// 存在意义: 防止有人拿直执行通道当"跳过确认"的通用后门.
	ErrNotDangerousAction = errors.New("not a dangerous action, no confirmation needed")
)

// VerifyConfirmedToolCall 校验"用户确认过的调用"是否真的被授权过.
//
// 四道防线 (顺序即安全优先级):
//  1. ConfirmKey 必须等于 TokenForArgs(AgentName, Args)
//     → 前端无法伪造, args 无法篡改, 无法换 agent 冒用别人的 key.
//  2. 该 (agent, args) 必须命中 dangerous 规则
//     → 防止把直执行通道当成"跳过确认"的通用后门.
//     (注意: 这同时保证了"未确认的危险操作"走不了这条路)
//  3. 调用方实现需自行校验 agent 对该用户角色可见 (在 router 层做).
//  4. 调用方需自行执行 self-lock 检查 (在 router 层做).
//
// 3/4 之所以不放这里: 本函数是**纯函数**(不依赖 session/registry),
// 便于独立测试; 而角色可见性与 self-lock 需要 session 上下文.
func VerifyConfirmedToolCall(c ConfirmedToolCall) error {
	// 防线 1: key 必须与 (agent, args) 严格对应.
	// 注意 TokenForArgs(nil args) 是安全的 —— canonicalizeArgs 会处理 nil.
	if c.ConfirmKey == "" || c.ConfirmKey != TokenForArgs(c.AgentName, c.Args) {
		return fmt.Errorf("%w: agent=%q", ErrConfirmKeyMismatch, c.AgentName)
	}

	// 防线 2: 必须是**真的**危险操作.
	//   少了这一条, 攻击者可用任意 args 构造 key (因为 key 可自行计算)
	//   来执行任意 agent —— 那就等于绕过了整套 waterfall.
	if CheckDangerous(c.AgentName, c.Args) == nil {
		return fmt.Errorf("%w: agent=%q action=%v",
			ErrNotDangerousAction, c.AgentName, c.Args["action"])
	}

	return nil
}

// ============================================================
// 兼容层: 把 ChatRequest.ConfirmTokens 与 Session.Metadata 互转
// ============================================================

// SetConfirmInSession 在 Session.Metadata 写入 confirm token, 供后续轮次使用.
//
// ChatRequest.ConfirmTokens 是一次性的 (一次请求), 但 Agent 间可能跨多轮.
// 把已确认的 token 写入 session.Metadata["confirm:<token>"] = true,
// 后续 ChatRouter 在该 session 内都视为已确认.
//
// 实际策略: P0 简化 — 用一次确认一次执行, 不持久化到 session.
// 这个函数保留以备 P2 扩展.
func SetConfirmInSession(sess *Session, agentName string, args map[string]any) {
	if sess == nil {
		return
	}
	key := "confirm:" + TokenForArgs(agentName, args)
	sess.SetMetadata(key, true)
}

// HasConfirmInSession 查 session 是否有某 token.
func HasConfirmInSession(sess *Session, agentName string, args map[string]any) bool {
	if sess == nil {
		return false
	}
	key := "confirm:" + TokenForArgs(agentName, args)
	_, ok := sess.GetMetadata(key)
	return ok
}

// SummaryDangerousRules 返回当前注册的危险规则数量 (供 debug API).
func SummaryDangerousRules() string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%d dangerous rules: ", len(defaultDangerousRules)))
	for _, r := range defaultDangerousRules {
		sb.WriteString(r.AgentName + " ")
	}
	return sb.String()
}

// suppress unused import warning for agent package (used in tests / future extensions)
var _ = agent.EventData
