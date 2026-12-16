/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    confirm_ticket.go
 * @Brief     :    危险操作确认票据 —— 服务端签发的随机、一次性、带 TTL 的凭证.
 * @History   :
 *    2026-10-30 Initial: v2.0 WP5 (审计断点 F6 的修复)
 *------------------------------------------------------------------------------
 */

package chat

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// 确认票据的错误类型.
var (
	// ErrTicketNotFound: 票据不存在 (从未签发过, 或是已被 GC 掉).
	ErrTicketNotFound = errors.New("confirm ticket not found")
	// ErrTicketExpired: 票据已过期.
	ErrTicketExpired = errors.New("confirm ticket expired")
	// ErrTicketConsumed: 票据已被使用过 (一次性语义).
	ErrTicketConsumed = errors.New("confirm ticket already consumed")
	// ErrTicketArgsMismatch: 票据绑定的参数与实际执行参数不一致.
	ErrTicketArgsMismatch = errors.New("confirm ticket args mismatch")
	// ErrTicketScopeMismatch: 票据绑定的会话/用户与当前请求不一致.
	ErrTicketScopeMismatch = errors.New("confirm ticket session/user mismatch")
)

// ConfirmTicket 是一次危险操作确认的凭证.
//
// ★ 为什么必须换成这种结构 (审计断点 F6 的根因):
//
//	旧实现 TokenForArgs 是 **公开确定性哈希**:
//
//	    token = sha256(agentName + ":" + canonicalJSON(args))[0:8]
//
//	它没有秘密: 任何能调用 Chat API 的客户端都能自己算出合法 token.
//	于是 "用户必须确认" 这条防线在协议层是**不存在的** ——
//	攻击者只要构造出同样的 args, 就能拿到一个"合法"的 key,
//	从而让任意危险操作通过 VerifyConfirmedToolCall.
//
//	旧代码的注释自己也承认了这一点:
//
//	    "攻击者可用任意 args 构造 key (因为 key 可自行计算)
//	     来执行任意 agent —— 那就等于绕过了整套 waterfall."
//
//	⇒ 修复方式: token 必须是**服务端签发**的**不可预测**随机值,
//	  并绑定 (agent, args, session, user) + TTL + 一次性.
type ConfirmTicket struct {
	// Token 是随机不可预测的凭证 (32 字节 hex).
	Token string
	// Agent 是被确认的 agent 名.
	Agent string
	// ArgsHash 是被确认参数的规范化哈希.
	ArgsHash string
	// SessionID / UserID 是签发时的会话与用户 (用于绑定).
	SessionID string
	UserID    string
	// ExpiresAt 是过期时间.
	ExpiresAt time.Time
	// Consumed 标记是否已被消费.
	Consumed bool
	// CreatedAt 是签发时间.
	CreatedAt time.Time
}

// TicketStore 是确认票据存储的公共接口.
//
// ★ G-19: 引入持久化后端后, 上层不应关心票据存在内存还是 SQLite.
//
//	内存版 (ConfirmTicketStore) 与持久化版 (PersistentTicketStore)
//	暴露**同名方法**且返回**同名同义**的错误 ⇒ 上层代码零改动.
//
// ★ 为什么消费必须原子:
//
//	校验与消费必须在**同一个原子步骤**内完成, 否则两个并发请求
//	可以同时通过校验 ⇒ 危险操作执行两次.
type TicketStore interface {
	// Issue 签发一张票据.
	Issue(agent string, args map[string]any, sessionID, userID string) (string, error)
	// Validate 校验票据 (不消费).
	Validate(token, agent string, args map[string]any, sessionID, userID string) error
	// Consume 校验并**原子消费**票据.
	Consume(token, agent string, args map[string]any, sessionID, userID string) error
	// VerifyConfirmedToolCall 校验"已确认的直执行调用" (票据 + 必须是危险操作).
	VerifyConfirmedToolCall(c ConfirmedToolCall, sessionID, userID string) error
}

// DefaultConfirmTicketTTL 是票据默认有效期.
//
// ★ 为什么是 5 分钟:
//
//	危险操作确认是"人看一眼然后点"的交互 —— 超过 5 分钟说明用户已经离开,
//	继续授权反而危险. 同时要给前端留出加载与点击的余量.
const DefaultConfirmTicketTTL = 5 * time.Minute

// ConfirmTicketStore 存储确认票据.
//
// ★ 线程安全: ChatRouter 是单例且被多请求并发调用.
// ★ 过期清理: 惰性清理 (签发/校验时顺带扫一遍) —— 不需要定时器.
type ConfirmTicketStore struct {
	mu      sync.Mutex
	tickets map[string]*ConfirmTicket
	ttl     time.Duration
	// now 可注入 (便于测试).
	now func() time.Time
}

// NewConfirmTicketStore 创建票据存储.
//
// ttl <= 0 ⇒ 用 DefaultConfirmTicketTTL.
func NewConfirmTicketStore(ttl time.Duration) *ConfirmTicketStore {
	if ttl <= 0 {
		ttl = DefaultConfirmTicketTTL
	}
	return &ConfirmTicketStore{
		tickets: make(map[string]*ConfirmTicket),
		ttl:     ttl,
		now:     time.Now,
	}
}

