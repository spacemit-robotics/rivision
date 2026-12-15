/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    manager.go
 * @Brief     :    LLM Manager - 多 Provider 抽象层, 包装已有 HubAIManager,
 *                  为 ChatRouter 和 Agent 框架提供统一的 Chat/Stream API.
 * @History   :
 *    2026-10-10 Initial: 包装 HubAIManager, 新增 Chat/Stream 能力
 *------------------------------------------------------------------------------
*/

// Package llm provides multi-LLM Provider abstraction.
//
// Key design (based on spec.md §9):
//  1. Do not rewrite HubAIManager - already production-ready
//  2. Do not break LLMManager interface - embed for extension
//  3. Add Chat/Stream capabilities - delegate to HubAIManager.Client()
//  4. Support multi-Provider registration - for Phase 2 OpenAI/Anthropic/Ollama
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
)

// ExtendedLLMManager extends the base LLMManager interface with Chat/Stream/Provider support.
//
// Note: Base LLMManager interface (IsHealthy/IsRunning/Stop/Client/HealthCheck)
// is defined in llm.go. Existing code (api/server.go, main.go) depends on it.
type ExtendedLLMManager interface {
	LLMManager // base interface (IsHealthy/IsRunning/Stop/Client/HealthCheck)

	// Chat synchronously calls the LLM (non-streaming).
	Chat(ctx context.Context, req *Request, taskCtx *TaskContext) (*Response, error)

	// Stream streams LLM responses (returns channel, pushes chunks).
	//
	// The returned channel closes when:
	//   - LLM completes (finish_reason="stop" or "end_turn")
	//   - ctx is cancelled
	//   - Error occurs (last chunk contains error field)
	Stream(ctx context.Context, req *Request, taskCtx *TaskContext) (<-chan *Chunk, error)

	// RegisterProvider registers an LLM Provider.
	RegisterProvider(p Provider)

	// GetProvider retrieves a Provider by name.
	GetProvider(name string) (Provider, bool)

	// DefaultProvider returns the current default Provider.
	DefaultProvider() Provider
}

// Provider abstracts a single LLM backend.
//
// Implementations:
//   - HubAIProvider (local llama-server)
//   - OpenAIProvider (Phase 2)
//   - AnthropicProvider (Phase 2)
//   - OllamaProvider (Phase 2)
type Provider interface {
	// Name returns the Provider unique identifier (e.g., "hub_ai", "openai", "anthropic", "ollama")
	Name() string

	// Type returns the Provider type (used for routing decisions).
	Type() ProviderType

	// Available checks if the Provider is currently available.
	Available(ctx context.Context) bool

	// Chat synchronously calls the LLM.
	Chat(ctx context.Context, req *Request) (*Response, error)

	// Stream streams LLM responses.
	Stream(ctx context.Context, req *Request) (<-chan *Chunk, error)
}

// ProviderType determines LLM Router selection strategy.
type ProviderType string

const (
	ProviderTypeLocal    ProviderType = "local"     // Local (hub_ai / ollama) - privacy first
	ProviderTypeCloud   ProviderType = "cloud"    // Cloud (openai / anthropic) - capability first
	ProviderTypeLocalCPU ProviderType = "local_cpu" // Local CPU inference (lightweight routing model)
)

