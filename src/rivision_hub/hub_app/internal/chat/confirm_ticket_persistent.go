/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    confirm_ticket_persistent.go
 * @Brief     :    基于 SQLite 的确认票据存储 (G-19).
 *
 * @为什么需要 (G-19) ★
 *
 *	内存版 ConfirmTicketStore 的两个硬限制:
 *	  1. Hub 重启 ⇒ 所有在途票据丢失
//	     ⇒ 用户点"确认"收到"确认凭证无效" ⇒ 确认流程在重启时必然失败.
//	  2. 多副本部署 ⇒ 签票与消费落在不同实例
//	     ⇒ 票据查不到 ⇒ 确认 100% 失败.
//
//	⇒ 落库. 与 Effect Ledger 同构.
//
// @设计: **薄适配器** ★
//
//	本类型**不重新实现**校验逻辑, 只是把内存版的调用形态翻译成
//	TicketDAO 的调用形态. 校验语义 (错误类型、scope 容忍、args 绑定)
//	由 storage 层实现, 与内存版共用 TicketScopeMatches.
//
//	⇒ 这样做的收益: 两条后端返回**同名同义**的错误,
//	  上层 (DirectInvokeGate / executeConfirmedCalls) 无需区分后端.
//----------------------------------------------------------------------------
*/

package chat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// PersistentTicketStore 是基于 TicketDAO 的确认票据存储.
//
// ★ 线程安全: ChatRouter 是单例且被多请求并发调用.
type PersistentTicketStore struct {
	dao TicketDAO
	ttl time.Duration
	// now 可注入 (便于测试).
	now func() time.Time
	// mu 只保护 now 的替换 (生产中不变).
	mu sync.RWMutex
}

// NewPersistentTicketStore 创建持久化票据存储.
//
// ★ dao 为 nil ⇒ 返回 nil, 调用方回退到内存版 (行为与老版本一致).
func NewPersistentTicketStore(dao TicketDAO, ttl time.Duration, logger *slog.Logger) *PersistentTicketStore {
	if dao == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = DefaultConfirmTicketTTL
	}
	return &PersistentTicketStore{
		dao: dao,
		ttl: ttl,
		now: time.Now,
	}
}

// ArgsHashOf 暴露参数哈希 (供持久化后端复用同一套绑定语义).
func ArgsHashOf(args map[string]any) string { return ArgsHash(args) }

// Issue 签发一张票据 (落库).
func (s *PersistentTicketStore) Issue(agent string, args map[string]any, sessionID, userID string) (string, error) {
	if s == nil || s.dao == nil {
		return "", ErrTicketNotFound
	}
	// ★ 随机源必须是 crypto/rand (同内存版: 可预测的 token 等于没修).
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("issue confirm ticket: %w", err)
	}
	token := hex.EncodeToString(raw)

	s.mu.RLock()
	now := s.now()
	ttl := s.ttl
	s.mu.RUnlock()

	t := &ConfirmTicket{
		Token:     token,
		Agent:     agent,
		ArgsHash:  ArgsHash(args),
		SessionID: sessionID,
		UserID:    userID,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
	}
	if err := s.dao.Issue(context.Background(), t); err != nil {
		return "", fmt.Errorf("issue confirm ticket: %w", err)
	}
	return token, nil
}

// Validate 校验票据 (不消费).
func (s *PersistentTicketStore) Validate(token, agent string, args map[string]any, sessionID, userID string) error {
	if s == nil || s.dao == nil {
		return ErrTicketNotFound
	}
	if token == "" {
		return ErrTicketNotFound
	}
	s.mu.RLock()
	now := s.now()
	s.mu.RUnlock()

	t, err := s.dao.Get(context.Background(), token)
	if err != nil {
		// ★ fail-closed: 查询出错 ⇒ 拒绝 (不能因为读不到就放行).
		return fmt.Errorf("validate ticket: %w", err)
	}
	if t == nil {
		return ErrTicketNotFound
	}
	if t.Consumed {
		return ErrTicketConsumed
	}
	if now.After(t.ExpiresAt) {
		return ErrTicketExpired
	}
	if t.Agent != agent {
		return fmt.Errorf("%w: agent=%q want=%q", ErrTicketArgsMismatch, agent, t.Agent)
	}
	if t.ArgsHash != ArgsHash(args) {
		return ErrTicketArgsMismatch
	}
	if !TicketScopeMatches(t.SessionID, t.UserID, sessionID, userID) {
		return ErrTicketScopeMismatch
	}
	return nil
}

// Consume 校验并**原子消费**票据.
//
// ★ 一次性语义由后端的原子 UPDATE 保证 (见 ConfirmTicketDAO.Consume).
func (s *PersistentTicketStore) Consume(token, agent string, args map[string]any, sessionID, userID string) error {
	if s == nil || s.dao == nil {
		return ErrTicketNotFound
	}
	if token == "" {
		return ErrTicketNotFound
	}
	s.mu.RLock()
	now := s.now()
	s.mu.RUnlock()

	_, err := s.dao.Consume(context.Background(), TicketConsumeRequest{
		Token:     token,
		Agent:     agent,
		ArgsHash:  ArgsHash(args),
		SessionID: sessionID,
		UserID:    userID,
		Now:       now,
	})
	return err
}

// Len 返回票据数 (供测试/监控).
//
// ★ 持久化后端无法廉价地统计 ⇒ 返回 -1 表示"未知".
func (s *PersistentTicketStore) Len() int { return -1 }

// VerifyConfirmedToolCall 校验"已确认的直执行调用" (票据 + 必须是危险操作).
//
// ★ 与内存版完全同构 (见 ConfirmTicketStore.VerifyConfirmedToolCall):
//
//	防线 1: 票据真实存在且未被消费/过期, 且绑定当前 agent+args+session+user.
//	防线 2: 必须是**真的**危险操作.
//
// ★ 防线 2 不可省: 否则攻击者可以用一张"忽略告警"的合法票据
//
//	去执行"删除用户".
func (s *PersistentTicketStore) VerifyConfirmedToolCall(c ConfirmedToolCall, sessionID, userID string) error {
	if err := s.Validate(c.ConfirmKey, c.AgentName, c.Args, sessionID, userID); err != nil {
		return err
	}
	if CheckDangerous(c.AgentName, c.Args) == nil {
		return fmt.Errorf("%w: agent=%q action=%v",
			ErrNotDangerousAction, c.AgentName, c.Args["action"])
	}
	return nil
}

// GC 清理过期票据.
func (s *PersistentTicketStore) GC() (int64, error) {
	if s == nil || s.dao == nil {
		return 0, nil
	}
	s.mu.RLock()
	now := s.now()
	s.mu.RUnlock()
	return s.dao.GC(context.Background(), now)
}

// compile-time: 持久化版与内存版暴露**同名方法**, 上层可互换.
var (
	_ interface {
		Issue(agent string, args map[string]any, sessionID, userID string) (string, error)
		Validate(token, agent string, args map[string]any, sessionID, userID string) error
		Consume(token, agent string, args map[string]any, sessionID, userID string) error
	} = (*PersistentTicketStore)(nil)
	_ interface {
		Issue(agent string, args map[string]any, sessionID, userID string) (string, error)
		Validate(token, agent string, args map[string]any, sessionID, userID string) error
		Consume(token, agent string, args map[string]any, sessionID, userID string) error
	} = (*ConfirmTicketStore)(nil)
)
