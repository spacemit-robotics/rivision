/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    ollama.go
 * @Brief     :    Ollama Provider - implements llm.Provider for Ollama API.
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

const defaultOllamaURL = "http://localhost:11434"

// OllamaProvider implements llm.Provider for Ollama API.
type OllamaProvider struct {
	baseURL     string
	defaultModel string
	httpClient  *http.Client
	models      []string
}

// NewOllamaProvider creates a new Ollama Provider.
func NewOllamaProvider(baseURL string, defaultModel string) *OllamaProvider {
	if baseURL == "" {
		baseURL = defaultOllamaURL
	}
	return &OllamaProvider{
		baseURL:     baseURL,
		defaultModel: defaultModel,
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
	}
}

// Name returns the provider identifier.
func (p *OllamaProvider) Name() string {
	return "ollama"
}

// Type returns ProviderTypeLocalCPU.
func (p *OllamaProvider) Type() ProviderType {
	return ProviderTypeLocalCPU
}

// Available checks if the Ollama server is reachable.
func (p *OllamaProvider) Available(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, "GET", p.baseURL+"/api/tags", nil)
	if err != nil {
		return false
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}

	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return false
	}

	p.models = make([]string, 0, len(tags.Models))
	for _, m := range tags.Models {
		p.models = append(p.models, m.Name)
	}

	return true
}

// ollamaRequest maps llm.Request to Ollama API format.
type ollamaRequest struct {
	Model       string          `json:"model"`
	Messages    []ollamaMessage `json:"messages"`
	Stream      bool            `json:"stream"`
	MaxTokens   int             `json:"num_predict,omitempty"`
	Temperature float64         `json:"temperature,omitempty"`
	TopP        float64         `json:"top_p,omitempty"`
	Stop        []string        `json:"stop,omitempty"`
}

type ollamaMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ollamaResponse maps Ollama API response to llm.Response.
type ollamaResponse struct {
	Model       string `json:"model"`
	DoneReason  string `json:"done_reason,omitempty"`
	Done        bool   `json:"done"`
	Message     struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"message"`
	TotalDuration int64 `json:"total_duration,omitempty"`
	LoadDuration  int64 `json:"load_duration,omitempty"`
	PromptEvalCount int  `json:"prompt_eval_count,omitempty"`
	EvalCount     int    `json:"eval_count,omitempty"`
}

// Chat implements llm.Provider.Chat for Ollama.
func (p *OllamaProvider) Chat(ctx context.Context, req *Request) (*Response, error) {
	model := req.Model
	if model == "" {
		model = p.defaultModel
	}

	ollReq := ollamaRequest{
		Model:       model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
	}

	for _, m := range req.Messages {
		ollReq.Messages = append(ollReq.Messages, ollamaMessage{
			Role:    m.Role,
			Content: m.Content,
		})
	}

	body, err := json.Marshal(ollReq)
	if err != nil {
		return nil, fmt.Errorf("marshal ollama request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.baseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("ollama request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama status %d: %s", resp.StatusCode, string(respBody))
	}

	var ollResp ollamaResponse
	if err := json.Unmarshal(respBody, &ollResp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	finishReason := "stop"
	if ollResp.DoneReason != "" {
		finishReason = ollResp.DoneReason
	}

	return &Response{
		ID:           fmt.Sprintf("ollama-%d", time.Now().UnixNano()),
		Model:        ollResp.Model,
		Content:      ollResp.Message.Content,
		FinishReason: finishReason,
		Usage: Usage{
			PromptTokens:     ollResp.PromptEvalCount,
			CompletionTokens: ollResp.EvalCount,
			TotalTokens:      ollResp.PromptEvalCount + ollResp.EvalCount,
		},
	}, nil
}

// Stream implements llm.Provider.Stream for Ollama.
func (p *OllamaProvider) Stream(ctx context.Context, req *Request) (<-chan *Chunk, error) {
	model := req.Model
	if model == "" {
		model = p.defaultModel
	}

	ollReq := ollamaRequest{
		Model:       model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
		Stream:      true,
	}

	for _, m := range req.Messages {
		ollReq.Messages = append(ollReq.Messages, ollamaMessage{
			Role:    m.Role,
			Content: m.Content,
		})
	}

	body, err := json.Marshal(ollReq)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.baseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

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
					Done    bool   `json:"done"`
					Message struct {
						Role    string `json:"role"`
						Content string `json:"content"`
					} `json:"message"`
					EvalCount int `json:"eval_count,omitempty"`
				}
				if err := dec.Decode(&event); err != nil {
					if strings.Contains(err.Error(), "EOF") {
						return
					}
					ch <- &Chunk{Error: err}
					return
				}

				chunk := &Chunk{DeltaContent: event.Message.Content}
				if event.Done {
					chunk.FinishReason = "stop"
					chunk.Done = true
				}
				select {
				case ch <- chunk:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return ch, nil
}

// ListModels returns available models from Ollama.
func (p *OllamaProvider) ListModels(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", p.baseURL+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return nil, err
	}

	models := make([]string, 0, len(tags.Models))
	for _, m := range tags.Models {
		models = append(models, m.Name)
	}
	return models, nil
}

// SupportedModels returns the list of supported models (discovered at runtime).
func (p *OllamaProvider) SupportedModels() []string {
	if p.models == nil {
		return []string{"llama3", "llama3.1", "llama3.2", "mistral", "codellama", "phi3", "qwen2.5"}
	}
	return p.models
}
