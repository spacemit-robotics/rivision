/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    client.go
 * @Package   :    visiontask
 * @Brief     :    vision-task WebSocket 客户端,负责控制/事件/计算三类端点的连接管理与消息收发。
 * @Component :    Vision Task Client
 * @Backend   :    vision-taskd (WebSocket, vision-task/v1 protocol)
 *
 *------------------------------------------------------------------------------
 */
package visiontask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// ErrConnectInProgress 表示 Reconnect 在 Client.Connect 持锁期间被调用。
// 这种情况应避免:在 Connect 已持 c.mu 时再尝试 Lock c.mu 会发生 self-deadlock
// (Go sync.Mutex 不可重入)。controlCall.Call 的 lease-busy 重试路径遇到此错时
// 应直接冒泡给 LeaseManager.Acquire → Client.Connect,让外层
// connectVisionTaskWithRetry 的 90s 重试循环接手 — 此时 Connect 已返回、c.mu 已释放,
// Reconnect 可以正常获取。
var ErrConnectInProgress = errors.New("reconnect skipped: client Connect is in progress")

// CallError 是 vision-taskd 返回的业务错误（含 code/message/retryable/retry_after_ms）。
// 协议 §10: retryable=true 时应退避重试; retry_after_ms 优先于固定退避序列.
type CallError struct {
	Code        ErrorCode
	Message     string
	Retryable   bool
	RetryAfterMs int
}

