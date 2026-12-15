/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    hub_ai_manager.go
 * @Brief     :    Hub-side manager that talks to a llama-server managed by the standalone hub_ai daemon.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package llm

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HubAIManager manages the Hub-side connection to llama-server.
//
// hub_ai (a standalone systemd service) is responsible for starting and
// managing the llama-server process; hub_app only needs to health-check it
// and invoke the HTTP API.
type HubAIManager struct {
	cfg          *HubAIConfig
	httpClient   *http.Client
	baseURL      string
	defaultModel string
	mu           sync.RWMutex
	healthy      bool
	started      bool

	// lastClient caches the most recently created Client so that
	// FetchMetrics can read its atomic counters. Without this, every call
	// to Client() would create a new Client and atomics would reset.
	lastClient *Client

	OnHealthChange func(healthy bool)
	logger         *slog.Logger
}

// HubAIConfig holds the connection configuration for llama-server.
type HubAIConfig struct {
	// llama-server endpoint (hub_app connects here directly)
	LLMServerHost string
	LLMServerPort int
	// StartupTimeout: how long to wait for llama-server to become healthy
	StartupTimeout time.Duration
	// DefaultModel: 默认模型名，所有 ChatRequest 的 Model 字段兜底值。
	//   - 留空 ("") 时: llama-server 使用其已加载的默认模型
	//   - 显式配置: hub_app 会在每次 ChatRequest 里覆盖调用方的 Model 字段
	//   修复历史: 之前 summarizer.go/reranker.go 硬编码了 "qwen3.5-4b" /
	//     "." 等非法模型名, 导致 LLM 调用必失败. 集中从配置读取避免 typo.
	DefaultModel string
}

// NewHubAIManager creates a HubAIManager that connects to llama-server.
//
// nil cfg and nil logger are tolerated and replaced with sensible defaults.
func NewHubAIManager(cfg *HubAIConfig, logger *slog.Logger) *HubAIManager {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg == nil {
		cfg = &HubAIConfig{
			LLMServerHost:   "127.0.0.1",
			LLMServerPort:    9090,
			StartupTimeout:   60 * time.Second,
		}
	}
	host := cfg.LLMServerHost
	if host == "" {
		host = "127.0.0.1"
	}
	port := cfg.LLMServerPort
	if port <= 0 {
		port = 9090
	}
	timeout := cfg.StartupTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &HubAIManager{
		cfg:          cfg,
		httpClient:   &http.Client{Timeout: 60 * time.Second},
		baseURL:      fmt.Sprintf("http://%s:%d", host, port),
		defaultModel: cfg.DefaultModel,
		logger:       logger,
		started:      false,
	}
}

// Start waits for llama-server to become healthy.
//
// In the new architecture, hub_ai (systemd) is already managing llama-server;
// hub_app just needs to wait for it to be ready.
func (m *HubAIManager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.started {
		return nil
	}

	m.logger.Info("waiting for llama-server to be ready",
		"endpoint", m.baseURL,
		"timeout", m.cfg.StartupTimeout,
	)

	healthCtx, cancel := context.WithTimeout(ctx, m.cfg.StartupTimeout)
	defer cancel()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-healthCtx.Done():
			m.started = true // Mark as started to avoid retry loops
			return fmt.Errorf("llama-server startup timeout after %s", m.cfg.StartupTimeout)
		case <-ticker.C:
			req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, m.baseURL+"/health", nil)
			if err != nil {
				continue
			}
			resp, err := m.httpClient.Do(req)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					m.healthy = true
					m.started = true
					m.logger.Info("llama-server is healthy and ready", "endpoint", m.baseURL)
					if m.OnHealthChange != nil {
						m.OnHealthChange(true)
					}
					return nil
				}
			}
		}
	}
}

// Stop is a no-op since hub_ai (systemd) owns llama-server lifecycle.
//
// It still fires OnHealthChange(false) so listeners can react.
func (m *HubAIManager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.healthy && m.OnHealthChange != nil {
		m.OnHealthChange(false)
	}
	m.healthy = false
	m.started = false
}

// HealthCheck performs a live HTTP probe to llama-server's /health endpoint.
func (m *HubAIManager) HealthCheck(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// IsHealthy reports whether llama-server is currently reachable.
//
// It performs a live HTTP probe with a 3-second deadline.
func (m *HubAIManager) IsHealthy() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	m.healthy = resp.StatusCode == http.StatusOK
	return m.healthy
}

// IsRunning always returns true once Start() has succeeded.
//
// llama-server is managed by systemd, so its lifecycle is independent of hub_app.
func (m *HubAIManager) IsRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.started
}

// Client returns an HTTP client that targets llama-server directly.
//
// Note: NewClient is intentionally cheap (no socket creation, http.Client
// has its own connection pool). Per-request allocation is GC-friendly but
// not a bottleneck. We accept the small overhead to keep Client stateless
// and trivially mockable.
//
// The returned client auto-fills empty Model fields in ChatRequest with
// m.defaultModel. This avoids the historical bug where downstream code
// (summarizer.go, reranker.go) hardcoded "qwen3.5-4b" / "." and caused
// silent LLM call failures.
//
// 第一次调用 Client() 时缓存该实例, 后续调用复用 (避免每次新建 Client
// 导致原子计数器被重置, 让 FetchMetrics 能拿到累积调用统计).
func (m *HubAIManager) Client() *Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastClient == nil {
		m.lastClient = NewClientWithModel(m.baseURL, m.defaultModel)
	}
	return m.lastClient
}

