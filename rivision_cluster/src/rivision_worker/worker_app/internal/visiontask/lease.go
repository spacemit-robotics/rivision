/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    lease.go
 * @Package   :    visiontask
 * @Brief     :    vision-task 任务租约管理: 通过 control 端点 acquire/heartbeat/release,提供续约与丢失检测回调。
 * @Component :    Vision Task Lease Manager
 * @Backend   :    vision-taskd (WebSocket, vision-task/v1 protocol)
 *
 *------------------------------------------------------------------------------
 */
package visiontask

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// LeaseManager 租约管理器
type LeaseManager struct {
	client          *Client
	controllerID    string
	controllerEpoch string // 进程启动时生成 UUID

	mu         sync.RWMutex
	leaseToken string
	expiresAt  time.Time
	acquired   bool

	// ★ P0 FIX (2026-11-03, bug #lease-not-restartable-after-stop):
	//
	//	原实现 stopCh/doneCh 在 NewLeaseManager 里创建一次, stopOnce 保证只关一次.
	//	⇒ lease 一旦被 Stop() (Client.Reconnect 里必然调用), 就**永久无法重启**:
	//	  - StartAutoRenew 第二次执行时 defer close(m.doneCh) 会 panic
	//	    (close of closed channel);
	//	  - 且 stopCh 已关闭 ⇒ ticker 分支立刻走 <-m.stopCh 返回, 续约根本不会发生.
	//
	//	后果: 任何一次重连之后, lease 都拿不到 (Acquire 成功但不会续期),
	//	最终 lease 过期 ⇒ 控制面彻底不可用 ⇒ 视频链路停摆.
	//
	//	修复: 用 renewMu 保护"重建 channel + 启动 goroutine"这个整体动作,
	//	Stop 时先把 channel 换新, 让下一次 StartAutoRenew 能干净地重启.
	renewMu sync.Mutex
	stopCh  chan struct{}
	doneCh  chan struct{}

	log zerolog.Logger

	// BUG-8 修复: OnLeaseLost 回调, 连续 N 次续约失败时触发.
	// 由 Client 注册, 收到后调度 FullReconnect 重新获取租约.
	// 文档 §4 定义 ControllerBusy/ControllerLeaseExpired 需重试.
	muLeaseLost  sync.RWMutex
	onLeaseLost  func(err error)
	failCount    int
	failCountMax int // 连续失败 N 次后触发; 默认 3
}

// SetOnLeaseLost 注册租约丢失回调.
// 连续 failCountMax 次续约失败后触发, 通知 Client 调度 FullReconnect.
// 注册 nil 禁用回调.
func (m *LeaseManager) SetOnLeaseLost(cb func(err error)) {
	m.muLeaseLost.Lock()
	m.onLeaseLost = cb
	if cb != nil && m.failCountMax == 0 {
		m.failCountMax = 3
	}
	m.muLeaseLost.Unlock()
}

// NewLeaseManager 创建租约管理器
func NewLeaseManager(client *Client, controllerID string, log zerolog.Logger) *LeaseManager {
	return &LeaseManager{
		client:          client,
		controllerID:    controllerID,
		controllerEpoch: uuid.New().String(),
		stopCh:          make(chan struct{}),
		doneCh:          make(chan struct{}),
		log:             log.With().Str("component", "lease").Logger(),
	}
}

// Acquire 获取租约
//
// ★ 锁纪律: 网络调用**不能**在持有 m.mu 时进行.
//
//	controlCall.Call 在重试路径上会调用 refreshLease → Renew/Acquire,
//	而后者需要再次获取 m.mu. 若在这里持锁发起请求, 一旦服务端连续返回
//	ControllerBusy/ControllerLeaseExpired, 当前 goroutine 就会永久阻塞
//	在同一把非递归互斥锁上 (context 超时也无法解除锁等待),
//	后续读取租约、写入任务全部受阻.
//
//	因此: 锁内只做快照, 锁外发起 RPC, 锁内提交结果.
func (m *LeaseManager) Acquire(ctx context.Context, ttlMs int) error {
	m.mu.Lock()
	params := AcquireLeaseParams{
		ControllerID:    m.controllerID,
		ControllerEpoch: m.controllerEpoch,
		LeaseTTLMs:      ttlMs,
	}
	m.mu.Unlock()

	var result LeaseResult
	if err := m.client.controlCall().Call(ctx, "controller.acquire", nil, params, &result); err != nil {
		return fmt.Errorf("acquire lease: %w", err)
	}

	m.mu.Lock()
	m.leaseToken = result.LeaseToken
	m.expiresAt = time.UnixMilli(result.ExpiresAtUnixMs)
	m.acquired = true
	m.mu.Unlock()

	// P0-2 修复: Acquire 成功时重置 failCount。
	// 不重置的后果: vision-taskd 重启恢复后 (FullReconnect 调用 Acquire 成功)，
	// failCount 仍保持上一次的累积值，下次网络抖动 1 次就触发 OnLeaseLost，
	// 导致不必要的 FullReconnect 重连风暴。
	// 注意: m.mu 已在上方释放, 再加 muLeaseLost, 锁顺序与 StartAutoRenew 一致.
	m.muLeaseLost.Lock()
	m.failCount = 0
	m.muLeaseLost.Unlock()

	m.log.Info().
		Str("lease_token", result.LeaseToken).
		Time("expires_at", time.UnixMilli(result.ExpiresAtUnixMs)).
		Msg("lease acquired")

	return nil
}