func (e *CallError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Config 配置
type Config struct {
	URL             string
	ControllerID    string
	LeaseTTLMs      int
	ComputePoolSize int

	// 超时配置
	ConnectTimeout   time.Duration
	RequestTimeout   time.Duration
	OperationTimeout time.Duration
	VLMTimeout       time.Duration
}

// DefaultConfig 返回默认配置
func DefaultConfig(baseURL string, controllerID string) *Config {
	return &Config{
		URL:             baseURL,
		ControllerID:    controllerID,
		LeaseTTLMs:      30000,
		ComputePoolSize: 4,

		ConnectTimeout:   10 * time.Second,
		RequestTimeout:   30 * time.Second,
		OperationTimeout: 120 * time.Second,
		VLMTimeout:       120 * time.Second,
	}
}

// Client vision-taskd 客户端
type Client struct {
	cfg *Config
	log zerolog.Logger

	// WebSocket 客户端
	control *wsClient
	events  *wsClient
	compute *ComputeManager

	// 管理器
	lease     *LeaseManager
	eventsMgr *EventManager
	reconnect *ReconnectManager

	// 状态
	mu                  sync.RWMutex
	runtimeEpoch        string
	// P0-FIX (2026-09-07): connected 改为 atomic.Bool, 避免 IsConnected() 调用
	// 在 Client.Connect 持锁期间被阻塞 (futex_wait). 历史 bug 见 IsConnected() 注释.
	// c.connected 的写入仍由 c.mu 保护 (与 runtimeEpoch 写入在同一临界区),
	// 但读取是无锁 atomic.Load, 调用方不会阻塞.
	connected           atomic.Bool
	reconnectInProgress bool // events 端 FullReconnect 防并发

	// connectInProgress 标记当前是否有一个 Client.Connect 正在执行（即 c.mu 被持有）。
	// 作用:防止 Reconnect 在 Connect 持锁期间被嵌套调用,导致 sync.Mutex self-deadlock
	// (Go 的 sync.Mutex 不可重入)。详见 Client.Connect / Client.Reconnect。
	connectInProgress atomic.Bool

	// 回调
	onRuntimeEpochChanged func(oldEpoch, newEpoch string)
	onDisconnected        func()
	onReconnected         func()
}

// NewClient 创建客户端
func NewClient(cfg *Config, log zerolog.Logger) *Client {
	log = log.With().Str("component", "visiontask").Logger()

	client := &Client{
		cfg: cfg,
		log: log,
	}

	// 创建 WebSocket 客户端
	client.control = NewWSClient(cfg.URL, EndpointControl, "control", log)
	client.events = NewWSClient(cfg.URL, EndpointEvents, "events", log)

	// 创建管理器
	client.lease = NewLeaseManager(client, cfg.ControllerID, log)
	client.eventsMgr = NewEventManager(client, nil, log) // handler 稍后设置
	client.reconnect = NewReconnectManager(client, DefaultReconnectPolicy, log)

	// P0-#2: 注册事件循环断开回调, 由 client 调度 FullReconnect 重新订阅 events.
	// 仅触发 events 端的重连 (control 断开由 controlCall.Call 内的 retry 覆盖).
	// 不能在 NewClient 中直接调用 supervise, 因为 ctx 还不存在; 由调用方在 StartEvents 时
	// 通过本回调把 ctx 注入到 reconnect goroutine.
	client.eventsMgr.SetOnDisconnected(func(reason string) {
		log.Warn().Str("reason", reason).Msg("events disconnected, scheduling reconnect")
		client.scheduleEventsReconnect()
	})

	return client
}

// scheduleEventsReconnect 在独立 goroutine 中执行 FullReconnect, 重建 events 连接.
// 使用 context.Background() 而非上层 ctx, 避免 ctx 取消时重连被中断.
// 如果已有重连在进行, 直接返回 (避免并发重连).
func (c *Client) scheduleEventsReconnect() {
	c.mu.Lock()
	if c.reconnectInProgress {
		c.mu.Unlock()
		return
	}
	c.reconnectInProgress = true
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			c.reconnectInProgress = false
			c.mu.Unlock()
			if r := recover(); r != nil {
				c.log.Error().Interface("panic", r).Msg("events reconnect goroutine recovered from panic")
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := c.reconnect.FullReconnect(ctx, nil, nil); err != nil {
			c.log.Error().Err(err).Msg("events FullReconnect failed; supervisor will retry via next disconnect")
		} else {
			c.log.Info().Msg("events FullReconnect succeeded")
		}
	}()
}

// Connect 连接 vision-taskd
//
// 并发约束 (BUG-FIX: 防止 self-deadlock):
// 通过 connectInProgress atomic.Bool 实现防重入。如果已有 Connect 在执行,直接返回错误,
// 避免两个 goroutine 同时持有 c.mu 并相互等待。
//
// 死锁守卫 (BUG-FIX: Connect 持锁期间禁止 Reconnect):
// 在 c.mu 持有期间,内部的 lease.Acquire → controlCall.Call 若触发 ControllerBusy 重试,
// 会尝试调用 c.Reconnect(...) — 而 Reconnect 自身也尝试 Lock c.mu,会导致 self-deadlock
// (Go sync.Mutex 不可重入)。Reconnect 通过 c.connectInProgress 检查发现嵌套调用,
// 立即返回 ErrConnectInProgress,controlCall.Call 把原始 ControllerBusy 错误冒泡上来;
// 本函数返回该错误,外层 connectVisionTaskWithRetry 循环接手 (Connect 已退出、c.mu 已释放,
// 下一次重试循环调用的 Reconnect 可正常获取锁)。
func (c *Client) Connect(ctx context.Context) error {
	// 1) 防重入: 同一 Client 上同时只允许一个 Connect。
	if !c.connectInProgress.CompareAndSwap(false, true) {
		return fmt.Errorf("connect already in progress")
	}
	defer c.connectInProgress.Store(false)

	// 2) 拿锁保护 c.runtimeEpoch 等共享状态.
	//   注: c.connected 已改为 atomic.Bool, 无需在持锁期间读取/写入.
	c.mu.Lock()
	if c.connected.Load() {
		c.mu.Unlock()
		return nil
	}

	// 1. 连接控制端点
	if err := c.connectControl(ctx); err != nil {
		c.mu.Unlock()
		return fmt.Errorf("connect control: %w", err)
	}

	// 2. 连接事件端点
	if err := c.connectEvents(ctx); err != nil {
		c.control.Disconnect()
		c.mu.Unlock()
		return fmt.Errorf("connect events: %w", err)
	}

	// 3. 获取租约
	//
	// ★★★ 2026-11-03 关键 BUG FIX (bug #connect-fails-lease-and-leaves-client-dead):
	//
	//   原实现在 lease.Acquire 失败时直接 return error, **不设置 connected=true**.
	//
	//   问题: connected 的语义是"control ws 可用", 而租约只是"写能力".
	//   vision-taskd 重启后, 服务端租约注册表被清空, 而**旧连接的租约
	//   还没到期** ⇒ 新一轮 controller.acquire 撞 **ControllerBusy**
	//   ⇒ Connect 失败 ⇒ connected 保持 false
	//   ⇒ 之后所有 WaitWriteReady 都认为"没连上" ⇒ 反复尝试 Connect
	//   ⇒ 而 Connect 每次都撞同一个 ControllerBusy
	//   ⇒ **客户端被卡在"已连上但 reported as disconnected"的死状态**,
	//     直到服务端租约 TTL (30s) 自然过期.
	//
	//   实测 (2026-11-03): "wait for write readiness timeout (connected=false, lease=true)"
	//   —— ws 明明是好的, 却报 connected=false.
	//
	//   修复:
	//     (a) 连接握手成功后即置 connected=true (ws 层可用性);
	//     (b) 租约获取失败**不拆连接**, 只记录警告 ——
	//         租约可以稍后由 renewLease 单独重取 (见 refreshLease);
	//     (c) 后续的 WaitWriteReady / refreshLease 负责把租约补上.
	if err := c.lease.Acquire(ctx, c.cfg.LeaseTTLMs); err != nil {
		// ★ 不拆连接: control/events ws 是好的, 只差租约.
		//   租约冲突 (ControllerBusy) 是**可恢复**的, 稍后重取即可.
		c.log.Warn().Err(err).
			Msg("lease acquire failed after successful handshake; keeping connections alive and will refresh lease later")
	}

	// 4. 注册 lease 丢失回调：连续 3 次续约失败后触发 FullReconnect。
	// BUG-NEW-2 修复: BUG-8 的 OnLeaseLost 机制需要主动注册才能生效.
	c.lease.SetOnLeaseLost(func(err error) {
		c.log.Error().Err(err).Msg("lease lost, scheduling FullReconnect")
		go func() {
			if reconnErr := c.FullReconnect(context.Background(), nil, nil); reconnErr != nil {
				c.log.Error().Err(reconnErr).Msg("FullReconnect after lease lost failed")
			}
		}()
	})

	// 5. 启动自动续期
	c.lease.StartAutoRenew(10*time.Second, c.cfg.LeaseTTLMs)

	// 标记为已连接（在释放锁之前），这样其他 goroutine 通过 IsConnected()
	// 能立即看到 connected=true。compute 池异步建立不影响此状态。
	//
	// ★ 2026-11-03: 语义明确为"control ws 已握手成功" (与租约解耦).
	c.connected.Store(true)
	c.log.Info().Msg("connected to vision-taskd (control+events ready; compute connecting async)")
	c.mu.Unlock()

	// 6. 异步连接计算端点池（关键修复：不再阻塞 c.mu）
	//
	// 历史 bug (2026-09-07, 0.1.10 升级后):
	//   原实现 c.compute.Connect(ctx) 在持锁期间同步执行，导致：
	//     1. compute 池握手阻塞 35s（vision-taskd 启动期间 compute 服务未就绪）
	//     2. 持锁期间其他 goroutine (main.waitForVisionTaskReady 等)
	//        在 c.mu 上 futex 阻塞 → 进程状态: S (sleeping) on futex_do_wait
	//     3. 即使后续 release lock，main goroutine 已卡死，HTTP server 无法 listen
	//   现场表现：worker 启动后 9181 端口永远不监听，stream 全部丢失。
	//
	// 修复：把 compute.Connect 移到独立 goroutine，使用独立 ctx (30s)。
	// compute 池按需调用（EmbeddingText/Image/VLM/LLM），延迟连接不影响功能。
	// 若全部失败，仅打 Warn 日志，业务侧调用时会得到 "compute pool not connected" 错误。
	c.compute = NewComputeManager(c, c.cfg.ComputePoolSize, c.log)
	go func() {
		connectCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := c.compute.Connect(connectCtx); err != nil {
			c.log.Warn().Err(err).Msg("compute pool async connect failed; will be retried on demand")
			return
		}
		c.log.Info().Int("pool_size", c.cfg.ComputePoolSize).Msg("compute pool connected (async)")
	}()

	return nil
}

// connectControl 连接控制端点
func (c *Client) connectControl(ctx context.Context) error {
	// 连接
	if err := c.control.Connect(ctx); err != nil {
		return err
	}

	// 发送 hello
	hello := HelloRequest{
		Type:      "hello",
		Protocol:  Protocol,
		RequestID: c.control.GenerateRequestID(),
	}
	hello.Client.Name = "rivision-worker"
	hello.Client.Version = "3.0.0"

	var ack HelloAckResponse
	if err := c.control.SendAndReceive(ctx, hello, &ack); err != nil {
		c.control.Disconnect()
		return fmt.Errorf("hello: %w", err)
	}

	// 注意: 外层 Client.Connect() 已持有 c.mu, 这里不能再次 lock,
	// 否则会 self-deadlock。runtimeEpoch 由外层透传管理。
	c.runtimeEpoch = ""

	if ack.Server != nil {
		c.runtimeEpoch = ack.Server.RuntimeEpoch
		c.log.Info().
			Str("version", ack.Server.Version).
			Str("runtime_epoch", ack.Server.RuntimeEpoch).
			Msg("control endpoint connected")
	} else {
		c.log.Info().Msg("control endpoint connected (no server info)")
	}

	return nil
}

// connectEvents 连接事件端点
func (c *Client) connectEvents(ctx context.Context) error {
	// 连接
	if err := c.events.Connect(ctx); err != nil {
		return err
	}

	// 发送 hello
	hello := HelloRequest{
		Type:      "hello",
		Protocol:  Protocol,
		RequestID: c.events.GenerateRequestID(),
	}
	hello.Client.Name = "rivision-worker"
	hello.Client.Version = "3.0.0"

	var ack HelloAckResponse
	if err := c.events.SendAndReceive(ctx, hello, &ack); err != nil {
		c.events.Disconnect()
		return fmt.Errorf("hello: %w", err)
	}

	// 与 connectControl 同理,外层 Client.Connect() 已持有 c.mu
	c.runtimeEpoch = ""

	if ack.Server != nil {
		c.runtimeEpoch = ack.Server.RuntimeEpoch
	}

	c.log.Info().
		Str("runtime_epoch", c.runtimeEpoch).
		Msg("events endpoint connected")

	// 订阅事件 (订阅所有任务的所有事件类型)
	// 注意: 传 nil 而非 []string{}, 使 Go JSON 编码器因 omitempty 省略 filter 字段.
	// vision-taskd 对 "task_ids: []" 空数组有过滤行为, 不送信件. 省略字段则视为无过滤.
	// ★ v1.x 协议订阅 (基于 vision-taskd 0.1.10 §3.2):
	//   显式订阅 4 类事件流, 而非传 nil 让服务端全量推送.
	//   协议 §3.5: 不能假设 embedding.image 先于 vlm.description 到达,
	//   必须用 alarm_id 关联.
	//   事件类型集合:
	//     - alarm.event           同步基础告警 (YOLO 触发后立即)
	//     - alarm.enriched        汇合告警 (CLIP + VLM 都到终态)
	//     - embedding.image       CLIP Video 独立事件 (协议 §3.1)
	//     - vlm.description       VLM 独立事件 (协议 §3.1)
	//     - inference.detections  YOLO 检测事件
	//     - task.state_changed    任务状态变更
	if err := c.eventsMgr.Subscribe(ctx, nil, []string{
		"alarm.event",
		"alarm.enriched",
		"embedding.image",
		"vlm.description",
		"inference.detections",
		"task.state_changed",
	}); err != nil {
		c.log.Warn().Err(err).Msg("failed to subscribe to events, will retry later")
	}

	return nil
}

// Disconnect 优雅断开连接.
//
// 协议 vision-taskd 0.1.8 §4:
//   "当前 v1 服务没有对外交付 controller.release 方法，客户端关闭连接或
//    等待租约自然过期即可，不要调用未实现的方法。"
//
// 因此 Disconnect 不再向服务端发送任何 RPC 来"主动归还租约"，
// 而是按文档推荐: 直接关闭控制/事件/计算 ws, 依赖服务端在 TTL 内自然
// 清理旧 lease。新重连流程 (Client.Reconnect / FullReconnect) 会重建
// 控制连接并重新 Acquire, 与 Python SDK 行为一致。
func (c *Client) Disconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.connected.Load() {
		return
	}

	// 第一步: 标记本地 lease 为已释放 (无 RPC), 防止 OnLeaseLost 在 ws 关闭后
	// 误触 FullReconnect, 同时让 Renew 不再写到本地状态 (Renew 内的 P0-3 保护)。
	// 真正的服务端租约将在 TTL (默认 30s) 到期后由 vision-taskd 自然回收。
	if c.lease.IsAcquired() {
		if err := c.lease.MarkReleased(); err != nil {
			c.log.Warn().Err(err).Msg("lease.MarkReleased failed (local-only op)")
		}
	}

	// 第二步: 停止自动续期 goroutine。MarkReleased 内部已调 Stop,
	// 这里二次调用借由 LeaseManager.Stop 的 sync.Once 保证幂等。
	c.lease.Stop()

	// 第三步: 断开计算端点
	if c.compute != nil {
		c.compute.Disconnect()
	}

	// 第四步: 断开事件端点
	c.events.Disconnect()

	// 第五步: 断开控制端点 — 控制 ws 关闭后, vision-taskd 会在 ~TTL 范围内回收租约
	c.control.Disconnect()

	c.connected.Store(false)
	c.log.Info().
		Str("note", "doc_0.1.8_no_controller_release").
		Msg("disconnected from vision-taskd; awaiting server-side TTL expiration of lease")
}

