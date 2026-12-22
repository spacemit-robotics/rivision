/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types.go
 * @Brief     :    Chat layer type definitions - ChatRequest, ChatResponse, TimeRange.
 *                  Aligned with spec.md §5.2 ChatRequest and §7.1 Session data model.
 * @History   :
 *    2026-10-10 Initial: Week 2 type definitions
 *------------------------------------------------------------------------------
 */

package chat

import (
	"encoding/json"
	"errors"
	"time"
)

// ChatRequest 是用户发起的 Chat 请求 (spec.md §5.2).
//
// 设计要点:
//   - Query: 自然语言查询, LLM 决策的核心输入
//   - SessionID: 多轮对话上下文 ID (空则创建新会话)
//   - CameraIDs: 摄像头范围过滤 (Agent 可用)
//   - TimeRange: 时间范围过滤 (Agent 可用)
//   - AgentNames: 用户指定 Agent (可选, 绕过 LLM 决策)
//   - AutoAgent: 是否自动选 Agent (默认 true)
//   - Stream: 是否流式返回 (SSE)
//   - Attachments: 多模态附件 (P1-FIX, image/video)
//   - UserRole: 用户角色 (P0, 由 JWT 中间件注入, 用于 role-based agent filter)
//   - Username: 用户名 (用于审计与显示, P0)
//   - ConfirmTokens: 已确认的危险操作 token 集合 (P0 pre-execute waterfall)
type ChatRequest struct {
	Query     string   `json:"query"`                // 自然语言查询
	SessionID string   `json:"session_id,omitempty"` // 会话 ID (空=创建新会话)
	UserID    string   `json:"user_id"`              // 用户 ID (可选, 缺省 "anonymous")
	UserRole  string   `json:"user_role,omitempty"`  // P0: 用户角色 (admin/operator/viewer)
	Username  string   `json:"username,omitempty"`   // P0: 用户名 (审计)
	CameraIDs []string `json:"camera_ids,omitempty"` // 摄像头范围

	// ★★★ RequestID (2026-11-10, bug #stop-button-ineffective):
	//
	//	客户端生成的**请求标识** (UUID), 用于"用户点停止"时定向取消.
	//
	//	为什么需要:
	//	  前端 AbortController 依赖 TCP 断开; 在 nginx 缓冲 / 企业网络半开 /
	//	  SSE 心跳维持连接等场景下, 客户端断开不一定传到 Hub.
	//	  ⇒ 需要一条**服务端主动取消**通道, 而它需要一个 key.
	//
	//	语义:
	//	  - 空 ⇒ 不注册到取消注册表 ⇒ 行为与旧客户端**完全一致** (零回归).
	//	  - 非空 ⇒ 注册 (request_id → cancel func), 供 POST /api/v1/chat/cancel 使用.
	//
	//	★ 与 SessionID 的区别 (不要混淆):
	//	  SessionID = 一次**对话**的身份, 跨多轮不变, 用于历史与上下文.
	//	  RequestID = 一次**请求**的身份, 每次发送都不同, 用于取消.
	RequestID string `json:"request_id,omitempty"`
	// ★ 方案 B (2026-10-21): 位置范围 (业务位置名, 如 "前区").
	//   与 CameraIDs 并存, 在 router 层展开成 CameraIDs 后写入 session.
	//   语义: 用户选中的是"整个位置", 而非位置下的具体摄像头.
	//   向后兼容: 老客户端只发 camera_ids, 本字段为空, 行为完全不变.
	Locations   []string         `json:"locations,omitempty"`
	TimeRange   *TimeRange       `json:"time_range,omitempty"`  // 时间范围
	AgentNames  []string         `json:"agent_names,omitempty"` // 指定 Agent (可选)
	AutoAgent   bool             `json:"auto_agent,omitempty"`  // 自动选 Agent (默认 true)
	Stream      bool             `json:"stream,omitempty"`      // 流式返回
	Attachments []ChatAttachment `json:"attachments,omitempty"` // ★ 多模态附件 (P1)
	// ConfirmTokens 是 P0 pre-execute waterfall 的确认令牌.
	// key = "<agent_name>:<action>:<args_hash>", value = token string (任意非空即放行)
	ConfirmTokens map[string]string `json:"confirm_tokens,omitempty"`

	// ★★★ ConfirmedToolCalls (2026-10-23, P0-3, bug #confirmed-action-never-executed):
	//
	//	"用户已确认的待执行调用" —— 前端把 confirm 事件里收到的
	//	(agent_name, args, confirm_key) **原样回传**, 后端直接执行,
	//	**不再经过 LLM**.
	//
	//	为什么必须绕过 LLM (断链④):
	//	  旧流程让 LLM 从一句"请执行操作"重新推断出原始 args, 但 LLM
	//	  每次臆造的值都不同 (实测 alert_123 → alert_id_1234567890),
	//	  而 confirm key = TokenForArgs(agent, args) 的哈希, args 一变
	//	  key 必然不匹配 ⇒ 永远不放行 ⇒ 用户点确认后什么都没发生.
	//	  把**确定性操作**交给**概率性模型**重新推断, 本身就是架构错配.
	//
	//	安全: 每一条都会经 VerifyConfirmedToolCall 校验 (key 匹配 +
	//	      必须是真正的危险操作), 且仍要走角色可见性与 self-lock 检查.
	//	      详见 waterfall.go 的四道防线说明.
	ConfirmedToolCalls []ConfirmedToolCall `json:"confirmed_tool_calls,omitempty"`
	// ★★★ ForcedIntent (2026-10-23, bug #at-mention-intent-responsibility):
	//
	//	由 extractMentions + forcedIntentForAgents 推导, 表示"用户 @ 的 agent
	//	已经决定了检索意图". 非空时, search.Engine 会调用
	//	ParseWithForcedIntent() 跳过意图重新分类.
	//
	//	⚠️ json:"-" : 该字段**不可**由客户端设置.
	//	   否则外部可任意注入意图, 绕过检索语义 (例如强制 anomaly_check
	//	   让任意查询走 SQL-only, 或强制 summary_search 关闭文本过滤).
	//	   它必须只由服务端 extractMentions 推导, 故标记为不可序列化.
	//
	//	设计意图: 让"确定性信号"无法被"外部输入"伪造.
	ForcedIntent string `json:"-"`
	// ★★★ confirmedInRequest (2026-10-30, v2.0 / G-14 收尾):
	//
	//	"本次请求内已通过确认闸门的 (agent, args)" 集合.
	//
	//	为什么需要它:
	//	  直执行通道 (executeConfirmedCalls) 走完四道防线后, 会把
	//	  构造好的 ToolCall 交给 executeToolCall —— 而后者内部**还会**再跑一遍
	//	  waterfall 的危险操作检查. 若不放行, 会重复弹确认框 (死循环);
	//	  若用 TokenForArgs 这种**公开可算的哈希**当放行标记, 则
	//	  "用户必须确认"在协议层完全失效 (实测: 零人工确认即可执行
	//	  escalate / delete 等危险操作).
	//
	//	★ 为什么它是安全的:
	//	  1. json:"-" ⇒ **客户端无法伪造** (不可序列化, 只能服务端设置).
	//	  2. 只在**本次请求**内有效 ⇒ 生命周期 = 单次请求, 不可跨请求复用.
	//	  3. 只能由 executeConfirmedCalls (已完成全部四道防线) 设置.
	//
	//	⇒ 它不是安全边界 (安全边界是 ConfirmTicketStore 的票据校验),
	//	  只是"已通过确认闸门"这一事实的**请求内传递**.
	confirmedInRequest map[string]bool
}

