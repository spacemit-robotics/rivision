/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    events.go
 * @Package   :    visiontask
 * @Brief     :    vision-task 事件订阅与分发: 订阅 events 端点,解析 v1.x 协议事件并回调上层 EventHandler (含报警、检测、CLIP/VLM 等扩展事件)。
 * @Component :    Vision Task Event Dispatcher
 * @Backend   :    vision-taskd (WebSocket, vision-task/v1 protocol)
 *
 *------------------------------------------------------------------------------
 */
package visiontask

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// EventHandler 事件处理器接口
//
// ★ v1.x 协议扩展 (基于 vision-taskd 0.1.10):
//   - embedding.image: CLIP Video 异步事件流 (独立事件流, 不依赖 alarm.enriched)
//   - vlm.description: VLM 异步事件流 (独立事件流, 不依赖 alarm.enriched)
//   - task.health, output.state_changed: 新增运维事件
//   所有事件通过 alarm_id 关联, 顺序不固定 (协议 §3.5).
type EventHandler interface {
	OnTaskStateChanged(*Event)
	OnAlarmEvent(*Event)
	OnAlarmEnriched(*Event)
	OnDetection(*Event)
	OnEmbeddingImage(*Event)   // ★ 新增: CLIP Video 独立事件
	OnVLMDescription(*Event)   // ★ 新增: VLM 独立事件
	OnTaskHealth(*Event)       // ★ 新增: 任务健康事件
	OnOutputStateChanged(*Event) // ★ 新增: 输出状态事件
	OnDeliveryGap(*DeliveryGap)
	OnHeartbeat(*Heartbeat)
}

// DefaultEventHandler 默认事件处理器
type DefaultEventHandler struct{}

// OnTaskStateChanged 处理状态变更
func (h *DefaultEventHandler) OnTaskStateChanged(e *Event) {}

// OnAlarmEvent 处理告警事件
func (h *DefaultEventHandler) OnAlarmEvent(e *Event) {}

// OnAlarmEnriched 处理富化告警
func (h *DefaultEventHandler) OnAlarmEnriched(e *Event) {}

// OnDetection 处理检测事件
func (h *DefaultEventHandler) OnDetection(e *Event) {}

// OnEmbeddingImage 处理 CLIP Video 独立事件 (v1.x 新增)
func (h *DefaultEventHandler) OnEmbeddingImage(e *Event) {}

// OnVLMDescription 处理 VLM 独立事件 (v1.x 新增)
func (h *DefaultEventHandler) OnVLMDescription(e *Event) {}

// OnTaskHealth 处理任务健康事件 (v1.x 新增)
func (h *DefaultEventHandler) OnTaskHealth(e *Event) {}

// OnOutputStateChanged 处理输出状态变更 (v1.x 新增)
func (h *DefaultEventHandler) OnOutputStateChanged(e *Event) {}

// OnDeliveryGap 处理事件缺口
func (h *DefaultEventHandler) OnDeliveryGap(gap *DeliveryGap) {}

// OnHeartbeat 处理心跳
func (h *DefaultEventHandler) OnHeartbeat(hb *Heartbeat) {}

// EventManager 事件管理器
type EventManager struct {
	client *Client
	log    zerolog.Logger

	// ctx 是事件循环的 context, 传递给 handler 用于取消下游 DB/Qdrant 操作
	ctx context.Context

	handler EventHandler

	mu             sync.RWMutex
	runtimeEpoch   string
	subscriptionID string

	// generation tracking: 协议 §8.2 要求核对 task_id+generation,
	// 任务删除重建后旧 generation 的事件必须丢弃。
	// key=taskID, value=已知最大 generation。
	taskGenerations map[string]int

	// epochChangeCallbacks 在 runtime_epoch 变化时触发 (由调用方实现 task.list 同步)
	muEpochCb        sync.RWMutex
	epochChangeCb    func(oldEpoch, newEpoch string)

	// onDisconnected 在事件循环非正常退出时触发 (idle timeout / receive error),
	// 由 Client 注册为整体重连信号。worker 上层据此恢复 events 订阅。
	onDisconnected func(reason string)

	stopCh chan struct{}
	doneCh chan struct{}
}

// SetOnDisconnected 注册事件循环断开回调.
// 当 eventLoop 因 idle 超时或 receive 错误退出时 (非 ctx/stopCh 主动 cancel),
// 会同步触发该回调, 供 Client 触发 FullReconnect 恢复事件订阅.
func (m *EventManager) SetOnDisconnected(cb func(reason string)) {
	m.mu.Lock()
	m.onDisconnected = cb
	m.mu.Unlock()
}

