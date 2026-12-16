/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    webhook_notifier.go
 * @Brief     :    Generic HTTP webhook notifier with HMAC signature support.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package notify

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

// WebhookNotifier sends notifications to a generic HTTP webhook endpoint.
type WebhookNotifier struct {
	// name identifies this notifier.
	name string
	// config holds webhook settings.
	config WebhookConfig
	// client for HTTP requests.
	client *http.Client
	// logger for structured logging.
	logger *slog.Logger
}

// WebhookConfig holds webhook configuration.
type WebhookConfig struct {
	// URL is the webhook endpoint to POST to.
	URL string
	// Secret is used for HMAC-SHA256 signature (optional).
	Secret string
	// Timeout sets the request timeout.
	Timeout time.Duration
	// MaxRetries defines retry attempts for failed deliveries.
	MaxRetries int
	// Headers adds custom headers to each request.
	Headers map[string]string
	// Method specifies HTTP method (default POST).
	Method string
}

// DefaultWebhookConfig returns sensible defaults.
func DefaultWebhookConfig() WebhookConfig {
	return WebhookConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 3,
		Method:     http.MethodPost,
	}
}

// NewWebhookNotifier creates a new WebhookNotifier.
func NewWebhookNotifier(config WebhookConfig, logger *slog.Logger) *WebhookNotifier {
	if logger == nil {
		logger = slog.Default()
	}
	if config.Timeout == 0 {
		config.Timeout = 10 * time.Second
	}
	if config.Method == "" {
		config.Method = http.MethodPost
	}

	return &WebhookNotifier{
		name:   string(ChannelWebhook),
		config: config,
		client: &http.Client{
			Timeout: config.Timeout,
		},
		logger: logger,
	}
}

// Name returns the notifier identifier.
func (n *WebhookNotifier) Name() string {
	return n.name
}

// Send delivers a notification to the configured webhook endpoint.
func (n *WebhookNotifier) Send(notification *Notification) error {
	if n.config.URL == "" {
		return &NotifierError{
			Notifier: n.name,
			Message:  "webhook URL not configured",
		}
	}

	// Build the payload
	payload := WebhookPayload{
		Event:     "notification",
		ID:        notification.ID,
		UserID:    notification.UserID,
		Title:     notification.Title,
		Body:      notification.Body,
		Data:      notification.Data,
		Channel:   string(notification.Channel),
		Priority:  string(notification.Priority),
		Timestamp: time.Now().Unix(),
	}

	// Serialize to JSON
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return &NotifierError{
			Notifier: n.name,
			Message:  "failed to marshal payload",
			Cause:    err,
		}
	}

	// Create request
	req, err := http.NewRequest(n.config.Method, n.config.URL, bytes.NewBuffer(jsonData))
	if err != nil {
		return &NotifierError{
			Notifier: n.name,
			Message:  "failed to create request",
			Cause:    err,
		}
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "VideoChat-Notifier/1.0")

	// Add custom headers
	for k, v := range n.config.Headers {
		req.Header.Set(k, v)
	}

	// Add HMAC signature if secret configured
	if n.config.Secret != "" {
		signature := n.computeHMAC(jsonData)
		req.Header.Set("X-Webhook-Signature", signature)
		req.Header.Set("X-Webhook-Timestamp", fmt.Sprintf("%d", time.Now().Unix()))
	}

	// Execute request
	resp, err := n.client.Do(req)
	if err != nil {
		n.logger.Error("webhook request failed",
			"notification_id", notification.ID,
			"url", n.config.URL,
			"error", err,
		)
		return &NotifierError{
			Notifier: n.name,
			Message:  "request failed",
			Cause:    err,
		}
	}
	defer resp.Body.Close()

	// Check response status
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		n.logger.Warn("webhook returned non-success status",
			"notification_id", notification.ID,
			"status", resp.StatusCode,
			"body", string(body),
		)
		return &NotifierError{
			Notifier: n.name,
			Message:  fmt.Sprintf("webhook returned status %d", resp.StatusCode),
		}
	}

	n.logger.Info("webhook notification sent",
		"notification_id", notification.ID,
		"url", n.config.URL,
		"status", resp.StatusCode,
	)

	return nil
}

// computeHMAC calculates the HMAC-SHA256 signature of the payload.
func (n *WebhookNotifier) computeHMAC(payload []byte) string {
	mac := hmac.New(sha256.New, []byte(n.config.Secret))
	mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature checks if an incoming webhook payload has a valid HMAC signature.
func (n *WebhookNotifier) VerifySignature(payload []byte, signature, timestamp string) bool {
	if n.config.Secret == "" {
		return true // No secret configured, skip verification
	}

	// Check timestamp to prevent replay attacks (5 minute window)
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	if time.Since(time.Unix(ts, 0)) > 5*time.Minute {
		return false
	}

	// Compute expected signature
	mac := hmac.New(sha256.New, []byte(n.config.Secret))
	mac.Write(payload)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	return hmac.Equal([]byte(signature), []byte(expected))
}

// Available checks if the webhook is properly configured.
func (n *WebhookNotifier) Available() bool {
	return n.config.URL != ""
}

// WebhookPayload represents the JSON payload sent to the webhook.
type WebhookPayload struct {
	// Event identifies the event type.
	Event string `json:"event"`
	// ID is the notification ID.
	ID string `json:"id"`
	// UserID is the target user.
	UserID string `json:"user_id"`
	// Title is the notification title.
	Title string `json:"title"`
	// Body is the notification body.
	Body string `json:"body"`
	// Data contains additional metadata.
	Data map[string]interface{} `json:"data,omitempty"`
	// Channel is the delivery channel.
	Channel string `json:"channel"`
	// Priority indicates urgency level.
	Priority string `json:"priority"`
	// Timestamp is the event time.
	Timestamp int64 `json:"timestamp"`
}