// MarkConfirmed 记录"本次请求内 (agent, args) 已通过确认闸门".
//
// ★ 仅供 chat 包内部使用 (executeConfirmedCalls → executeToolCall).
func (r *ChatRequest) MarkConfirmed(agentName string, args map[string]any) {
	if r == nil || agentName == "" {
		return
	}
	if r.confirmedInRequest == nil {
		r.confirmedInRequest = make(map[string]bool)
	}
	r.confirmedInRequest[confirmedRequestKey(agentName, args)] = true
}

// IsConfirmedInRequest 判断"本次请求内 (agent, args) 是否已通过确认闸门".
func (r *ChatRequest) IsConfirmedInRequest(agentName string, args map[string]any) bool {
	if r == nil || r.confirmedInRequest == nil {
		return false
	}
	return r.confirmedInRequest[confirmedRequestKey(agentName, args)]
}

// confirmedRequestKey 生成 (agent, args) 的规范化请求内键.
//
// ★ 与 TokenForArgs 用同一套规范化 (canonicalizeArgs), 保证
//
//	"外层标记"与"内层查表"看到的是**同一个** args 形状
//	(JSON 数字/字符串差异会规范化成同一结果).
func confirmedRequestKey(agentName string, args map[string]any) string {
	return agentName + ":" + TokenForArgs(agentName, args)
}

