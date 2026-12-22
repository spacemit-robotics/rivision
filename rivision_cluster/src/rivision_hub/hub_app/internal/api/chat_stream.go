/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    chat_stream.go
 * @Brief     :    Chat SSE streaming HTTP handler. Replaces the existing
 *                  simplified api/agent.go with full ChatRouter-based implementation.
 *                  Provides backward compatibility with existing chatStream.ts
 *                  protocol.
 * @History   :
 *    2026-10-10 Initial: Week 2 chat stream handler
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/chat"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// ChatStreamHandler handles Chat SSE streaming requests.
//
// Replaces the simplified AgentHandler for /api/v1/agent/stream endpoint.
// Integrates with ChatEngine for full ChatRouter capabilities.
type ChatStreamHandler struct {
	cfg      *conf.Config
	engine   *chat.ChatEngine
	registry *agent.Registry // ★ FIX 2026-10-16: 注入真实 registry, 修复 /agents/:name/invoke 永远 not_found 的 BUG
	logger   *slog.Logger
}

// SSEEvent is the SSE event format for rivision_app_web compatibility.
type SSEEvent struct {
	EventType   string         `json:"event_type,omitempty"`
	SessionID   string         `json:"session_id,omitempty"`
	Intent      map[string]any `json:"intent,omitempty"`
	Delta       string         `json:"delta,omitempty"`
	Text        string         `json:"text,omitempty"`
	Tool        map[string]any `json:"tool,omitempty"`
	Component   map[string]any `json:"component,omitempty"`
	Summary     string         `json:"summary,omitempty"`
	TotalTimeMs int64          `json:"total_time_ms,omitempty"`
	Message     string         `json:"message,omitempty"`
	Code        string         `json:"code,omitempty"`
	// ★ P0 FIX (2026-10-22): action 事件的载荷容器.
	//   agent.NewActionEvent 的 payload 形状是
	//     { label, type, action_type, payload }
	//   前端 chatStream.ts 的 case 'action' 读的正是
	//     event.payload.label / event.payload.action_type / event.payload.payload
	//   之前无此字段 → agent 发的 action 按钮 (alert.go:606-613) 无处可放,
	//   且 agentEventToSSE 的 EventAction 分支缺失 → 双重断链.
	Payload map[string]any `json:"payload,omitempty"`
}

// NewChatStreamHandler constructs ChatStreamHandler.
//
// P2.1: optional sessionDAO enables SQLite-backed chat session persistence.
// P2.3: optional auditDAO records post-execute agent actions to audit_log.
// ★ 方案 B (2026-10-21): optional locationResolver 启用 "locations" → camera_ids 展开.
// ★ P2-2 (2026-10-26): optional alertResolver 启用告警 ID 真实性前置校验.
func NewChatStreamHandler(
	cfg *conf.Config,
	registry *agent.Registry,
	llmMgr llm.ExtendedLLMManager,
	logger *slog.Logger,
	sessionDAO chat.SessionDAO,
	auditDAO chat.AuditRecorder,
	userDAO *storage.UserDAO,
	locationResolver chat.LocationResolver,
	alertResolver chat.AlertResolver,
) *ChatStreamHandler {
	if logger == nil {
		logger = slog.Default()
	}

	// ★ P0 FIX (2026-10-27, bug #max-iter-config-ignored):
	//   把 conf 的 [chat] 段真实接线进 ChatEngine.
	//   之前 NewChatEngine 内部写死 nil ⇒ max_iter 配置静默失效, 恒为 5.
	var chatCfg *chat.ChatEngineConfig
	if cfg != nil {
		chatCfg = &chat.ChatEngineConfig{
			MaxIter:    cfg.Chat.MaxIter,
			SessionTTL: 24 * time.Hour,
		}
	}
	engine := chat.NewChatEngine(chatCfg, registry, llmMgr, 24*time.Hour, logger)

	// P0: 注入 user validator (强校验 user 存在+enabled)
	if userDAO != nil {
		engine.WithUserValidator(userDAO)
	}
	// P2.1: 注入 session DAO (chat session 持久化到 SQLite)
	if sessionDAO != nil {
		engine.WithSessionDAO(sessionDAO)
	}
	// P2.3: 注入 audit recorder (post-execute 审计日志)
	if auditDAO != nil {
		engine.WithAuditRecorder(auditDAO)
	}
	// ★ 方案 B (2026-10-21): 注入位置解析器 (locations → camera_ids 展开)
	if locationResolver != nil {
		engine.WithLocationResolver(locationResolver)
	}
	// ★ P2-2 (2026-10-26): 注入告警 ID 真实性校验器.
	//   在弹确认框之前确认告警存在 —— 避免用户为一个不存在的告警做决策.
	if alertResolver != nil {
		engine.WithAlertResolver(alertResolver)
	}
	// ★ P0 FIX (2026-10-16, bug #auto-agent-fail):
	//   之前: 只注入了 userDAO / sessionDAO / auditDAO, 漏了 PreRouter.
	//   → NewPreRouter(llmMgr) 创建了实例, 但 engine.WithPreRouter(pr) 从未被调用
	//   → PreRouter 只在 engine.go 的 NewChatEngine 中硬编码初始化, 而 NewChatEngine
	//     在 NewChatStreamHandler 里被 new 了一次 (用 local llmMgr 而非生产注入的).
	//   → 真正的生产 ChatEngine 由 NewChatStreamHandler 创建, 它的 router 没有 PreRouter.
	//   → PreRouter 完全不生效 → 自然语言无法自动路由 → 失败.
	//   修复: 在 NewChatStreamHandler 中补上 WithPreRouter, 让生产 engine 也有意图路由.
	pr := chat.NewPreRouter(llmMgr, logger, nil)
	engine.WithPreRouter(pr)

	// ★★★ P0 (2026-11-10, bug #stop-button-ineffective):
	//   注入进行中请求的取消注册表 —— 支持 POST /api/v1/chat/cancel.
	//
	//   为什么生产路径**必须**注入:
	//     前端的 AbortController 依赖 TCP 断开; 在 nginx 缓冲 / 企业网络半开 /
	//     SSE 心跳维持连接等场景下, 客户端断开不一定传到 Hub
	//     ⇒ 需要一条服务端主动取消通道, 不依赖 TCP 状态.
	engine.WithCancelRegistry(chat.NewCancelRegistry(logger))

	return &ChatStreamHandler{
		cfg:      cfg,
		engine:   engine,
		registry: registry, // ★ FIX 2026-10-16: 注入真实 registry (main.go 启动时构造的含 10 个 agent 的实例)
		logger:   logger,
	}
}

