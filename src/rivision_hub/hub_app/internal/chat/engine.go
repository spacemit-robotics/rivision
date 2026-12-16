/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    engine.go
 * @Brief     :    ChatEngine - HTTP handler entry point that bridges the Gin HTTP
 *                  framework with ChatRouter, providing both sync and SSE streaming
 *                  response modes.
 * @History   :
 *    2026-10-10 Initial: ChatEngine with Handle/HandleStream methods
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// ChatEngine 是 Chat 模块的顶层抽象, 提供 HTTP handler 接口.
//
// 设计要点:
//   - ChatRouter: 多轮 LLM 决策核心
//   - SessionManager: 内存 + 持久化 Session 管理
//   - 提供 Handle() (同步) 和 HandleStream() (SSE) 两种调用方式
//   - 由 api 层 (chat_stream.go) 调用
//   - P0: 可选 UserValidator, 强校验 user 存在+enabled
//   - P2.1: 可选 SessionDAO, 持久化 chat sessions 到 SQLite
type ChatEngine struct {
	router   *ChatRouter
	sessions *SessionManager
	logger   *slog.Logger
	users    UserValidator // P0: optional, nil = skip
	audit    AuditRecorder // P2.3: optional, nil = skip
}

// AuditRecorder is the P2.3 contract for post-execute audit logging.
type AuditRecorder interface {
	Record(entry *AuditEntry) error
}

// AuditEntry is the audit log entry passed to AuditRecorder.
type AuditEntry struct {
	UserID     string
	Action     string
	TargetType string
	TargetID   string
	Args       map[string]any
	Result     string
	Ts         time.Time
}

// NewChatEngine 构造 ChatEngine.
//
// ★ P0 FIX (2026-10-16, bug #auto-agent-fail-v2): 默认注入 PreRouter.
//
//	之前: PreRouter 必须由外部调用 WithPreRouter 才生效. 任何忘记注入的入口
//	(测试 / 未来新增的 admin / SDK) 都会静默退化到 LLM 自由选 17 tools 的老问题.
//	现在: NewChatEngine 内部自动 new PreRouter 并注入, 保证生产路径的"必须存在".
//	外部仍可调用 WithPreRouter 覆盖默认实例 (用于 A/B 测试或自定义配置).
//
// ★ P0 FIX (2026-10-27, bug #max-iter-config-ignored):
//
//	修复前: 签名没有 cfg 参数, 内部写死 NewChatRouter(..., nil)
//	        ⇒ ChatRouterConfig.MaxIter 走 nil 分支, 恒为默认 5,
//	          配置文件的 [chat] max_iter 永远不生效 (静默失效).
//	修复: 把 cfg 提为**必填参数** (可为 nil = 默认).
//	      这样任何调用点都必须显式表态, 编译器强制, 不会再有"忘记接线".
//	      nil 语义 = 使用 ChatRouterConfig 的默认值 (5), 便于测试.
func NewChatEngine(
	cfg *ChatEngineConfig,
	registry *agent.Registry,
	llmMgr llm.ExtendedLLMManager,
	sessionTTL time.Duration,
	logger *slog.Logger,
) *ChatEngine {
	if logger == nil {
		logger = slog.Default()
	}
	if sessionTTL <= 0 && cfg != nil && cfg.SessionTTL > 0 {
		sessionTTL = cfg.SessionTTL
	}

	// ★ 把 cfg.MaxIter 真实接线到 ChatRouterConfig.
	routerCfg := &ChatRouterConfig{}
	if cfg != nil && cfg.MaxIter > 0 {
		routerCfg.MaxIter = cfg.MaxIter
	}

	sessionMgr := NewSessionManager(logger, sessionTTL)
	router := NewChatRouter(registry, llmMgr, sessionMgr, routerCfg)

	// ★ P0 FIX (2026-10-16, bug #auto-agent-fail-v2): 默认注入 PreRouter.
	//   防止 NewChatEngine 的 caller 忘记调用 WithPreRouter 而导致 PreRouter 失效.
	//   注: 内部注入的 PreRouter 用 nil conf, 走 DefaultPreRouterConfig
	//   (Enabled=true, threshold=0.6, LLM 兜底 60s —— 见 intent_router.go 的 P0 FIX 说明).
	defaultPreRouter := NewPreRouter(llmMgr, logger, nil)
	router.WithPreRouter(defaultPreRouter)

	return &ChatEngine{
		router:   router,
		sessions: sessionMgr,
		logger:   logger,
	}
}

// UserValidator is the P0 contract for validating users before chat execution.
// Implementations should return an error if the user is unknown or disabled.
type UserValidator interface {
	ValidateUserActive(userID string) error
}

// WithUserValidator attaches a UserValidator. P0: validates user_id before chat.
func (e *ChatEngine) WithUserValidator(v UserValidator) *ChatEngine {
	e.users = v
	return e
}

