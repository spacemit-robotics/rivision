/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    session.go
 * @Brief     :    Chat Session management - in-memory session state and
 *                  persistence helpers for ChatRouter. Session data model
 *                  aligned with spec.md §7.1.
 * @History   :
 *    2026-10-10 Initial: Session management + SQLite persistence helpers
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rivision/rivision_hub/hub_app/internal/grounding"
)

// Session 是多轮对话的上下文 (spec.md §7.1).
//
// 设计要点:
//   - ID: 唯一标识, UUID 格式
//   - UserID: 所属用户
//   - CameraIDs / TimeRange: 上下文过滤器 (跨 Agent 共享)
//   - Messages: 对话历史 (含 user/assistant/tool 三种 role)
//   - Metadata: 跨 Agent 共享状态 (Agent 间数据传递)
//   - CreatedAt / UpdatedAt: 持久化时间戳
type Session struct {
	ID        string         `json:"id"`                   // UUID
	UserID    string         `json:"user_id"`              // 用户 ID
	UserRole  string         `json:"user_role,omitempty"`  // P0: 角色
	Username  string         `json:"username,omitempty"`   // P0: 用户名
	CameraIDs []string       `json:"camera_ids,omitempty"` // 摄像头范围
	TimeRange *TimeRange     `json:"time_range,omitempty"` // 时间范围
	Messages  []Message      `json:"messages"`             // 对话历史
	Metadata  map[string]any `json:"metadata,omitempty"`   // 跨 Agent 共享状态
	// Evidences 是本会话累积的**可溯源证据** (v2.0 WP4).
	//
	// ★ 为什么累积在 Session 而不是单轮变量:
	//	多轮对话里用户会追问"刚才那个事件呢?" ——
	//	此时前一轮的证据仍是合法依据. 逐轮丢弃会让追问失去依据,
	//	迫使模型重新检索 (慢) 或凭空回忆 (不可信).
	//
	// ★ 只存**结构化**证据 (有 id + title/summary), 不存模型的转述.
	Evidences []grounding.Evidence `json:"evidences,omitempty"`
	CreatedAt time.Time            `json:"created_at"` // 创建时间
	UpdatedAt time.Time            `json:"updated_at"` // 更新时间
	mu        sync.RWMutex         // 保护并发访问
}

// AddEvidence 累积证据 (按 ID 去重, 保留首次出现的).
//
// ★ 为什么按 ID 去重:
//
//	同一证据被多个 agent 命中时只应注入一次.
//	重复注入既浪费 token, 又会让模型误以为"有两件事".
func (s *Session) AddEvidence(evs ...grounding.Evidence) {
	if s == nil || len(evs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool, len(s.Evidences))
	for _, e := range s.Evidences {
		seen[e.ID] = true
	}
	for _, e := range evs {
		if e.ID == "" || seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		s.Evidences = append(s.Evidences, e)
	}
}