// ChatStreamRequest is the request body for /api/v1/chat.
type ChatStreamRequest struct {
	Query     string   `json:"query"`
	SessionID string   `json:"session_id,omitempty"`
	UserID    string   `json:"user_id,omitempty"`
	CameraIDs []string `json:"camera_ids,omitempty"`

	// ★★★ RequestID (2026-11-10, bug #stop-button-ineffective):
	//
	//	客户端生成的请求标识 (UUID), 用于"用户点停止"时定向取消.
	//	空 ⇒ 不注册 ⇒ 行为与旧客户端完全一致.
	RequestID string `json:"request_id,omitempty"`
	// ★ 方案 B (2026-10-21): 位置范围 (业务位置名, 如 "前区").
	//   与 camera_ids 并存. Hub 端展开成 camera_ids 后再下发给 Agent.
	//   向后兼容: 老客户端不传此字段 → 行为不变.
	Locations  []string        `json:"locations,omitempty"`
	TimeRange  *chat.TimeRange `json:"time_range,omitempty"`
	AgentNames []string        `json:"agent_names,omitempty"`
	AutoAgent  bool            `json:"auto_agent,omitempty"`
	Stream     bool            `json:"stream,omitempty"`
	// 多模态附件 (image / video URLs)
	Attachments []chat.ChatAttachment `json:"attachments,omitempty"`
	// P0: 二次确认令牌 (来自前端 confirm dialog 重发)
	//   key 格式 "<agent>:<action>" 由 pre-execute waterfall 生成
	//   前端用户在 confirm dialog 点确认后, 把 token 带回下一次请求
	ConfirmTokens map[string]string `json:"confirm_tokens,omitempty"`

	// ★★★ P0-3 (2026-10-23): 用户已确认的调用 (直执行通道).
	//
	//   前端在 confirm dialog 点"确认"后, 把 confirm 事件里收到的
	//   (agent_name, args, confirm_key) **原样回传**, 后端直接执行, 不经 LLM.
	//
	//   与 ConfirmTokens 的关系 (为什么两个都要保留):
	//     · ConfirmTokens  = 旧协议, 依赖 LLM 重新生成相同 args (断链④, 实际不可用)
	//     · ConfirmedToolCalls = 新协议, 确定性执行 (本批次的正式路径)
	//   保留旧字段是为了不破坏 app_web 等旧客户端; 新前端只走新字段.
	ConfirmedToolCalls []chat.ConfirmedToolCall `json:"confirmed_tool_calls,omitempty"`
}

// ToChatRequest converts to chat.ChatRequest.
//
// P1: Attachments 直接透传, 由 ChatRouter.buildMessages 构造 multimodal content.
//
//	旧 LLM provider (local llama-server) 会在 Manager 层自动降级为 markdown URL 文本.
//
// P0: 可选注入器, 从 gin.Context 读取 JWT 中间件写入的 user_id / role / username,
//
//	覆盖请求体中的 user_id, 避免前端伪造. 这是 P0 鉴权补齐的关键步骤.
func (r *ChatStreamRequest) ToChatRequest(injectors ...func(*chat.ChatRequest)) *chat.ChatRequest {
	c := &chat.ChatRequest{
		Query:              r.Query,
		SessionID:          r.SessionID,
		UserID:             r.UserID,
		CameraIDs:          r.CameraIDs,
		Locations:          r.Locations,
		TimeRange:          r.TimeRange,
		AgentNames:         r.AgentNames,
		AutoAgent:          r.AutoAgent,
		Stream:             r.Stream,
		Attachments:        r.Attachments,
		ConfirmTokens:      r.ConfirmTokens,
		ConfirmedToolCalls: r.ConfirmedToolCalls,
		RequestID:          r.RequestID,
	}
	for _, fn := range injectors {
		fn(c)
	}
	return c
}

// injectUserFromGin 是从 gin.Context 提取 JWT claims 注入到 ChatRequest 的注入器.
// 中间件 RequireAuth 已把 user_id/role/username 写入 context, 这里强制覆盖请求体.
//
// 这是 P0 鉴权补齐的核心: 即便前端 body 传任意 user_id, 也会被 JWT 的 user_id 覆盖,
// 前端无法伪装成其他用户.
func injectUserFromGin(c *gin.Context) func(*chat.ChatRequest) {
	return func(req *chat.ChatRequest) {
		if v, ok := c.Get("user_id"); ok && v != nil {
			if s, ok := v.(string); ok && s != "" {
				req.UserID = s
			}
		}
		if v, ok := c.Get("role"); ok && v != nil {
			if s, ok := v.(string); ok {
				req.UserRole = s
			}
		}
		if v, ok := c.Get("username"); ok && v != nil {
			if s, ok := v.(string); ok {
				req.Username = s
			}
		}
	}
}

