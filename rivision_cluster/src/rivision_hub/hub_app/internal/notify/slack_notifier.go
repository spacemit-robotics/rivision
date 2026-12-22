/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    slack_notifier.go
 * @Brief     :    Slack notifier using Incoming Webhooks with Block Kit format.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// SlackNotifier sends notifications to Slack via Incoming Webhooks.
type SlackNotifier struct {
	// name identifies this notifier.
	name string
	// config holds Slack webhook settings.
	config SlackConfig
	// client for HTTP requests.
	client *http.Client
	// logger for structured logging.
	logger *slog.Logger
}

// SlackConfig holds Slack integration configuration.
type SlackConfig struct {
	// WebhookURL is the Slack Incoming Webhook URL.
	WebhookURL string
	// Channel overrides the default channel (optional).
	Channel string
	// Username sets the bot username (optional).
	Username string
	// IconEmoji sets the bot icon (optional, e.g., ":bell:").
	IconEmoji string
	// Timeout sets the request timeout.
	Timeout time.Duration
	// MaxRetries defines retry attempts.
	MaxRetries int
}

// DefaultSlackConfig returns sensible defaults.
func DefaultSlackConfig() SlackConfig {
	return SlackConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 3,
		Username:   "VideoChat Bot",
		IconEmoji:  ":bell:",
	}
}

// NewSlackNotifier creates a new SlackNotifier.
func NewSlackNotifier(config SlackConfig, logger *slog.Logger) *SlackNotifier {
	if logger == nil {
		logger = slog.Default()
	}
	if config.Timeout == 0 {
		config.Timeout = 10 * time.Second
	}

	return &SlackNotifier{
		name:   string(ChannelSlack),
		config: config,
		client: &http.Client{
			Timeout: config.Timeout,
		},
		logger: logger,
	}
}

// Name returns the notifier identifier.
func (n *SlackNotifier) Name() string {
	return n.name
}

// Send delivers a notification to Slack using Block Kit format.
func (n *SlackNotifier) Send(notification *Notification) error {
	if n.config.WebhookURL == "" {
		return &NotifierError{
			Notifier: n.name,
			Message:  "Slack webhook URL not configured",
		}
	}

	// Build Slack message with Block Kit
	payload := n.buildPayload(notification)

	// Serialize to JSON
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return &NotifierError{
			Notifier: n.name,
			Message:  "failed to marshal Slack payload",
			Cause:    err,
		}
	}

	// Create request
	req, err := http.NewRequest(http.MethodPost, n.config.WebhookURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return &NotifierError{
			Notifier: n.name,
			Message:  "failed to create request",
			Cause:    err,
		}
	}
	req.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := n.client.Do(req)
	if err != nil {
		n.logger.Error("Slack webhook request failed",
			"notification_id", notification.ID,
			"error", err,
		)
		return &NotifierError{
			Notifier: n.name,
			Message:  "request failed",
			Cause:    err,
		}
	}
	defer resp.Body.Close()

	// Slack returns empty 200 on success
	if resp.StatusCode != http.StatusOK {
		n.logger.Warn("Slack webhook returned non-success status",
			"notification_id", notification.ID,
			"status", resp.StatusCode,
		)
		return &NotifierError{
			Notifier: n.name,
			Message:  fmt.Sprintf("Slack returned status %d", resp.StatusCode),
		}
	}

	n.logger.Info("Slack notification sent",
		"notification_id", notification.ID,
	)

	return nil
}

// buildPayload creates a Slack Block Kit message from the notification.
func (n *SlackNotifier) buildPayload(notification *Notification) SlackPayload {
	// Build blocks
	blocks := []SlackBlock{}

	// Header block with priority color
	priorityEmoji := n.getPriorityEmoji(notification.Priority)
	blocks = append(blocks, SlackBlock{
		Type: "header",
		Text: &SlackText{
			Type: "plain_text",
			Text: fmt.Sprintf("%s %s", priorityEmoji, notification.Title),
		},
	})

	// Body section
	bodySection := SlackBlock{
		Type: "section",
		Text: &SlackText{
			Type: "mrkdwn",
			Text: notification.Body,
		},
	}
	blocks = append(blocks, bodySection)

	// Context block with timestamp
	blocks = append(blocks, SlackBlock{
		Type: "context",
		Elements: []SlackText{
			{
				Type: "mrkdwn",
				Text: fmt.Sprintf("Sent: %s | Priority: *%s*", time.Now().Format(time.RFC1123), notification.Priority),
			},
		},
	})

	// Add data fields if present
	if len(notification.Data) > 0 {
		fields := []SlackText{}
		for k, v := range notification.Data {
			fields = append(fields, SlackText{
				Type: "mrkdwn",
				Text: fmt.Sprintf("*%s:*\n%s", k, formatValue(v)),
			})
		}
		blocks = append(blocks, SlackBlock{
			Type:   "section",
			Fields: fields,
		})
	}

	// Divider
	blocks = append(blocks, SlackBlock{
		Type: "divider",
	})

	// Build payload
	payload := SlackPayload{
		Blocks:    blocks,
		Username: n.config.Username,
		IconEmoji: n.config.IconEmoji,
	}

	if n.config.Channel != "" {
		payload.Channel = n.config.Channel
	}

	return payload
}

// getPriorityEmoji returns the Slack emoji for a priority level.
func (n *SlackNotifier) getPriorityEmoji(priority Priority) string {
	switch priority {
	case PriorityCritical:
		return ":rotating_light:"
	case PriorityHigh:
		return ":warning:"
	case PriorityMedium:
		return ":large_yellow_circle:"
	default:
		return ":information_source:"
	}
}

// formatValue converts a value to string for Slack display.
func formatValue(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case fmt.Stringer:
		return val.String()
	default:
		return fmt.Sprintf("%v", val)
	}
}

// Available checks if Slack integration is properly configured.
func (n *SlackNotifier) Available() bool {
	return n.config.WebhookURL != ""
}

// SlackPayload represents a Slack webhook payload with Block Kit.
type SlackPayload struct {
	// Channel overrides the default channel.
	Channel string `json:"channel,omitempty"`
	// Username sets the bot username.
	Username string `json:"username,omitempty"`
	// IconEmoji sets the bot icon.
	IconEmoji string `json:"icon_emoji,omitempty"`
	// IconURL sets the bot icon (takes precedence over IconEmoji).
	IconURL string `json:"icon_url,omitempty"`
	// Blocks contains Block Kit elements.
	Blocks []SlackBlock `json:"blocks,omitempty"`
	// Text is the fallback text (used in notifications).
	Text string `json:"text,omitempty"`
}

// SlackBlock represents a Block Kit block.
type SlackBlock struct {
	// Type is the block type (section, header, divider, context, etc.).
	Type string `json:"type"`
	// Text is the text content (for section, header, context).
	Text *SlackText `json:"text,omitempty"`
	// Fields are text elements (for section with fields).
	Fields []SlackText `json:"fields,omitempty"`
	// Elements are inline elements (for context).
	Elements []SlackText `json:"elements,omitempty"`
}

// SlackText represents Slack text content.
type SlackText struct {
	// Type is the text type (plain_text or mrkdwn).
	Type string `json:"type"`
	// Text is the actual text content.
	Text string `json:"text,omitempty"`
	// Emoji enables emoji parsing.
	Emoji bool `json:"emoji,omitempty"`
	// Verbatim disables markdown parsing.
	Verbatim bool `json:"verbatim,omitempty"`
}
