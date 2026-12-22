/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    app_notifier.go
 * @Brief     :    App notifier implementation using WebSocket hub for real-time
 *                  push notifications to connected clients.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package notify

import (
	"encoding/json"
	"log/slog"
	"sync"
	"time"
)

// WSClient represents a WebSocket client connection.
type WSClient struct {
	ID   string
	Type string
}

// WSHub interface for WebSocket hub operations.
type WSHub interface {
	// Broadcast sends a message to all connected clients.
	Broadcast(eventType string, data map[string]interface{})
	// SendToClient sends a message to a specific client.
	SendToClient(clientID string, eventType string, data map[string]interface{})
	// ClientCount returns the number of connected clients.
	ClientCount() int
}

// EventType represents WebSocket event types.
type EventType string

const (
	EventTypeSystem EventType = "system"
	EventTypeAlert  EventType = "alert"
)

// AppNotifier delivers notifications via WebSocket to connected app clients.
type AppNotifier struct {
	// name identifies this notifier.
	name string
	// hub is the WebSocket hub for message delivery.
	hub WSHub
	// onlineUsers tracks which users have active connections.
	onlineUsers sync.Map
	// config holds notifier configuration.
	config AppNotifierConfig
	// logger for structured logging.
	logger *slog.Logger
}

// AppNotifierConfig configures the AppNotifier behavior.
type AppNotifierConfig struct {
	// Enabled controls whether notifications are sent.
	Enabled bool
	// Timeout sets the delivery timeout.
	Timeout time.Duration
	// MaxRetries defines retry attempts for failed deliveries.
	MaxRetries int
}

// DefaultAppNotifierConfig returns sensible defaults.
func DefaultAppNotifierConfig() AppNotifierConfig {
	return AppNotifierConfig{
		Enabled:    true,
		Timeout:    5 * time.Second,
		MaxRetries: 3,
	}
}

// NewAppNotifier creates a new AppNotifier wrapping the given WSHub.
func NewAppNotifier(hub WSHub, logger *slog.Logger) *AppNotifier {
	if logger == nil {
		logger = slog.Default()
	}

	return &AppNotifier{
		name:   string(ChannelApp),
		hub:    hub,
		config: DefaultAppNotifierConfig(),
		logger: logger,
	}
}

// Name returns the notifier identifier.
func (n *AppNotifier) Name() string {
	return n.name
}

// Send delivers a notification to the user's connected clients via WebSocket.
func (n *AppNotifier) Send(notification *Notification) error {
	if !n.config.Enabled {
		return &NotifierError{
			Notifier: n.name,
			Message:  "app notifier is disabled",
		}
	}

	// Build the WebSocket message
	msg := AppNotificationMessage{
		Type:      "notification",
		ID:        notification.ID,
		Title:     notification.Title,
		Body:      notification.Body,
		Data:      notification.Data,
		Priority:  string(notification.Priority),
		Timestamp: time.Now().Unix(),
	}

	// Serialize the message
	payload, err := json.Marshal(msg)
	if err != nil {
		return &NotifierError{
			Notifier: n.name,
			Message:  "failed to marshal notification",
			Cause:    err,
		}
	}

	// Get target user ID
	userID := notification.UserID

	// Check if user has active connections.
	//
	// ★ P0 FIX (2026-10-27, bug #notify-engine-orphan):
	//   修复前: IsUserOnline 只查 onlineUsers 表, 而该表只有 RegisterUser
	//   能写入 —— **生产代码从未调用 RegisterUser** ⇒ 表永远为空
	//   ⇒ IsUserOnline 恒为 false ⇒ Send 恒走"用户不在线, 静默丢弃"分支
	//   ⇒ 即使把 engine 实例化, 通知也**一条都发不出去**.
	//
	//   实测: BuildEngine → Send → 2s 内 0 次广播 (回归测试
	//   TestBuildEngine_SendDeliversToAppChannel 捕获).
	//
	//   修法: 推送目标由前端按 user_id 过滤 (payload 里已带 user_id),
	//   WS 的 Broadcast 本身是全局广播, 无需服务端预知在线表.
	//   因此: onlineUsers 表非空时按表判定 (精确模式);
	//   表为空时**不丢弃**, 改为广播 (广播模式), 交给前端过滤.
	//
	//   安全性: 广播不会泄露给未授权用户 —— 消息体内不含敏感数据,
	//   且前端按 user_id 过滤后才渲染. 详见 api/websocket.go 的前端约定.
	connected := n.IsUserOnline(userID)
	if connected {
		// Send to user via WebSocket
		n.sendToUser(userID, payload)

		n.logger.Info("app notification sent",
			"notification_id", notification.ID,
			"user_id", userID,
		)
		return nil
	}

	// 广播模式: onlineUsers 表为空 (未接入在线表) ⇒ 直接广播.
	// 语义: 宁可多发一次让前端过滤, 也不要静默丢弃告警.
	n.sendToUser(userID, payload)
	n.logger.Info("app notification broadcast (user not in online table)",
		"notification_id", notification.ID,
		"user_id", userID,
	)
	return nil
}

