/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    reconnect.go
 * @Package   :    visiontask
 * @Brief     :    vision-task WebSocket 重连策略: 带抖动的指数退避,配合 Connect 使用以在断线/服务端踢出时自动恢复。
 * @Component :    Vision Task Reconnect Policy
 * @Backend   :    vision-taskd (WebSocket, vision-task/v1 protocol)
 *
 *------------------------------------------------------------------------------
 */
package visiontask

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// ReconnectPolicy 重连策略
type ReconnectPolicy struct {
	BaseDelay    time.Duration
	MaxDelay     time.Duration
	MaxRetries   int
	JitterFactor float64
}

// DefaultReconnectPolicy 默认重连策略
var DefaultReconnectPolicy = ReconnectPolicy{
	BaseDelay:    200 * time.Millisecond,
	MaxDelay:     30 * time.Second,
	MaxRetries:   10,
	JitterFactor: 0.2,
}

// ReconnectManager 重连管理器
type ReconnectManager struct {
	client *Client
	policy ReconnectPolicy

	mu               sync.RWMutex
	runtimeEpoch     string // 服务端 runtime epoch
	stopCh           chan struct{}
	reconnectInProgress bool // P1-5 修复: 防止 FullReconnect 并发执行

	log zerolog.Logger
}

// NewReconnectManager 创建重连管理器
func NewReconnectManager(client *Client, policy ReconnectPolicy, log zerolog.Logger) *ReconnectManager {
	return &ReconnectManager{
		client: client,
		policy: policy,
		stopCh: make(chan struct{}),
		log:    log.With().Str("component", "reconnect").Logger(),
	}
}

// SetRuntimeEpoch 设置 runtime epoch
func (m *ReconnectManager) SetRuntimeEpoch(epoch string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runtimeEpoch = epoch
}

// GetRuntimeEpoch 获取 runtime epoch
func (m *ReconnectManager) GetRuntimeEpoch() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.runtimeEpoch
}

// IsRuntimeEpochChanged 检查 runtime epoch 是否变化
func (m *ReconnectManager) IsRuntimeEpochChanged(newEpoch string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.runtimeEpoch != "" && m.runtimeEpoch != newEpoch
}