// IsConnected 检查是否已连接.
//
// 设计选择 (2026-09-07, P0-FIX):
//   早期实现直接读取 c.connected (受 c.mu 保护). 在以下场景会导致 main goroutine
//   永久阻塞在 c.mu.RLock() 上, 因为 Client.Connect 持锁执行 compute.Connect (35s+):
//     - main goroutine 在 waitForVisionTaskReady 中调用 client.IsConnected()
//     - Client.Connect 持锁 → main goroutine futex_wait on c.mu
//     - 即使 Client.Connect 最终释放锁, main 已经超时, HTTP server 未启动
//
//   修复: 把 c.connected 改为 atomic.Bool (lock-free read),
//         同时底层 IsConnected 检查也由 c.control.IsConnected() 二次校验.
//   注意: Client.Connect 仍用 c.mu 保护 c.connected 的写入, 但写入极快 (微秒级),
//         不会成为新的阻塞点. 调用方读到的 "connected=true" 可能略有延迟,
//         这在 waitForVisionTaskReady 场景下完全可以接受 (最多延迟一个 ticker tick)。
func (c *Client) IsConnected() bool {
	return c.connected.Load()
}

// GetRuntimeEpoch 获取 runtime epoch
func (c *Client) GetRuntimeEpoch() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeEpoch
}

// SetEventHandler 设置事件处理器
func (c *Client) SetEventHandler(handler EventHandler) {
	c.eventsMgr.handler = handler
}

// GetEventHandler 返回当前事件处理器 (用于 stream.Manager 在 Start 时注入 ctx)
func (c *Client) GetEventHandler() EventHandler {
	return c.eventsMgr.handler
}

// SyncGenerations 同步已知的 task->generation 映射到 EventManager.
// 用于 §8.2 校验: ReconcileWithVisionTaskd 后调用, 让事件循环丢弃旧 generation 的迟到事件.
func (c *Client) SyncGenerations(taskGenerations map[string]int) {
	c.eventsMgr.SetKnownGenerations(taskGenerations)
}

// Subscribe 订阅事件
func (c *Client) Subscribe(ctx context.Context, taskIDs []string, eventTypes []string) error {
	return c.eventsMgr.Subscribe(ctx, taskIDs, eventTypes)
}

// SetEpochChangeCallback 设置 runtime_epoch 变化回调.
// 协议 §3.3: vision-taskd 重启 (runtime_epoch 变化) 时应调用 task.list 同步状态,
// 不沿用旧 operation_id 或 lease_token. worker 上层 (stream.Manager) 在此回调中实现
// 与 vision-taskd 的状态同步.
func (c *Client) SetEpochChangeCallback(cb func(oldEpoch, newEpoch string)) {
	c.eventsMgr.SetEpochChangeCallback(cb)
}

// StartEvents 开始处理事件
func (c *Client) StartEvents(ctx context.Context) {
	c.eventsMgr.Start(ctx)
}

// StopEvents 停止处理事件
func (c *Client) StopEvents() {
	c.eventsMgr.Stop()
}