// EvidenceSet 返回本会话的证据集合.
//
// ★ 返回拷贝而非内部切片: 避免调用方误改会话状态.
func (s *Session) EvidenceSet() *grounding.Set {
	if s == nil {
		return grounding.NewSet(nil)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return grounding.NewSet(s.Evidences)
}

// Message 是单条对话消息 (spec.md §7.1).
type Message struct {
	Role       string        `json:"role"`              // user / assistant / tool
	Content    string        `json:"content,omitempty"` // 文本内容
	ToolCalls  []ToolCallMsg `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"` // tool 时填 agent name
	Timestamp  time.Time     `json:"timestamp"`      // 消息时间
	// ★ P0 FIX (2026-10-15, bug #history-missing-plugin): 存储 agent 原始 plugin 数据,
	//   用于历史加载时前端渲染 plugin 卡片 (SummaryCard, VideoClipList 等).
	//   实时 SSE 时 plugin 数据通过 channel 推送前端, 但未持久化; 本字段解决历史加载丢数据.
	Plugins []map[string]any `json:"plugins,omitempty"`
}

// ToolCallMsg 是 LLM 决策的 tool_calls (spec.md §7.1).
type ToolCallMsg struct {
	ID     string         `json:"id"`               // tool_call ID
	Name   string         `json:"name"`             // Agent 名称
	Args   map[string]any `json:"args"`             // 调用参数
	Result any            `json:"result,omitempty"` // 执行结果 (P0-13: 改为 any 兼容 string/[]any)
}

// === Session 构造与操作 ===

// NewSession 构造一个新 Session.
func NewSession(userID string) *Session {
	now := time.Now().UTC()
	return &Session{
		ID:        uuid.New().String(),
		UserID:    userID,
		CameraIDs: []string{},
		Messages:  []Message{},
		Metadata:  make(map[string]any),
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// AddUserMessage 添加用户消息.
func (s *Session) AddUserMessage(content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = append(s.Messages, Message{
		Role:      "user",
		Content:   content,
		Timestamp: time.Now().UTC(),
	})
	s.UpdatedAt = time.Now().UTC()
}

// AddAssistantMessage 添加助手消息.
func (s *Session) AddAssistantMessage(content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = append(s.Messages, Message{
		Role:      "assistant",
		Content:   content,
		Timestamp: time.Now().UTC(),
	})
	s.UpdatedAt = time.Now().UTC()
}

// AddToolMessage 添加工具调用记录 (含结果).
// P0 FIX (2026-10-13, bug #llm-400-no-content): result 现在支持 string 和 []any 两种形式.
// tool 消息的 Content 字段必须非空, 否则 llama-server 返回 400:
//
//	"All non-assistant messages must contain 'content'"
//
// ★★★ P0 FIX (2026-10-23, bug #session-poisoning-orphan-tool):
//
//	孤儿 tool 消息 (orphaned tool message) —— 会话投毒的根因之一.
//
//	OpenAI tool-calling 协议要求消息序列必须是:
//	    assistant (携带 tool_calls)
//	    tool      (tool_call_id 指向上面的 tool_call)
//	    assistant (最终回答)
//
//	之前的问题:
//	  1. router.go 只在 textContent != "" 时才 AddAssistantMessage, 且该消息
//	     **从不携带 tool_calls**.
//	  2. AddToolMessage 里"找到最后一个 assistant 消息, 添加 tool_calls"
//	     这个分支要求上一条消息 role == "assistant".
//	     但 tool 调用路径下, 上一条是 user (中间没有 assistant),
//	     所以 tool_calls **根本没挂上**.
//	  3. 然后仍然 append 了一条独立的 role="tool" 消息.
//
//	结果落库序列变成:
//	    user      ("@事件摘要 执行")
//	    tool      (tool_call_id=X)   ← ❌ 前面没有带 tool_calls 的 assistant
//	    user      ("你是什么模型")
//
//	后果: 后续每一轮都带着这条坏历史.
//	llama-server 侧表现为 tool 消息找不到对应的 tool_call,
//	小模型 (0.6B) 更是容易因此跑偏或反复请求调用工具 →
//	首 token 迟迟不返回 → 前端 SSE 读失败 → "Error in input stream".
//
//	修复: 保证"带 tool_calls 的 assistant 消息"一定存在.
//	  - 若上一条不是 assistant, 就在 tool 消息**之前**补一条 assistant 消息,
//	    它携带本次的 tool_calls (这是协议要求的形态).
//	  - 若上一条是 assistant, 直接把 tool_calls 挂上去 (原有行为).
//
//	这样保证: 每条 role="tool" 消息都能对应到一条 assistant.tool_calls.
func (s *Session) AddToolMessage(toolCall llmToolCall, result any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	argsMap := make(map[string]any)
	if toolCall.ArgsJSON != "" {
		_ = json.Unmarshal([]byte(toolCall.ArgsJSON), &argsMap)
	}

	// 把 result 转为字符串 (作为 tool 消息的 content)
	var content string
	switch v := result.(type) {
	case string:
		content = v
	case []any:
		if b, err := json.Marshal(v); err == nil {
			content = string(b)
		}
	default:
		if b, err := json.Marshal(v); err == nil {
			content = string(b)
		}
	}

	// ★ P0 FIX (2026-10-22, bug #session-poisoning-empty-tool):
	//   agent 无结构化输出时 content 为 "", 落库后每次 buildMessages 都会把
	//   role=tool + content="" 发给 llama-server → HTTP 400 → 后续 HistoryWindow
	//   内的所有自然语言请求全部失败. 在写入点兜底为 "{}".
	if strings.TrimSpace(content) == "" {
		content = "{}"
	}

	tc := ToolCallMsg{
		ID:     toolCall.ID,
		Name:   toolCall.Name,
		Args:   argsMap,
		Result: result,
	}

	// ★ P0 FIX (2026-10-23, bug #session-poisoning-orphan-tool):
	//   保证带 tool_calls 的 assistant 消息存在 (协议要求).
	//
	//   情况 1: 上一条已是 assistant → 直接挂 tool_calls (原有行为)
	//   情况 2: 上一条不是 assistant (通常是 user) → 先补一条 assistant 消息,
	//           携带本次的 tool_calls, 再追加 tool 消息.
	//
	//   ⚠️ 补的 assistant 消息 Content 为空字符串是**合法的**
	//      (OpenAI 允许 assistant 消息无 content, 只要有 tool_calls).
	//      但 buildMessages 发送前会把非 assistant 的空 content 兜底为 "{}",
	//      assistant 的空 content 会被 omitempty 省略 —— 符合协议.
	if len(s.Messages) > 0 && s.Messages[len(s.Messages)-1].Role == "assistant" {
		s.Messages[len(s.Messages)-1].ToolCalls = append(s.Messages[len(s.Messages)-1].ToolCalls, tc)
	} else {
		// 情况 2: 补一条 assistant 消息承载 tool_calls
		s.Messages = append(s.Messages, Message{
			Role:      "assistant",
			Content:   "",
			ToolCalls: []ToolCallMsg{tc},
			Timestamp: time.Now().UTC(),
		})
	}

	// 添加独立的 tool 消息 (role=tool)
	s.Messages = append(s.Messages, Message{
		Role:       "tool",
		Content:    content, // ★ 必须非空, 否则 llama-server 400
		ToolCallID: toolCall.ID,
		Name:       toolCall.Name,
		Timestamp:  time.Now().UTC(),
	})

	s.UpdatedAt = time.Now().UTC()
}

// AddPlugins 将 agent 原始 plugin 数据写入最近一个 tool 消息.
// ★ P0 FIX (2026-10-15, bug #history-missing-plugin):
//
//	router 在 agent 执行完后, 调用此方法将完整 plugin 数据 (含 description) 写入 tool 消息.
//	后续 GET /sessions/:id/messages 会返回这些 plugins, 前端 loadSession 才能渲染插件卡片.
//	agentResults 是 []any, 内部过滤出 map[string]any 类型的条目.
func (s *Session) AddPlugins(toolCallID string, agentResults []any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(agentResults) == 0 {
		return
	}

	// 过滤并转换: []any → []map[string]any
	plugins := make([]map[string]any, 0, len(agentResults))
	for _, raw := range agentResults {
		if p, ok := raw.(map[string]any); ok {
			plugins = append(plugins, p)
		}
	}
	if len(plugins) == 0 {
		return
	}

	// 遍历找最后一个 role=tool 且 ID 匹配的 message, 写入 Plugins
	for i := len(s.Messages) - 1; i >= 0; i-- {
		if s.Messages[i].Role == "tool" && s.Messages[i].ToolCallID == toolCallID {
			s.Messages[i].Plugins = plugins
			return
		}
	}
}

// llmToolCall 是 LLM 层的 ToolCall (避免 import cycle).
type llmToolCall struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ArgsJSON string `json:"arguments"` // JSON string
}

// SetMetadata 设置跨 Agent 共享状态.
func (s *Session) SetMetadata(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Metadata == nil {
		s.Metadata = make(map[string]any)
	}
	s.Metadata[key] = value
}

// GetMetadata 获取跨 Agent 共享状态.
func (s *Session) GetMetadata(key string) (any, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.Metadata[key]
	return v, ok
}

// ClearMetadataWithPrefix 删除所有以 prefix 开头的 metadata key, 返回删除个数.
//
// ★ P0 FIX (2026-10-22, bug #stale-agent-text-flag-blank-answer):
//
//	"_agent_text_emitted:<agent>" 是**单轮语义**的瞬时信号 (本轮该 agent 是否
//	已发过 text_delta), 但之前写入后从不清理:
//	  1) 会随 Session 一起落库 (chat_sessions.metadata), 进程重启后依然存在;
//	  2) 下一轮/下一次请求读取时仍是 true → router 误判"Agent 已给用户总结",
//	     直接 skip LLM summary 并 return nil → 用户看到空气泡, 无任何报错.
//	本方法用于每轮开始时把这些瞬时 flag 清零.
func (s *Session) ClearMetadataWithPrefix(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k := range s.Metadata {
		if strings.HasPrefix(k, prefix) {
			delete(s.Metadata, k)
			n++
		}
	}
	return n
}

// MessageCount 返回消息总数.
func (s *Session) MessageCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.Messages)
}