// WithSessionDAO attaches a SessionDAO. P2.1: persists chat sessions to SQLite.
func (e *ChatEngine) WithSessionDAO(dao SessionDAO) *ChatEngine {
	e.sessions.WithDAO(dao)
	return e
}

// WithAuditRecorder attaches an AuditRecorder. P2.3: logs agent actions to audit trail.
func (e *ChatEngine) WithAuditRecorder(ar AuditRecorder) *ChatEngine {
	e.audit = ar
	e.router.WithAuditRecorder(ar)
	return e
}

// WithPreRouter attaches a PreRouter for intent classification.
// This enables automatic agent routing for queries without explicit @mention.
//
// ★ P0 FIX (2026-10-16, bug #auto-agent-fail):
//
//	注入点: NewChatStreamHandler (生产路径) 会在 NewChatEngine 之后调用此方法,
//	确保真正的生产 ChatRouter 有意图路由能力.
//	注意: NewChatEngine 内部也已初始化一个 PreRouter (WithPreRouter 已调用),
//	此方法是让外部 caller 可以覆盖默认 PreRouter 配置.
func (e *ChatEngine) WithPreRouter(pr *PreRouter) *ChatEngine {
	e.router.WithPreRouter(pr)
	return e
}

// WithLocationResolver attaches a LocationResolver (方案 B, 2026-10-21).
//
// 用途: 前端传 "locations": ["前区"] 时展开成 CameraIDs, 下游 Agent 无需感知位置概念.
// 不注入时 locations 字段被忽略, 行为与老版本一致.
func (e *ChatEngine) WithLocationResolver(lr LocationResolver) *ChatEngine {
	e.router.WithLocationResolver(lr)
	return e
}

// WithAlertResolver attaches an AlertResolver (P2-2, 2026-10-26).
//
// 用途: 在弹确认框之前校验告警 ID 真实性 —— 避免用户被要求确认一个
// 不存在的告警 (实测: 无效 ID 原本照样弹确认框).
//
// 不注入时跳过校验, 行为与老版本一致.
func (e *ChatEngine) WithAlertResolver(ar AlertResolver) *ChatEngine {
	e.router.WithAlertResolver(ar)
	return e
}

// WithCancelRegistry attaches a CancelRegistry (P0, 2026-11-10).
//
// 用途: 支持 POST /api/v1/chat/cancel —— 用户点"停止"时定向取消
// 进行中的请求, 不依赖 TCP 断开.
//
// 不注入时不支持显式取消 (退化为仅靠客户端断开), 行为与老版本一致.
func (e *ChatEngine) WithCancelRegistry(cr CancelRegistry) *ChatEngine {
	e.router.WithCancelRegistry(cr)
	return e
}

// CancelRegistry 返回进行中请求的取消注册表 (可能为 nil).
//
// 供 API 层实现 POST /api/v1/chat/cancel 使用.
func (e *ChatEngine) CancelRegistry() CancelRegistry {
	return e.router.cancelRegistry()
}

// WithTicketStore attaches a TicketStore (G-19).
//
// 用途: 注入持久化确认票据后端 (SQLite) —— 解决 Hub 重启丢票与
// 多副本部署时签票/消费落在不同实例的问题.
//
// 不注入时保持进程内票据存储 (老行为).
func (e *ChatEngine) WithTicketStore(ts TicketStore) *ChatEngine {
	e.router.WithTicketStoreIface(ts)
	return e
}

// ChatEngineConfig 配置.
type ChatEngineConfig struct {
	// MaxIter 最大 LLM 决策轮次
	MaxIter int
	// SessionTTL Session 过期时间
	SessionTTL time.Duration
	// EnablePersistence 是否启用持久化 (需要 DAO)
	EnablePersistence bool
}