// Request is a unified LLM call request.
type Request struct {
	Model       string    `json:"model,omitempty"`    // Empty uses Provider default
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`     // OpenAI tool_calls
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Temperature float64   `json:"temperature,omitempty"`
	TopP        float64   `json:"top_p,omitempty"`
	Stop        []string  `json:"stop,omitempty"`
	Stream      bool      `json:"stream,omitempty"`
}

// Message is a single conversation message.
//
// 两种使用方式 (互斥):
//   1. 纯文本: 用 Content 字段
//   2. 多模态: 用 MultiContent (OpenAI/Anthropic 标准格式)
//
// Manager 会在调用具体 provider 时自动检测:
//   - 优先使用 MultiContent (含 image_url)
//   - 如果 provider 不支持, 降级到 Content (URL 拼成 markdown)
type Message struct {
	Role         string        `json:"role"`                        // system/user/assistant/tool
	Content      string        `json:"content,omitempty"`           // 纯文本 (与 MultiContent 互斥)
	MultiContent []ContentPart `json:"content_parts,omitempty"`     // 多模态 (image_url 等)
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID   string        `json:"tool_call_id,omitempty"`      // filled when role=tool
	Name         string        `json:"name,omitempty"`              // filled when role=tool
}

// ContentPart 是多模态消息的一段 (OpenAI chat.completions 标准格式).
// 支持: text / image_url / image (base64).
type ContentPart struct {
	Type     string `json:"type"`               // "text" | "image_url"
	Text     string `json:"text,omitempty"`     // 当 type="text"
	ImageURL string `json:"image_url,omitempty"` // 当 type="image_url" (URL 或 data:base64)
}

// Tool is an OpenAI tool_calls format tool description.
//
// ★ P0 FIX (2026-10-15, bug #llm-tools-format-wrong):
// 之前用 flat 格式 {type, name, description, parameters}, 但 OpenAI 协议 (及 llama-server 兼容)
// 要求 nested 格式 {type:"function", function:{name, description, parameters}}.
// 修复: 改为 nested 格式, 字段对齐 OpenAI chat.completions tools 协议.
type Tool struct {
	Type     string         `json:"type"` // "function"
	Function ToolFunction   `json:"function"`
}

// ToolFunction is the inner function object for OpenAI tools format.
type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"` // JSON Schema (map or json.RawMessage)
}

// ToolCall is the tool_calls field from LLM decisions.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // "function"
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON string
	} `json:"function"`
}

// Response is the LLM complete response (non-streaming).
type Response struct {
	ID           string     `json:"id"`
	Model        string     `json:"model"`
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason"` // stop/tool_calls/length
	Usage        Usage      `json:"usage"`
}

// Chunk is a single streaming response chunk.
type Chunk struct {
	// Text delta (OpenAI style: delta.content)
	DeltaContent string

	// Tool call delta (OpenAI style: delta.tool_calls, accumulated per chunk)
	DeltaToolCalls []ToolCall

	// FinishReason only set in the last chunk
	FinishReason string

	// Error non-empty indicates a stream error
	Error error

	// Done marks stream end
	Done bool
}

// TaskContext describes call context (used for Router decisions).
type TaskContext struct {
	// Tier task complexity: "router" (lightweight routing) / "agent" (Agent execution) / "complex" (complex reasoning)
	Tier string

	// Privacy force local (for sensitive data)
	Privacy bool

	// ForceCloud force cloud (user config)
	ForceCloud bool

	// TenantID tenant ID (Phase 2 multi-tenancy)
	TenantID string
}

// Manager implements ExtendedLLMManager, wrapping an existing LLMManager.
type Manager struct {
	LLMManager // embedded base interface (HubAIManager)

	providers map[string]Provider
	defaultP  string
	mu        sync.RWMutex

	logger *slog.Logger
}

// NewManager creates a new LLM Manager (wrapping an existing LLMManager like HubAIManager).
//
// Usage:
//
//	mgr := llm.NewManager(hubAiMgr, logger)
//	mgr.RegisterProvider(llm.NewHubAIProvider(hubAiMgr))
//	// Phase 2:
//	// mgr.RegisterProvider(llm.NewOpenAIProvider(apiKey, "gpt-4o"))
//	// mgr.RegisterProvider(llm.NewAnthropicProvider(apiKey, "claude-3-5-sonnet"))
func NewManager(base LLMManager, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		LLMManager: base,
		providers:   make(map[string]Provider),
		logger:      logger,
	}
}

// RegisterProvider registers an LLM Provider.
func (m *Manager) RegisterProvider(p Provider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.providers[p.Name()] = p
	if m.defaultP == "" {
		m.defaultP = p.Name()
	}
	m.logger.Info("LLM provider registered",
		"name", p.Name(),
		"type", p.Type(),
	)
}

// GetProvider retrieves a Provider by name.
func (m *Manager) GetProvider(name string) (Provider, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.providers[name]
	return p, ok
}

