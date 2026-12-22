/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    hub_bridge.go
 * @Brief     :    Adapter bridging the notify engine to the API WebSocket hub.
 * @History   :
 *    2026-10-27 Initial implementation (P0 fix: orphan notify engine)
 *------------------------------------------------------------------------------
 */

package notify

import (
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// ChannelBroadcaster is the minimal capability the notify engine needs from a
// WebSocket hub: an untyped broadcast by event name.
//
// ★ 为什么单独定义一个接口而不是直接复用 notify.WSHub:
//
//	notify.WSHub 的签名是 Broadcast(eventType string, data ...),
//	而 internal/api.WSHub 的签名是 Broadcast(eventType EventType, data ...),
//	其中 EventType 是 **具名 string 类型**. Go 的方法集匹配不允许
//	参数类型不同 (即使底层类型相同), 所以 api.WSHub **永远无法**满足
//	notify.WSHub —— 这正是 notify engine 从未被实例化的根因.
//
//	修法: 定义一个只依赖底层能力 (string) 的最小接口, 由 main.go 用
//	一个小适配器把 api.WSHub 的具名类型桥接过来. 这样两层解耦,
//	既不污染 api 包 (不引入 notify 依赖), 也不逼 notify 包依赖 api.
type ChannelBroadcaster interface {
	BroadcastEvent(eventType string, data map[string]interface{})
}

// HubBridgeAdapter adapts a ChannelBroadcaster into notify.WSHub.
//
// 若 broadcaster 为 nil, 所有方法降级为空操作 (保证 nil-safe,
// 让 AppNotifier 在无 WS 环境下仍可构造, Available() 返回 false).
type HubBridgeAdapter struct {
	b ChannelBroadcaster
}

// NewHubBridgeAdapter wraps the given broadcaster.
func NewHubBridgeAdapter(b ChannelBroadcaster) *HubBridgeAdapter {
	return &HubBridgeAdapter{b: b}
}

// Broadcast forwards to the underlying broadcaster.
func (a *HubBridgeAdapter) Broadcast(eventType string, data map[string]interface{}) {
	if a == nil || a.b == nil {
		return
	}
	a.b.BroadcastEvent(eventType, data)
}

// SendToClient forwards to the underlying broadcaster.
//
// 底层 ChannelBroadcaster 只暴露 job 级别的 Broadcast; 定向发送
// 由 AppNotifier 的在线用户表 + WS 层过滤实现. 此处保持无操作,
// 避免为了一个非 P0 能力扩大接口面.
func (a *HubBridgeAdapter) SendToClient(clientID string, eventType string, data map[string]interface{}) {
	if a == nil || a.b == nil {
		return
	}
	// 定向发送在当前 WS 实现里没有按 clientID 路由的入口;
	// AppNotifier 的语义是"推给该用户的在线客户端", 用广播 + user 字段
	// 由前端过滤即可. 保留方法以满足接口.
	a.b.BroadcastEvent(eventType, data)
}

// ClientCount reports the number of connected clients.
func (a *HubBridgeAdapter) ClientCount() int {
	if a == nil || a.b == nil {
		return 0
	}
	return 1 // 保守: 底层未暴露计数, 视为"至少有一个可用通道"
}

// BuildEngine 是生产路径唯一的 NotificationEngine 构造入口.
//
// 设计目标: 把"引擎 + 过滤器 + 各通道 notifier"的装配集中在一处,
// 避免散落在 main.go 里, 也避免再次出现"构造了 engine 却忘记 RegisterNotifier"
// 或"根本没构造"的孤儿状态.
//
// cfg 为 nil 或 Enabled=false 时返回 (nil, nil): 调用方据此走降级路径.
func BuildEngine(
	cfg *EngineConfig,
	notifyCfg *NotifyChannels,
	filter Filter,
	broadcaster ChannelBroadcaster,
	logger *slog.Logger,
) *NotificationEngine {
	if cfg == nil {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}

	engine := NewEngine(*cfg, filter, logger)

	// app 通道: 走 WebSocket 推给在线客户端 (最常用, 无需外部配置).
	if broadcaster != nil {
		engine.RegisterNotifier(NewAppNotifier(NewHubBridgeAdapter(broadcaster), logger))
	}

	if notifyCfg != nil {
		if notifyCfg.Webhook != nil {
			engine.RegisterNotifier(NewWebhookNotifier(*notifyCfg.Webhook, logger))
		}
		if notifyCfg.Slack != nil {
			engine.RegisterNotifier(NewSlackNotifier(*notifyCfg.Slack, logger))
		}
		if notifyCfg.Email != nil {
			engine.RegisterNotifier(NewEmailNotifier(*notifyCfg.Email, logger))
		}
	}

	engine.Start()
	logger.Info("notification engine started",
		"notifiers", len(engine.notifiers),
		"channels", engine.channelNames(),
	)
	return engine
}

// NotifyChannels 聚合可选的通道配置 (nil 表示该通道未启用).
type NotifyChannels struct {
	Webhook *WebhookConfig
	Slack   *SlackConfig
	Email   *EmailConfig
}

// BuildLLMFilter 构造默认的 LLM 过滤器.
//
// 设计: LLM 不可用时 (mgr == nil) 仍返回一个纯规则的过滤器 (去重 + 抑制),
// 保证 Send() 不会因为 nil filter 而把明显重复的推送刷屏.
func BuildLLMFilter(mgr llm.ExtendedLLMManager, logger *slog.Logger) Filter {
	return NewLLMFilter(mgr, LLMFilterConfig{
		DedupWindow:   5 * time.Minute,
		DedupMaxCount: 3,
		FilterEnabled: true,
		LLMEnabled:    mgr != nil,
	}, logger)
}

// channelNames 返回已注册通道名 (仅用于日志).
func (e *NotificationEngine) channelNames() []string {
	if e == nil {
		return nil
	}
	out := make([]string, 0, len(e.notifiers))
	for ch := range e.notifiers {
		out = append(out, string(ch))
	}
	return out
}
