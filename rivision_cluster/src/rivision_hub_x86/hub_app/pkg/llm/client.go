/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    client.go
 * @Brief     :    Provides an OpenAI-compatible HTTP client for llama-server chat APIs.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Client is a thin HTTP client targeting a llama-server's OpenAI-compatible
// /v1/chat/completions endpoint.
type Client struct {
	BaseURL      string
	defaultModel string
	client       *http.Client

	// 进程级 metrics 计数器 (P1 2026-09-03): 提供最小可观测性.
	// 暴露给 HubAIManager.FetchMetrics 拉取并整合到现有 LlamaMetrics.
	// 注意: 原子计数跨 Client 实例分别累加 (每个 NewClient 一个实例),
	// hub_app 在主流程只创建 1 个 hub_llm 路径下使用的 Client, 实际场景可用.
	callsTotal       atomic.Int64
	successTotal     atomic.Int64
	errorTotal       atomic.Int64
	timeoutTotal     atomic.Int64
	totalDurationMs  atomic.Int64
	lastCallUnixNano atomic.Int64
}

// LLMMetrics 单 Client 实例的调用统计. 与 HubAIManager.FetchMetrics 配合上报.
type LLMMetrics struct {
	CallsTotal      int64
	SuccessTotal    int64
	ErrorTotal      int64
	TimeoutTotal    int64
	TotalDurationMs int64
	LastCallAt      time.Time
}

// Metrics returns a snapshot of the current call counters.
func (c *Client) Metrics() LLMMetrics {
	return LLMMetrics{
		CallsTotal:      c.callsTotal.Load(),
		SuccessTotal:    c.successTotal.Load(),
		ErrorTotal:      c.errorTotal.Load(),
		TimeoutTotal:    c.timeoutTotal.Load(),
		TotalDurationMs: c.totalDurationMs.Load(),
		LastCallAt:      time.Unix(0, c.lastCallUnixNano.Load()),
	}
}

// NewClient creates a Client pointing at the given llama-server base URL.
//
// model="" means "use llama-server's default loaded model". Pass any other
// string to hard-pin the model name.
func NewClient(baseURL string) *Client {
	return &Client{
		BaseURL: baseURL,
		client: &http.Client{
			Timeout: 300 * time.Second,
		},
	}
}

// NewClientWithModel creates a Client that auto-fills empty Model fields in
// ChatRequests with the given model. This is the recommended constructor for
// hub_app: a single HubAIManager.CreateLLMClient() helper feeds every
// downstream component (IntentParser / LLMReranker / Summarizer / PromptManager)
// and ensures model names are not hardcoded.
func NewClientWithModel(baseURL, model string) *Client {
	return &Client{
		BaseURL:      baseURL,
		defaultModel: model,
		client: &http.Client{
			Timeout: 300 * time.Second,
		},
	}
}

// resolveModel returns req.Model if set, otherwise the client default.
// Empty default is allowed: llama-server will use its loaded model.
//
// 修复历史 (2026-09-03): 修复 summarizer.go 硬编码 "qwen3.5-4b"（typo，
// 真实不存在）+ reranker.go 硬编码 "."（非法模型名）导致的 LLM 调用
// 必失败问题。
func (c *Client) resolveModel(req *ChatRequest) {
	if req.Model == "" {
		req.Model = c.defaultModel
	}
}

// ChatRequest is the OpenAI-compatible chat completion request payload.
type ChatRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Stream      bool          `json:"stream,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature float64       `json:"temperature,omitempty"`
	TopP        float64       `json:"top_p,omitempty"`
	Stop        []string      `json:"stop,omitempty"`
}

// ChatMessage is a single message inside a ChatRequest.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatResponse is the OpenAI-compatible chat completion response payload.
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`
}

// Choice is one alternative answer returned by the chat completion API.
type Choice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// Usage reports the token usage of a chat completion response.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ModelsResponse is the response payload returned by /v1/models.
type ModelsResponse struct {
	Object string      `json:"object"`
	Data   []ModelInfo `json:"data"`
}

// ModelInfo describes a single model entry returned by /v1/models.
type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ChatCompletion sends a non-streaming chat completion request.
//
// It returns the parsed ChatResponse or an error.
func (c *Client) ChatCompletion(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	c.callsTotal.Add(1)
	start := time.Now()
	defer func() {
		c.totalDurationMs.Add(time.Since(start).Milliseconds())
		c.lastCallUnixNano.Store(time.Now().UnixNano())
	}()

	c.resolveModel(req)
	body, err := json.Marshal(req)
	if err != nil {
		c.errorTotal.Add(1)
		return nil, fmt.Errorf("marshal: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		c.errorTotal.Add(1)
		return nil, fmt.Errorf("request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		c.errorTotal.Add(1)
		if ctx.Err() == context.DeadlineExceeded {
			c.timeoutTotal.Add(1)
		}
		return nil, fmt.Errorf("do: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		c.errorTotal.Add(1)
		return nil, fmt.Errorf("read: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		c.errorTotal.Add(1)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(respBody))
	}

	var chatResp ChatResponse
	if err := json.Unmarshal(respBody, &chatResp); err != nil {
		c.errorTotal.Add(1)
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	c.successTotal.Add(1)
	return &chatResp, nil
}

// Models issues a GET /v1/models request and returns the raw HTTP response.
//
// The caller is responsible for closing the response body.
func (c *Client) Models(ctx context.Context) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.BaseURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	return c.client.Do(req)
}

// StreamChat sends a streaming chat request and invokes onChunk for each
// "data: ..." line received from llama-server.
//
// The chunk passed to onChunk is the raw line bytes including the "data: "
// prefix. The callback may return an error to abort the stream; the caller
// is responsible for writing the bytes to its own response writer and
// flushing as needed.
//
// The function takes care of setting stream=true on the request, translating
// non-2xx status codes to errors, closing resp.Body on return, and
// respecting ctx cancellation through the http.Request.
func (c *Client) StreamChat(ctx context.Context, req *ChatRequest, onChunk func(line []byte) error) error {
	c.callsTotal.Add(1)
	start := time.Now()
	defer func() {
		c.totalDurationMs.Add(time.Since(start).Milliseconds())
		c.lastCallUnixNano.Store(time.Now().UnixNano())
	}()

	c.resolveModel(req)
	req.Stream = true
	body, err := json.Marshal(req)
	if err != nil {
		c.errorTotal.Add(1)
		return fmt.Errorf("marshal: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		c.errorTotal.Add(1)
		return fmt.Errorf("request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// SSE: tell llama-server we'll consume chunked transfer.
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		c.errorTotal.Add(1)
		if ctx.Err() == context.DeadlineExceeded {
			c.timeoutTotal.Add(1)
		}
		return fmt.Errorf("do: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.errorTotal.Add(1)
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("status %d: %s", resp.StatusCode, string(b))
	}

	scanner := bufio.NewScanner(resp.Body)
	// llama-server chunks can occasionally exceed the default 64KiB line limit
	// for long single-token deltas in verbose mode.
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		// Skip SSE comment lines and empty heartbeats.
		if len(line) == 0 {
			continue
		}
		if bytes.HasPrefix(line, []byte(":")) {
			continue
		}
		if err := onChunk(line); err != nil {
			c.errorTotal.Add(1)
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		// Treat context cancellation as a clean shutdown.
		if strings.Contains(err.Error(), "context canceled") {
			c.successTotal.Add(1)
			return nil
		}
		c.errorTotal.Add(1)
		return fmt.Errorf("scan: %w", err)
	}
	c.successTotal.Add(1)
	return nil
}