// SetKnownGenerations 设置已知的 task->generation 映射.
// 由 stream.Manager.ReconcileWithVisionTaskd 调用, 避免事件先于 task.list 到达时被误判为旧事件.
func (m *EventManager) SetKnownGenerations(taskGenerations map[string]int) {
	m.mu.Lock()
	if m.taskGenerations == nil {
		m.taskGenerations = make(map[string]int)
	}
	for k, v := range taskGenerations {
		if v > m.taskGenerations[k] {
			m.taskGenerations[k] = v
		}
	}
	m.mu.Unlock()
}

// SetEpochChangeCallback 设置 runtime_epoch 变化回调.
// 协议 §3.3: 新 runtime_epoch 表示服务端重启, 客户端应调用 task.list/task.get 同步状态,
// 不沿用旧 operation_id 或 lease_token.
func (m *EventManager) SetEpochChangeCallback(cb func(oldEpoch, newEpoch string)) {
	m.muEpochCb.Lock()
	m.epochChangeCb = cb
	m.muEpochCb.Unlock()
}

// triggerEpochChange 在 runtime_epoch 变化时触发回调 (由调用方实现 task.list 同步)
func (m *EventManager) triggerEpochChange(oldEpoch, newEpoch string) {
	if oldEpoch == "" || oldEpoch == newEpoch {
		return
	}
	m.muEpochCb.RLock()
	cb := m.epochChangeCb
	m.muEpochCb.RUnlock()
	if cb != nil {
		m.log.Warn().
			Str("old_epoch", oldEpoch).
			Str("new_epoch", newEpoch).
			Msg("runtime epoch changed, triggering sync callback")
		cb(oldEpoch, newEpoch)
	}
}

// triggerDisconnect 在事件循环非正常退出时回调, 由 Client 调度 FullReconnect 恢复.
// 仅在设置了 onDisconnected 时触发; nil-safe.
func (m *EventManager) triggerDisconnect(reason string) {
	m.mu.RLock()
	cb := m.onDisconnected
	m.mu.RUnlock()
	if cb == nil {
		return
	}
	m.log.Warn().Str("reason", reason).Msg("eventLoop exited unexpectedly, triggering reconnect callback")
	cb(reason)
}

// NewEventManager 创建事件管理器
func NewEventManager(client *Client, handler EventHandler, log zerolog.Logger) *EventManager {
	return &EventManager{
		client:  client,
		handler: handler,
		log:     log.With().Str("component", "events").Logger(),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

// Subscribe 订阅事件
func (m *EventManager) Subscribe(ctx context.Context, taskIDs []string, eventTypes []string) error {
	m.log.Info().
		Strs("task_ids", taskIDs).
		Strs("event_types", eventTypes).
		Msg("subscribing to events")

	filter := &SubscribeFilter{
		TaskIDs:    taskIDs,
		EventTypes: eventTypes,
	}

	req := SubscribeRequest{
		Type:      "subscribe",
		Protocol:  Protocol,
		RequestID: m.client.events.GenerateRequestID(), // 使用 events wsClient 的 ID 生成器，保持与发送连接的语义一致
		Filter:    filter,
	}

	var resp SubscribedResponse
	if err := m.client.events.SendAndReceive(ctx, req, &resp); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	m.mu.Lock()
	oldEpoch := m.runtimeEpoch
	m.subscriptionID = resp.SubscriptionID
	m.runtimeEpoch = resp.RuntimeEpoch
	m.mu.Unlock()

	m.triggerEpochChange(oldEpoch, resp.RuntimeEpoch)

	m.log.Info().
		Str("request_id", req.RequestID).
		Str("endpoint", "events").
		Str("subscription_id", resp.SubscriptionID).
		Str("runtime_epoch", resp.RuntimeEpoch).
		Msg("subscribed successfully")

	return nil
}

// Unsubscribe 取消订阅
func (m *EventManager) Unsubscribe() {
	m.mu.Lock()
	m.subscriptionID = ""
	m.mu.Unlock()
}

// GetRuntimeEpoch 获取当前 runtime epoch
func (m *EventManager) GetRuntimeEpoch() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.runtimeEpoch
}

// SetRuntimeEpoch 设置 runtime epoch
func (m *EventManager) SetRuntimeEpoch(epoch string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runtimeEpoch = epoch
}

// Start 开始处理事件
//
// 启动一个 supervisor goroutine: 持续重启 eventLoop 直到 ctx 取消或 stopCh 关闭.
// 每次 eventLoop 退出 (无论 idle 超时 / receive 错误 / panic) 都会触发 FullReconnect
// 重新建立 events 连接, 然后再启动下一轮 eventLoop. 这样:
//  1. events ws 短暂断开后能自动恢复, 不再永久丢失事件
//  2. runtime_epoch 变化后的事件订阅也能复用 FullReconnect 路径
func (m *EventManager) Start(ctx context.Context) {
	m.ctx = ctx
	go m.supervise(ctx)
}

// supervise 事件循环 supervisor: 反复启动 eventLoop 直到 ctx 取消.
//
// ★ P0 FIX (2026-09-02, bug #worker-app-panic):
//   修复前: doneCh 由 eventLoop 的 defer close(m.doneCh) 关闭.
//           但 supervise 会循环重启 eventLoop, 第二次进入 eventLoop 时
//           defer close(m.doneCh) 关闭已关闭的 channel → panic: close of closed channel.
//           panic 发生在 defer 注册时, recover 无法捕获.
//   修复后: doneCh 由 supervise 退出时关闭, eventLoop 不再操作 doneCh.
func (m *EventManager) supervise(ctx context.Context) {
	defer close(m.doneCh)

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		default:
		}

		// 单次 eventLoop (在内部正常退出或异常退出时返回)
		m.eventLoop(ctx)

		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		default:
			// eventLoop 已退出 (因 idle / receive 错误 / panic).
			// onDisconnected 回调会触发 FullReconnect 重新订阅;
			// 这里 sleep 短暂避免 busy loop, 然后再次启动 eventLoop
			// (此时 client.events 已被 reconnect 替换).
			time.Sleep(1 * time.Second)
			m.log.Info().Msg("eventLoop supervisor: restarting event loop")
		}
	}
}

