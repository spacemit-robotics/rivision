/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    engine.go
 * @Brief     :    Notification engine with priority queue, rate limiting, and
 *                  worker goroutine for async dispatch.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package notify

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// NotificationEngine manages notification delivery across multiple channels.
type NotificationEngine struct {
	// notifiers maps channel names to their Notifier implementations.
	notifiers map[Channel]Notifier
	// queue holds pending notifications waiting for dispatch.
	queue chan *Notification
	// rateLimits tracks per-user per-channel rate limit state.
	rateLimits sync.Map
	// history stores recent notification results.
	history     []NotificationResult
	historyMu   sync.RWMutex
	historySize int

	// filter performs LLM-based intelligent filtering.
	filter Filter

	// rateLimitPerMinute sets the per-user per-channel rate limit.
	rateLimitPerMinute int
	// rateLimitWindow is the duration of the rate limit window.
	rateLimitWindow int64 // in seconds

	// workerCtrl controls the dispatcher goroutine.
	workerCtx    context.Context
	workerCancel context.CancelFunc
	workerWg     sync.WaitGroup

	// Metrics
	enqueued   atomic.Int64
	processed  atomic.Int64
	failed     atomic.Int64
	deduplicated atomic.Int64

	logger *slog.Logger
}

// EngineConfig configures the NotificationEngine behavior.
type EngineConfig struct {
	// QueueSize sets the maximum pending notification capacity.
	QueueSize int
	// WorkerCount sets the number of dispatch goroutines.
	WorkerCount int
	// HistorySize sets how many results to retain for deduplication.
	HistorySize int
	// RateLimitPerMinute limits notifications per user per channel per minute.
	RateLimitPerMinute int
	// FilterEnabled enables LLM-based filtering.
	FilterEnabled bool
}

// DefaultEngineConfig returns sensible defaults.
func DefaultEngineConfig() EngineConfig {
	return EngineConfig{
		QueueSize:         1000,
		WorkerCount:       3,
		HistorySize:       1000,
		RateLimitPerMinute: 60,
		FilterEnabled:     true,
	}
}

// NewEngine creates a new NotificationEngine with the given configuration.
func NewEngine(cfg EngineConfig, filter Filter, logger *slog.Logger) *NotificationEngine {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultEngineConfig().QueueSize
	}
	if cfg.WorkerCount <= 0 {
		cfg.WorkerCount = DefaultEngineConfig().WorkerCount
	}
	if cfg.HistorySize <= 0 {
		cfg.HistorySize = DefaultEngineConfig().HistorySize
	}
	if cfg.RateLimitPerMinute <= 0 {
		cfg.RateLimitPerMinute = DefaultEngineConfig().RateLimitPerMinute
	}
	if logger == nil {
		logger = slog.Default()
	}

	ctx, cancel := context.WithCancel(context.Background())

	engine := &NotificationEngine{
		notifiers:          make(map[Channel]Notifier),
		queue:              make(chan *Notification, cfg.QueueSize),
		history:            make([]NotificationResult, 0, cfg.HistorySize),
		historySize:        cfg.HistorySize,
		filter:             filter,
		workerCtx:          ctx,
		workerCancel:       cancel,
		logger:             logger,
		rateLimitPerMinute: cfg.RateLimitPerMinute,
		rateLimitWindow:   60, // 60 seconds
	}

	return engine
}

// RegisterNotifier registers a notifier for a specific channel.
func (e *NotificationEngine) RegisterNotifier(n Notifier) {
	channel := Channel(n.Name())
	e.notifiers[channel] = n
	e.logger.Info("notifier registered",
		"name", n.Name(),
		"available", n.Available(),
	)
}

// Send queues a notification for delivery through all specified channels.
// It returns immediately after enqueueing; delivery happens asynchronously.
func (e *NotificationEngine) Send(n *Notification) error {
	// Assign ID if not set
	if n.ID == "" {
		n.ID = uuid.New().String()
	}
	if n.CreatedAt == 0 {
		n.CreatedAt = time.Now().Unix()
	}

	// Apply intelligent filtering if enabled
	if e.filter != nil {
		filtered, reason := e.filter.ShouldNotify(n)
		if filtered {
			e.logger.Debug("notification filtered",
				"id", n.ID,
				"reason", reason,
			)
			e.deduplicated.Add(1)
			return nil
		}
	}

	// Enqueue for async dispatch
	select {
	case e.queue <- n:
		e.enqueued.Add(1)
		e.logger.Debug("notification enqueued",
			"id", n.ID,
			"user_id", n.UserID,
			"channel", n.Channel,
			"priority", n.Priority,
		)
		return nil
	default:
		e.logger.Warn("notification queue full, dropping",
			"id", n.ID,
			"user_id", n.UserID,
		)
		return ErrQueueFull
	}
}

