/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    ticket_dao.go
 * @Brief     :    确认票据的持久化接口 (G-19).
 * @History   :
    10| *    2026-10-30 Initial: v2.0 WP6 — 票据持久化 (解决多实例/重启丢票)
 *------------------------------------------------------------------------------
*/

package chat

import (
	"context"
	"time"
)

// ★ 错误类型复用 confirm_ticket.go 中已有的定义 ★
//
//	ErrTicketNotFound / ErrTicketExpired / ErrTicketConsumed /
//	ErrTicketArgsMismatch / ErrTicketScopeMismatch
//
//	⇒ 持久化后端与内存后端返回**同名同义**的错误,
//	  上层 (DirectInvokeGate / executeConfirmedCalls) 无需区分后端.

// TicketConsumeRequest 是一次"校验并消费"的查询条件.
type TicketConsumeRequest struct {
	// Token 是待消费的票据凭证.
	Token string
	// Agent 是被确认的 agent 名.
	Agent string
	// ArgsHash 是被确认参数的规范化哈希.
	ArgsHash string
	// SessionID / UserID 是当前请求的会话与用户.
	SessionID string
	UserID    string
	// Now 是判定"是否过期"用的当前时间 (由调用方注入, 便于测试).
	Now time.Time
}

// TicketDAO 是确认票据的持久化后端.
//
// ★ 为什么需要它 (G-19) ★
//
//	原实现是进程内 map + sync.Mutex. 后果:
//	  1. Hub 重启 ⇒ 所有在途票据丢失 ⇒ 用户点"确认"收到"确认凭证无效".
//	  2. 多副本部署 ⇒ 第 1 次请求命中实例 A 签票, 第 2 次命中实例 B
//	     ⇒ 票据不存在 ⇒ 确认 100% 失败.
//
//	⇒ 票据必须落库 (与 Effect Ledger 同构 —— 后者本来就落 SQLite).
//
// ★ 接口放在 chat 包、实现在 storage 包 ★
//
//	与 SessionDAO / AlertResolver 完全同构: 避免 chat → storage 的
//	包循环依赖 (storage 已经 import chat).
type TicketDAO interface {
	// Issue 持久化一张新票据.
	//
	// ★ 实现应当**幂等**: 同一个 token 重复写入不应报错
	//   (崩溃重试可能重发同一个 token).
	Issue(ctx context.Context, t *ConfirmTicket) error

	// Get 读取票据 (不消费). 用于非消费性的校验.
	//
	// 返回 (nil, nil) 表示不存在; 返回错误表示查询失败
	// (调用方应 fail-closed 拒绝).
	Get(ctx context.Context, token string) (*ConfirmTicket, error)

	// Consume **原子地**校验并消费票据.
	//
	// ★ 原子性是**一次性语义**的唯一保证点:
	//   两个并发请求同时调用, 必须只有一个成功.
	//
	// 校验项 (全部不满足时返回对应错误):
	//   - 存在
	//   - 未过期
	//   - 未被消费过
	//   - agent 匹配
	//   - args_hash 匹配
	//   - session/user 匹配 (签发时为空则跳过该项)
	Consume(ctx context.Context, req TicketConsumeRequest) (*ConfirmTicket, error)

	// GC 清理过期票据 (惰性清理用).
	//
	// 返回删除的行数.
	GC(ctx context.Context, now time.Time) (int64, error)
}

// TicketScopeMatches 判断票据的 session/user 绑定是否与当前请求匹配.
//
// ★ 空值容忍语义 (与内存版 ConfirmTicketStore.Validate 保持一致) ★
//
//	签发时 session/user 为空 (老客户端未带) ⇒ 不校验该项.
//	校验时为空 ⇒ 不校验该项.
//
//	⇒ 条件: 两者都非空且不相等 ⇒ 不匹配.
//
// ★ 抽成包级函数的理由 (G-19):
//
//	内存版 (Validate) 与持久化版 (ConfirmTicketDAO.Consume) 必须**同语义**.
//	⇒ 单一实现, 避免两处实现漂移.
func TicketScopeMatches(ticketSession, ticketUser, reqSession, reqUser string) bool {
	if ticketSession != "" && reqSession != "" && ticketSession != reqSession {
		return false
	}
	if ticketUser != "" && reqUser != "" && ticketUser != reqUser {
		return false
	}
	return true
}