// ===== 并发访问: 共享可变字段的加锁访问器 ============================
//
// ★ 为什么需要 (2026-10-30, G-16 同类 data race):
//
//	Session 是**进程内共享**的: SessionManager 按 session_id 复用同一个
//	*Session 对象. 同一会话的两个并发请求 (e.g. 前端重复提交 / SSE 重连
//	与普通请求同时在飞) 会拿到**同一个** sess 指针, 于是并发执行:
//
//	  goroutine A: sess.SetMetadata("_iter", 1)          ← 写 (持锁)
//	  goroutine B: for k, v := range sess.Metadata {...}  ← 读 (**不持锁**)
//
//	这是真 data race (Go race detector 会报), 且不只是"理论问题":
//	range 一个正在被并发写的 map 在 Go 里**可能直接 panic**
//	("concurrent map iteration and map write" 是 fatal error, 不可 recover).
//
//	因此所有跨 goroutine 触达的共享可变字段必须走加锁访问器.
//	三个字段的并发写者:
//	  - Metadata:  runChat 每轮写 "_iter" / "_agent_text_emitted:*"
//	  - CameraIDs: RunWithSink 写 (req.CameraIDs / 位置展开)
//	  - TimeRange: RunWithSink 写 (req.TimeRange)
//
//	读取方: executeToolCall (复制到 agentSess)、buildMessages、buildTools.