// ChatAttachment 是用户上传的图片/视频引用.
// 后端会按 LLM provider 能力自动转换为 multimodal content (image_url) 或降级为文本 URL.
type ChatAttachment struct {
	URL     string `json:"url"`  // /api/v1/chat/uploads/xxx.png
	Type    string `json:"type"` // "image" | "video"
	Name    string `json:"name"` // 原始文件名
	MediaID string `json:"media_id"`
}

// TimeRange 定义时间范围 (spec.md §5.2).
type TimeRange struct {
	Start int64 `json:"start"` // Unix seconds
	End   int64 `json:"end"`   // Unix seconds
}

// ChatResponse 是 Chat 请求的响应 (spec.md §6.1).
//
// 设计要点:
//   - Events channel: 流式事件 (ChatRouter → SSE → 前端)
//   - SessionID: 会话 ID (前端可存储, 后续请求带上)
type ChatResponse struct {
	SessionID string            `json:"session_id"` // 会话 ID
	Events    <-chan *ChatEvent `json:"-"`          // 流式事件 channel
}

// SyncResponse 是非流式响应的结构 (stream=false).
type SyncResponse struct {
	SessionID   string      `json:"session_id"`  // 会话 ID
	Text        string      `json:"text"`        // 最终回答
	AgentCalls  []AgentCall `json:"agent_calls"` // Agent 调用记录
	DurationMs  int64       `json:"duration_ms"` // 总耗时 (ms)
	TotalTokens int         `json:"total_tokens,omitempty"`
}

// AgentCall 是 Agent 调用的记录.
type AgentCall struct {
	Name       string         `json:"name"`                  // Agent 名称
	Args       map[string]any `json:"args"`                  // 调用参数
	Result     any            `json:"result,omitempty"`      // 执行结果
	DurationMs int64          `json:"duration_ms,omitempty"` // 耗时
	Error      string         `json:"error,omitempty"`       // 错误信息
}

// === 错误定义 ===

var (
	// ErrQueryRequired Query 字段必填
	ErrQueryRequired = errors.New("query is required")
	// ErrUserIDRequired UserID 字段必填
	ErrUserIDRequired = errors.New("user_id is required")
)

// === 辅助方法 ===

// Validate 验证 ChatRequest 的必填字段.
//
// P0: UserID 由 JWT 中间件注入, 如果为空说明认证中间件没有走通, 应当报错.
//
//	早期版本允许 "anonymous" fallback, 但在 P0 鉴权补齐后必须强校验.
//
// ★ P0-3 (2026-10-23): query 对**直执行通道**不再是必填.
//
//	confirmed_tool_calls 请求里, 用户点击"确认"后前端**不需要**再组织
//	一句自然语言 query —— 参数已由 confirm 事件原样回传. 若此时仍强制
//	要求 query, 前端只能被迫发一句无意义的占位文本 (旧实现正是发的
//	"请执行操作"), 让请求语义变得扭曲.
//
//	注意: 这是**收窄**校验而非放宽 —— query 为空时仍必须至少有
//	confirmed_tool_calls, 否则请求没有任何可执行内容.
func (r *ChatRequest) Validate() error {
	if r.Query == "" && len(r.ConfirmedToolCalls) == 0 {
		return ErrQueryRequired
	}
	if r.UserID == "" {
		return ErrUserIDRequired
	}
	return nil
}

// HasTimeRange 检查是否设置了时间范围.
func (r *ChatRequest) HasTimeRange() bool {
	return r.TimeRange != nil && r.TimeRange.Start > 0 && r.TimeRange.End > 0
}

// TimeRangeDuration 返回时间范围的持续时长 (秒).
func (r *ChatRequest) TimeRangeDuration() int64 {
	if !r.HasTimeRange() {
		return 0
	}
	return r.TimeRange.End - r.TimeRange.Start
}

// NowTimeRange 返回以当前时间为准的时间范围 (过去 N 小时).
func NowTimeRange(hours int) *TimeRange {
	now := time.Now().Unix()
	return &TimeRange{
		Start: now - int64(hours*3600),
		End:   now,
	}
}

// MarshalJSON implements json.Marshaler for ChatRequest.
// 确保 TimeRange 被正确序列化为 JSON.
func (r ChatRequest) MarshalJSON() ([]byte, error) {
	type alias ChatRequest
	aux := struct {
		alias
		TimeRange *TimeRange `json:"time_range,omitempty"`
	}{
		alias:     alias(r),
		TimeRange: r.TimeRange,
	}
	return json.Marshal(aux)
}