// SendSync sends a notification synchronously (blocks until delivery attempt).
func (e *NotificationEngine) SendSync(n *Notification) *NotificationResult {
	if n.ID == "" {
		n.ID = uuid.New().String()
	}

	// Check rate limit
	if !e.checkRateLimit(n.UserID, n.Channel) {
		n.Status = StatusFailed
		n.Error = "rate limit exceeded"
		return &NotificationResult{
			NotificationID: n.ID,
			Success:        false,
			Channel:        n.Channel,
			Message:         "rate limit exceeded",
			Timestamp:      time.Now().Unix(),
		}
	}

	// Get notifier for channel
	notifier, ok := e.notifiers[n.Channel]
	if !ok || !notifier.Available() {
		n.Status = StatusFailed
		n.Error = "notifier unavailable"
		return &NotificationResult{
			NotificationID: n.ID,
			Success:        false,
			Channel:        n.Channel,
			Message:         "notifier unavailable",
			Timestamp:      time.Now().Unix(),
		}
	}

	// Attempt delivery
	err := notifier.Send(n)
	result := &NotificationResult{
		NotificationID: n.ID,
		Success:       err == nil,
		Channel:        n.Channel,
		Timestamp:      time.Now().Unix(),
	}

	if err != nil {
		n.MarkFailed(err)
		result.Message = err.Error()
		e.failed.Add(1)
	} else {
		n.MarkSent()
		result.Message = "delivered"
		e.processed.Add(1)
	}

	// Record in history
	e.recordResult(*result)

	return result
}

// Start launches the dispatcher goroutines.
func (e *NotificationEngine) Start() {
	e.logger.Info("starting notification engine workers",
		"workers", 3,
	)

	for i := 0; i < 3; i++ {
		e.workerWg.Add(1)
		go e.worker(i)
	}
}

// Stop gracefully shuts down the engine.
func (e *NotificationEngine) Stop() {
	e.workerCancel()
	e.workerWg.Wait()
	e.logger.Info("notification engine stopped")
}

// worker is the dispatcher goroutine that processes the queue.
func (e *NotificationEngine) worker(id int) {
	defer e.workerWg.Done()

	e.logger.Debug("notification worker started", "worker_id", id)

	for {
		select {
		case <-e.workerCtx.Done():
			e.logger.Debug("notification worker stopping", "worker_id", id)
			return

		case n, ok := <-e.queue:
			if !ok {
				return
			}

			e.processNotification(n)
		}
	}
}

// processNotification handles a single notification from the queue.
func (e *NotificationEngine) processNotification(n *Notification) {
	// Check rate limit
	if !e.checkRateLimit(n.UserID, n.Channel) {
		e.logger.Debug("rate limited",
			"id", n.ID,
			"user_id", n.UserID,
			"channel", n.Channel,
		)
		// Re-queue with delay for rate-limited notifications
		go func() {
			time.Sleep(30 * time.Second)
			select {
			case e.queue <- n:
			default:
			}
		}()
		return
	}

	// Process based on priority
	switch n.Priority {
	case PriorityCritical:
		e.processHighPriority(n)
	case PriorityHigh:
		e.processHighPriority(n)
	default:
		e.processNormal(n)
	}
}

// processHighPriority handles urgent notifications immediately.
func (e *NotificationEngine) processHighPriority(n *Notification) {
	result := e.SendSync(n)
	e.logger.Info("high priority notification processed",
		"id", n.ID,
		"success", result.Success,
	)
}

// processNormal handles standard priority notifications.
func (e *NotificationEngine) processNormal(n *Notification) {
	result := e.SendSync(n)
	e.logger.Debug("notification processed",
		"id", n.ID,
		"success", result.Success,
	)
}

// checkRateLimit implements per-user per-channel rate limiting.
func (e *NotificationEngine) checkRateLimit(userID string, channel Channel) bool {
	key := RateLimitKey(userID, channel)

	now := time.Now().Unix()

	value, _ := e.rateLimits.LoadOrStore(key, &rateLimitEntry{
		count:     1,
		windowEnd: now + e.rateLimitWindow,
	})
	entry := value.(*rateLimitEntry)

	entry.mu.Lock()
	defer entry.mu.Unlock()

	if now > entry.windowEnd {
		entry.count = 1
		entry.windowEnd = now + e.rateLimitWindow
		return true
	}

	if entry.count > e.rateLimitPerMinute {
		return false
	}

	entry.count++
	return true
}

type rateLimitEntry struct {
	count     int
	windowEnd int64
	mu        sync.Mutex
}

// recordResult stores a notification result for history and deduplication.
func (e *NotificationEngine) recordResult(result NotificationResult) {
	e.historyMu.Lock()
	defer e.historyMu.Unlock()

	e.history = append(e.history, result)
	if len(e.history) > e.historySize {
		e.history = e.history[len(e.history)-e.historySize:]
	}
}

// GetHistory returns recent notification results.
func (e *NotificationEngine) GetHistory(limit int) []NotificationResult {
	e.historyMu.RLock()
	defer e.historyMu.RUnlock()

	if limit <= 0 || limit > len(e.history) {
		limit = len(e.history)
	}

	result := make([]NotificationResult, limit)
	copy(result, e.history[len(e.history)-limit:])
	return result
}

// GetStats returns engine metrics.
func (e *NotificationEngine) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"enqueued":     e.enqueued.Load(),
		"processed":    e.processed.Load(),
		"failed":       e.failed.Load(),
		"deduplicated": e.deduplicated.Load(),
		"queue_len":    len(e.queue),
		"notifiers":    len(e.notifiers),
	}
}

// GetNotifier returns the notifier for a specific channel.
func (e *NotificationEngine) GetNotifier(channel Channel) (Notifier, bool) {
	n, ok := e.notifiers[channel]
	return n, ok
}

// Error definitions.
var (
	ErrQueueFull      = &EngineError{Message: "notification queue is full"}
	ErrNotifierNotFound = &EngineError{Message: "notifier not found for channel"}
	ErrRateLimited   = &EngineError{Message: "rate limit exceeded"}
)

// EngineError represents an engine-level error.
type EngineError struct {
	Message string
}

func (e *EngineError) Error() string {
	return e.Message
}