// MetadataSnapshot 返回 Metadata 的**快照副本** (加锁读取).
//
// ★ 为什么不返回原 map:
//
//	返回原 map 的话, 调用方在锁外遍历它仍会与并发写冲突.
//	必须复制一份, 让调用方在锁外安全遍历.
func (s *Session) MetadataSnapshot() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Metadata == nil {
		return nil
	}
	out := make(map[string]any, len(s.Metadata))
	for k, v := range s.Metadata {
		out[k] = v
	}
	return out
}

// CameraIDsSnapshot 返回 CameraIDs 的**快照副本** (加锁读取).
func (s *Session) CameraIDsSnapshot() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.CameraIDs) == 0 {
		return nil
	}
	out := make([]string, len(s.CameraIDs))
	copy(out, s.CameraIDs)
	return out
}

// TimeRangeSnapshot 返回 TimeRange 的**快照副本** (加锁读取).
func (s *Session) TimeRangeSnapshot() *TimeRange {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.TimeRange == nil {
		return nil
	}
	cp := *s.TimeRange
	return &cp
}

// SetCameraIDs 设置摄像头范围 (加锁写).
func (s *Session) SetCameraIDs(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.CameraIDs = ids
}

// SetTimeRange 设置时间范围 (加锁写).
func (s *Session) SetTimeRange(tr *TimeRange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TimeRange = tr
}

// UserRoleSnapshot 返回当前角色 (加锁读取).
//
// ★ 为什么需要: LoadOrCreateWithUser 在**复用**已有 Session 时会写
//
//	sess.UserRole (持锁), 而 executeToolCall / executeConfirmedCalls
//	并发读它 —— 不加锁 ⇒ 真 data race.
func (s *Session) UserRoleSnapshot() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.UserRole
}

// UserIDSnapshot 返回当前用户 ID (加锁读取).
func (s *Session) UserIDSnapshot() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.UserID
}

// UsernameSnapshot 返回当前用户名 (加锁读取).
func (s *Session) UsernameSnapshot() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Username
}

