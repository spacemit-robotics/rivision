/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    notifier.go
 * @Brief     :    Core notification interfaces and data structures.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package notify

import (
	"time"

	"github.com/google/uuid"
)

// Channel represents the delivery channel for a notification.
type Channel string

const (
	// ChannelApp delivers notifications via the in-app WebSocket.
	ChannelApp Channel = "app"
	// ChannelEmail delivers notifications via SMTP email.
	ChannelEmail Channel = "email"
	// ChannelWebhook delivers notifications via HTTP webhook.
	ChannelWebhook Channel = "webhook"
	// ChannelSlack delivers notifications to Slack.
	ChannelSlack Channel = "slack"
)

// Priority represents the urgency level of a notification.
type Priority string

const (
	// PriorityLow low priority notification.
	PriorityLow Priority = "low"
	// PriorityMedium medium priority notification.
	PriorityMedium Priority = "medium"
	// PriorityHigh high priority notification.
	PriorityHigh Priority = "high"
	// PriorityCritical critical notification requiring immediate attention.
	PriorityCritical Priority = "critical"
)

// Status represents the delivery status of a notification.
type Status string

const (
	// StatusPending notification is queued for delivery.
	StatusPending Status = "pending"
	// StatusSent notification was delivered successfully.
	StatusSent Status = "sent"
	// StatusFailed notification delivery failed.
	StatusFailed Status = "failed"
)

// Notification represents a single notification to be delivered.
type Notification struct {
	// ID uniquely identifies the notification.
	ID string `json:"id"`
	// UserID is the target user for this notification.
	UserID string `json:"user_id"`
	// Title is the notification title.
	Title string `json:"title"`
	// Body is the notification body text.
	Body string `json:"body"`
	// Data contains additional metadata (camera_id, alert_id, etc.).
	Data map[string]interface{} `json:"data,omitempty"`
	// Channel specifies how to deliver the notification.
	Channel Channel `json:"channel"`
	// Priority determines processing order and throttling behavior.
	Priority Priority `json:"priority"`
	// Status reflects the current delivery state.
	Status Status `json:"status"`
	// CreatedAt is the notification creation timestamp.
	CreatedAt int64 `json:"created_at"`
	// SentAt is the successful delivery timestamp (0 if not sent).
	SentAt int64 `json:"sent_at,omitempty"`
	// Error contains the last delivery error message.
	Error string `json:"error,omitempty"`
	// RetryCount tracks delivery attempts.
	RetryCount int `json:"retry_count"`
}

// NotificationResult contains the outcome of a notification delivery attempt.
type NotificationResult struct {
	// NotificationID is the ID of the notification.
	NotificationID string `json:"notification_id"`
	// Success indicates whether delivery succeeded.
	Success bool `json:"success"`
	// Channel is the delivery channel used.
	Channel Channel `json:"channel"`
	// Message provides details on success or failure.
	Message string `json:"message,omitempty"`
	// Timestamp when the result was recorded.
	Timestamp int64 `json:"timestamp"`
}

// Notifier is the interface for notification delivery backends.
//
// Each notifier implementation handles delivery to a specific Channel.
type Notifier interface {
	// Name returns the notifier's unique identifier.
	Name() string
	// Send delivers a notification and returns an error if delivery failed.
	Send(n *Notification) error
	// Available checks if the notifier is currently operational.
	Available() bool
}

// NotifierConfig holds common configuration for all notifiers.
type NotifierConfig struct {
	// Name identifies the notifier instance.
	Name string
	// Enabled controls whether the notifier processes notifications.
	Enabled bool
	// Timeout sets the maximum duration for delivery attempts.
	Timeout time.Duration
	// MaxRetries defines how many times to retry failed deliveries.
	MaxRetries int
}

// RateLimitKey returns a composite key for rate limiting purposes.
func RateLimitKey(userID string, channel Channel) string {
	return userID + ":" + string(channel)
}

// NewNotification creates a new notification with default values.
func NewNotification(userID, title, body string, channel Channel, priority Priority) *Notification {
	return &Notification{
		ID:       uuid.New().String(),
		UserID:   userID,
		Title:    title,
		Body:     body,
		Channel:  channel,
		Priority: priority,
		Status:   StatusPending,
		CreatedAt: time.Now().Unix(),
		Data:    make(map[string]interface{}),
	}
}

// SetData sets a key-value pair in the notification data.
func (n *Notification) SetData(key string, value interface{}) {
	if n.Data == nil {
		n.Data = make(map[string]interface{})
	}
	n.Data[key] = value
}

// GetData retrieves a value from notification data.
func (n *Notification) GetData(key string) interface{} {
	if n.Data == nil {
		return nil
	}
	return n.Data[key]
}

// MarkSent updates the notification status to sent.
func (n *Notification) MarkSent() {
	n.Status = StatusSent
	n.SentAt = time.Now().Unix()
}

// MarkFailed updates the notification status to failed with an error.
func (n *Notification) MarkFailed(err error) {
	n.Status = StatusFailed
	if err != nil {
		n.Error = err.Error()
	}
	n.RetryCount++
}