// buildQueryWithAttachments 是为旧 LLM provider 提供的 fallback:
// 当 LLM 不支持 multimodal 时 (例如本地 llama-server), manager.FlattenMultimodal
// 会调用这个函数 (通过 image_url → markdown URL 转换).
// 保留此函数供 LLM 层降级使用 + 单元测试.
//
//	![image]( /uploads/xxx.png )
func buildQueryWithAttachments(query string, atts []chat.ChatAttachment) string {
	if len(atts) == 0 {
		return query
	}
	prefix := query
	if prefix == "" {
		prefix = "请分析以下附件"
	}
	var sb strings.Builder
	sb.WriteString(prefix)
	for i, a := range atts {
		sb.WriteString(fmt.Sprintf("\n\n[%d. %s (%s)]\n", i+1, a.Name, a.Type))
		if a.Type == "image" {
			sb.WriteString(fmt.Sprintf("![image](%s)\n", a.URL))
		} else {
			sb.WriteString(fmt.Sprintf("[video](%s)\n", a.URL))
		}
	}
	return sb.String()
}

// HandleChat is the main Chat endpoint handler (POST /api/v1/chat).
//
// Supports both streaming (SSE) and non-streaming (JSON) responses.
func (h *ChatStreamHandler) HandleChat(c *gin.Context) {
	var req ChatStreamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("invalid request: %v", err),
		})
		return
	}

	// 提前校验 query (必填), user_id 缺省在 router 端 fallback.
	// 分离 400 (client error) vs 500 (server error) 是 HTTP 语义必需.
	//
	// ★ P0-3 (2026-10-23): 直执行通道 (confirmed_tool_calls) 不需要 query ——
	//   参数已由 confirm 事件原样回传, 无需用户再组织一句自然语言.
	//   与 router 的 ChatRequest.Validate() 保持同一判定, 否则会出现
	//   "API 放行但 router 拒绝" 或反之的不一致.
	if req.Query == "" && len(req.ConfirmedToolCalls) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "query is required",
			"code":  "missing_query",
		})
		return
	}

	// Default Stream to true for SSE
	if !req.Stream {
		// 非流式: 返回 JSON
		h.handleSyncChat(c, &req)
		return
	}

	// 流式: 返回 SSE
	h.handleStreamChat(c, &req)
}

// handleSyncChat handles non-streaming chat requests.
func (h *ChatStreamHandler) handleSyncChat(c *gin.Context, req *ChatStreamRequest) {
	// P0: 从 JWT context 注入 user_id/role/username, 覆盖请求体
	chatReq := req.ToChatRequest(injectUserFromGin(c))

	resp, err := h.engine.Handle(c.Request.Context(), chatReq)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"session_id":  resp.SessionID,
		"text":        resp.Text,
		"agent_calls": resp.AgentCalls,
		"duration_ms": resp.DurationMs,
	})
}

// ChatCancelRequest 是 POST /api/v1/chat/cancel 的请求体.
type ChatCancelRequest struct {
	// RequestID 是要取消的请求标识 (与发起 chat 请求时携带的一致).
	RequestID string `json:"request_id" binding:"required"`
}

// HandleCancel 取消一个进行中的 chat 请求.
//
// ★★★ P0 (2026-11-10, bug #stop-button-ineffective):
//
//	背景: 用户点"停止"后, 后端任务仍要跑完 (实测 35-40s).
//	  前端根因: 停止按钮没接任何逻辑 + SSE 裸 fetch 无 AbortController.
//
//	为什么服务端还需要一条取消通道 (前端 AbortController 之外):
//	  AbortController 依赖 TCP 断开. 在 nginx 缓冲 / 企业网络半开 /
//	  SSE 心跳维持连接等场景下, 客户端断开不一定传到 Hub.
//	  ⇒ 需要一条**服务端主动取消**通道, 不依赖 TCP 状态.
//
//	语义:
//	  - 200 + {"cancelled": true}  : 已取消
//	  - 200 + {"cancelled": false} : 未找到 (已完成 / 已取消 / request_id 无效)
//	  - 403                          : 请求存在但归属用户不匹配
//	  - 400                          : 缺少 request_id
//
//	★ 为什么"未找到"返回 200 而不是 404:
//	  对用户而言, "点停止"的目标是"别再跑了". 若请求其实已经跑完了,
//	  用户的心愿已经达成 —— 返回 404 会被前端当成错误并弹出红字,
//	  反而制造困扰. ⇒ 幂等地返回"已达成目标".
func (h *ChatStreamHandler) HandleCancel(c *gin.Context) {
	var req ChatCancelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":      "request_id is required",
			"code":       "missing_request_id",
			"cancelled":  false,
			"details":    err.Error(),
		})
		return
	}

	// user_id 从 JWT 取 (不信任请求体) —— 与 injectUserFromGin 同一原则.
	userID := ""
	if v, ok := c.Get("user_id"); ok && v != nil {
		if s, ok := v.(string); ok {
			userID = s
		}
	}

	registry := h.engine.CancelRegistry()
	if registry == nil {
		// 未注入取消注册表 ⇒ 不支持显式取消.
		// 退化为 200 + cancelled=false (前端仍有 AbortController 兜底).
		c.JSON(http.StatusOK, gin.H{
			"cancelled": false,
			"reason":    "cancel not supported on this server",
		})
		return
	}

	cancelled, err := registry.Cancel(req.RequestID, userID)
	switch {
	case err == chat.ErrCancelForbidden:
		// 越权取消 ⇒ 403. 不泄露该 request_id 是否存在.
		h.logger.Warn("chat cancel denied: request belongs to another user",
			"request_id", req.RequestID, "user_id", userID)
		c.JSON(http.StatusForbidden, gin.H{
			"error":     "not allowed to cancel this request",
			"code":      "cancel_forbidden",
			"cancelled": false,
		})
		return
	case err != nil:
		h.logger.Error("chat cancel failed", "request_id", req.RequestID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":     "cancel failed",
			"code":      "cancel_failed",
			"cancelled": false,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"cancelled": cancelled,
		"request_id": req.RequestID,
	})
}

