/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    base.go
 * @Brief     :    Base agent with shared functionality.
 *                  Provides common methods for all agents.
 * @History   :
 *    2026-10-10 Initial: Week 7 refactor - base agent helpers
 *------------------------------------------------------------------------------
 */

package agentcommon

import (
	"context"
	"log/slog"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// BaseAgent provides common functionality for all agents.
type BaseAgent struct {
	logger *slog.Logger
}

// NewBaseAgent creates a new BaseAgent.
func NewBaseAgent() *BaseAgent {
	return &BaseAgent{
		logger: slog.Default(),
	}
}

// NewBaseAgentWithLogger creates a new BaseAgent with a custom logger.
func NewBaseAgentWithLogger(logger *slog.Logger) *BaseAgent {
	return &BaseAgent{
		logger: logger,
	}
}

// Logger returns the agent's logger.
func (b *BaseAgent) Logger() *slog.Logger {
	if b.logger == nil {
		b.logger = slog.Default()
	}
	return b.logger
}

// SetLogger sets the agent's logger.
func (b *BaseAgent) SetLogger(logger *slog.Logger) {
	b.logger = logger
}

// =============================================================================
// Event Emission Methods
// =============================================================================

// EmitText emits a text delta event safely.
func (b *BaseAgent) EmitText(events chan<- *agent.AgentEvent, agentName, text string) {
	EmitTextDelta(events, agentName, text)
}

// EmitProgress emits a progress event safely.
func (b *BaseAgent) EmitProgress(events chan<- *agent.AgentEvent, agentName string, percent int, message string) {
	EmitProgress(events, agentName, percent, message)
}

// EmitError emits an error event safely.
func (b *BaseAgent) EmitError(events chan<- *agent.AgentEvent, agentName string, err error) {
	EmitError(events, agentName, err)
}

// EmitData emits a data event safely.
func (b *BaseAgent) EmitData(events chan<- *agent.AgentEvent, agentName, dataType string, data any) {
	EmitData(events, agentName, dataType, data)
}

// EmitAction emits an action event safely.
func (b *BaseAgent) EmitAction(events chan<- *agent.AgentEvent, agentName, label, actionType string, payload map[string]any) {
	EmitAction(events, agentName, label, actionType, payload)
}

// EmitAgentStart emits an agent start event.
func (b *BaseAgent) EmitAgentStart(events chan<- *agent.AgentEvent, agentName string, args map[string]any) {
	EmitAgentStart(events, agentName, args)
}

// EmitAgentEnd emits an agent end event.
func (b *BaseAgent) EmitAgentEnd(events chan<- *agent.AgentEvent, agentName string) {
	EmitAgentEnd(events, agentName)
}

// =============================================================================
// Goroutine Helpers
// =============================================================================

// RunInGoroutine runs a function in a goroutine with proper cleanup.
//
// 设计: 接管 channel 关闭 + panic recover, 替代所有 Agent 中手写的
//
//	go func() {
//	    defer close(events)
//	    // ...业务...
//	}()
//
// 关键保证:
//   - 无论 fn 是否 panic, events 都会被 close (ChatRouter 不会死锁)
//   - panic 时发 agent_error 事件, 让前端可见
//   - fn 中不应再 defer close(events) (会导致 double close panic)
//
// 调用模式:
//
//	func (a *XxxAgent) Run(ctx, args, session) (<-chan *agent.AgentEvent, error) {
//	    events := make(chan *agent.AgentEvent, 50)
//	    a.RunInGoroutine(ctx, events, func() {
//	        // 业务逻辑, 无需 defer close(events)
//	    })
//	    return events, nil
//	}
func (b *BaseAgent) RunInGoroutine(
	ctx context.Context,
	events chan<- *agent.AgentEvent,
	fn func(),
) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				b.logger.Error("agent goroutine panicked", "panic", r)
				// panic 后 channel 仍可写 (有 cap), 发 error 让前端知道
				EmitError(events, "panic", &PanicError{Panic: r})
			}
			close(events) // ★ 统一关闭, 防止 fn panic 后 channel 永不 close → ChatRouter 死锁
		}()
		fn()
	}()
}

// PanicError represents a panic that occurred in an agent goroutine.
type PanicError struct {
	Panic any
}

func (e *PanicError) Error() string {
	return "agent goroutine panicked"
}

// =============================================================================
// Argument Helpers (delegates to package-level functions)
// =============================================================================

// GetString extracts a string argument.
func (b *BaseAgent) GetString(args map[string]any, key, defaultVal string) string {
	return GetString(args, key, defaultVal)
}

// GetInt64 extracts an int64 argument.
func (b *BaseAgent) GetInt64(args map[string]any, key string) int64 {
	return GetInt64(args, key)
}

// GetInt extracts an int argument.
func (b *BaseAgent) GetInt(args map[string]any, key string, defaultVal int) int {
	return GetInt(args, key, defaultVal)
}

// GetFloat64 extracts a float64 argument.
func (b *BaseAgent) GetFloat64(args map[string]any, key string, defaultVal float64) float64 {
	return GetFloat64(args, key, defaultVal)
}

// GetBool extracts a bool argument.
func (b *BaseAgent) GetBool(args map[string]any, key string, defaultVal bool) bool {
	return GetBool(args, key, defaultVal)
}

// GetStringSlice extracts a string slice argument.
func (b *BaseAgent) GetStringSlice(args map[string]any, key string) []string {
	return GetStringSlice(args, key)
}

// GetInt64Slice extracts an int64 slice argument.
func (b *BaseAgent) GetInt64Slice(args map[string]any, key string) []int64 {
	return GetInt64Slice(args, key)
}

// GetStringMap extracts a string map argument.
func (b *BaseAgent) GetStringMap(args map[string]any, key string) map[string]any {
	return GetStringMap(args, key)
}

// FormatTimestamp formats a Unix timestamp.
func (b *BaseAgent) FormatTimestamp(ts int64) string {
	return FormatTimestamp(ts)
}

// SafeArgs returns a defensive copy of args.
func (b *BaseAgent) SafeArgs(args map[string]any) map[string]any {
	return SafeArgs(args)
}

// GetTimeRange extracts time range from args with session fallback.
func (b *BaseAgent) GetTimeRange(args map[string]any, sessionStart, sessionEnd int64) (start, end int64) {
	return GetTimeRange(args, sessionStart, sessionEnd)
}