// Renew 续期租约
func (m *LeaseManager) Renew(ctx context.Context, ttlMs int) error {
	m.mu.RLock()
	if !m.acquired {
		m.mu.RUnlock()
		return fmt.Errorf("lease not acquired")
	}
	// 释放读锁后进行网络调用，期间其他 goroutine 可能调用 Release。
	m.mu.RUnlock()

	// 调用 controller.acquire (用相同 controller_id + controller_epoch 续期)
	params := AcquireLeaseParams{
		ControllerID:    m.controllerID,
		ControllerEpoch: m.controllerEpoch,
		LeaseTTLMs:      ttlMs,
	}

	var result LeaseResult
	err := m.client.controlCall().Call(ctx, "controller.acquire", nil, params, &result)
	if err != nil {
		return fmt.Errorf("renew lease: %w", err)
	}

	// P0-3 修复: Renew 在 Release 之后完成时，不应覆盖已清空的 token/acquired。
	// 原理: Release 把 acquired=false + token="" 后，Renew 收到的 server 新 token
	// 不应被写入本地状态 (因为这个 token 属于 Release 前的旧租约周期)。
	// 若不检查，GetController() 会返回一个服务端仍认可但本地认为无效的 token，
	// 导致业务层认为持有租约而实际已释放。
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.acquired {
		// 本地租约已被 Release，此响应属于旧的租约周期，丢弃。
		m.log.Debug().
			Str("lease_token", result.LeaseToken).
			Msg("Renew completed after Release; discarding stale token")
		return nil
	}
	m.leaseToken = result.LeaseToken
	m.expiresAt = time.UnixMilli(result.ExpiresAtUnixMs)

	m.log.Debug().
		Str("lease_token", m.leaseToken).
		Time("expires_at", m.expiresAt).
		Msg("lease renewed")

	return nil
}

// MarkReleased 仅清除本地持有的租约状态，不向服务端发送任何请求。
//
// 协议 vision-taskd 0.1.8 §4:
//   "当前 v1 服务没有对外交付 controller.release 方法，客户端关闭连接或
//    等待租约自然过期即可，不要调用未实现的方法。"
//
// 因此，worker 不再主动 RPC 调用 controller.release。本方法在断开连接时
// 把本地的 acquired/token/expiresAt 清空，并停止 AutoRenew goroutine，
// 避免 OnLeaseLost 在 ws 已关闭后误触 FullReconnect，也避免 Renew 在
// Release 之后覆盖已清空的本地状态（详见 Renew 内的 P0-3 保护）。
//
// 调用后本方法始终返回 nil；幂等。
func (m *LeaseManager) MarkReleased() error {
	m.mu.Lock()
	if !m.acquired {
		m.mu.Unlock()
		return nil // 幂等: 未 acquire 时直接返回
	}
	m.acquired = false
	m.leaseToken = ""
	m.expiresAt = time.Time{}
	m.mu.Unlock()

	// 同样把 AutoRenew goroutine 停掉, 保证 ws 关闭后不再续约。
	// Stop 内部用 sync.Once 保证幂等, 多次调用安全 (即使 Client.Disconnect
	// 后面又再调一次 lease.Stop 也不会重复 close 引发 panic)。
	m.Stop()

	m.log.Info().
		Str("reason", "doc_0.1.8_no_controller_release").
		Msg("lease marked released locally; relying on server-side TTL expiration (vision-taskd v1 does not expose controller.release)")
	return nil
}

// Release 兼容旧调用入口。
//
// 已废弃(deprecated): 0.1.8 协议未对外交付 controller.release 方法, 严禁再用
// RPC 调用。本实现完全等价于 MarkReleased, 不发送任何请求, 仅清本地状态,
// 等服务端 TTL 到期后自然释放。
//
// 保留此方法是为了不破坏现有调用点 (Client.Disconnect) 的签名, 并在
// 调用日志层面提示调用方迁移到 MarkReleased。
func (m *LeaseManager) Release(ctx context.Context) error {
	// 参数 ctx 在 0.1.8 协议下不再有意义 (没有 RPC 调用), 仅兼容签名。
	_ = ctx
	return m.MarkReleased()
}