// Handle 处理同步 Chat 请求 (stream=false).
//
// 返回最终文本响应, 不发送中间事件.
func (e *ChatEngine) Handle(ctx context.Context, req *ChatRequest) (*SyncResponse, error) {
	startTime := time.Now()

	// 验证请求
	if err := req.Validate(); err != nil {
		return nil, fmt.Errorf("validate: %w", err)
	}

	// P0: 强校验 user 存在 + enabled (由 JWT 中间件注入的 user_id)
	if e.users != nil {
		if err := e.users.ValidateUserActive(req.UserID); err != nil {
			return nil, fmt.Errorf("user validation: %w", err)
		}
	}

	// ★ FIX (2026-10-29, bug #double-session + cross-request-state-lost):
	//
	//	Session 生命周期必须由 ChatRouter **独占**:
	//	  load → 上下文 (camera_ids / time_range) → AddUserMessage → 保存.
	//
	//	之前 engine 也自己 load/create + AddUserMessage, 同时制造两个独立缺陷:
	//	  1) engine 与 router 各自 LoadOrCreateWithUser("") → 各自生成**不同 UUID**.
	//	     客户端拿到的是 engine 那个 (对话内容为空), 真正带对话的是 router 那个 →
	//	     跨请求状态 (含渐进披露集合 _progressive_disclosed) 全部丢失.
	//	  2) 二者对**同一个** session 各 AddUserMessage 一次 →
	//	     当前 user 消息在历史里出现两遍 (小模型看到"用户问了两次" → 跑偏/重复).
	//
	//	现在: engine 不再建 session, 统一使用 router 解析出的 session_id.
	//	注意: 相机/时间上下文与 user 消息由 router 写入同一个 session, 行为不变.

	// 运行 ChatRouter
	var accumulatedText string
	var agentCalls []AgentCall

	// ★ FIX (2026-10-28, G-16 后续 race, bug #router-event-sink-shared):
	//
	//	旧实现把 sink 挂在 ChatRouter 单例上 (`e.router.SetEventSink(...)`),
	//	每个同步请求都会覆盖它 —— 并发请求互相污染 (data race +
	//	跨请求文本/Agent 调用串流), 而且 SSE 请求还会触发上一个同步请求
	//	遗留的 stale sink.
	//
	//	现在 sink 由 RunWithSink **按请求**传入, 生命周期等于单个请求,
	//	与其他请求完全隔离; 流式路径不传 sink, 因此不会误触发.
	//
	//	事件 sink 与 resp.Events 消费不重复计数: router 内部把 inner 事件
	//	用 sendTo 搬运到 events (不触发 sink), sink 只在事件产生处触发一次.
	sink := func(ev *ChatEvent) {
		switch ev.Type {
		case EventTextDelta:
			if p := ev.Payload; p != nil {
				if text, ok := p["text"].(string); ok {
					accumulatedText += text
				}
			}
		case EventAgentStart:
			if p := ev.Payload; p != nil {
				if args, ok := p["args"].(map[string]any); ok {
					agentCalls = append(agentCalls, AgentCall{
						Name: ev.AgentName,
						Args: args,
					})
				}
			}
		case EventAgentEnd:
			if len(agentCalls) > 0 {
				agentCalls[len(agentCalls)-1].DurationMs = 0 // TODO: 计算实际耗时
			}
		}
	}

	// 同步运行 (不启用流式)
	resp, err := e.router.RunWithSink(ctx, req, sink)
	if err != nil {
		return nil, fmt.Errorf("router run: %w", err)
	}

	// 消费事件 channel
	for ev := range resp.Events {
		e.logger.Debug("sync chat event", "type", ev.Type, "agent", ev.AgentName)
	}

	// 收集结果
	durationMs := time.Since(startTime).Milliseconds()

	// P2.1: 持久化 session.
	// router 内部已异步落库 (SaveAsync); 这里补一次同步保存,
	// 保证响应返回时历史已落库 (进程重启后仍可续接).
	if sess, ok := e.sessions.Get(resp.SessionID); ok {
		if err := e.sessions.Save(sess); err != nil {
			e.logger.Warn("session persist failed", "session_id", sess.ID, "error", err)
		}
	}

	return &SyncResponse{
		SessionID:  resp.SessionID,
		Text:       accumulatedText,
		AgentCalls: agentCalls,
		DurationMs: durationMs,
	}, nil
}

// HandleStream 处理流式 Chat 请求 (stream=true).
//
// 返回 ChatResponse 包含事件 channel.
// SSE handler 负责消费 channel 并发送 SSE 事件.
func (e *ChatEngine) HandleStream(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	// 验证请求
	if err := req.Validate(); err != nil {
		return nil, fmt.Errorf("validate: %w", err)
	}

	// P0: 强校验 user
	if e.users != nil {
		if err := e.users.ValidateUserActive(req.UserID); err != nil {
			return nil, fmt.Errorf("user validation: %w", err)
		}
	}

	// 运行 ChatRouter
	resp, err := e.router.Run(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("router run: %w", err)
	}

	return resp, nil
}

// GetSession 获取 Session.
func (e *ChatEngine) GetSession(sessionID string) (*Session, bool) {
	return e.sessions.Get(sessionID)
}

// ListSessions 列出用户的所有 Session.
func (e *ChatEngine) ListSessions(userID string) []*Session {
	return e.sessions.List(userID)
}

// DeleteSession 删除 Session.
func (e *ChatEngine) DeleteSession(sessionID string) bool {
	return e.sessions.Delete(sessionID)
}

// SessionCount 返回 Session 总数.
func (e *ChatEngine) SessionCount() int {
	return e.sessions.Count()
}

// CleanupSessions 清理过期 Session.
func (e *ChatEngine) CleanupSessions() int {
	return e.sessions.Cleanup()
}

// Router 返回底层 ChatRouter (供测试).
func (e *ChatEngine) Router() *ChatRouter {
	return e.router
}

// Sessions 返回底层 SessionManager (供测试).
func (e *ChatEngine) Sessions() *SessionManager {
	return e.sessions
}

// GetSessionDAO 返回 SessionDAO (可能为 nil, 如果未配置持久化).
func (e *ChatEngine) GetSessionDAO() SessionDAO {
	return e.sessions.GetDAO()
}
