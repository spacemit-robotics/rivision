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

// DefaultModel 返回本 client 的默认模型名.
//
// ★ P0 FIX (2026-11-03, bug #meta-question-slow):
//
//	用途: 用户问"你是什么模型"时, chat 层需要读出**真实**的模型标识
//	来给出确定性答案 (而不是硬编码常量).
//
//	返回空串是合法的: 表示"未指定, 由 llama-server 用它加载的默认模型",
//	此时调用方应回退到 llm.DefaultModelName.
func (c *Client) DefaultModel() string {
	if c == nil {
		return ""
	}
	return c.defaultModel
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
	// ★ P0 FIX (2026-10-15, bug #llm-no-tool-calls):
	// 之前: ChatRequest 缺少 Tools 字段, 导致 HubAIProvider.Stream 转换时
	//       整个 tools 列表被丢弃 → LLM 永远看不到可调用的 agent 工具
	//       → 用户任何不显式 @<agent> 的查询都被迫走 LLM 闲聊回答.
	// 现在: 加回 Tools 字段, 让 OpenAI 格式的 /v1/chat/completions 能正常
	//       携带工具描述, LLM 可以自主选择调用哪个 agent.
	Tools []Tool `json:"tools,omitempty"`
}

// ChatMessage is a single message inside a ChatRequest.
//
// ★★★ P0 FIX (2026-10-23, bug #llm-400-assistant-empty-content) — **类别根因**:
//
//	历史上 ChatMessage 和 Message 是**两个字段几乎相同、但各自独立**的结构体,
//	靠"手抄字段"的转换函数互相搬运:
//
//	    llm.Message  {Role, Content, MultiContent, ToolCalls, ToolCallID, Name}
//	    llm.ChatMessage {Role, Content, MultiContent}          ← 少了三个
//
//	而 HubAIProvider / wrapper / openai 的转换函数都只抄了 Role+Content.
//	少抄一个字段 → 历史里的 tool_calls 消失 → assistant 退化成
//	{"role":"assistant"} → llama-server 400.
//
//	**只要两个结构体可以各自演进, 少抄字段就会再次发生.**
//	所以这里把 ChatMessage 变成 Message 的**类型别名** (type alias):
//
//	    type ChatMessage = Message
//
//	别名 = 同一个类型, 字段永远一致, 不存在"漏抄"的可能.
//	所有转换函数退化为一次整体拷贝 (out[i] = msg), 也不可能漏字段.
//
//	兼容说明: 类型别名与原类型完全等价, 所有以 ChatMessage 命名的
//	外部用法 (internal/search/*) 无需改动, JSON tag 也不变.
type ChatMessage = Message

// ChatResponse is the OpenAI-compatible chat completion response payload.
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`
}

// fixProtocolViolations 在**序列化之前**修正 OpenAI chat.completions 协议的
// 硬性要求, 避免 llama-server 直接 400 整个请求.
//
// 规则 (llama-server 实测, 见 tools/probe_400_live.py):
//
//	role=assistant  必须有 content **或** tool_calls, 否则 400
//	                 "Assistant message must contain either 'content' or 'tool_calls'!"
//	role=tool      必须有 content, 否则 400
//	                 "All non-assistant messages must contain 'content'"
//
// 关键点: ChatMessage.Content 是 `json:",omitempty"`, 空串在序列化时
// **整个字段消失**, 所以"content 存在但为空串"其实不成立 —— 消息会退化成
// {"role":"assistant"}. 因此必须在这里把空 content 填成非空占位.
//
// 放在 client 层 (真正发字节前) 的原因: 它覆盖**所有** provider 与所有
// 消息转换路径, 是唯一能保证 100% 不漏的位置. 上游 (router / provider)
// 的清洗属于纵深防御.
func fixProtocolViolations(msgs []ChatMessage) {
	for i := range msgs {
		m := &msgs[i]
		switch m.Role {
		case "assistant":
			if strings.TrimSpace(m.Content) == "" && len(m.ToolCalls) == 0 {
				m.Content = "(no content)"
			}
			// tool_calls 的 type 必须是 "function"
			for j := range m.ToolCalls {
				if m.ToolCalls[j].Type == "" {
					m.ToolCalls[j].Type = "function"
				}
			}
		case "tool":
			if strings.TrimSpace(m.Content) == "" {
				m.Content = "{}"
			}
		case "user", "system":
			if strings.TrimSpace(m.Content) == "" && len(m.MultiContent) == 0 {
				m.Content = "{}"
			}
		}
	}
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
	// ★ P0 FIX (2026-10-23): 与 StreamChat 同一个协议兜底 (见 fixProtocolViolations).
	fixProtocolViolations(req.Messages)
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

// PropsResponse is the subset of llama-server's GET /props payload we consume.
//
// ★ P0 FIX (2026-10-22, bug #false-ctx-overflow-reject follow-up):
//   n_ctx 只能从**运行中的推理服务**读取 —— 它由 llama-server 启动参数 -c 决定,
//   可以在任何时刻与 hub_app 常量 / hub_ai.yaml 配置不一致.
//   实测设备上四个值就完全不同:
//     源码 yaml=4096, 部署 yaml=16384, 运行中 llama-server=-c 8192,
//     hub_app 常量 llmCtxSizeBudget=16384.
//   硬编码常量必然漂移, 故改为从服务端读取真实值.
type PropsResponse struct {
	DefaultGenerationSettings struct {
		NCtx int `json:"n_ctx"`
	} `json:"default_generation_settings"`
}

// ContextSize 返回 llama-server 当前真实的 n_ctx (上下文窗口大小).
//
// 用途: chat 层预算守卫需要知道服务端**实际**能吃多少 token.
// 用它替代硬编码常量, 从根本上消除 "chat 层预算" 与 "推理服务能力" 之间的漂移.
//
// 注意: n_ctx 对进程生命周期恒定 (由启动参数 -c 决定), 调用方应缓存结果,
// 无需高频轮询.
func (c *Client) ContextSize(ctx context.Context) (int, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.BaseURL+"/props", nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("get /props: unexpected status %d", resp.StatusCode)
	}

	var props PropsResponse
	if err := json.NewDecoder(resp.Body).Decode(&props); err != nil {
		return 0, fmt.Errorf("decode /props: %w", err)
	}
	if props.DefaultGenerationSettings.NCtx <= 0 {
		return 0, fmt.Errorf("get /props: invalid n_ctx=%d", props.DefaultGenerationSettings.NCtx)
	}
	return props.DefaultGenerationSettings.NCtx, nil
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

	// ★★★ P0 FIX (2026-10-23, bug #llm-400-assistant-empty-content) — 最后防线:
	//
	//   这是**真正发字节之前**的位置, 覆盖所有 provider / 所有转换路径
	//   (hub_ai_provider / wrapper / openai ...). 只要有一条 assistant 消息
	//   既无 content 也无 tool_calls, llama-server 就会返回:
	//
	//     400 "Assistant message must contain either 'content' or 'tool_calls'!"
	//
	//   而 ChatMessage.Content 是 `json:",omitempty"`, 空串会整个消失,
	//   消息退化成 {"role":"assistant"} —— 所以必须在**序列化前**兜底.
	//
	//   注: 这里同时兜住 tool 消息的 tool_call_id (另一条 400:
	//   "All non-assistant messages must contain 'content'").
	fixProtocolViolations(req.Messages)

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
