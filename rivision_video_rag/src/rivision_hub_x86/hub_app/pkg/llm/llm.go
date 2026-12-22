/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    llm.go
 * @Brief     :    Defines the LLMManager interface and shared HTTP transport for LLM clients.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package llm provides LLM inference via llama-server.
//
// Core interface: LLMManager.
// Both the legacy exec-based Manager and the new HubAIManager implement it:
//   - *Manager     — fork llama-server directly (CPU, deprecated for NPU)
//   - *HubAIManager — hub_ai subprocess that manages llama-server on NPU
//
// All consumers (api/handlers, search/engine) accept LLMManager, not concrete types.
package llm

import (
	"context"
	"net/http"
	"time"
)

// Process holds process metadata for the LLM subprocess.
type Process struct {
	PID        int
	StartTime  time.Time
	MemoryMB   int64
	CPUPercent float64
}

// LLMManager is the interface for LLM service management.
// Both *Manager and *HubAIManager satisfy this interface.
type LLMManager interface {
	// IsHealthy returns true when the LLM service is reachable and responding.
	IsHealthy() bool
	// IsRunning returns true when the manager's subprocess is alive.
	IsRunning() bool
	// Stop terminates the LLM service/subprocess.
	Stop()
	// Client returns an HTTP client for chat completions.
	Client() *Client
	// Snapshot returns process metadata, or nil if not running.
	Snapshot() *Process
	// HealthCheck performs a live HTTP probe (used by health-check handlers).
	HealthCheck(ctx context.Context) error
}

// httpTransport returns a shared http.Client for LLM HTTP calls.
var httpTransport = &http.Transport{
	MaxIdleConns:        10,
	IdleConnTimeout:     90 * time.Second,
	DisableKeepAlives:   false,
}

// sharedClient is the default HTTP client for chat requests.
var sharedClient = &http.Client{Transport: httpTransport}
