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

// DefaultModelName 是"模型身份"的**兜底**名称.
//
// ★ P0 FIX (2026-11-03, bug #meta-question-slow):
//
//	用途: 用户问"你是什么模型"时, 需要给出一个确定性的答案.
//	这是**兜底值** —— 真实模型名来自 HubAIManager.SetDefaultModel /
//	配置注入 (llm.Client.DefaultModel()), 只有在拿不到时才用本常量.
//
//	为什么不在这里硬编码 "Qwen3-0.6B-Q4_K_M.gguf":
//	  模型是可配置的 (hub_ai.yaml 的 model.model_path),
//	  硬编码会随模型升级而漂移 ⇒ 助手会报出错误的身份.
//	  因此本常量只作为"最后兜底", 且措辞上不承诺具体版本.
const DefaultModelName = "Qwen3 (本地部署)"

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
