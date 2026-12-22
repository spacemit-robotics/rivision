/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    parallel.go
 * @Brief     :    Parallel agent dispatcher for concurrent execution.
 *                  Part of Phase 2 Week 15-16 Performance Optimization (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Parallel Dispatcher
 *------------------------------------------------------------------------------
 */

package agentcommon

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// AgentRunner interface for agents that can be run
type AgentRunner interface {
	Name() string
	Run(context.Context, map[string]any, *agent.Session) (<-chan *agent.AgentEvent, error)
}

// ParallelAgentDispatcher dispatches multiple agents in parallel
type ParallelAgentDispatcher struct {
	logger *slog.Logger
}

// NewParallelAgentDispatcher creates a new parallel dispatcher
func NewParallelAgentDispatcher() *ParallelAgentDispatcher {
	return &ParallelAgentDispatcher{
		logger: slog.Default(),
	}
}

// DispatchEvent represents an event from a dispatched agent
type DispatchEvent struct {
	AgentName string
	Event     *agent.AgentEvent
	Err       error
	Index     int
	Duration  time.Duration
}

// Dispatch dispatches multiple agents in parallel and returns merged events
func (d *ParallelAgentDispatcher) Dispatch(
	ctx context.Context,
	agents []AgentRunner,
	args map[string]any,
	session *agent.Session,
) <-chan *DispatchEvent {

	events := make(chan *DispatchEvent, 100)

	go func() {
		defer close(events)

		if len(agents) == 0 {
			return
		}

		// For single agent, run normally
		if len(agents) == 1 {
			d.runSingleAgent(ctx, agents[0], args, session, 0, events)
			return
		}

		// Run multiple agents in parallel
		var wg sync.WaitGroup
		for i, a := range agents {
			wg.Add(1)
			go func(idx int, ag AgentRunner) {
				defer wg.Done()
				d.runSingleAgent(ctx, ag, args, session, idx, events)
			}(i, a)
		}

		wg.Wait()
	}()

	return events
}

// runSingleAgent runs a single agent and sends events to the channel
func (d *ParallelAgentDispatcher) runSingleAgent(
	ctx context.Context,
	a AgentRunner,
	args map[string]any,
	session *agent.Session,
	index int,
	events chan<- *DispatchEvent,
) {
	start := time.Now()

	// Create agent session
	agentSess := &agent.Session{
		ID:        session.ID,
		UserID:    session.UserID,
		CameraIDs: session.CameraIDs,
		TimeRange: session.TimeRange,
		Metadata:  make(map[string]any),
	}

	// Copy metadata
	for k, v := range session.Metadata {
		agentSess.Metadata[k] = v
	}

	// Send start event
	events <- &DispatchEvent{
		AgentName: a.Name(),
		Event:     agent.NewAgentStart(a.Name(), args),
		Index:     index,
	}

	// Run agent
	agentEvents, err := a.Run(ctx, args, agentSess)
	if err != nil {
		events <- &DispatchEvent{
			AgentName: a.Name(),
			Err:       err,
			Index:     index,
			Duration:  time.Since(start),
		}
		return
	}

	// Stream events
	for ev := range agentEvents {
		events <- &DispatchEvent{
			AgentName: a.Name(),
			Event:     ev,
			Index:     index,
		}
	}

	// Send end event
	events <- &DispatchEvent{
		AgentName: a.Name(),
		Event:     agent.NewAgentEnd(a.Name()),
		Index:     index,
		Duration:  time.Since(start),
	}
}

// DispatchWithTimeout dispatches agents with a timeout
func (d *ParallelAgentDispatcher) DispatchWithTimeout(
	ctx context.Context,
	agents []AgentRunner,
	args map[string]any,
	session *agent.Session,
	timeout time.Duration,
) <-chan *DispatchEvent {

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	events := make(chan *DispatchEvent, 100)

	go func() {
		defer close(events)

		if len(agents) == 0 {
			return
		}

		// For single agent, run normally
		if len(agents) == 1 {
			d.runSingleAgent(ctx, agents[0], args, session, 0, events)
			return
		}

		// Run multiple agents in parallel
		var wg sync.WaitGroup
		for i, a := range agents {
			wg.Add(1)
			go func(idx int, ag AgentRunner) {
				defer wg.Done()
				d.runSingleAgent(ctx, ag, args, session, idx, events)
			}(i, a)
		}

		wg.Wait()
	}()

	return events
}

// DispatchResult represents aggregated results from parallel dispatch
type DispatchResult struct {
	AgentResults map[string][]any
	Errors       map[string]error
	TotalTime    time.Duration
	AgentTimes   map[string]time.Duration
}

// CollectResults collects events into a structured result
func (d *ParallelAgentDispatcher) CollectResults(
	ctx context.Context,
	agents []AgentRunner,
	args map[string]any,
	session *agent.Session,
	timeout time.Duration,
) *DispatchResult {

	result := &DispatchResult{
		AgentResults: make(map[string][]any),
		Errors:       make(map[string]error),
		AgentTimes:   make(map[string]time.Duration),
	}

	start := time.Now()
	events := d.DispatchWithTimeout(ctx, agents, args, session, timeout)

	for ev := range events {
		if ev.Err != nil {
			result.Errors[ev.AgentName] = ev.Err
			continue
		}

		if ev.Event != nil && ev.Event.Type == agent.EventData {
			result.AgentResults[ev.AgentName] = append(
				result.AgentResults[ev.AgentName],
				ev.Event.Payload,
			)
		}

		if ev.Duration > 0 {
			result.AgentTimes[ev.AgentName] = ev.Duration
		}
	}

	result.TotalTime = time.Since(start)
	return result
}

// ParallelCameraSearch searches multiple cameras in parallel
func (d *ParallelAgentDispatcher) ParallelCameraSearch(
	ctx context.Context,
	agents []AgentRunner,
	cameraIDs []string,
	query string,
) <-chan *DispatchEvent {

	args := map[string]any{
		"camera_ids": cameraIDs,
		"query":      query,
	}

	session := &agent.Session{
		ID: "parallel-search",
	}

	return d.Dispatch(ctx, agents, args, session)
}

// FanOutResult merges results from multiple agents
type FanOutResult struct {
	Results      []any
	Errors       []error
	TotalTime    time.Duration
	AgentCount   int
	SuccessCount int
}

// FanOut dispatches to multiple agents and merges results
func (d *ParallelAgentDispatcher) FanOut(
	ctx context.Context,
	agents []AgentRunner,
	args map[string]any,
	session *agent.Session,
) *FanOutResult {

	result := &FanOutResult{
		AgentCount: len(agents),
	}

	start := time.Now()
	events := d.Dispatch(ctx, agents, args, session)

	for ev := range events {
		if ev.Err != nil {
			result.Errors = append(result.Errors, ev.Err)
			continue
		}

		result.SuccessCount++
		if ev.Event != nil && ev.Event.Type == agent.EventData {
			result.Results = append(result.Results, ev.Event.Payload)
		}
	}

	result.TotalTime = time.Since(start)
	return result
}

// MergeAgentEvents merges events from multiple agents into a single channel
func (d *ParallelAgentDispatcher) MergeAgentEvents(
	ctx context.Context,
	agentChannels []<-chan *agent.AgentEvent,
) <-chan *agent.AgentEvent {

	merged := make(chan *agent.AgentEvent, 100)

	go func() {
		defer close(merged)

		var wg sync.WaitGroup
		for i, ch := range agentChannels {
			wg.Add(1)
			go func(idx int, c <-chan *agent.AgentEvent) {
				defer wg.Done()
				for ev := range c {
					select {
					case merged <- ev:
					case <-ctx.Done():
						return
					}
				}
			}(i, ch)
		}
		wg.Wait()
	}()

	return merged
}