// handleStreamChat handles streaming chat requests (SSE).
func (h *ChatStreamHandler) handleStreamChat(c *gin.Context, req *ChatStreamRequest) {
	// Set SSE headers
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Header("Transfer-Encoding", "chunked")

	// P0: 从 JWT context 注入 user_id/role/username
	chatReq := req.ToChatRequest(injectUserFromGin(c))
	chatReq.Stream = true

	resp, err := h.engine.HandleStream(c.Request.Context(), chatReq)
	if err != nil {
		h.sendSSEError(c, "router_error", err.Error())
		return
	}

	// Send events as SSE
	h.streamEvents(c, resp.Events, resp.SessionID)
}

// chatSSEHeartbeatInterval 是 SSE 空闲心跳的间隔.
//
// ★★★ P0 FIX (2026-11-03, bug #nginx-sse-60s-cutoff):
//
//	背景: nginx 的 proxy_read_timeout 计时的是"两次上游读之间的**空闲间隔**",
//	不是整个请求的总时长. SSE 在"LLM 还在算"的这段时间里**一个字节都不会写**,
//	于是 nginx 的空闲计时器一路走到超时, 把连接掐掉, 浏览器侧就表现为
//	"TypeError: Error in input stream".
//
//	为什么心跳能根治 (而不是只把超时调大):
//	  心跳每 15s 往连接里写一个 SSE 注释行 ": keep-alive\n\n".
//	  - 浏览器: SSE 规范里以 ':' 开头的行是**注释**, 会被 fetch reader 读走但
//	    不触发任何事件 ⇒ 前端零感知, 不会误渲染成消息.
//	  - nginx: 上游**有字节写出** ⇒ proxy_read_timeout 的空闲计时器被重置,
//	    永远不会走到超时.
//
//	15s 的选取依据:
//	  - 必须显著小于最短的空闲超时 (nginx 现在是 300s, 旧默认 60s),
//	    留足余量应对一次 GC / 调度抖动;
//	  - 又不能太频繁: 每个心跳是一个 TCP 包 + 一次浏览器 reader 唤醒,
//	    15s × 长期挂起的会话, 开销可忽略;
//	  - 对比: 编排流 (orchestration_stream.go) 已经在用 15s 心跳, 与之对齐.
//
//	为什么不能只靠"调大 nginx 超时":
//	  调大只是把问题往后推. 只要出现一次"上游连续安静超过阈值"的场景
//	  (模型卡顿、Worker 慢查询占满 CPU、宿主机负载高), 就会再次复现.
//	  心跳是**主动**维持连接, 与"上游何时说话"解耦 ⇒ 才是根治.
const chatSSEHeartbeatInterval = 15 * time.Second

// streamEvents streams ChatEvents as SSE to the client.
func (h *ChatStreamHandler) streamEvents(
	c *gin.Context,
	events <-chan *chat.ChatEvent,
	sessionID string,
) {
	// Channel to signal connection closure
	clientGone := c.Request.Context().Done()

	// ★ P0 FIX (2026-11-03, bug #nginx-sse-60s-cutoff): 空闲心跳.
	//
	// 见 chatSSEHeartbeatInterval 的详细说明: 防止"LLM 还在算"的这段时间里
	// 连接因零字节输出而被中间代理判定为空闲超时.
	heartbeat := time.NewTicker(chatSSEHeartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-clientGone:
			h.logger.Debug("client disconnected", "session_id", sessionID)
			return

		case <-heartbeat.C:
			// SSE 注释行: 浏览器端按 SSE 规范忽略, 但能让中间代理看到"有流量".
			// 写失败说明连接已断 ⇒ 与写普通事件一样, 直接结束流.
			if _, err := c.Writer.WriteString(": keep-alive\n\n"); err != nil {
				h.logger.Debug("sse heartbeat write failed, closing stream",
					"session_id", sessionID, "error", err)
				return
			}
			c.Writer.Flush()

		case ev, ok := <-events:
			if !ok {
				// Channel closed, stream finished
				return
			}

			// Send the event
			if err := h.sendChatEvent(c, ev); err != nil {
				h.logger.Error("failed to send SSE event", "error", err)
				return
			}

			// Flush immediately
			c.Writer.Flush()
		}
	}
}

// sendChatEvent sends a ChatEvent as SSE.
func (h *ChatStreamHandler) sendChatEvent(c *gin.Context, ev *chat.ChatEvent) error {
	// ★ DEBUG: 追踪所有 SSE 事件类型 (诊断 AgentTrail 不显示问题)
	h.logger.Info("SSE sending event", "type", ev.Type, "agent_name", ev.AgentName)
	// 尝试 backward-compatible 格式 (旧前端 app_web)
	sse := ev.ToSSEEvent()

	if sse == nil {
		// ToSSEEvent() 对新格式事件 (progress/image/video/chart/table/action)
		// 返回 nil 表示"旧前端不认识"。
		// 解决方案: 直接发送新格式, 旧前端不认识 event_type → 静默忽略,
		// 新前端 (app_videochat) 的 chatStream.ts 支持所有类型 → 正常处理.
		// 这修复了 P0 bug: progress 事件被静默丢弃, 导致 UI 看不到进度.
		eventType := ev.Type
		data, err := json.Marshal(map[string]any{
			"type":       ev.Type,
			"agent_name": ev.AgentName,
			"payload":    ev.Payload,
		})
		if err != nil {
			return fmt.Errorf("marshal event: %w", err)
		}
		c.Writer.WriteString(fmt.Sprintf("event: %s\n", eventType))
		c.Writer.WriteString("data: ")
		c.Writer.Write(data)
		c.Writer.WriteString("\n\n")
		return nil
	}

	// Set event type
	eventType := sse.EventType
	if eventType == "" {
		eventType = ev.Type
	}

	// Send as "event: <type>\ndata: <json>\n\n"
	c.Writer.WriteString(fmt.Sprintf("event: %s\n", eventType))

	data, err := json.Marshal(sse)
	if err != nil {
		return fmt.Errorf("marshal SSE event: %w", err)
	}

	c.Writer.WriteString("data: ")
	c.Writer.Write(data)
	c.Writer.WriteString("\n\n")

	return nil
}