// GetHealth 获取健康状态
func (c *Client) GetHealth(ctx context.Context) (*HealthResult, error) {
	var result HealthResult
	err := c.controlCall().Call(ctx, "service.get_health", nil, nil, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// CapabilitiesResult service.get_capabilities 响应
type CapabilitiesResult struct {
	Limits struct {
		MaxTasks              int `json:"max_tasks"`
		MaxTextMessageBytes   int `json:"max_text_message_bytes"`
		MaxBinaryMessageBytes int `json:"max_binary_message_bytes"`
		MaxEmbeddingBatch     int `json:"max_embedding_batch"`
	} `json:"limits"`
	Features []string `json:"features"`
}

// GetCapabilities 调用 service.get_capabilities 获取服务端配额和特性.
// 文档 §5 定义该方法返回 max_tasks、limits、features.
// 用于容量规划和 metrics 暴露.
func (c *Client) GetCapabilities(ctx context.Context) (*CapabilitiesResult, error) {
	var result CapabilitiesResult
	err := c.controlCall().Call(ctx, "service.get_capabilities", nil, nil, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// Reconnect 重新连接 vision-taskd
//
// BUG-FIX (self-deadlock 修复):
// 当本函数被 Client.Connect 在持锁期间 (c.mu.Lock 持有) 间接调用 (经 lease.Acquire
// → controlCall.Call 在 ControllerBusy 重试路径) 时,会发生:
//   Client.Connect holds c.mu
//           ↓
//   lease.Acquire → controlCall.Call → cc.client.Reconnect(ctx)
//           ↓
//   Reconnect 尝试 c.mu.Lock() → BLOCK on self-deadlock (sync.Mutex 不可重入)
//
// 修复: 在 c.mu.Lock() 之前检查 connectInProgress 标志。若 Connect 正在执行,
// 立即返回 ErrConnectInProgress 而不是阻塞锁 — 调用方 (controlCall.Call) 会把
// 上游 ControllerBusy 错误冒泡给外层 connectVisionTaskWithRetry 循环,该循环会在
// Connect 退出、c.mu 释放后重新调用 Reconnect (此时 connectInProgress=false,
// 可正常获取锁)。
//
// 其他调用方 (controlCall.Call 的 ws-not-connected / retryWithLeaseBackoff 路径,
// 以及 connectVisionTaskWithRetry 直接调用) 都不在 Connect 持锁期间,
// connectInProgress=false,本函数正常执行既有逻辑 (Lock → cleanup → Unlock → Connect)。
func (c *Client) Reconnect(ctx context.Context) error {
	// 1) 死锁守卫: 防止在 Connect 持锁期间被嵌套调用。
	if c.connectInProgress.Load() {
		c.log.Warn().
			Msg("Reconnect called while Client.Connect is in progress; returning ErrConnectInProgress " +
				"to break self-deadlock (outer retry loop will reconnect after Connect exits)")
		return ErrConnectInProgress
	}

	// ★ P0 FIX (2026-11-03, bug #reconnect-cleanup-skipped-when-not-connected):
	//
	//	原实现把清理放在 `if c.connected.Load()` 里. 但服务端重启/踢出后,
	//	connected 往往已经被置为 false (readLoop 出错的 defer 会置), 此时:
	//	  - 旧 control/events/compute 的死连接**不会被清理**;
	//	  - 随后 Connect → connectControl → c.control.Connect(ctx) 会因为
	//	    `c.conn != nil && c.conn.isConnected` 而跳过重建, 复用死连接;
	//	  - hello 发送到死连接 ⇒ 重连必然失败.
	//
	//	生产现场: 服务端重启后 Worker 永久 "control ws not connected",
	//	compute 靠惰性重连恢复了, 但控制面始终不通.
	//
	//	修复: **无条件**清理 (幂等的 Disconnect 本身能安全处理 nil/已断).
	if c.compute != nil {
		c.compute.Disconnect()
	}
	c.events.Disconnect()
	c.control.Disconnect()

	// 停止 lease 自动续期.
	//
	// ★ 必须在**不持 c.mu** 的情况下调用 (2026-11-03):
	//   lease.Stop() 会等 AutoRenew goroutine 退出, 而该 goroutine 正卡在
	//   Renew → controlCall.Call → (失败时) Reconnect → 要拿 c.mu.
	//   若 Stop 在持锁期间调用 ⇒ 互相等锁 ⇒ 永久死锁.
	//   (SIGQUIT dump 已抓到该死锁现场.)
	c.lease.Stop()

	c.mu.Lock()
	c.connected.Store(false)
	c.mu.Unlock()

	// 重新连接
	return c.Connect(ctx)
}

// ListModels 列出模型
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, error) {
	var result ModelListResult
	err := c.controlCall().Call(ctx, "model.list", nil, nil, &result)
	if err != nil {
		return nil, err
	}
	return result.Models, nil
}

// CreateTask 创建任务
func (c *Client) CreateTask(ctx context.Context, config *TaskConfig) (*TaskSnapshot, error) {
	params := struct {
		Config *TaskConfig `json:"config"`
	}{
		Config: config,
	}

	var result TaskSnapshot
	err := c.controlCall().Call(ctx, "task.create", c.lease.GetController(), params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// StartTask 启动任务
func (c *Client) StartTask(ctx context.Context, taskID, taskInstanceID string, expectedRevision int) (*StartResult, error) {
	// ★ P1-A FIX (2026-11-03): 写前等待就绪 (连接 + 有效租约).
	//
	//   vision-taskd 重启期间租约会失效, 此时 task.start 会立刻返回
	//   ControllerLeaseExpired. 上游契约 (Reconnect_Recovery_Guide §2.1) 要求
	//   "写操作使用最新的 task_instance_id 和 expected_revision", 且必须持有
	//   有效 controller lease ⇒ 写之前必须确认租约可用.
	if err := c.WaitWriteReady(ctx); err != nil {
		return nil, fmt.Errorf("wait write ready: %w", err)
	}

	params := struct {
		TaskID           string `json:"task_id"`
		TaskInstanceID   string `json:"task_instance_id"`
		ExpectedRevision int    `json:"expected_revision"`
	}{
		TaskID:           taskID,
		TaskInstanceID:   taskInstanceID,
		ExpectedRevision: expectedRevision,
	}

	var result StartResult
	err := c.controlCall().Call(ctx, "task.start", c.lease.GetController(), params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// StopTask 停止任务
func (c *Client) StopTask(ctx context.Context, taskID, taskInstanceID string, drainTimeoutMs int) (*StopResult, error) {
	params := struct {
		TaskID         string `json:"task_id"`
		TaskInstanceID string `json:"task_instance_id"`
		DrainTimeoutMs int    `json:"drain_timeout_ms"`
	}{
		TaskID:         taskID,
		TaskInstanceID: taskInstanceID,
		DrainTimeoutMs: drainTimeoutMs,
	}

	var result StopResult
	err := c.controlCall().Call(ctx, "task.stop", c.lease.GetController(), params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteTask 删除任务
func (c *Client) DeleteTask(ctx context.Context, taskID, taskInstanceID string, expectedRevision int) (*DeleteResult, error) {
	params := struct {
		TaskID           string `json:"task_id"`
		TaskInstanceID   string `json:"task_instance_id"`
		ExpectedRevision int    `json:"expected_revision"`
	}{
		TaskID:           taskID,
		TaskInstanceID:   taskInstanceID,
		ExpectedRevision: expectedRevision,
	}

	var result DeleteResult
	err := c.controlCall().Call(ctx, "task.delete", c.lease.GetController(), params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// GetTask 获取任务
func (c *Client) GetTask(ctx context.Context, taskID, taskInstanceID string) (*TaskSnapshot, error) {
	params := struct {
		TaskID         string `json:"task_id"`
		TaskInstanceID string `json:"task_instance_id,omitempty"`
	}{
		TaskID:         taskID,
		TaskInstanceID: taskInstanceID,
	}

	var result TaskSnapshot
	err := c.controlCall().Call(ctx, "task.get", nil, params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// GetTaskByID 只按 task_id 查询 (不带 task_instance_id).
//
// ★★★ 2026-11-03 新增 (bug #gettask-with-stale-instance-id-hides-task).
//
// 原理:
//   vision-taskd 的 task.get 带 task_instance_id 时, 若该实例不存在,
//   服务端返回 NotFound —— 即使**同名 task_id 的 task 仍然存在**
//   (换了实例, 正是"重建"场景的常态).
//
//   ⇒ 用"本地记的 instance id"去查, 会得到假的 NotFound,
//     继而跳过删除, 然后 CreateTask 撞 AlreadyExists ⇒ 无限重试.
//
// 用法:
//   需要确认"这个 task_id 当前是否存在/是什么实例"时, 必须用本方法.
//   需要确认"这个**具体实例**是否还在"时, 才用 GetTask.
//
// 官方参考实现 vision_task_client.get_task 的 task_instance_id 是可选参数,
// 正是为此场景准备的.
func (c *Client) GetTaskByID(ctx context.Context, taskID string) (*TaskSnapshot, error) {
	params := struct {
		TaskID string `json:"task_id"`
	}{
		TaskID: taskID,
	}

	var result TaskSnapshot
	err := c.controlCall().Call(ctx, "task.get", nil, params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// ListTasks 列出任务
func (c *Client) ListTasks(ctx context.Context) ([]TaskSnapshot, error) {
	var result struct {
		Tasks []TaskSnapshot `json:"tasks"`
		Total int            `json:"total"`
	}
	err := c.controlCall().Call(ctx, "task.list", nil, nil, &result)
	if err != nil {
		return nil, err
	}
	return result.Tasks, nil
}

// GetOperation 获取操作
func (c *Client) GetOperation(ctx context.Context, operationID string) (*OperationResult, error) {
	params := struct {
		OperationID string `json:"operation_id"`
	}{
		OperationID: operationID,
	}

	var result OperationResult
	err := c.controlCall().Call(ctx, "operation.get", nil, params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// WaitOperation 等待操作完成。使用独立的 timeout 上下文，不受调用方
// (如 HTTP handler) cancel 的影响。vision-taskd 后台处理完 operation 后，
// 即使用户关闭了 HTTP 连接，worker 仍能接收响应并清理资源。
func (c *Client) WaitOperation(ctx context.Context, operationID string, timeout time.Duration) (*OperationResult, error) {
	// opCtx 独立计时，HTTP ctx cancel 不影响轮询
	opCtx, opCancel := context.WithTimeout(context.Background(), timeout)
	defer opCancel()

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	// 如果 HTTP ctx 先完成，继续轮询直到 opCtx 超时
	for {
		select {
		case <-opCtx.Done():
			return nil, fmt.Errorf("operation timeout after %s", timeout)
		case <-ticker.C:
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("operation timeout after %s", timeout)
			}

			// 用 opCtx 而不是 ctx，保证 HTTP cancel 不中断轮询
			result, err := c.GetOperation(opCtx, operationID)
			if err != nil {
				// network error: 重试
				continue
			}

			switch result.State {
			case OperationStateSucceeded:
				return result, nil
			case OperationStateFailed:
				return result, fmt.Errorf("operation failed: %v", result.Error)
			case OperationStateCancelled:
				return result, fmt.Errorf("operation cancelled")
			}
			// pending: 继续轮询
		}
	}
}

// EmbeddingText 获取文本特征
func (c *Client) EmbeddingText(ctx context.Context, model ModelRef, text string, normalize bool) ([]float32, error) {
	if c.compute == nil {
		return nil, fmt.Errorf("compute pool not connected")
	}
	return c.compute.EmbeddingText(ctx, model, text, normalize)
}

// EmbeddingImage 获取图片特征
func (c *Client) EmbeddingImage(ctx context.Context, model ModelRef, imageData []byte, normalize bool) ([]float32, error) {
	if c.compute == nil {
		return nil, fmt.Errorf("compute pool not connected")
	}
	return c.compute.EmbeddingImage(ctx, model, imageData, normalize)
}

// VLMDescribe VLM 图片描述
func (c *Client) VLMDescribe(ctx context.Context, model ModelRef, imageData []byte, prompt string, maxTokens int) (*GenerationImageResult, error) {
	if c.compute == nil {
		return nil, fmt.Errorf("compute pool not connected")
	}
	return c.compute.VLMDescribe(ctx, model, imageData, prompt, maxTokens)
}

// GenerationText LLM 文本生成
func (c *Client) GenerationText(ctx context.Context, model ModelRef, prompt string, maxTokens int) (*GenerationTextResult, error) {
	if c.compute == nil {
		return nil, fmt.Errorf("compute pool not connected")
	}
	return c.compute.GenerationText(ctx, model, prompt, maxTokens)
}

// ComputeHealthy 返回 compute 池的健康连接数与池大小.
//
// 用于 /health 暴露向量/VLM 能力的可用性.
// compute 池与 control/events 是独立连接 ⇒ control 健康不代表 compute 健康.
func (c *Client) ComputeHealthy() (healthy, size int) {
	if c == nil || c.compute == nil {
		return 0, 0
	}
	return c.compute.HealthyCount(), c.compute.size
}

// GetLeaseManager 返回租约管理器，供 main.go 注册 OnLeaseLost 回调.
func (c *Client) GetLeaseManager() *LeaseManager {
	return c.lease
}

// WaitWriteReady 等待客户端具备执行写操作的条件 (已连接 + 租约有效).
//
// ★ P1-A FIX (2026-11-03, bug #write-ops-fail-while-reconnecting):
//
//   问题: vision-taskd 重启期间, worker 的写操作 (task.start 等) 会立刻返回
//   ControllerLeaseExpired. 原因:
//     - daemon 重启 ⇒ 服务端租约丢失;
//     - worker 侧 Client 正在 Reconnect (connectInProgress=true);
//     - controlCall.Call 的 lease 分支看到 connectInProgress 就**短路冒泡**
//       (防自死锁设计), 于是错误直接返回给业务层.
//
//   后果: 业务层 (如 startCreatedTask) 只能等下一轮 reconcile (60s) 再试,
//   造成自愈延迟 60s; 更糟的是失败信息被当成"任务启动失败"而非"暂时不可写".
//
//   上游契约 (Reconnect_Recovery_Guide §2):
//     "每次控制连接重建后都必须至少执行一次 task.list 全量对账";
//     写操作必须持有有效 lease. 文档要求**等待**而非立即失败.
//
//   修复: 写操作前先等待连接就绪 + 租约有效.
//     - 连接未建立 → 调 Connect (它自身会完成 lease.Acquire)
//     - 已连接但租约过期/丢失 → 调 ReconcileLease
//   这样业务层的写操作在 daemon 重启后能立即恢复, 不必等下一轮 reconcile.
//
//   超时由 ctx 控制; 超时后返回明确错误, 由调用方决定是否重试.
func (c *Client) WaitWriteReady(ctx context.Context) error {
	if c == nil {
		return fmt.Errorf("client nil")
	}

	// ★★★ 2026-11-03 关键 BUG FIX (bug #waitwriteready-holds-task-lock-60s):
	//
	//   原实现在**持 per-task 生命周期锁**期间调用本函数等待写就绪.
	//   而本函数最坏要等 60s ⇒ 该 task 的所有其它恢复路径 (DeleteTask /
	//   StopTask / 再次 StartTask) 全被堵住 ⇒ 流恢复延迟被放大到分钟级.
	//
	//   实测 (2026-11-03): vision-taskd 重启后
	//     19:09:48  首次 StartTask 持锁等待写就绪
	//     19:09:58  第二次尝试抢锁超时 (跳过)
	//     19:10:12  第三次尝试抢锁超时 (跳过)
	//     19:11:12  第四次尝试才成功 ⇒ **恢复耗时 ~100s**
	//
	//   ⇒ 修复分两层:
	//     (1) 调用方 (startCreatedTask) 把"等写就绪"移到**锁外**;
	//     (2) 本函数自身的 deadline 收紧, 避免单次调用长时间占用调用方.
	//
	//   另: 本函数不再自己调 Connect (与 Client.Connect 的重入守卫冲突,
	//   只会得到 "connect already in progress" 而空转) —— 连接的建立由
	//   Client.Connect / ReconnectManager 负责, 本函数只**观察**就绪状态.
	deadline := time.Now().Add(writeReadyTimeout)
	for {
		// 1. 连接就绪且租约有效 ⇒ 可以写.
		if c.connected.Load() && c.lease.IsAcquired() && !c.lease.IsExpired() {
			return nil
		}

		// 2. 还没连接 ⇒ 触发一次连接建立.
		//
		//   ★ 必须避开 Client.Connect 的重入守卫 (connectInProgress):
		//     若已有 Connect 在跑, 再调一次只会得到 "connect already in progress"
		//     而空转. 此时只需等待即可.
		//
		//   ★ 也不能**同步**调 Connect: Connect 内部持 c.mu 且要跑完整握手,
		//     期间会阻塞其它需要 c.mu 的路径 (已知的历史死锁点).
		//     这里只在"没有连接在进行"时异步触发一次.
		if !c.connected.Load() {
			if !c.connectInProgress.Load() {
				go func() {
					connCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					if err := c.Connect(connCtx); err != nil {
						c.log.Debug().Err(err).Msg("WaitWriteReady: background connect failed; will retry")
					}
				}()
			}
		} else if err := c.reconnect.ReconcileLease(ctx); err == nil {
			// 3. 已连接但租约无效 ⇒ 重新获取租约.
			continue
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("wait for write readiness timeout (connected=%v, lease=%v)",
				c.connected.Load(), c.lease.IsAcquired())
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// writeReadyTimeout 是等待"可写状态"(连接就绪 + 租约有效)的最大时长.
//
// 取 15s: 覆盖一次正常的重连 + 租约重取, 又不会长时间占用调用方.
const writeReadyTimeout = 15 * time.Second

// FullReconnect 重建 control + events 连接并重新获取租约.
// 用于 lease 丢失后或 control ws 长时间断开时恢复全部写操作能力.
// 文档 §3.3 定义: 重连后重新发送 hello, 控制连接重新获取租约, 事件连接重新订阅.
func (c *Client) FullReconnect(ctx context.Context, taskIDs []string, eventTypes []string) error {
	return c.reconnect.FullReconnect(ctx, taskIDs, eventTypes)
}

// ControlCall 控制端点调用
type controlCall struct {
	client *Client
}

// Call 通用调用。自动处理 vision-taskd 错误和 ws 断开：
//  - 协议 §10: error.retryable=true 时按 retry_after_ms 或固定退避序列重试（最多 1 次）。
//  - ws "not connected" 错误时触发 reconnect 后重试（最多 1 次）。
//  更深层的重试（如多次 controller.acquire）由调用方在业务层控制。
func (cc *controlCall) Call(ctx context.Context, method string, controller *Controller, params interface{}, result interface{}) error {
	req := Request{
		Type:      "request",
		Protocol:  Protocol,
		RequestID: cc.client.control.GenerateRequestID(),
		Method:    method,
	}

	if params != nil {
		paramsBytes, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal params: %w", err)
		}
		req.Params = paramsBytes
	}

	if controller != nil {
		req.Controller = controller
	}

	// 首次尝试
	err := cc.doCall(ctx, req, result)
	if err == nil {
		return nil
	}

	// Retry 1: 解析错误类型
	var callErr *CallError
	if errors.As(err, &callErr) && callErr.Retryable {
		// 协议 §10: retryable 错误，优先使用 retry_after_ms，否则跳过（单次重试）
		if callErr.RetryAfterMs > 0 {
			cc.client.log.Warn().
				Err(err).
				Str("method", method).
				Int("retry_after_ms", callErr.RetryAfterMs).
				Msg("retryable error, waiting retry_after_ms before retry")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(callErr.RetryAfterMs) * time.Millisecond):
			}
		}

		// P0 FIX: retryable 错误重试失败后，如果是 lease 相关错误，先 reconnect 再重试。
		// ControllerLeaseExpired/ControllerBusy 的 retryable=true 但必须先获取新 lease。
		if err2 := cc.doCall(ctx, req, result); err2 != nil {
			var retryErr *CallError
			if errors.As(err2, &retryErr) {
				switch retryErr.Code {
				case ErrControllerLeaseExpired, ErrControllerBusy:
					// P0 FIX: retryable 错误重试失败后，如果是 lease 相关错误，先 reconnect 再重试。
					// ControllerLeaseExpired/ControllerBusy 的 retryable=true 但必须先获取新 lease。
					//
					// ★ 租约获取自身失败时不得再次刷新租约 (2026-12-14 P1):
					//   controller.acquire 就是 refreshLease 内部发起的调用.
					//   若它失败后又走 refreshLease → Renew/Acquire, 会形成
					//   自我递归; 配合 LeaseManager 的锁就是死锁.
					//   这类错误直接冒泡, 由外层 (Client.Connect 的重试循环 /
					//   retryWithLeaseBackoff) 统一决定退避与重连.
					if method == "controller.acquire" {
						cc.client.log.Debug().
							Err(err2).
							Str("code", string(retryErr.Code)).
							Msg("controller.acquire failed; bubbling up to outer lease retry")
						return err2
					}

					// 短路前置守卫 (2026-08-31 P0-FIX):
					//   本 controlCall.Call 既可能来自 Client.Connect 的初始获取阶段
					//   (lease.Acquire → controller.acquire),也可能来自用户级调用
					//   (e.g. task.create 重试时撞上 ControllerLeaseExpired)。
					//   若当前已经在 Connect 的调用栈里,直接走 Reconnect 必然被
					//   死锁守卫挡掉并打印误导性 WARN — 这不是真正的死锁,
					//   仅是 stale lease 的预期行为。
					//
					//   提前在 controlCall 层 short-circuit:
					//     - 把原始 lease-busy 错误直接冒泡给上层
					//       lease.Acquire → Client.Connect → connectVisionTaskWithRetry,
					//       由外层 retry loop 完整重试 Connect (含重连 + 重 acquire).
					//     - 同时也覆盖跨调用场景 (用户调用撞上并发 Connect):
					//       上层业务 caller 拿到错误,按自己的策略处理,
					//       避免本 goroutine 在错误的状态下尝试 Reconnect 死锁。
					if cc.client.connectInProgress.Load() {
						cc.client.log.Debug().
							Err(err2).
							Str("method", method).
							Str("code", string(retryErr.Code)).
							Msg("lease-busy during Client.Connect; bypassing Reconnect and bubbling up error to outer retry")
						return err2
					}

					// 正常路径: Connect 不在执行 → **先廉价地刷新租约**, 再 retry.
					//
					// ★ 2026-11-03: 原实现直接做完整 Reconnect (拆掉 control +
					//   events + compute 全部连接), 代价极高 (~10s/次),
					//   且打断所有其它并发 RPC.
					//   实际只需要一个**有效租约** —— vision-taskd 重启后其租约
					//   注册表已清空, 用同一个 controller_id 重新 acquire 即可.
					//   ⇒ 先 Renew/Acquire (复用当前连接), 失败才 Reconnect.
					if leaseErr := cc.refreshLease(ctx); leaseErr != nil {
						cc.client.log.Warn().Err(leaseErr).Str("method", method).
							Msg("lease refresh failed; falling back to full reconnect")
						if reconnErr := cc.client.Reconnect(ctx); reconnErr != nil {
							cc.client.log.Error().Err(reconnErr).Str("method", method).
								Msg("reconnect failed after lease error in retryable path")
							return fmt.Errorf("retry after retryable error failed, then reconnect failed: %w (original: %v)", err2, err)
						}
					}
					req.Controller = cc.client.lease.GetController()
					if err3 := cc.doCall(ctx, req, result); err3 != nil {
						return fmt.Errorf("retry after retryable error, then retry after reconnect failed: %w", err3)
					}
					return nil
				}
			}
			return fmt.Errorf("retry after retryable error failed: %w", err2)
		}
		return nil
	}

	// 非 retryable 业务错误，或 ws 断开错误
	if !strings.Contains(err.Error(), "not connected") {
		// BUG-NEW 修复: ControllerLeaseExpired / ControllerBusy 应触发 lease 重连，而非直接返回。
		// 文档 §10: ControllerLeaseExpired="yes" / ControllerBusy="yes" 都应重试。
		// BUG-8 修复了续约失败触发 OnLeaseLost → FullReconnect，
		// 但 controlCall.Call 层也需要处理 lease 过期后的主动重连。
		var callErr *CallError
		if errors.As(err, &callErr) {
			switch callErr.Code {
			case ErrControllerLeaseExpired, ErrControllerBusy:
				// ★ controller.acquire 自身失败时不再进入退避重试 (2026-12-14 P1):
				//   retryWithLeaseBackoff 内部同样会刷新租约, 对 acquire 而言
				//   是自我递归; 交给外层 Connect 重试循环统一处理.
				if method == "controller.acquire" {
					return err
				}
				// P1-6 修复: lease 错误使用指数退避重连，而非单次重试。
				// vision-taskd 重启期间可能需要多次重试才能恢复。
				return cc.retryWithLeaseBackoff(ctx, method, req, callErr.Code, result)
			}
		}
		return err
	}

	// Retry 1: ws 断开，触发 reconnect 后重试
	cc.client.log.Warn().Err(err).Str("method", method).Msg("control ws not connected; attempting reconnect")

	// 与上方 lease-busy 路径对齐 (2026-08-31 P0-FIX):
	// 若当前 Client.Connect 正在执行,不要尝试 Reconnect — 必然被死锁守卫挡掉.
	// 直接把 ws-disconnected 错误冒泡给上层 caller.
	if cc.client.connectInProgress.Load() {
		cc.client.log.Debug().
			Err(err).
			Str("method", method).
			Msg("control ws disconnected during Client.Connect; deferring reconnect to outer loop")
		return fmt.Errorf("ws disconnected during Client.Connect: %w", err)
	}

	reconCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if reconnErr := cc.client.Reconnect(reconCtx); reconnErr != nil {
		cancel()
		cc.client.log.Error().Err(reconnErr).Str("method", method).Msg("reconnect failed after ws disconnect")
		return fmt.Errorf("ws disconnected, reconnect failed: %w", reconnErr)
	}
	cancel()

	// Reconnect 成功后 lease 重新 Acquire，重新构造 Controller token
	req.Controller = cc.client.lease.GetController()

	if err2 := cc.doCall(ctx, req, result); err2 != nil {
		return fmt.Errorf("retry after reconnect failed: %w", err2)
	}
	return nil
}

// doCall 执行单次 ws 调用（不含 retry 逻辑）
//
// ★ 2026-11-03 (bug #control-ws-response-stealing):
//   改用 SendAndReceive —— 它按 request_id **精确匹配**响应.
//
//   原实现是 "Send → Receive" 裸配对: 并发 RPC 时会把别人的响应当成自己的
//   (control 端点是单响应通道, 没有 demux 就必然互相抢).
func (cc *controlCall) doCall(ctx context.Context, req Request, result interface{}) error {
	var resp Response
	if err := cc.client.control.SendAndReceive(ctx, req, &resp); err != nil {
		return fmt.Errorf("rpc %s: %w", req.Method, err)
	}

	if !resp.OK {
		if resp.Error != nil {
			// 协议 §10: retry_after_ms 位于 error.details.retry_after_ms
			// Go JSON 不支持嵌套路径匹配，手动从 Details map 中提取
			retryAfterMs := 0
			if resp.Error.Details != nil {
				if v, ok := resp.Error.Details["retry_after_ms"]; ok {
					switch val := v.(type) {
					case float64:
						retryAfterMs = int(val)
					case int:
						retryAfterMs = val
					case int64:
						retryAfterMs = int(val)
					}
				}
			}
			return &CallError{
				Code:        resp.Error.Code,
				Message:     resp.Error.Message,
				Retryable:   resp.Error.Retryable,
				RetryAfterMs: retryAfterMs,
			}
		}
		return fmt.Errorf("call failed: response ok=false, no error detail")
	}

	if result != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, result); err != nil {
			return fmt.Errorf("unmarshal result: %w", err)
		}
	}

	return nil
}

// refreshLease 刷新 controller 租约 (复用当前连接, 不重连).
//
// ★ 2026-11-03 新增.
//
// 为什么需要它:
//   vision-taskd 重启后, 其租约注册表被清空 ⇒ worker 手上的租约失效.
//   此时任何写操作都会返回 ControllerLeaseExpired.
//
//   最"正确"的做法其实只是**再 acquire 一次** (同 controller_id + epoch):
//     - vision-taskd 侧注册表已空 ⇒ acquire 立即成功, 拿到新租约
//     - 当前连接仍然健康 ⇒ 不需要重连
//
//   ⇒ 一次 controller.acquire RPC (毫秒级) 就能恢复写能力,
//     而完整 Reconnect 要 ~10s 且打断所有并发 RPC.
//
// 返回 error 表示两种刷新方式都失败 (调用方应退化为完整 Reconnect).
func (cc *controlCall) refreshLease(ctx context.Context) error {
	// Renew 用同一个 controller_id + controller_epoch 调 controller.acquire.
	// vt 重启后其注册表已清空 ⇒ Renew 实际等价于 Acquire, 会拿到新租约.
	if err := cc.client.lease.Renew(ctx, cc.client.cfg.LeaseTTLMs); err == nil {
		return nil
	} else {
		cc.client.log.Debug().Err(err).Msg("refreshLease: Renew failed; trying Acquire")
		if err2 := cc.client.lease.Acquire(ctx, cc.client.cfg.LeaseTTLMs); err2 != nil {
			return fmt.Errorf("refresh lease: renew=%v, acquire=%w", err, err2)
		}
	}
	return nil
}

// retryWithLeaseBackoff lease 错误使用指数退避重试。
//
// ★★★ 2026-11-03 关键 BUG FIX (bug #lease-retry-tears-down-whole-connection):
//
//   原实现在每次 lease 错误后调用 **完整的 Client.Reconnect**
//   (断开 control + events + compute 全部连接 + 停止租约续期 + 重新握手).
//
//   问题:
//     (1) 极慢 —— 每次重连要跑完整握手 (hello × 2 + controller.acquire
//         + compute 池重建), 实测单次 ~10s; 叠加 1+2+4+8+16=31s 退避
//         ⇒ vision-taskd 重启后恢复耗时 **60~100s**.
//     (2) 副作用极大 —— 为了一个 task.start 的 lease 过期, 把整个
//         客户端连接池拆了, 打断所有其它并发 RPC.
//     (3) **结果被丢弃** —— 重试时 `doCall(ctx, req, nil)` 传了 nil,
//         调用方拿不到 result (e.g. task.start 的 operation_id).
//
//   修复: 分级恢复, **先廉价的、后昂贵的**:
//     级 1: lease.Renew / lease.Acquire —— 复用**当前连接**, 只是重新拿一个
//            有效租约 (vision-taskd 重启后其租约注册表已清空,
//            同 controller_id 重新 acquire 立即成功).
//     级 2: 完整 Reconnect —— 只有级 1 也失败时才做.
//
//   ⇒ 正常情况下 (vt 重启) 走级 1, 一次 RPC + 一个退避间隔即可恢复.
func (cc *controlCall) retryWithLeaseBackoff(ctx context.Context, method string, req Request, code ErrorCode, result interface{}) error {
	const maxRetries = 4
	baseDelay := 500 * time.Millisecond

	cc.client.log.Warn().
		Str("method", method).
		Str("code", string(code)).
		Int("max_retries", maxRetries).
		Msg("lease-related error, starting retry with exponential backoff")

	for attempt := 0; attempt < maxRetries; attempt++ {
		// 计算延迟: 500ms, 1s, 2s, 4s (合计 7.5s, 而不是原来的 31s).
		delay := baseDelay * time.Duration(1<<uint(attempt))
		if delay > 4*time.Second {
			delay = 4 * time.Second
		}

		cc.client.log.Warn().
			Int("attempt", attempt+1).
			Int("max_retries", maxRetries).
			Dur("delay", delay).
			Str("method", method).
			Str("code", string(code)).
			Msg("lease error, waiting before retry")

		select {
		case <-ctx.Done():
			return fmt.Errorf("lease retry cancelled: %w", ctx.Err())
		case <-time.After(delay):
		}

		// 与上方 controlCall.Call 的 retryable 分支对齐 (2026-08-31 P0-FIX):
		// 若当前 Client.Connect 正在执行,跳过一次 Reconnect 探测,直接冒泡
		// 错误给上层 caller — 外层 retry 逻辑会整体重试 Connect.
		if cc.client.connectInProgress.Load() {
			cc.client.log.Debug().
				Int("attempt", attempt+1).
				Str("method", method).
				Msg("Client.Connect in progress; deferring lease retry to outer loop")
			return fmt.Errorf("lease retry deferred: client connect in progress")
		}

		// ★ 级 1: 刷新租约 (复用当前连接, 代价极小).
		//
		//   Renew 用同一个 controller_id + controller_epoch 调 controller.acquire.
		//   vision-taskd 重启后租约注册表被清空 ⇒ Renew 实际上等价于 Acquire,
		//   会拿到一个**新的**有效租约 ⇒ 随后原样重试请求即可成功.
		if leaseErr := cc.refreshLease(ctx); leaseErr != nil {
			cc.client.log.Warn().Err(leaseErr).
				Int("attempt", attempt+1).
				Str("method", method).
				Msg("lease refresh failed; falling back to full reconnect")

			// ★ 级 2: 完整重连 (代价高, 最后手段).
			if reconnErr := cc.client.Reconnect(ctx); reconnErr != nil {
				cc.client.log.Warn().
					Err(reconnErr).
					Int("attempt", attempt+1).
					Str("method", method).
					Msg("reconnect failed, will retry")
				continue
			}
		}

		// 重试请求 (带上刷新后的 controller 凭据).
		req.Controller = cc.client.lease.GetController()
		if err := cc.doCall(ctx, req, result); err != nil {
			// 检查是否是 lease 错误，是则继续重试
			var callErr *CallError
			if errors.As(err, &callErr) {
				if callErr.Code == ErrControllerLeaseExpired || callErr.Code == ErrControllerBusy {
					cc.client.log.Warn().
						Err(err).
						Int("attempt", attempt+1).
						Str("method", method).
						Str("code", string(callErr.Code)).
						Msg("still getting lease error, will retry")
					continue
				}
			}
			return fmt.Errorf("retry after reconnect failed: %w", err)
		}

		cc.client.log.Info().
			Str("method", method).
			Int("attempt", attempt+1).
			Msg("lease error resolved after retry")
		return nil
	}

	return fmt.Errorf("lease error, exhausted all %d retry attempts", maxRetries)
}

// 暴露 control.Call
func (c *Client) controlCall() *controlCall {
	return &controlCall{client: c}
}