// eventLoop 事件循环
//
// 协议 §3.3: events 通道约每 15 秒发 heartbeat, 连续 45 秒无事件/心跳应主动重连.
// 实现: 用 ReadDeadline + 心跳活跃时间双重检测, 超过 45s 无活跃则关闭连接
// 由上层 (ReconnectManager.FullReconnect) 触发重连.
//
// 非 ctx/stopCh 主动 cancel 的退出 (idle timeout / receive error / 异常) 必须
// 触发 onDisconnected 回调, 由 Client 调度 FullReconnect. 否则事件订阅会永久
// 断开, alarm/detection/inference.detections 全部丢失.
//
// ★ P0 FIX (2026-09-02, bug #worker-app-panic):
//   修复前: defer close(m.doneCh) 在此注册, supervise 循环重启时第二次进入
//           会 panic: close of closed channel, 且 recover 无法捕获 (panic 发生在
//           defer 注册阶段, 后注册的 recover defer 永远不会被触发).
//   修复后: doneCh 由 supervise 关闭, eventLoop 不再操作 doneCh.
func (m *EventManager) eventLoop(ctx context.Context) {
	defer func() {
		// 兜底 panic 隔离: eventLoop 内部 panic 不应杀死 worker 进程
		if r := recover(); r != nil {
			m.log.Error().Interface("panic", r).Msg("eventLoop recovered from panic")
			m.triggerDisconnect("eventLoop panic")
		}
	}()

	idleTimeout := 45 * time.Second
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()

	resetTimer := func() {
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(idleTimeout)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-idleTimer.C:
			// 协议 §3.3: 45s 无事件, 视为连接已断, 主动关闭
			m.log.Warn().Dur("idle", idleTimeout).Msg("events channel idle beyond 45s; forcing reconnect")
			m.client.events.Disconnect()
			m.triggerDisconnect("events idle 45s")
			return
		default:
		}

		// 接收消息
		//
		// ★ 必须给 Receive 一个可取消的超时: 服务端可能停止发送应用层事件和
		//   心跳但保持 TCP/WebSocket 连接, 此时 Receive 会一直阻塞, 循环再也
		//   回不到上面的 idleTimer 分支, 45s 空闲检测形同虚设. 底层读取超时
		//   是 10 分钟, 且 WebSocket pong 会不断延长它, 因此不能依赖底层.
		recvCtx, recvCancel := context.WithTimeout(ctx, idleTimeout)
		data, err := m.client.events.Receive(recvCtx)
		timedOut := recvCtx.Err() == context.DeadlineExceeded
		recvCancel()
		if err != nil {
			// ctx 或 stopCh cancel: 正常退出, 不触发重连
			if ctx.Err() != nil {
				return
			}
			if timedOut {
				m.log.Warn().Dur("idle", idleTimeout).Msg("events channel idle beyond 45s; forcing reconnect")
				m.client.events.Disconnect()
				m.triggerDisconnect("events idle 45s")
				return
			}
			m.log.Error().Err(err).Msg("receive error")
			m.triggerDisconnect("events receive error: " + err.Error())
			return
		}

		// 收到任何消息重置 45s 计时器
		resetTimer()

		// 解析消息类型
		var msgType struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &msgType); err != nil {
			m.log.Error().Err(err).Msg("unmarshal message type")
			continue
		}

		switch msgType.Type {
		case "heartbeat":
			m.handleHeartbeat(data)
		case "event":
			m.handleEvent(data)
		case "delivery_gap":
			m.handleDeliveryGap(data)
		default:
			m.log.Warn().Str("type", msgType.Type).Msg("unknown message type")
		}
	}
}