// Snapshot 返回会话上下文的整体快照 (加锁读取).
//
// 用于 agentSess 构造: 把 session 的上下文一次性安全地拷出来.
//
// ★ 注意: 不能用 `cp := *s` 整体拷贝 —— Session 内含 sync.RWMutex,
//
//	拷贝锁是 go vet 的错误 (copies lock value), 且拷贝出来的锁与原对象
//	毫无关系 (等于绕过加锁语义). 因此这里**逐字段**构造副本.
func (s *Session) Snapshot() *Session {
	s.mu.RLock()
	defer s.mu.RUnlock()

	cp := &Session{
		ID:        s.ID,
		UserID:    s.UserID,
		UserRole:  s.UserRole,
		Username:  s.Username,
		CreatedAt: s.CreatedAt,
		UpdatedAt: s.UpdatedAt,
	}
	// 复制可变容器, 避免调用方持有与本 Session 共享的底层数组/map.
	cp.CameraIDs = append([]string(nil), s.CameraIDs...)
	cp.Messages = append([]Message(nil), s.Messages...)
	if s.Metadata != nil {
		cp.Metadata = make(map[string]any, len(s.Metadata))
		for k, v := range s.Metadata {
			cp.Metadata[k] = v
		}
	}
	if s.TimeRange != nil {
		tr := *s.TimeRange
		cp.TimeRange = &tr
	}
	return cp
}

// === Session Manager (in-memory) ===

// SessionManager 管理所有活跃 Session.
//
// 线程安全: 所有操作都有锁保护.
// 设计要点:
//   - 内存缓存: 快速访问
//   - 可选持久化: 通过 DAO 接口 (internal/storage/chat_session.go)
//   - 过期清理: configurable TTL
type SessionManager struct {
	sessions map[string]*Session
	mu       sync.RWMutex
	logger   *slog.Logger
	ttl      time.Duration // Session 过期时间
	// P2.1: 持久化 DAO (可选, nil = 仅内存)
	dao SessionDAO
}

// SessionDAO is the persistence contract for ChatSessionManager.
// Implementations: storage.ChatSessionDAO
type SessionDAO interface {
	Upsert(sess *Session) error
	Get(id string) (*Session, error)
	// ★ P0 FIX (2026-10-16, bug #history-session-lost-on-restart):
	//   GetByUser 让 List 能从持久化层拉取历史 session, 解决重启后侧栏列表为空问题.
	GetByUser(userID string, limit, offset int) ([]*Session, error)
	Delete(id string) error
	// SaveAsync 异步保存 Session (用于 updateSession 重命名后持久化).
	SaveAsync(ctx context.Context, sess *Session, logger *slog.Logger)
}

// NewSessionManager 构造 SessionManager.
func NewSessionManager(logger *slog.Logger, ttl time.Duration) *SessionManager {
	if logger == nil {
		logger = slog.Default()
	}
	if ttl == 0 {
		ttl = 24 * time.Hour // 默认 24 小时过期
	}
	return &SessionManager{
		sessions: make(map[string]*Session),
		logger:   logger,
		ttl:      ttl,
	}
}

// WithDAO attaches a persistence DAO. P2.1: enables SQLite-backed chat sessions.
func (m *SessionManager) WithDAO(dao SessionDAO) *SessionManager {
	m.dao = dao
	return m
}

// GetDAO returns the attached SessionDAO (may be nil).
func (m *SessionManager) GetDAO() SessionDAO {
	return m.dao
}

// EnsurePersisted 保证 Session 已经落到持久层, 返回"该 session 是否可信地落库了".
//
// ★★★ G-19 配套修复 (2026-10-30, bug #confirm-ticket-dangling-after-restart) ★★★
//
//	★ 现象 (生产实测, 10.5.90.187):
//	  1) 直调危险操作 ⇒ 下发 confirm_key + session_id, 票据**已落库** ✅
//	  2) Hub 重启
//	  3) 带票据回传确认 ⇒ "确认凭证不属于当前会话, 请重新确认。" ❌
//	  ⇒ 票据是持久的, 但它绑定的 **session 不是** ⇒ 重启后必然失配.
//
//	★ 根因:
//	  票据绑定 sessionID (安全要求: 防止票据被复制到别的会话里重放).
//	  而**直调路径** (/agents/:name/invoke) 从不持久化 session:
//	    - chat 路径: router.go 的 `defer r.saveSession(sess)` 会落库 ✅
//	    - 直调路径: 只在内存里建 session, 从不调 Save ⇒ 重启即丢 ❌
//	  ⇒ 票据成了"悬空票据" (token 在, session 没了).
//
//	★ 修复:
//	  签发票据**之前**先确保 session 落库.
//	  落库失败 ⇒ 返回 false ⇒ 上层**拒绝签票** (fail-closed).
//	  (退化成"签了票但确认不了" = 用户点了确认却没反应, 比直接报错更糟.)
//
//	★ 为什么不在"创建 session 时"就落库:
//	  那会让**每一个**直调请求 (哪怕是只读操作) 都产生一行空 session
//	  ⇒ 污染用户侧栏 (侧栏会显示一堆"新对话").
//	  ⇒ 改为**按需**落库: 只在真的要签发票据 (危险操作) 时才落.
func (m *SessionManager) EnsurePersisted(sess *Session) bool {
	if sess == nil {
		return false
	}
	dao := m.dao
	if dao == nil {
		// 没有持久层 ⇒ 无所谓"重启后还在", 视为可信 (纯内存部署).
		return true
	}
	// ★ 用 Snapshot 而非直接引用: 避免与并发的 Session 写入产生 data race.
	snap := sess.Snapshot()
	if err := dao.Upsert(snap); err != nil {
		m.logger.Error("ensure session persisted failed",
			"session_id", snap.ID, "user_id", snap.UserID, "error", err)
		return false
	}
	return true
}