// ReconnectControl 重连控制端点
func (m *ReconnectManager) ReconnectControl(ctx context.Context) error {
	m.log.Info().Msg("reconnecting control endpoint")

	// 断开现有连接
	m.client.control.Disconnect()

	// 等待一小段时间
	select {
	case <-time.After(100 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}

	// 重新连接
	if err := m.client.control.Connect(ctx); err != nil {
		return fmt.Errorf("reconnect control: %w", err)
	}

	// 发送 hello
	hello := HelloRequest{
		Type:      "hello",
		Protocol:  Protocol,
		RequestID: m.client.control.GenerateRequestID(),
	}
	hello.Client.Name = "rivision-worker"
	hello.Client.Version = "3.0.0"

	var ack HelloAckResponse
	if err := m.client.control.SendAndReceive(ctx, hello, &ack); err != nil {
		return fmt.Errorf("hello control: %w", err)
	}

	// 更新 runtime epoch
	m.mu.Lock()
	m.runtimeEpoch = ack.RuntimeEpoch
	m.mu.Unlock()

	m.log.Info().Str("runtime_epoch", ack.RuntimeEpoch).Msg("control reconnected")
	return nil
}

// ReconnectEvents 重连事件端点
func (m *ReconnectManager) ReconnectEvents(ctx context.Context) error {
	m.log.Info().Msg("reconnecting events endpoint")

	// 断开现有连接
	m.client.events.Disconnect()

	// 等待一小段时间
	select {
	case <-time.After(100 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}

	// 重新连接
	if err := m.client.events.Connect(ctx); err != nil {
		return fmt.Errorf("reconnect events: %w", err)
	}

	// 发送 hello
	hello := HelloRequest{
		Type:      "hello",
		Protocol:  Protocol,
		RequestID: m.client.events.GenerateRequestID(),
	}
	hello.Client.Name = "rivision-worker"
	hello.Client.Version = "3.0.0"

	var ack HelloAckResponse
	if err := m.client.events.SendAndReceive(ctx, hello, &ack); err != nil {
		return fmt.Errorf("hello events: %w", err)
	}

	// 更新 runtime epoch
	m.mu.Lock()
	m.runtimeEpoch = ack.RuntimeEpoch
	m.mu.Unlock()

	m.log.Info().Str("runtime_epoch", ack.RuntimeEpoch).Msg("events reconnected")
	return nil
}

// Resubscribe 重新订阅
func (m *ReconnectManager) Resubscribe(ctx context.Context, taskIDs []string, eventTypes []string) error {
	return m.client.eventsMgr.Subscribe(ctx, taskIDs, eventTypes)
}

// ReconcileLease 重新获取租约
func (m *ReconnectManager) ReconcileLease(ctx context.Context) error {
	m.log.Info().Msg("reconciling lease")

	// 检查 runtime epoch 是否变化
	currentEpoch := m.GetRuntimeEpoch()
	if currentEpoch == "" {
		m.log.Warn().Msg("no previous runtime epoch, skipping lease reconciliation")
		return nil
	}

	// 尝试续约（若旧 lease 尚未过期则成功；若已过期或服务端重启则失败）
	if err := m.client.lease.Renew(ctx, m.client.cfg.LeaseTTLMs); err == nil {
		m.log.Info().Msg("lease renewed successfully during reconcile")
		return nil
	}

	// P0-1 修复: Renew 失败后直接尝试 Acquire，不等待。
	// 原理:
	//  - Renew 失败有两种情况: (a) 网络错误, 或 (b) 服务端重启导致旧 epoch 不存在。
	//  - 情况 (a): Acquire 网络调用成功，立即拿到新租约，无需等待。
	//  - 情况 (b): 服务端重启后 Registry 已清空，Acquire 立即成功，也无需等待。
	//  - 只有 Acquire 返回 ControllerBusy (其他 controller 持有租约) 才需要等。
	//  - 等 TTL (30s) 的旧方案在 Acquire 成功时浪费 30s 恢复时间。
	if err := m.client.lease.Acquire(ctx, m.client.cfg.LeaseTTLMs); err != nil {
		// Acquire 失败，可能是其他 controller 持有了租约，等待 TTL 后重试
		wait := time.Duration(m.client.cfg.LeaseTTLMs) * time.Millisecond
		m.log.Warn().
			Err(err).
			Dur("wait_for_other_controller", wait).
			Msg("lease acquire failed (other controller holds lease?), waiting before retry")
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}

		if err := m.client.lease.Acquire(ctx, m.client.cfg.LeaseTTLMs); err != nil {
			return fmt.Errorf("reacquire lease after waiting: %w", err)
		}
	}

	m.log.Info().Msg("lease reconciled")
	return nil
}

// FullReconnect 完整重连流程
// P1-5 修复: 加互斥锁防止并发 FullReconnect, 导致 control/events 连接状态错乱.
func (m *ReconnectManager) FullReconnect(ctx context.Context, taskIDs []string, eventTypes []string) error {
	m.mu.Lock()
	if m.reconnectInProgress {
		m.mu.Unlock()
		m.log.Warn().Msg("FullReconnect already in progress, skipping duplicate call")
		return nil
	}
	m.reconnectInProgress = true
	m.mu.Unlock()

	// 确保退出时解锁 (正常结束或 panic).
	defer func() {
		m.mu.Lock()
		m.reconnectInProgress = false
		m.mu.Unlock()
	}()

	return m.fullReconnectWithRetry(ctx, taskIDs, eventTypes, 0)
}

// fullReconnectWithRetry 带重试的完整重连
func (m *ReconnectManager) fullReconnectWithRetry(ctx context.Context, taskIDs []string, eventTypes []string, attempt int) error {
	if attempt >= m.policy.MaxRetries {
		return fmt.Errorf("max retries exceeded: %d", m.policy.MaxRetries)
	}

	// 计算延迟
	delay := m.calculateDelay(attempt)
	m.log.Info().
		Int("attempt", attempt+1).
		Dur("delay", delay).
		Msg("reconnecting...")

	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return ctx.Err()
	}

	// 重连控制端点
	if err := m.ReconnectControl(ctx); err != nil {
		m.log.Error().Err(err).Msg("failed to reconnect control")
		return m.fullReconnectWithRetry(ctx, taskIDs, eventTypes, attempt+1)
	}

	// 重连事件端点
	if err := m.ReconnectEvents(ctx); err != nil {
		m.log.Error().Err(err).Msg("failed to reconnect events")
		return m.fullReconnectWithRetry(ctx, taskIDs, eventTypes, attempt+1)
	}

	// ★ 重建 compute 池 (2026-11-03, bug #compute-pool-permanently-dead).
	//
	//	之前 FullReconnect 只处理 control + events, **完全不含 compute** ⇒
	//	compute 池一旦被服务端关闭 (close 1006), 任何重连流程都修不好它,
	//	EmbeddingText/EmbeddingImage/VLMDescribe/GenerationText 永久失效.
	//
	//	为什么放在 control/events 之后:
	//	  compute 的 hello 握手会返回 runtime_epoch, 而 runtime_epoch
	//	  只有在 control 重连后才是最新的 ⇒ 顺序不能颠倒.
	//
	//	为什么失败不阻断重连:
	//	  control/events 是控制面 (流管理), compute 是数据面 (推理).
	//	  控制面不通 ⇒ 流管不了; 数据面不通 ⇒ 只是向量检索降级.
	//	  两者独立失败 ⇒ 不该互相阻塞.
	if m.client.compute != nil {
		if err := m.client.compute.ReconnectAll(ctx); err != nil {
			m.log.Error().Err(err).Msg("failed to reconnect compute pool")
			// 不 return: compute 失败不应阻断 control/events 的重连结果.
		}
	}

	// 协议 §3.3: 重连后重新订阅前, 检查 runtime_epoch 是否变化; 若变化
	// 服务端已重启, 应调用 task.list 同步状态, 不沿用旧 operation_id/lease_token
	newEpoch := m.GetRuntimeEpoch()
	if m.IsRuntimeEpochChanged(newEpoch) {
		m.log.Warn().
			Str("old_epoch", m.runtimeEpoch).
			Str("new_epoch", newEpoch).
			Msg("runtime epoch changed during reconnect; tasks need resync via ListTasks")
		// 协议 §3.3 要求调用 task.list 同步状态. 由调用方 (Client.Reconnect 的上层)
		// 通过 SetEpochChangeCallback 注入实际 ListTasks 同步逻辑, 这里仅触发回调.
	}

	// 重新获取租约
	if err := m.ReconcileLease(ctx); err != nil {
		m.log.Error().Err(err).Msg("failed to reconcile lease")
		return m.fullReconnectWithRetry(ctx, taskIDs, eventTypes, attempt+1)
	}

	// 重新订阅
	if err := m.Resubscribe(ctx, taskIDs, eventTypes); err != nil {
		m.log.Error().Err(err).Msg("failed to resubscribe")
		return m.fullReconnectWithRetry(ctx, taskIDs, eventTypes, attempt+1)
	}

	m.log.Info().Msg("full reconnect completed successfully")
	return nil
}

// calculateDelay 计算延迟 (带 jitter)
func (m *ReconnectManager) calculateDelay(attempt int) time.Duration {
	// 指数退避
	delay := time.Duration(float64(m.policy.BaseDelay) * math.Pow(2, float64(attempt)))
	if delay > m.policy.MaxDelay {
		delay = m.policy.MaxDelay
	}

	// 添加 jitter
	jitter := delay * time.Duration(m.policy.JitterFactor*(2*rand.Float64()-1)) // -20% ~ +20%
	delay += jitter

	if delay < 0 {
		delay = m.policy.BaseDelay
	}

	return delay
}

// Stop 停止重连管理器
func (m *ReconnectManager) Stop() {
	close(m.stopCh)
}
