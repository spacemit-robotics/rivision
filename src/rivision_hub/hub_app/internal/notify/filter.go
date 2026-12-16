/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    filter.go
 * @Brief     :    LLM-based intelligent alert filtering with deduplication,
 *                  severity escalation, and rule-based suppression.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// Filter provides LLM-based intelligent notification filtering.
type Filter interface {
	// ShouldNotify determines if a notification should be sent.
	// Returns (filtered, reason).
	ShouldNotify(n *Notification) (bool, string)
}

// LLMFilter implements intelligent filtering using the LLM Manager.
type LLMFilter struct {
	// mgr is the LLM Manager for context-aware decisions.
	mgr llm.ExtendedLLMManager
	// dedupWindow is the time window for deduplication.
	dedupWindow time.Duration
	// dedupCache stores recent notification hashes for deduplication.
	dedupCache *DedupCache
	// suppressionRules for rule-based filtering.
	suppressionRules []SuppressionRule
	// escalationRules for severity escalation.
	escalationRules []EscalationRule
	// logger for structured logging.
	logger *slog.Logger
}

// DedupCache stores notification hashes for deduplication.
type DedupCache struct {
	entries map[string]*dedupEntry
	mu      struct {
		sync.RWMutex
	}
}

// dedupEntry represents a cached notification for deduplication.
type dedupEntry struct {
	hash      string
	count     int
	windowEnd int64
}

// SuppressionRule defines a rule-based suppression condition.
type SuppressionRule struct {
	// Name identifies the rule.
	Name string
	// Condition evaluates whether to suppress.
	Condition func(n *Notification) bool
	// Reason explains why suppression occurred.
	Reason string
}

// EscalationRule defines conditions for severity escalation.
type EscalationRule struct {
	// Name identifies the rule.
	Name string
	// Condition evaluates whether to escalate.
	Condition func(n *Notification) bool
	// TargetPriority is the escalated priority level.
	TargetPriority Priority
	// Reason explains why escalation occurred.
	Reason string
}

// DefaultLLMFilterConfig returns sensible defaults.
func DefaultLLMFilterConfig() LLMFilterConfig {
	return LLMFilterConfig{
		DedupWindow:    5 * time.Minute,
		DedupMaxCount:  3,
		FilterEnabled:  true,
		LLMEnabled:     true,
	}
}

// LLMFilterConfig configures the LLMFilter behavior.
type LLMFilterConfig struct {
	// DedupWindow sets the deduplication time window.
	DedupWindow time.Duration
	// DedupMaxCount is the max duplicate count before forcing notification.
	DedupMaxCount int
	// FilterEnabled enables the filter.
	FilterEnabled bool
	// LLMEnabled enables LLM-based analysis.
	LLMEnabled bool
}

// NewLLMFilter creates a new LLM-based notification filter.
func NewLLMFilter(mgr llm.ExtendedLLMManager, cfg LLMFilterConfig, logger *slog.Logger) *LLMFilter {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.DedupWindow == 0 {
		cfg.DedupWindow = 5 * time.Minute
	}
	if cfg.DedupMaxCount == 0 {
		cfg.DedupMaxCount = 3
	}

	f := &LLMFilter{
		mgr:          mgr,
		dedupWindow:  cfg.DedupWindow,
		dedupCache:   newDedupCache(),
		logger:       logger,
	}

	// Initialize default suppression rules
	f.suppressionRules = []SuppressionRule{
		{
			Name: "empty_body",
			Condition: func(n *Notification) bool {
				return n.Body == "" && n.Title == ""
			},
			Reason: "notification has no content",
		},
		{
			Name: "test_notification",
			Condition: func(n *Notification) bool {
				lowerTitle := strings.ToLower(n.Title)
				lowerBody := strings.ToLower(n.Body)
				return strings.Contains(lowerTitle, "test") &&
					strings.Contains(lowerBody, "test") &&
					len(n.Body) < 20
			},
			Reason: "test notification",
		},
		{
			Name: "duplicate_fields",
			Condition: func(n *Notification) bool {
				return n.Title == n.Body && len(n.Title) < 50
			},
			Reason: "title and body are identical",
		},
	}

	// Initialize default escalation rules
	f.escalationRules = []EscalationRule{
		{
			Name: "camera_offline_critical",
			Condition: func(n *Notification) bool {
				if n.Data == nil {
					return false
				}
				data, _ := json.Marshal(n.Data)
				lower := strings.ToLower(string(data))
				return strings.Contains(lower, "camera") &&
					strings.Contains(lower, "offline") &&
					n.Priority == PriorityLow
			},
			TargetPriority: PriorityMedium,
			Reason:         "camera offline escalated to medium",
		},
		{
			Name: "repeated_failure",
			Condition: func(n *Notification) bool {
				if n.Data == nil {
					return false
				}
				if count, ok := n.Data["repeat_count"].(int); ok && count > 5 {
					return true
				}
				return false
			},
			TargetPriority: PriorityHigh,
			Reason:         "repeated failures escalated to high priority",
		},
	}

	return f
}