// handleHeartbeat 处理心跳
func (m *EventManager) handleHeartbeat(data []byte) {
	var hb Heartbeat
	if err := json.Unmarshal(data, &hb); err != nil {
		m.log.Error().Err(err).Msg("unmarshal heartbeat")
		return
	}

	m.mu.Lock()
	oldEpoch := m.runtimeEpoch
	m.runtimeEpoch = hb.RuntimeEpoch
	m.mu.Unlock()

	// 协议 §3.3: 新 runtime_epoch 表示服务端已重启, 应调用 task.list 同步状态
	m.triggerEpochChange(oldEpoch, hb.RuntimeEpoch)

	if m.handler != nil {
		m.handler.OnHeartbeat(&hb)
	}
}

// handleEvent 处理事件
func (m *EventManager) handleEvent(data []byte) {
	var event Event
	if err := json.Unmarshal(data, &event); err != nil {
		m.log.Error().Err(err).Msg("unmarshal event")
		return
	}

	m.log.Debug().
		Str("event_id", event.EventID).
		Str("event_type", event.EventType).
		Str("task_id", event.TaskID).
		Int("generation", event.Generation).
		Int64("wall_time_ms", event.WallTimeMs).
		Msg("received event")

	// 协议 §8.2: 核对 task_id + generation.
	// 任务删除重建后旧 generation 的迟到事件必须丢弃.
	// 如果事件 generation 小于已知的最大 generation, 说明是旧实例的迟到事件, 丢弃.
	if event.TaskID != "" && event.Generation > 0 {
		m.mu.Lock()
		if m.taskGenerations == nil {
			m.taskGenerations = make(map[string]int)
		}
		knownGen, haveKnown := m.taskGenerations[event.TaskID]
		// 更新已知最大 generation (事件可能先于 task.list 到达)
		if !haveKnown || event.Generation > knownGen {
			m.taskGenerations[event.TaskID] = event.Generation
		} else if event.Generation < knownGen {
			// 已知有更新 generation, 当前事件是旧实例的迟到事件, 丢弃
			m.mu.Unlock()
			m.log.Warn().
				Str("task_id", event.TaskID).
				Int("event_gen", event.Generation).
				Int("known_gen", knownGen).
				Msg("dropping stale event: generation behind known value")
			return
		}
		m.mu.Unlock()
	}

	// 更新 runtime epoch
	m.mu.Lock()
	oldEpoch := m.runtimeEpoch
	m.runtimeEpoch = event.RuntimeEpoch
	m.mu.Unlock()

	// 协议 §3.3: 事件中也可能携带新 runtime_epoch, 触发同步回调
	m.triggerEpochChange(oldEpoch, event.RuntimeEpoch)

	if m.handler == nil {
		return
	}

	// 协议 §3.5: 不能假设 embedding.image 一定先于 vlm.description 到达,
	// 也不能仅根据事件到达顺序关联数据; 必须用 alarm_id 关联.
	// 所有终态事件都被分发到对应 handler:
	//   - completed | failed | unavailable | dropped | disabled 都是合法终态
	switch event.EventType {
	case "task.state_changed":
		m.handler.OnTaskStateChanged(&event)
	case "task.health":
		m.handler.OnTaskHealth(&event)
	case "output.state_changed":
		m.handler.OnOutputStateChanged(&event)
	case "alarm.event":
		m.handler.OnAlarmEvent(&event)
	case "alarm.enriched":
		m.handler.OnAlarmEnriched(&event)
	case "embedding.image":
		m.handler.OnEmbeddingImage(&event)
	case "vlm.description":
		m.handler.OnVLMDescription(&event)
	case "inference.detections":
		m.handler.OnDetection(&event)
	default:
		m.log.Debug().Str("event_type", event.EventType).Msg("unhandled event type")
	}
}

// handleDeliveryGap 处理事件缺口
func (m *EventManager) handleDeliveryGap(data []byte) {
	var gapWrapper struct {
		DeliveryGap DeliveryGap `json:"delivery_gap"`
	}

	if err := json.Unmarshal(data, &gapWrapper); err != nil {
		m.log.Error().Err(err).Msg("unmarshal delivery gap")
		return
	}

	m.log.Warn().
		Int("dropped_events", gapWrapper.DeliveryGap.DroppedEvents).
		Msg("event delivery gap detected")

	if m.handler != nil {
		m.handler.OnDeliveryGap(&gapWrapper.DeliveryGap)
	}
}

// Stop 停止事件管理器
func (m *EventManager) Stop() {
	select {
	case <-m.stopCh:
		return
	default:
		close(m.stopCh)
	}
}

// Wait 等待完成
func (m *EventManager) Wait() {
	<-m.doneCh
}