// DefaultModel returns the configured default model name. Empty string means
// "let llama-server pick the loaded default".
func (m *HubAIManager) DefaultModel() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.defaultModel
}

// SetDefaultModel updates the default model name at runtime. Useful for
// hot-swap or test fixtures. Empty string reverts to llama-server default.
func (m *HubAIManager) SetDefaultModel(model string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultModel = model
}

// ResolveModel returns the request's Model if set; otherwise the configured
// default. Use this in every ChatRequest construction site to avoid hardcoding
// model names (history: "qwen3.5-4b" / "." typos caused silent failures).
func (m *HubAIManager) ResolveModel(requested string) string {
	if requested != "" {
		return requested
	}
	return m.DefaultModel()
}

// LlamaMetrics captures the metrics scraped from llama-server's /metrics endpoint.
//
// Fields prefixed with "LLMClient" come from the hub_app-side Client
// counters (2026-09-03 P1); the others come from llama-server's /metrics.
// Fetching errors for the client-side counters do not fail the function;
// callers should check LLMClientSamplingError to detect the condition.
type LlamaMetrics struct {
	// llama-server /metrics
	PromptTokensTotal    int64
	PredictedTokensTotal int64
	RequestsTotal        int64
	KVCacheUsageRatio    float64
	SlotsIdle            int64
	SlotsTotal           int64

	// hub_app Client-side counters (P1 2026-09-03)
	LLMClientCalls       int64
	LLMClientSuccess     int64
	LLMClientErrors      int64
	LLMClientTimeouts    int64
	LLMClientTotalMs     int64
	LLMClientLastCallAt  time.Time
	LLMClientSamplingErr string

	FetchedAt time.Time
}

// FetchMetrics fetches llama-server's /metrics endpoint and parses key counters.
func (m *HubAIManager) FetchMetrics(ctx context.Context) (*LlamaMetrics, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metrics endpoint returned status %d", resp.StatusCode)
	}

	out := &LlamaMetrics{FetchedAt: time.Now()}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		space := strings.IndexByte(line, ' ')
		if space < 0 {
			continue
		}
		name := line[:space]
		valStr := strings.TrimSpace(line[space+1:])
		val, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			continue
		}
		switch name {
		case "llama_prompt_tokens_total", "llama:prompt_tokens_total":
			out.PromptTokensTotal = int64(val)
		case "llama_tokens_predicted_total", "llama:tokens_predicted_total":
			out.PredictedTokensTotal = int64(val)
		case "llama_requests_total", "llama:requests_total":
			out.RequestsTotal = int64(val)
		case "llama_slots_id", "llama:slots_id":
			out.SlotsIdle = int64(val)
		case "llama_slots", "llama:slots":
			out.SlotsTotal = int64(val)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan metrics: %w", err)
	}
	if out.SlotsTotal > 0 {
		out.KVCacheUsageRatio = 1.0 - float64(out.SlotsIdle)/float64(out.SlotsTotal)
	}

	// 合并 hub_app Client 端 metrics (P1 2026-09-03). 即使 Client 未实例化也不报错,
	// 让 Prometheus / 其他监控端能看到调用次数/成功率/超时, 配合 llama-server
	// 自带的 token 计数形成完整观测.
	clientMetrics := m.clientMetrics()
	out.LLMClientCalls = clientMetrics.CallsTotal
	out.LLMClientSuccess = clientMetrics.SuccessTotal
	out.LLMClientErrors = clientMetrics.ErrorTotal
	out.LLMClientTimeouts = clientMetrics.TimeoutTotal
	out.LLMClientTotalMs = clientMetrics.TotalDurationMs
	out.LLMClientLastCallAt = clientMetrics.LastCallAt

	return out, nil
}

// clientMetrics 拉取最近一次创建/注入的 Client metrics 快照.
// 当前实现: 调用 Client() 拿一个新 Client, 但每次 NewClient 都新建原子计数器
// 会丢失历史. 因此改用 m.lastClient 字段保留最近一次 (详见 Client 注入路径).
// 若从未调过 Client() 则返回零值.
func (m *HubAIManager) clientMetrics() LLMMetrics {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.lastClient == nil {
		return LLMMetrics{}
	}
	return m.lastClient.Metrics()
}

// Snapshot returns a placeholder Process snapshot.
//
// llama-server is managed by systemd, so hub_app no longer tracks its
// lifecycle fields; PID/Memory/CPU are zeroed.
func (m *HubAIManager) Snapshot() *Process {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return &Process{
		PID:        0, // Not tracked by hub_app anymore
		StartTime:  time.Now(),
		MemoryMB:   0,
		CPUPercent: 0,
	}
}