// LoadOrCreate 加载或创建 Session.
func (m *SessionManager) LoadOrCreate(sessionID, userID string) (*Session, error) {
	return m.LoadOrCreateWithUser(sessionID, userID, "", "")
}

// LoadOrCreateWithUser 是 P0 扩展, 携带角色和用户名, 用于权限/审计.
// 如果 sessionID 为空字符串或 "null", 视为"不指定", 创建新 Session.
// 这允许前端在未指定 session_id 时创建新 Session, 而在指定时复用已有 Session.
//
// ★ P0 FIX (2026-10-16, bug #history-session-lost-on-restart):
//
//	之前: 只查内存 m.sessions, 重启后历史 session 全部失效 → 切换历史对话时无响应.
//	现在: 先查内存 (快路径), miss 则查 DAO (慢路径), 仍然 miss 才创建.
//	保证: 用户在历史对话中发消息 → 一定能找到原 session, 续接成功.
func (m *SessionManager) LoadOrCreateWithUser(sessionID, userID, role, username string) (*Session, error) {
	// 1) 已有 Session: 仅在 sessionID 非空且非 "null" 字符串时复用
	if sessionID != "" && sessionID != "null" {
		// 1a) 快速路径: 内存命中
		m.mu.RLock()
		sess, ok := m.sessions[sessionID]
		m.mu.RUnlock()
		if ok {
			sess.mu.Lock()
			if role != "" {
				sess.UserRole = role
			}
			if username != "" {
				sess.Username = username
			}
			sess.UpdatedAt = time.Now().UTC()
			sess.mu.Unlock()
			return sess, nil
		}
		// 1b) 慢速路径: 内存 miss, 查 DAO (用于重启/迁移场景)
		if m.dao != nil {
			persisted, err := m.dao.Get(sessionID)
			if err == nil && persisted != nil {
				// 验证 user 匹配 (防止 user A 访问 user B 的 session)
				if persisted.UserID != "" && persisted.UserID != userID {
					m.logger.Warn("session user mismatch, creating new",
						"session_id", sessionID,
						"expected_user", persisted.UserID,
						"actual_user", userID)
					// 不返回原 session, 落到下面创建新 session
				} else {
					// 恢复成功: 注入内存并更新 role/username
					if role != "" {
						persisted.UserRole = role
					}
					if username != "" {
						persisted.Username = username
					}
					persisted.UpdatedAt = time.Now().UTC()
					m.mu.Lock()
					m.sessions[persisted.ID] = persisted
					m.mu.Unlock()
					m.logger.Info("session restored from DAO",
						"session_id", persisted.ID, "user_id", userID,
						"messages", len(persisted.Messages))
					return persisted, nil
				}
			} else if err != nil {
				m.logger.Warn("DAO Get failed, falling through to create",
					"session_id", sessionID, "error", err)
			}
		}
	}

	// 2) 创建新 Session
	m.mu.Lock()
	defer m.mu.Unlock()
	// 双检查: 进入临界区后, 可能其他 goroutine 刚创建过 (防止并发重复创建)
	if sessionID != "" && sessionID != "null" {
		if sess, ok := m.sessions[sessionID]; ok {
			return sess, nil
		}
	}
	sess := NewSession(userID)
	sess.UserRole = role
	sess.Username = username
	m.sessions[sess.ID] = sess
	m.logger.Info("session created", "session_id", sess.ID, "user_id", userID, "role", role)
	return sess, nil
}