// GetToken 获取当前租约 token
func (m *LeaseManager) GetToken() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.leaseToken
}

// GetController 获取控制器信息
func (m *LeaseManager) GetController() *Controller {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return &Controller{
		ControllerID:    m.controllerID,
		ControllerEpoch: m.controllerEpoch,
		LeaseToken:      m.leaseToken,
	}
}

// IsAcquired 检查是否已获取租约
func (m *LeaseManager) IsAcquired() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.acquired
}

// IsExpired 检查租约是否过期
func (m *LeaseManager) IsExpired() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.acquired {
		return true
	}
	return time.Now().After(m.expiresAt)
}

// TimeToExpiry 返回距离过期的时间
func (m *LeaseManager) TimeToExpiry() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.acquired {
		return 0
	}
	return time.Until(m.expiresAt)
}

// StartAutoRenew 启动自动续期.
//
// ★ P0 FIX (2026-11-03, bug #lease-not-restartable-after-stop):
//
//	每次调用都会**重建** stopCh/doneCh 并启动一个新的续约 goroutine.
//	原因: Client.Reconnect 里必然调用 lease.Stop(), 而 Stop 会关闭 stopCh.
//	若 channel 是一次性的, 重连之后 lease 再也无法续期
//	(见 stopCh/doneCh 字段注释).
func (m *LeaseManager) StartAutoRenew(interval time.Duration, ttlMs int) {
	// renewMu 保证"换 channel + 起 goroutine"与 Stop 的"关 channel"互斥.
	m.renewMu.Lock()
	defer m.renewMu.Unlock()

	// 重建 channel (旧的可能已被 Stop 关闭).
	m.stopCh = make(chan struct{})
	m.doneCh = make(chan struct{})

	stopCh := m.stopCh
	doneCh := m.doneCh

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		defer close(doneCh)

		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if err := m.Renew(ctx, ttlMs); err != nil {
					m.log.Error().Err(err).Msg("auto renew failed")

					// BUG-8 修复: 连续 N 次续约失败 → 触发 OnLeaseLost 回调
					m.muLeaseLost.Lock()
					m.failCount++
					failMax := m.failCountMax
					cb := m.onLeaseLost
					triggered := m.failCount >= failMax && failMax > 0
					m.muLeaseLost.Unlock()

					if triggered {
						m.log.Error().
							Int("consecutive_failures", m.failCount).
							Msg("lease renewal failed consecutively; triggering OnLeaseLost")
						if cb != nil {
							cb(err)
						}
					}
				} else {
					// 续约成功, 重置失败计数
					m.muLeaseLost.Lock()
					m.failCount = 0
					m.muLeaseLost.Unlock()
				}
				cancel()
			case <-stopCh:
				return
			}
		}
	}()
}

// Stop 停止租约管理器.
// 关闭 stopCh 信号并等待 AutoRenew goroutine 真正退出，防止 goroutine 泄漏.
//
// ★ P0 FIX (2026-11-03, bug #lease-stop-deadlock):
//
//	原实现无超时地等 <-m.doneCh. 而 AutoRenew goroutine 可能正卡在
//	Renew() → controlCall.Call → Receive() → 阻塞在旧连接上.
//	调用方 Client.Reconnect 持 c.mu 调 lease.Stop(), 而 Renew 失败时
//	也可能走 Reconnect (要拿 c.mu) ⇒ **互相等锁 ⇒ 永久死锁**.
//
//	生产现场证据 (SIGQUIT goroutine dump):
//	  LeaseManager.Stop.func1() → wsClient.receiveFrame (ws.go:267) 阻塞
//
//	修复 (2026-11-03):
//	  1. 加超时兜底 —— 拿不到 doneCh 也必须返回, 绝不能把调用方拖死;
//	  2. 不再用 stopOnce —— channel 已在 StartAutoRenew 里改为可重建,
//	     幂等性由 renewMu + "channel 已关闭则跳过" 保证.
//
//	注意: 残留的 AutoRenew goroutine 会在下一轮 ticker 里看到 stopCh 关闭后自行退出.
func (m *LeaseManager) Stop() {
	m.renewMu.Lock()
	stopCh := m.stopCh
	doneCh := m.doneCh
	m.renewMu.Unlock()

	if stopCh == nil {
		return
	}

	// 幂等关闭: 用 recover 吞掉 "close of closed channel".
	// (StartAutoRenew 可能已经换过 channel, 这里闭的是当前这代.)
	func() {
		defer func() { _ = recover() }()
		close(stopCh)
	}()

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		m.log.Warn().Msg("lease auto-renew goroutine did not exit within timeout; continuing anyway")
	}
}