// sendSSEError sends an SSE error event.
func (h *ChatStreamHandler) sendSSEError(c *gin.Context, code, message string) {
	c.Writer.WriteString("event: error\n")
	c.Writer.WriteString(fmt.Sprintf("data: {\"code\":%q,\"message\":%q}\n\n", code, message))
	c.Writer.Flush()
}

// === Legacy compatibility: delegate to existing AgentHandler ===

// HandleAgentStream is the legacy streaming endpoint (/api/v1/agent/stream).
// Delegates to the existing simplified AgentHandler for backward compatibility.
func (h *ChatStreamHandler) HandleAgentStream(c *gin.Context) {
	// Delegate to existing AgentHandler
	agentH := NewAgentHandler(h.cfg)
	agentH.HandleAgentStream(c)
}

// HandleAgentChat is the legacy non-streaming endpoint (/api/v1/agent/chat).
func (h *ChatStreamHandler) HandleAgentChat(c *gin.Context) {
	agentH := NewAgentHandler(h.cfg)
	agentH.HandleAgentChat(c)
}

// === Chat API helpers ===

// HandleDirectInvoke directly invokes an Agent (POST /api/v1/agents/:name/invoke).
//
// ★★★ G-17 (2026-10-30): 本处理器此前**完全绕过**整套 pre-execute waterfall,
//
//	直接 `a.Run(ctx, args, agentSess)`.
//
//	绕过的东西 (逐条):
//	  1. 角色可见性 (IsAgentVisibleToRole)  —— viewer 也能调 manage_users
//	  2. 危险操作检查 (CheckDangerous)        —— 无需确认即可 escalate/delete
//	  3. 告警 ID 真实性 (ValidateAlertIDRealness)
//	  4. 自我锁死 (CheckSelfLock)
//	  5. 确认票据 (ConfirmTicketStore)
//
//	⇒ 直调通道 = "跳过整套安全链的后门".
//	  最坏后果: fall_detection + {"action":"call_emergency"} 会**真的**拨打 120,
//	  且没有任何人工确认环节.
//
//	修复: 改走 ChatRouter.DirectInvokeGate() —— 与 LLM 路径**同源**的判定.
//	  危险操作 ⇒ 服务端签发票据 + 下发 confirm_required 事件,
//	  用户确认后带 confirm_key 回来 ⇒ 票据校验 + 一次性消费 ⇒ 执行.
//
//	★ 为什么不用 ChatRouter.executeToolCall:
//	  那条路径会重新走一遍 LLM 迭代, 而直调的语义是"确定性执行一次".
//	  这里用 DirectInvokeToolCall 构造等价 ToolCall, 但**执行**逻辑
//	  仍复用 router 的实现 (见下方注释).
func (h *ChatStreamHandler) HandleDirectInvoke(c *gin.Context) {
	agentName := c.Param("name")
	if agentName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "agent name required"})
		return
	}

	var req struct {
		Args      map[string]any `json:"args"`
		SessionID string         `json:"session_id"`
		UserID    string         `json:"user_id"`
		// ★ G-17: 用户确认票据 (后端 confirm_required 事件下发, 原样回传).
		ConfirmKey string `json:"confirm_key"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// P0: 用 JWT context 覆盖 body 中的 user_id, 防止伪装
	if v, ok := c.Get("user_id"); ok && v != nil {
		if s, ok := v.(string); ok && s != "" {
			req.UserID = s
		}
	}
	if req.UserID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_id required (auth context missing)"})
		return
	}

	// P0: 携带 role
	role, _ := c.Get("role")
	roleStr, _ := role.(string)

	// Create session
	//
	// ★★★ G-17 修复 (2026-10-30, bug #confirm-roundtrip-always-fails):
	//
	//	★ 现象 (线上实测, 10.5.90.187):
	//	  1st 调用 (无票据) ⇒ 下发 confirm_required + confirm_key ✅
	//	  2nd 调用 (带票据) ⇒ "确认凭证不属于当前会话, 请重新确认。" ❌
	//	  ⇒ **确认往返 100% 失败** ⇒ 危险操作永远执行不了.
	//
	//	★ 根因: 票据绑定 session, 而每次直调都会**新建**一个 session:
	//
	//	  LoadOrCreateWithUser("", userID, role, "")
	//	  ⇒ sessionID 为空 ⇒ 走"创建新 Session"分支 ⇒ sess.ID 是**随机 UUID**
	//	  ⇒ 第 1 次签发票据时绑定 session#A
	//	  ⇒ 第 2 次又新建 session#B ⇒ session 绑定不匹配 ⇒ ErrTicketScopeMismatch
	//
	//	  ★ 而客户端**无法**提前知道 session#A (它没被下发给客户端)
	//	    ⇒ 就算前端把 session_id 带回来也没用 (前端压根没拿到过).
	//
	//	★ 修复 (两处):
	//	  1. 把实际使用的 session_id **随 confirm 事件一起下发**给客户端,
	//	     客户端确认时原样带回 ⇒ 第 2 次复用同一个 session ⇒ 绑定匹配.
	//	  2. 客户端带回来的 session_id 必须**真的被复用** (不能新建),
	//	     否则仍然不匹配 —— 见下方 LoadOrCreateWithUser 的调用.
	//
	//	★ 为什么票据要绑定 session (不能去掉):
	//	  票据是"某个人在某次对话里对某个操作点了确认".
	//	  不绑定 ⇒ 一个合法票据可被复制到另一个会话/用户下使用 (XSS 抓包后重放).
	//	  ⇒ 必须保留绑定, 修的是"客户端拿不到 session"这个**传输缺口**.
	sess, err := h.engine.Sessions().LoadOrCreateWithUser(req.SessionID, req.UserID, roleStr, "")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Set SSE headers
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	// Execute agent directly
	registry := h.getRegistry()
	a, ok := registry.Get(agentName)
	if !ok {
		h.sendSSEError(c, "not_found", fmt.Sprintf("agent %q not found", agentName))
		return
	}

	// ★★★ G-17: 安全门控 (与 LLM 路径同源) ★★★
	//
	// 判定顺序: 角色可见性 → self-lock → 告警真实性 → 危险操作确认.
	// 任一不通过 ⇒ **不执行 Agent**, 直接下发错误或确认事件.
	gate := h.engine.Router().DirectInvokeGate()
	result := gate.GateDirectInvoke(chat.DirectInvokeRequest{
		AgentName:  agentName,
		Args:       req.Args,
		SessionID:  sess.ID,
		UserID:     req.UserID,
		UserRole:   roleStr,
		ConfirmKey: req.ConfirmKey,
	})

	switch result.Decision {
	case chat.DirectInvokeDeny:
		// ★ fail-closed: 拒绝时**绝不**调用 Agent.Run.
		h.logger.Warn("direct invoke denied",
			"agent", agentName, "user", req.UserID, "role", roleStr,
			"code", result.Code, "error", result.Err)
		code := result.Code
		if code == "" {
			code = "forbidden"
		}
		h.sendSSEError(c, code, result.Message)
		return

	case chat.DirectInvokeNeedsConfirm:
		// ★ 命中危险规则且用户尚未确认 ⇒ 下发确认事件, **不执行**.
		//
		//   事件形状与 LLM 路径**完全一致** (复用 BuildConfirmEvent),
		//   ⇒ 前端同一套 ConfirmDialog 逻辑即可消费, 无需新增前端分支.
		h.logger.Info("direct invoke requires confirmation",
			"agent", agentName, "user", req.UserID)
		ev := chat.BuildDirectInvokeConfirmEvent(
			agentName, req.Args, result.Rule, result.Ticket)
		// ★★★ G-17 (2026-10-30): 把 session_id 一并下发.
		//
		//	票据绑定了 sess.ID, 而客户端**必须**在下一次调用时带回同一个
		//	session_id 才能通过 session 绑定校验 (ErrTicketScopeMismatch).
		//	⇒ 必须把 session_id 下发给客户端, 否则确认往返 100% 失败.
		//
		//	★ 这个字段是**直调路径专属**的补充, 不影响 LLM 路径
		//	  (LLM 路径的 session 由 chat 请求天然携带).
		if ev.Payload == nil {
			ev.Payload = map[string]any{}
		}
		ev.Payload["session_id"] = sess.ID
		h.sendChatEvent(c, ev)
		return
	}

	// Create agent session
	agentSess := agent.NewSession(sess.ID, sess.UserID)
	agentSess.CameraIDs = sess.CameraIDs
	// ★ P0 FIX (2026-10-22, bug #invoke-missing-role):
	//   role 只从 gin.Context 读到, 但从未透传给 agent session.
	//   后果: AlertAgent.handleAcknowledge/handleEscalate 内部 canWriteAlert(session.UserRole)
	//   拿到空串 → fail-closed 拒绝一切写操作 → /invoke 路径的确认/升级永远失败.
	//   (ChatRouter.executeToolCall 一直有传, 只有这条直调路径漏了)
	agentSess.UserRole = roleStr

	// Execute
	events, err := a.Run(c.Request.Context(), req.Args, agentSess)
	if err != nil {
		h.sendSSEError(c, "agent_error", err.Error())
		return
	}

	// Stream events
	h.streamAgentEvents(c, events, agentName)
}

// streamAgentEvents streams AgentEvents as SSE.
func (h *ChatStreamHandler) streamAgentEvents(
	c *gin.Context,
	events <-chan *agent.AgentEvent,
	agentName string,
) {
	clientGone := c.Request.Context().Done()

	for {
		select {
		case <-clientGone:
			return

		case ev, ok := <-events:
			if !ok {
				return
			}

			// Convert to SSE format
			sse := h.agentEventToSSE(ev)
			if sse != nil {
				data, _ := json.Marshal(sse)
				c.Writer.WriteString(fmt.Sprintf("event: %s\ndata: %s\n\n", sse.EventType, data))
				c.Writer.Flush()
			}
		}
	}
}

// agentEventToSSE converts AgentEvent to SSEEvent.
func (h *ChatStreamHandler) agentEventToSSE(ev *agent.AgentEvent) *SSEEvent {
	switch ev.Type {
	case agent.EventAgentStart:
		args := make(map[string]any)
		if ev.Payload != nil {
			if a, ok := ev.Payload["args"].(map[string]any); ok {
				args = a
			}
		}
		return &SSEEvent{
			EventType: "tool_call_start",
			Tool: map[string]any{
				"name": ev.AgentName,
				"args": args,
			},
		}

	case agent.EventAgentEnd:
		return &SSEEvent{
			EventType: "tool_call_end",
			Tool: map[string]any{
				"name": ev.AgentName,
			},
		}

	case agent.EventAgentError:
		return &SSEEvent{
			EventType: "error",
			Code:      "agent_error",
			Message:   fmt.Sprintf("%s: %v", ev.AgentName, ev.Payload),
		}

	case agent.EventTextDelta:
		text := ""
		if ev.Payload != nil {
			if t, ok := ev.Payload["text"].(string); ok {
				text = t
			}
		}
		return &SSEEvent{
			EventType: "text_delta",
			Delta:     text,
			Text:      text,
		}

	case agent.EventData:
		return &SSEEvent{
			EventType: "component_delta",
			Component: ev.Payload,
		}

	// ★ P0 FIX (2026-10-22, bug #invoke-action-event-dropped):
	//   之前 EventAction 落到 default → nil, 直接丢弃.
	//   后果: AlertAgent.handleAnalyze 发出的 3 个 action 按钮
	//   (acknowledge_alert / escalate_alert / ignore_alert, alert.go:606-613)
	//   在 /agents/:name/invoke 路径上**永远不会到达前端**.
	//   前端 chatStream.ts 有 case 'action' 处理器, store 也缺 onAction 实现,
	//   但后端根本没发, 所以整条链是断的.
	//   现在: 透传 action 事件, 前端可渲染可点击按钮.
	case agent.EventAction:
		payload := map[string]any{}
		if ev.Payload != nil {
			for k, v := range ev.Payload {
				payload[k] = v
			}
		}
		return &SSEEvent{
			EventType: "action",
			Payload:   payload,
		}

	default:
		return nil
	}
}

// getRegistry 返回注入的真实 registry.
//
// ★ FIX 2026-10-16 (bug #invoke-always-not-found):
//
//	之前: 这里是占位符, 每次返回 NewRegistry() (空), 导致 /agents/:name/invoke
//	      永远 not_found.
//	现在: 返回构造函数注入的真实 registry (与 main.go 启动时构造的 10 个 agent 实例相同).
func (h *ChatStreamHandler) getRegistry() *agent.Registry {
	return h.registry
}

// Engine returns the underlying ChatEngine (for testing).
func (h *ChatStreamHandler) Engine() *chat.ChatEngine {
	return h.engine
}

// ============================================================================
// Action API: export_clip / retry_load
// ============================================================================

// ExportClipRequest is the request body for export_clip.
type ExportClipRequest struct {
	URLs     []string `json:"urls"`
	Titles   []string `json:"titles"`
	CameraID string   `json:"camera_id"`
	Format   string   `json:"format"`
	Quality  string   `json:"quality"`
}

// HandleExportClip exports/clips video segments.
// POST /api/v1/chat/export
func (h *ChatStreamHandler) HandleExportClip(c *gin.Context) {
	var req ExportClipRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
		return
	}
	if len(req.URLs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "urls is required"})
		return
	}
	if req.Format == "" {
		req.Format = "mp4"
	}
	if req.Quality == "" {
		req.Quality = "high"
	}

	exportID := uuid.New().String()
	exportDir := "./exports"
	if h.cfg != nil && h.cfg.Export.Dir != "" {
		exportDir = h.cfg.Export.Dir
	}
	if err := os.MkdirAll(exportDir, 0755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create export directory: " + err.Error()})
		return
	}

	outputPath := filepath.Join(exportDir, fmt.Sprintf("export_%s.mp4", exportID))
	outputURL := fmt.Sprintf("/api/v1/chat/export/%s", exportID)

	go h.runFFmpegConcat(req.URLs, outputPath, req.Quality)

	c.JSON(http.StatusAccepted, gin.H{
		"export_id":  exportID,
		"url":        outputURL,
		"status":     "processing",
		"format":     req.Format,
		"quality":    req.Quality,
		"clip_count": len(req.URLs),
	})
}

func (h *ChatStreamHandler) runFFmpegConcat(urls []string, outputPath, quality string) {
	tmpDir := filepath.Dir(outputPath)
	concatFile := filepath.Join(tmpDir, fmt.Sprintf("concat_%s.txt", uuid.New().String()))
	defer os.Remove(concatFile)

	content := ""
	for _, url := range urls {
		content += fmt.Sprintf("file '%s'\n", url)
	}
	if err := os.WriteFile(concatFile, []byte(content), 0644); err != nil {
		h.logger.Error("failed to write concat file", "error", err)
		return
	}

	var ffmpegArgs []string
	switch quality {
	case "low":
		ffmpegArgs = []string{"-f", "concat", "-safe", "0", "-i", concatFile, "-c:v", "libx264", "-crf", "28", "-preset", "fast", "-c:a", "aac", "-b:a", "128k", "-y", outputPath}
	case "medium":
		ffmpegArgs = []string{"-f", "concat", "-safe", "0", "-i", concatFile, "-c:v", "libx264", "-crf", "23", "-preset", "medium", "-c:a", "aac", "-b:a", "128k", "-y", outputPath}
	default:
		ffmpegArgs = []string{"-f", "concat", "-safe", "0", "-i", concatFile, "-c:v", "libx264", "-crf", "18", "-preset", "slow", "-c:a", "aac", "-b:a", "192k", "-y", outputPath}
	}

	cmd := exec.Command("ffmpeg", ffmpegArgs...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		h.logger.Error("ffmpeg concat failed", "error", err, "output", outputPath)
		return
	}
	h.logger.Info("export completed", "path", outputPath, "quality", quality)
}

// ServeExportedFile serves the exported file.
func (h *ChatStreamHandler) ServeExportedFile(c *gin.Context) {
	exportID := c.Param("id")
	if exportID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "export id required"})
		return
	}
	exportDir := "./exports"
	if h.cfg != nil && h.cfg.Export.Dir != "" {
		exportDir = h.cfg.Export.Dir
	}
	outputPath := filepath.Join(exportDir, fmt.Sprintf("export_%s.mp4", exportID))
	if _, err := os.Stat(outputPath); os.IsNotExist(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "export not found or still processing"})
		return
	}
	c.Header("Content-Type", "video/mp4")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=export_%s.mp4", exportID))
	c.File(outputPath)
}

// RetryLoadRequest is the request body for retry_load.
type RetryLoadRequest struct {
	SessionID string   `json:"session_id"`
	Query     string   `json:"query"`
	AgentIDs  []string `json:"agent_ids"`
}

// HandleRetryLoad retries a chat query.
func (h *ChatStreamHandler) HandleRetryLoad(c *gin.Context) {
	var req RetryLoadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
		return
	}
	if req.Query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "query is required"})
		return
	}

	chatReq := &ChatStreamRequest{
		Query:     req.Query,
		SessionID: req.SessionID,
		Stream:    false,
	}
	if len(req.AgentIDs) > 0 {
		chatReq.AgentNames = req.AgentIDs
	}

	resp, err := h.engine.Handle(c.Request.Context(), chatReq.ToChatRequest(injectUserFromGin(c)))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"session_id":  resp.SessionID,
		"text":        resp.Text,
		"agent_calls": resp.AgentCalls,
		"duration_ms": resp.DurationMs,
	})
}

// ============================================================================
// Multimodal Upload API
// ============================================================================

// HandleUpload handles file uploads (image/video) for multimodal chat input.
// POST /api/v1/chat/upload (multipart/form-data, field: "file")
//
// 用途: 用户在 chat composer 拖拽/选择图片或视频, 后端保存到 uploads 目录,
//
//	返回 URL, 前端把 URL 作为 context 注入到下一个 chat query.
//
// 返回:
//   - url: 可访问的文件 URL (/api/v1/chat/uploads/<filename>)
//   - type: "image" | "video"
//   - size: 文件字节数
//   - name: 原始文件名
func (h *ChatStreamHandler) HandleUpload(c *gin.Context) {
	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file is required: " + err.Error()})
		return
	}

	// 文件大小限制: 100MB
	const maxSize = 100 * 1024 * 1024
	if file.Size > maxSize {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{
			"error": fmt.Sprintf("file too large: %d bytes (max %d)", file.Size, maxSize),
		})
		return
	}

	// 推断文件类型 (image / video)
	contentType := file.Header.Get("Content-Type")
	var mediaType string
	switch {
	case len(contentType) >= 5 && contentType[:5] == "image":
		mediaType = "image"
	case len(contentType) >= 5 && contentType[:5] == "video":
		mediaType = "video"
	default:
		// 按扩展名兜底
		ext := strings.ToLower(filepath.Ext(file.Filename))
		switch ext {
		case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
			mediaType = "image"
		case ".mp4", ".webm", ".mov", ".avi", ".mkv":
			mediaType = "video"
		default:
			c.JSON(http.StatusUnsupportedMediaType, gin.H{
				"error": "unsupported media type: " + contentType,
			})
			return
		}
	}

	// 生成唯一文件名, 保留扩展名
	ext := filepath.Ext(file.Filename)
	if ext == "" {
		ext = "." + mediaType
	}
	fileName := fmt.Sprintf("%s%s", uuid.New().String(), ext)

	// 上传目录
	uploadDir := "./uploads"
	if err := os.MkdirAll(uploadDir, 0755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create upload dir: " + err.Error()})
		return
	}

	dst := filepath.Join(uploadDir, fileName)
	if err := c.SaveUploadedFile(file, dst); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save file: " + err.Error()})
		return
	}

	// P1: 懒清理过期 upload (1/20 概率触发, 避免每次都遍历目录)
	if h.shouldRunCleanup() {
		go h.cleanupOldUploads(24 * time.Hour) // 保留 24h
	}

	c.JSON(http.StatusOK, gin.H{
		"url":      "/api/v1/chat/uploads/" + fileName,
		"type":     mediaType,
		"size":     file.Size,
		"name":     file.Filename,
		"media_id": fileName, // 用于后续 chat 引用
	})
}

// cleanupState 防止多个并发 upload 同时触发 cleanup
var (
	cleanupMu       sync.Mutex
	lastCleanupTime time.Time
)

// shouldRunCleanup 控制 cleanup 频率: 5 分钟内最多跑一次.
func (h *ChatStreamHandler) shouldRunCleanup() bool {
	cleanupMu.Lock()
	defer cleanupMu.Unlock()
	if time.Since(lastCleanupTime) < 5*time.Minute {
		return false
	}
	lastCleanupTime = time.Now()
	return true
}

// cleanupOldUploads 清理 uploads 目录中超过 maxAge 的旧文件.
// 性能优化: 用 Readdirnames 一次性列出, 而不是 ReadDir (节省 stat).
func (h *ChatStreamHandler) cleanupOldUploads(maxAge time.Duration) {
	uploadDir := "./uploads"
	if h.cfg != nil && h.cfg.Export.Dir != "" {
		// 复用 export 目录配置 (一般不会复用, 但保持灵活)
	}
	entries, err := os.ReadDir(uploadDir)
	if err != nil {
		h.logger.Warn("cleanup uploads: read dir failed", "error", err)
		return
	}
	now := time.Now()
	cleaned := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > maxAge {
			fp := filepath.Join(uploadDir, e.Name())
			if err := os.Remove(fp); err == nil {
				cleaned++
			}
		}
	}
	if cleaned > 0 {
		h.logger.Info("upload cleanup done", "files_removed", cleaned, "max_age", maxAge.String())
	}
}

// HandleUploadServe 提供已上传文件的访问.
// GET /api/v1/chat/uploads/:filename
func (h *ChatStreamHandler) HandleUploadServe(c *gin.Context) {
	fileName := c.Param("filename")
	if fileName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "filename required"})
		return
	}
	// 防止路径穿越
	if strings.Contains(fileName, "..") || strings.Contains(fileName, "/") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid filename"})
		return
	}
	uploadDir := "./uploads"
	fp := filepath.Join(uploadDir, fileName)
	if _, err := os.Stat(fp); os.IsNotExist(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "file not found"})
		return
	}
	// 推断 content-type
	ext := strings.ToLower(filepath.Ext(fileName))
	var contentType string
	switch ext {
	case ".jpg", ".jpeg":
		contentType = "image/jpeg"
	case ".png":
		contentType = "image/png"
	case ".gif":
		contentType = "image/gif"
	case ".webp":
		contentType = "image/webp"
	case ".mp4":
		contentType = "video/mp4"
	case ".webm":
		contentType = "video/webm"
	default:
		contentType = "application/octet-stream"
	}
	c.Header("Content-Type", contentType)
	c.File(fp)
}
