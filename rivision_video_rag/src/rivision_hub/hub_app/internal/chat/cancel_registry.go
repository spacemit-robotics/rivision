/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    cancel_registry.go
 * @Brief     :    进行中 chat 请求的注册表 —— 支持"用户点停止"的定向取消.
 *
 * @Problem   :    (bug #stop-button-ineffective, 2026-11-10)
 *
 *	现象: 用户点"停止"后, 后端任务仍要跑完 (实测 35-40s) 才返回.
 *	根因: 前端停止按钮**根本没有接任何逻辑** (onSendClick → handleSend →
 *	      `chatStore.isStreaming` 守卫直接 return), 且 SSE 用裸 fetch +
 *	      reader.read() 读流, **没有 AbortController** ⇒ 无法主动断开.
 *
 *	★ 但后端的 ctx 链路其实是完整的:
 *	  c.Request.Context() → engine → router → runChat → llm.Stream(ctx)
 *	  → agent.Run(ctx) → searchEngine.Search(ctx) → Hub→Worker HTTP(ctx)
 *	  ⇒ 客户端断开 TCP ⇒ Go 自动取消 Request.Context() ⇒ 全链路级联取消.
 *	  (已有测试锁定: internal/chat/mention_test.go TestChatRouter_CtxCancel_UnblocksOnHangedAgent)
 *
 *	⇒ 所以**最小可行修复**是前端加 AbortController.
 *
 * @Why       :    为什么还需要本文件 (显式取消端点)?
 *
 *	AbortController 依赖 TCP 断开, 在下列场景会失效:
 *	  1. 反向代理 (nginx) 缓冲了响应 —— 客户端断开不一定立刻传到 Hub;
 *	  2. 企业网络 / CDN 中断 —— TCP 可能处于半开状态;
 *	  3. SSE 心跳让连接看起来是"活的" —— nginx 不会主动关.
 *
 *	⇒ 补一个**服务端主动取消**通道: 客户端带 request_id 发起请求,
 *	  点停止时调 POST /api/v1/chat/cancel {request_id} ⇒ Hub 侧
 *	  主动 cancel 对应的 ctx ⇒ 不依赖 TCP 状态.
 *
 * @Design    :
 *
 *	- 注册表是**进程内**的 (Hub 单实例部署), 不落库.
 *	  理由: cancel 语义天然是短生命周期的, 且重启后旧请求本就不存在.
 *	- key = request_id (客户端生成, UUID). 空 request_id ⇒ 不注册
 *	  (保持与旧客户端完全兼容: 那些客户端没有停止按钮).
 *	- value = context.CancelFunc + 归属的 user_id (防越权取消他人请求).
 *	- 注册项在请求结束时**自动清理** (defer), 避免内存泄漏.
 *
 * @ThreadSafety:
 *	全程用 mutex 保护. 注册/注销是低频操作 (每请求 2 次), 争用极低.
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"errors"
	"log/slog"
	"sync"
)

// ErrCancelForbidden 表示请求存在但归属用户不匹配 (无权取消).
var ErrCancelForbidden = errors.New("not allowed to cancel this request")

// CancelRegistry 跟踪"进行中"的 chat 请求, 供客户端定向取消.
//
//	★ 为什么用接口而不是具体类型:
//	  便于测试注入 (单测可以用一个不真的 cancel 的假实现),
//	  也便于未来换 Redis 等跨进程实现.
type CancelRegistry interface {
	// Register 注册一个进行中的请求, 返回 unregister 清理函数.
	//
	//	requestID 为空 ⇒ 不注册 (返回空操作 unregister).
	//	这保证未携带 request_id 的旧客户端行为**完全不变**.
	//
	//	unregister 必须在请求结束时调用, 否则注册项泄漏.
	Register(requestID, userID string, cancel context.CancelFunc) (unregister func())

	// Cancel 取消指定 request_id 的请求.
	//
	//	返回 (true, nil)   = 找到并已取消
	//	返回 (false, nil)  = 未找到 (已完成 / 已取消 / request_id 无效)
	//	返回 (false, ErrCancelForbidden) = 存在但无权取消 (user_id 不匹配)
	Cancel(requestID, userID string) (bool, error)

	// Count 返回当前进行中的请求数 (供监控与测试).
	Count() int
}

// inFlightEntry 是一个进行中请求的注册项.
type inFlightEntry struct {
	// cancel 取消该请求的 ctx.
	cancel context.CancelFunc
	// userID 归属用户 —— 防止 A 用户取消 B 用户的请求.
	userID string
}

// memoryCancelRegistry 是 CancelRegistry 的进程内实现.
//
//	★ 为什么不用 sync.Map:
//	  注销时需要原子地"取出并删除", 且 Cancel 要做"取出即移除"的一次性语义.
//	  sync.Map 的 LoadAndDelete 是 Go 1.15+ 才有的; 本场景争用极低
//	  (每请求 2 次操作), 用普通 mutex + map 更直白, 原子性也更容易保证.
type memoryCancelRegistry struct {
	mu      sync.Mutex
	entries map[string]*inFlightEntry
	logger  *slog.Logger
}

// NewCancelRegistry 创建一个进程内的取消注册表.
func NewCancelRegistry(logger *slog.Logger) CancelRegistry {
	if logger == nil {
		logger = slog.Default()
	}
	return &memoryCancelRegistry{
		entries: make(map[string]*inFlightEntry),
		logger:  logger,
	}
}

// Register 注册一个进行中的请求.
//
//	requestID 为空 ⇒ 不注册 (返回空操作 unregister).
//	这保证未携带 request_id 的旧客户端行为完全不变.
func (r *memoryCancelRegistry) Register(
	requestID, userID string,
	cancel context.CancelFunc,
) func() {
	if requestID == "" {
		return func() {}
	}
	if cancel == nil {
		cancel = func() {}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// 同 id 重复注册 (客户端复用 id) ⇒ 覆盖旧项并取消它.
	// 旧请求实际上已经"失去控制", 取消掉比泄漏掉好.
	if old, ok := r.entries[requestID]; ok {
		r.logger.Warn("cancel registry: duplicate request_id, cancelling previous",
			"request_id", requestID)
		old.cancel()
	}

	r.entries[requestID] = &inFlightEntry{cancel: cancel, userID: userID}

	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.entries, requestID)
	}
}

// Cancel 取消指定 request_id 的请求.
func (r *memoryCancelRegistry) Cancel(requestID, userID string) (bool, error) {
	if requestID == "" {
		return false, nil
	}

	r.mu.Lock()
	entry, ok := r.entries[requestID]
	if !ok {
		r.mu.Unlock()
		return false, nil
	}

	// 权限检查: 只能取消自己的请求.
	//
	// ⚠️ 为什么要检查:
	//   request_id 由客户端生成并可见 (前端持有), 若不校验 user_id,
	//   任何登录用户都能取消他人的请求 (DoS).
	//
	// ⚠️ 为什么"权限不足"时**不**移除注册项:
	//   取消是一次性操作, 但权限不足**不是**用户的取消意图 ——
	//   把注册项移除会让真正的主人随后也无法取消自己的请求.
	if entry.userID != "" && userID != "" && entry.userID != userID {
		r.mu.Unlock()
		return false, ErrCancelForbidden
	}

	// 取出即删除 —— 取消是**一次性**的, 重复调用无意义.
	delete(r.entries, requestID)
	r.mu.Unlock()

	r.logger.Info("cancelling in-flight chat request",
		"request_id", requestID, "user_id", userID)
	entry.cancel()
	return true, nil
}

// Count 返回当前进行中的请求数 (供监控与测试).
func (r *memoryCancelRegistry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}