// ShouldNotify determines if a notification should be sent.
func (f *LLMFilter) ShouldNotify(n *Notification) (bool, string) {
	// Check rule-based suppression first (fast path)
	for _, rule := range f.suppressionRules {
		if rule.Condition(n) {
			return true, "suppressed: " + rule.Reason
		}
	}

	// Check deduplication
	if f.shouldDeduplicate(n) {
		return false, "deduplicated: similar notification within window"
	}

	// Apply LLM-based filtering if enabled
	if f.mgr != nil && f.mgr.IsRunning() {
		shouldSend, reason := f.analyzeWithLLM(n)
		if !shouldSend {
			return false, "LLM filtered: " + reason
		}
	}

	return false, "" // Not filtered - proceed with sending
}

// shouldDeduplicate checks if this notification is a duplicate.
func (f *LLMFilter) shouldDeduplicate(n *Notification) bool {
	hash := f.computeHash(n)

	entry := f.dedupCache.Get(hash)
	if entry == nil {
		f.dedupCache.Set(hash, 1, f.dedupWindow)
		return false
	}

	entry.count++
	entry.windowEnd = time.Now().Add(f.dedupWindow).Unix()

	// Allow notification if count exceeds threshold (important alerts shouldn't be suppressed)
	if entry.count >= 3 {
		return false
	}

	return true
}

// computeHash generates a unique hash for the notification content.
func (f *LLMFilter) computeHash(n *Notification) string {
	// Combine relevant fields for hashing
	key := fmt.Sprintf("%s:%s:%s:%v",
		n.UserID,
		n.Title,
		n.Body,
		n.Data,
	)
	return fmt.Sprintf("%x", hashString(key))
}

// hashString computes a simple hash of a string.
func hashString(s string) uint64 {
	var h uint64
	for _, c := range s {
		h = h*31 + uint64(c)
	}
	return h
}

// analyzeWithLLM uses the LLM to determine if notification should be sent.
func (f *LLMFilter) analyzeWithLLM(n *Notification) (bool, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Build prompt for filtering decision
	prompt := fmt.Sprintf(`Analyze this notification and decide if it should be sent:

Title: %s
Body: %s
Priority: %s
Channel: %s
Data: %v

Consider:
1. Is this notification important enough to bother the user?
2. Is it too vague or generic?
3. Does it contain actionable information?
4. Is it a duplicate of a previous notification?

Respond with JSON:
{"send": true/false, "reason": "explanation"}`, n.Title, n.Body, n.Priority, n.Channel, n.Data)

	messages := []llm.Message{
		{Role: "system", Content: "You are a notification filter assistant. Analyze notifications and decide if they should be sent to users. Be strict - only allow important, actionable notifications."},
		{Role: "user", Content: prompt},
	}

	req := &llm.Request{
		Messages:    messages,
		MaxTokens:   100,
		Temperature: 0.1,
	}

	resp, err := f.mgr.Chat(ctx, req, &llm.TaskContext{Tier: "router"})
	if err != nil {
		f.logger.Warn("LLM filter analysis failed, allowing notification", "error", err)
		return true, "" // Fail open - allow notification
	}

	// Parse LLM response
	var result struct {
		Send   bool   `json:"send"`
		Reason string `json:"reason"`
	}

	if err := json.Unmarshal([]byte(resp.Content), &result); err != nil {
		f.logger.Warn("LLM filter response parse failed", "response", resp.Content)
		return true, "" // Fail open
	}

	return result.Send, result.Reason
}

// EscalatePriority applies escalation rules to update notification priority.
func (f *LLMFilter) EscalatePriority(n *Notification) Priority {
	priority := n.Priority

	for _, rule := range f.escalationRules {
		if rule.Condition(n) && priorityWeight(rule.TargetPriority) > priorityWeight(priority) {
			priority = rule.TargetPriority
			f.logger.Debug("priority escalated",
				"notification_id", n.ID,
				"from", n.Priority,
				"to", priority,
				"rule", rule.Name,
			)
		}
	}

	return priority
}

// priorityWeight returns numeric weight for priority comparison.
func priorityWeight(p Priority) int {
	switch p {
	case PriorityCritical:
		return 4
	case PriorityHigh:
		return 3
	case PriorityMedium:
		return 2
	default:
		return 1
	}
}

// newDedupCache creates a new deduplication cache.
func newDedupCache() *DedupCache {
	c := &DedupCache{
		entries: make(map[string]*dedupEntry),
	}
	go c.cleanup() // Start background cleanup
	return c
}

// Get retrieves a deduplication entry.
func (c *DedupCache) Get(hash string) *dedupEntry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.entries[hash]
}

// Set stores a deduplication entry.
func (c *DedupCache) Set(hash string, count int, window time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[hash] = &dedupEntry{
		hash:      hash,
		count:     count,
		windowEnd: time.Now().Add(window).Unix(),
	}
}

// cleanup periodically removes expired entries.
func (c *DedupCache) cleanup() {
	ticker := time.NewTicker(1 * time.Minute)
	for range ticker.C {
		c.mu.Lock()
		now := time.Now().Unix()
		for k, v := range c.entries {
			if now > v.windowEnd {
				delete(c.entries, k)
			}
		}
		c.mu.Unlock()
	}
}

// NoOpFilter is a filter that allows all notifications through.
type NoOpFilter struct{}

// ShouldNotify always returns false (not filtered).
func (f *NoOpFilter) ShouldNotify(n *Notification) (bool, string) {
	return false, ""
}

// NewNoOpFilter creates a no-op filter.
func NewNoOpFilter() *NoOpFilter {
	return &NoOpFilter{}
}