// DefaultProvider returns the current default Provider (first registered).
func (m *Manager) DefaultProvider() Provider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if p, ok := m.providers[m.defaultP]; ok {
		return p
	}
	return nil
}

// SetDefault sets the default Provider.
func (m *Manager) SetDefault(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.providers[name]; !ok {
		return fmt.Errorf("provider %q not found", name)
	}
	m.defaultP = name
	return nil
}

// FlattenMultimodal 把 Message 列表的 MultiContent 降级为 Content (纯文本).
// 用于不支持多模态的 LLM provider (auto-fallback).
//
// 降级策略: 把每段 text 直接拼接, 把 image_url 渲染为 markdown:
//   ![image](url)
// 这样 LLM 至少能"看到"图片的 URL, 而非直接报错.
//
// 不会修改原 slice; 返回新的 slice.
func FlattenMultimodal(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		if len(m.MultiContent) == 0 {
			continue
		}
		var sb strings.Builder
		for _, p := range m.MultiContent {
			switch p.Type {
			case "text":
				sb.WriteString(p.Text)
			case "image_url":
				sb.WriteString("\n![")
				if p.ImageURL != "" {
					sb.WriteString(p.ImageURL)
				}
				sb.WriteString("]( ")
				sb.WriteString(p.ImageURL)
				sb.WriteString(" )\n")
			}
		}
		out[i].Content = sb.String()
		out[i].MultiContent = nil
	}
	return out
}

// Chat synchronously calls the LLM (uses Router to select Provider, or fallback to default).
func (m *Manager) Chat(ctx context.Context, req *Request, taskCtx *TaskContext) (*Response, error) {
	if taskCtx == nil {
		taskCtx = &TaskContext{Tier: "agent"}
	}
	provider, err := m.selectProvider(ctx, taskCtx)
	if err != nil {
		return nil, err
	}

	// Auto-fill Model before calling
	if req.Model == "" {
		switch p := provider.(type) {
		case *HubAIProvider:
			req.Model = p.mgr.DefaultModel()
		}
	}

	return provider.Chat(ctx, req)
}

// Stream streams LLM responses.
func (m *Manager) Stream(ctx context.Context, req *Request, taskCtx *TaskContext) (<-chan *Chunk, error) {
	if taskCtx == nil {
		taskCtx = &TaskContext{Tier: "agent"}
	}
	provider, err := m.selectProvider(ctx, taskCtx)
	if err != nil {
		return nil, err
	}

	// Auto-fill Model before calling
	if req.Model == "" {
		switch p := provider.(type) {
		case *HubAIProvider:
			req.Model = p.mgr.DefaultModel()
		}
	}

	req.Stream = true
	return provider.Stream(ctx, req)
}

// selectProvider selects a Provider by rules (Phase 1: simple fallback to default).
//
// Phase 2: Call Router.Select(taskCtx) here.
func (m *Manager) selectProvider(ctx context.Context, taskCtx *TaskContext) (Provider, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// 1. Privacy sensitive -> force local
	if taskCtx.Privacy {
		for _, p := range m.providers {
			if p.Type() == ProviderTypeLocal || p.Type() == ProviderTypeLocalCPU {
				if p.Available(ctx) {
					return p, nil
				}
			}
		}
		return nil, errors.New("no local LLM available for privacy-sensitive task")
	}

	// 2. Force cloud
	if taskCtx.ForceCloud {
		for _, p := range m.providers {
			if p.Type() == ProviderTypeCloud {
				if p.Available(ctx) {
					return p, nil
				}
			}
		}
		return nil, errors.New("no cloud LLM available")
	}

	// 3. Default
	if p, ok := m.providers[m.defaultP]; ok && p.Available(ctx) {
		return p, nil
	}

	// 4. Fallback: any available Provider
	for _, p := range m.providers {
		if p.Available(ctx) {
			m.logger.Warn("using fallback LLM provider", "name", p.Name())
			return p, nil
		}
	}

	return nil, errors.New("no LLM provider available")
}
