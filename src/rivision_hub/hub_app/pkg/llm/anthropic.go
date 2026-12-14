/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    anthropic.go
 * @Brief     :    Anthropic Provider - implements llm.Provider for Anthropic API.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 13 LLM Extensions
 *------------------------------------------------------------------------------
 */

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const anthropicAPIURL = "https://api.anthropic.com/v1/messages"

// AnthropicProvider implements llm.Provider for Anthropic API.
type AnthropicProvider struct {
	apiKey       string
	defaultModel string
	baseURL      string // override base URL (for tests/custom endpoints)
	httpClient   *http.Client
}

// NewAnthropicProvider creates a new Anthropic Provider.
func NewAnthropicProvider(apiKey string, defaultModel string) *AnthropicProvider {
	if defaultModel == "" {
		defaultModel = "claude-3-5-sonnet-20241022"
	}
	return &AnthropicProvider{
		apiKey:       apiKey,
		defaultModel: defaultModel,
		baseURL:      anthropicAPIURL,
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
	}
}

// NewAnthropicProviderWithBaseURL creates a Provider with custom base URL (for testing).
func NewAnthropicProviderWithBaseURL(apiKey, defaultModel, baseURL string) *AnthropicProvider {
	p := NewAnthropicProvider(apiKey, defaultModel)
	if baseURL != "" {
		p.baseURL = baseURL
	}
	return p
}

// Name returns the provider identifier.
func (p *AnthropicProvider) Name() string {
	return "anthropic"
}

// Type returns ProviderTypeCloud.
func (p *AnthropicProvider) Type() ProviderType {
	return ProviderTypeCloud
}

// Available checks if the Anthropic API key is configured.
func (p *AnthropicProvider) Available(ctx context.Context) bool {
	if p.apiKey == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, "GET", p.baseURL, nil)
	if err != nil {
		return false
	}
	p.addHeaders(req)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusMethodNotAllowed
}

// anthropicRequest maps llm.Request to Anthropic Messages API format.
type anthropicRequest struct {
	Model       string                `json:"model"`
	Messages    []anthropicMessage   `json:"messages"`
	MaxTokens   int                  `json:"max_tokens"`
	Temperature float64              `json:"temperature,omitempty"`
	TopP        float64              `json:"top_p,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Stream      bool                 `json:"stream,omitempty"`
	System      string               `json:"system,omitempty"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// anthropicResponse maps Anthropic API response to llm.Response.
type anthropicResponse struct {
	ID           string              `json:"id"`
	Type        string              `json:"type"`
	Role        string              `json:"role"`
	Content     []anthropicContent  `json:"content"`
	Model       string              `json:"model"`
	StopReason  string              `json:"stop_reason"`
	StopSequence string             `json:"stop_sequence,omitempty"`
	Usage       anthropicUsage      `json:"usage"`
}

type anthropicContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// addHeaders adds required Anthropic headers.
func (p *AnthropicProvider) addHeaders(req *http.Request) {
	req.Header.Set("x-api-key", p.apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
}

// Chat implements llm.Provider.Chat for Anthropic.
func (p *AnthropicProvider) Chat(ctx context.Context, req *Request) (*Response, error) {
	model := req.Model
	if model == "" {
		model = p.defaultModel
	}

	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = 4096
	}

	anthReq := anthropicRequest{
		Model:       model,
		MaxTokens:   maxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
	}

	var systemMsgs []string
	for _, m := range req.Messages {
		if m.Role == "system" {
			systemMsgs = append(systemMsgs, m.Content)
		} else {
			anthReq.Messages = append(anthReq.Messages, anthropicMessage{
				Role:    m.Role,
				Content: m.Content,
			})
		}
	}
	if len(systemMsgs) > 0 {
		anthReq.System = strings.Join(systemMsgs, "\n")
	}

	body, err := json.Marshal(anthReq)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	p.addHeaders(httpReq)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anthropic status %d: %s", resp.StatusCode, string(respBody))
	}

	var anthResp anthropicResponse
	if err := json.Unmarshal(respBody, &anthResp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	content := ""
	for _, c := range anthResp.Content {
		if c.Type == "text" {
			content += c.Text
		}
	}

	return &Response{
		ID:           anthResp.ID,
		Model:        anthResp.Model,
		Content:      content,
		FinishReason: anthResp.StopReason,
		Usage: Usage{
			PromptTokens:     anthResp.Usage.InputTokens,
			CompletionTokens: anthResp.Usage.OutputTokens,
			TotalTokens:     anthResp.Usage.InputTokens + anthResp.Usage.OutputTokens,
		},
	}, nil
}

// Stream implements llm.Provider.Stream for Anthropic.
func (p *AnthropicProvider) Stream(ctx context.Context, req *Request) (<-chan *Chunk, error) {
	model := req.Model
	if model == "" {
		model = p.defaultModel
	}

	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = 4096
	}

	anthReq := anthropicRequest{
		Model:       model,
		MaxTokens:   maxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      true,
	}

	for _, m := range req.Messages {
		if m.Role != "system" {
			anthReq.Messages = append(anthReq.Messages, anthropicMessage{
				Role:    m.Role,
				Content: m.Content,
			})
		}
	}

	body, err := json.Marshal(anthReq)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	p.addHeaders(httpReq)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	ch := make(chan *Chunk, 100)
	go func() {
		defer close(ch)
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			ch <- &Chunk{Error: fmt.Errorf("status %d: %s", resp.StatusCode, string(body))}
			return
		}

		dec := json.NewDecoder(resp.Body)
		for {
			select {
			case <-ctx.Done():
				return
			default:
				var event struct {
					Type    string `json:"type"`
					Index   int    `json:"index,omitempty"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text,omitempty"`
					} `json:"content,omitempty"`
					Delta struct {
						Text string `json:"text"`
					} `json:"delta,omitempty"`
					StopReason string `json:"stop_reason,omitempty"`
				}
				if err := dec.Decode(&event); err != nil {
					if strings.Contains(err.Error(), "EOF") {
						return
					}
					ch <- &Chunk{Error: err}
					return
				}

				switch event.Type {
				case "content_block_delta":
					chunk := &Chunk{DeltaContent: event.Delta.Text}
					select {
					case ch <- chunk:
					case <-ctx.Done():
						return
					}
				case "message_stop":
					chunk := &Chunk{Done: true}
					select {
					case ch <- chunk:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()

	return ch, nil
}

// SupportedModels returns the list of supported Anthropic models.
func (p *AnthropicProvider) SupportedModels() []string {
	return []string{
		"claude-3-5-sonnet-20241022",
		"claude-3-5-haiku-20241022",
		"claude-3-opus-20240229",
		"claude-3-haiku-20240307",
	}
}