// Get 获取 Session.
//
// ★ P0 FIX (2026-10-16, bug #history-session-lost-on-restart):
//
//	之前: 只查内存, 重启后返回 not found.
//	现在: 内存 miss 时查 DAO, 命中后回填到内存, 保证历史 session 始终可达.
func (m *SessionManager) Get(sessionID string) (*Session, bool) {
	m.mu.RLock()
	sess, ok := m.sessions[sessionID]
	m.mu.RUnlock()
	if ok {
		return sess, true
	}
	// 慢路径: 查 DAO
	if m.dao != nil {
		persisted, err := m.dao.Get(sessionID)
		if err == nil && persisted != nil {
			m.mu.Lock()
			m.sessions[persisted.ID] = persisted
			m.mu.Unlock()
			m.logger.Debug("session loaded from DAO", "session_id", persisted.ID)
			return persisted, true
		}
	}
	return nil, false
}

// Save 持久化 Session 到 DAO (如果配置了).
// P2.1: 用于在 chat 流程完成后将 session 状态写入 SQLite.
func (m *SessionManager) Save(sess *Session) error {
	if m.dao == nil {
		return nil
	}
	return m.dao.Upsert(sess)
}

// Delete 删除 Session.
func (m *SessionManager) Delete(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[sessionID]; ok {
		delete(m.sessions, sessionID)
		// 同步删除持久化记录
		if m.dao != nil {
			_ = m.dao.Delete(sessionID)
		}
		m.logger.Info("session deleted", "session_id", sessionID)
		return true
	}
	return false
}

// List 列出用户的所有 Session.
//
// ★ P0 FIX (2026-10-16, bug #history-session-lost-on-restart):
//
//	之前: 只查内存, 重启后侧栏历史对话列表为空.
//	现在: 内存结果 + DAO 结果合并去重, 保证完整列表.
//	限制: 只从 DAO 拉前 100 条最新, 避免大数据量 (前端侧栏本来就只显示前 50).
func (m *SessionManager) List(userID string) []*Session {
	m.mu.RLock()
	var result []*Session
	for _, sess := range m.sessions {
		if sess.UserID == userID {
			result = append(result, sess)
		}
	}
	m.mu.RUnlock()

	// 慢路径: 合并 DAO 中持久化的 session (防止内存丢失的)
	if m.dao != nil {
		persisted, err := m.dao.GetByUser(userID, 100, 0)
		if err == nil {
			seen := make(map[string]bool, len(result))
			for _, s := range result {
				seen[s.ID] = true
			}
			for _, p := range persisted {
				if !seen[p.ID] {
					// 回填到内存
					m.mu.Lock()
					m.sessions[p.ID] = p
					m.mu.Unlock()
					result = append(result, p)
				}
			}
		} else {
			m.logger.Warn("DAO GetByUser failed", "error", err)
		}
	}
	return result
}

// ListAll 列出所有 Session.
func (m *SessionManager) ListAll() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := make([]*Session, 0, len(m.sessions))
	for _, sess := range m.sessions {
		result = append(result, sess)
	}
	return result
}

// Count 返回 Session 总数.
func (m *SessionManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// Cleanup 清理过期 Session.
func (m *SessionManager) Cleanup() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	var removed int
	for id, sess := range m.sessions {
		sess.mu.RLock()
		expired := now.Sub(sess.UpdatedAt) > m.ttl
		sess.mu.RUnlock()
		if expired {
			delete(m.sessions, id)
			removed++
		}
	}
	if removed > 0 {
		m.logger.Info("expired sessions cleaned up", "removed", removed, "remaining", len(m.sessions))
	}
	return removed
}

// === Session 序列化 ===

// ToJSON 把 Session 序列化为 JSON bytes.
func (s *Session) ToJSON() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return json.Marshal(s)
}

// FromJSON 从 JSON 反序列化为 Session.
func FromJSON(data []byte) (*Session, error) {
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return nil, fmt.Errorf("unmarshal session: %w", err)
	}
	return &sess, nil
}