// ArgsHash 返回参数的规范化哈希 (用于票据与参数绑定).
//
// ★ 为什么要对 args 做哈希绑定:
//
//	票据必须**只**授权它被签发时的那份参数.
//	若只绑定 (agent, session), 攻击者拿到一个合法票据后可以替换 args
//	(如把 "忽略告警 a-1" 改成 "忽略告警 a-2") ⇒ 仍然是越权.
func ArgsHash(args map[string]any) string {
	canon, _ := json.Marshal(canonicalizeArgs(args))
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

// Issue 签发一张票据.
//
// ★ 随机源必须是 crypto/rand:
//
//	用 math/rand 或时间戳 ⇒ token 可预测 ⇒ 等于没修.
func (s *ConfirmTicketStore) Issue(agent string, args map[string]any, sessionID, userID string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("issue confirm ticket: %w", err)
	}
	token := hex.EncodeToString(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	now := s.now()
	s.tickets[token] = &ConfirmTicket{
		Token:     token,
		Agent:     agent,
		ArgsHash:  ArgsHash(args),
		SessionID: sessionID,
		UserID:    userID,
		ExpiresAt: now.Add(s.ttl),
		CreatedAt: now,
	}
	return token, nil
}

// Validate 校验票据 (不消费).
//
// ★ 校验顺序 (缺一不可):
//  1. 票据存在 (必须服务端签发过);
//  2. 未过期;
//  3. 未被消费;
//  4. agent 匹配;
//  5. args 哈希匹配 (绑定**具体**参数);
//  6. session/user 匹配 (票据不能跨会话/跨用户使用).
func (s *ConfirmTicketStore) Validate(token, agent string, args map[string]any, sessionID, userID string) error {
	if s == nil {
		return ErrTicketNotFound
	}
	if token == "" {
		return ErrTicketNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.tickets[token]
	if !ok {
		return ErrTicketNotFound
	}
	if t.Consumed {
		return ErrTicketConsumed
	}
	if s.now().After(t.ExpiresAt) {
		// 过期即删除 (避免占内存).
		delete(s.tickets, token)
		return ErrTicketExpired
	}
	if t.Agent != agent {
		return fmt.Errorf("%w: agent=%q want=%q", ErrTicketArgsMismatch, agent, t.Agent)
	}
	if t.ArgsHash != ArgsHash(args) {
		return ErrTicketArgsMismatch
	}
	// session/user 绑定.
	//
	// ★ 为什么要绑定:
	//	票据是"某个人在某次对话里对某个操作点了确认".
	//	若不绑定, 一个合法票据可以被复制到另一个会话/用户下使用
	//	(例如 XSS 抓包后重放给另一个用户).
	//
	// ★ 空值容忍: 签发时 session/user 为空 (老客户端未带), 则不校验该项.
	//
	// ★ G-19: 判定逻辑抽到包级 TicketScopeMatches, 与持久化后端
	//   (ConfirmTicketDAO.Consume) 共用同一实现 ⇒ 两处语义不会漂移.
	if !TicketScopeMatches(t.SessionID, t.UserID, sessionID, userID) {
		return ErrTicketScopeMismatch
	}
	return nil
}

// Consume 校验并**原子消费**票据.
//
// ★ 一次性语义是这里的核心:
//
//	校验与消费必须在**同一个锁内**完成,
//	否则两个并发请求可以同时通过校验 ⇒ 危险操作执行两次.
func (s *ConfirmTicketStore) Consume(token, agent string, args map[string]any, sessionID, userID string) error {
	if s == nil {
		return ErrTicketNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.tickets[token]
	if !ok {
		return ErrTicketNotFound
	}
	if t.Consumed {
		return ErrTicketConsumed
	}
	if s.now().After(t.ExpiresAt) {
		delete(s.tickets, token)
		return ErrTicketExpired
	}
	if t.Agent != agent {
		return fmt.Errorf("%w: agent=%q want=%q", ErrTicketArgsMismatch, agent, t.Agent)
	}
	if t.ArgsHash != ArgsHash(args) {
		return ErrTicketArgsMismatch
	}
	if t.SessionID != "" && sessionID != "" && t.SessionID != sessionID {
		return ErrTicketScopeMismatch
	}
	if t.UserID != "" && userID != "" && t.UserID != userID {
		return ErrTicketScopeMismatch
	}
	// ★ 消费: 置位 (不回滚).
	t.Consumed = true
	return nil
}

// gcLocked 清理过期票据 (调用方必须持锁).
func (s *ConfirmTicketStore) gcLocked() {
	now := s.now()
	for k, t := range s.tickets {
		if now.After(t.ExpiresAt) {
			delete(s.tickets, k)
		}
	}
}

// Len 返回当前票据数 (供测试/监控).
func (s *ConfirmTicketStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tickets)
}

// VerifyConfirmedToolCallTicket 校验"用户确认过的调用" (票据版).
//
// ★ 与旧的 VerifyConfirmedToolCall 的**根本区别**:
//
//	旧: key == TokenForArgs(agent, args) —— 公开可计算 ⇒ 无安全性.
//	新: key 必须是服务端签发、参数绑定、会话绑定、未过期、未消费的票据.
//
// 返回 nil ⇒ 校验通过.
func (s *ConfirmTicketStore) VerifyConfirmedToolCall(c ConfirmedToolCall, sessionID, userID string) error {
	// 防线 1: 票据必须真实存在且未被消费/过期, 且绑定当前 agent+args+session+user.
	if err := s.Validate(c.ConfirmKey, c.AgentName, c.Args, sessionID, userID); err != nil {
		return err
	}
	// 防线 2: 必须是**真的**危险操作.
	//
	//   少了这一条, 攻击者可以用一张**合法**票据去执行任意 agent
	//   (例如用"忽略告警"的票据去执行"删除用户").
	if CheckDangerous(c.AgentName, c.Args) == nil {
		return fmt.Errorf("%w: agent=%q action=%v",
			ErrNotDangerousAction, c.AgentName, c.Args["action"])
	}
	return nil
}