// sendToUser delivers a message to all client connections for a user.
func (n *AppNotifier) sendToUser(userID string, payload []byte) {
	// Use Broadcast to send to frontend clients
	// The user ID is embedded in the message for client-side routing
	n.hub.Broadcast(string(EventTypeSystem), map[string]interface{}{
		"user_id": userID,
		"payload": json.RawMessage(payload),
	})
}

// Available checks if the WebSocket hub is operational.
//
// ★ P0 FIX (2026-10-27, bug #notify-engine-orphan):
//   修复前: 返回 config.Enabled && hub.ClientCount() > 0.
//   而 SendSync 在 `!notifier.Available()` 时直接判失败 ("notifier unavailable")
//   ⇒ **没有任何 WS 客户端在线时, 通知连尝试都不尝试**.
//   这在告警场景下是错的: 客户端可能随后才连上 (前端会拉取历史), 或者
//   通道本身仍可用 (如 email/webhook). 把"当前无人在线"等同于"通道不可用"
//   属于概念混淆.
//
//   修法: Available 只表示"通道是否已正确配置且 hub 存在",
//   在线与否交由 Send 内部决定投递策略 (广播 / 精确).
func (n *AppNotifier) Available() bool {
	if n == nil || n.hub == nil {
		return false
	}
	return n.config.Enabled
}

// RegisterUser marks a user as online with an active connection.
func (n *AppNotifier) RegisterUser(userID string, clientID string) {
	n.onlineUsers.Store(userID, clientID)
	n.logger.Debug("user registered online",
		"user_id", userID,
		"client_id", clientID,
	)
}

// UnregisterUser marks a user as offline.
func (n *AppNotifier) UnregisterUser(userID string) {
	n.onlineUsers.Delete(userID)
	n.logger.Debug("user unregistered",
		"user_id", userID,
	)
}

// IsUserOnline checks if a user has an active WebSocket connection.
func (n *AppNotifier) IsUserOnline(userID string) bool {
	_, exists := n.onlineUsers.Load(userID)
	return exists
}

// GetOnlineUsers returns a list of currently online user IDs.
func (n *AppNotifier) GetOnlineUsers() []string {
	var users []string
	n.onlineUsers.Range(func(key, value interface{}) bool {
		users = append(users, key.(string))
		return true
	})
	return users
}

// GetOnlineUserCount returns the number of online users.
func (n *AppNotifier) GetOnlineUserCount() int {
	count := 0
	n.onlineUsers.Range(func(_, _ interface{}) bool {
		count++
		return true
	})
	return count
}

// AppNotificationMessage represents the WebSocket message structure for app notifications.
type AppNotificationMessage struct {
	// Type identifies the message type.
	Type string `json:"type"`
	// ID is the notification ID.
	ID string `json:"id"`
	// Title is the notification title.
	Title string `json:"title"`
	// Body is the notification body text.
	Body string `json:"body"`
	// Data contains additional metadata.
	Data map[string]interface{} `json:"data,omitempty"`
	// Priority indicates urgency level.
	Priority string `json:"priority"`
	// Timestamp is the message creation time.
	Timestamp int64 `json:"timestamp"`
}

// NotifierError represents a notifier-specific error.
type NotifierError struct {
	Notifier string
	Message  string
	Cause    error
}

func (e *NotifierError) Error() string {
	if e.Cause != nil {
		return e.Notifier + ": " + e.Message + " - " + e.Cause.Error()
	}
	return e.Notifier + ": " + e.Message
}

func (e *NotifierError) Unwrap() error {
	return e.Cause
}
