/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    openai.go
 * @Brief     :    OpenAI Provider - implements llm.Provider for OpenAI API.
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

// OpenAIProvider implements llm.Provider for OpenAI API.
type OpenAIProvider struct {
	apiKey      string
	baseURL     string
	defaultModel string
	httpClient  *http.Client
}

// NewOpenAIProvider creates a new OpenAI Provider.
func NewOpenAIProvider(apiKey string, defaultModel string) *OpenAIProvider {
	baseURL := "https://api.openai.com/v1"
	if apiKey == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAIProvider{
		apiKey:       apiKey,
		baseURL:      baseURL,
		defaultModel: defaultModel,
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
	}
}

// Name returns the provider identifier.
func (p *OpenAIProvider) Name() string {
	return "openai"
}

// Type returns ProviderTypeCloud.
func (p *OpenAIProvider) Type() ProviderType {
	return ProviderTypeCloud
}

// Available checks if the OpenAI API key is configured and network is reachable.
func (p *OpenAIProvider) Available(ctx context.Context) bool {
	if p.apiKey == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, "GET", p.baseURL+"/models", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// openAIRequest maps llm.Request to OpenAI API format.
type openAIRequest struct {
	Model       string           `json:"model"`
	Messages    []openAIMessage  `json:"messages"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
	Temperature float64          `json:"temperature,omitempty"`
	TopP        float64          `json:"top_p,omitempty"`
	Stop        []string         `json:"stop,omitempty"`
	Stream      bool             `json:"stream,omitempty"`
	Tools       []openAITool     `json:"tools,omitempty"`
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
	// ★ P0 FIX (2026-10-23, bug #llm-400-assistant-empty-content):
	//   必须能表达 tool_calls / tool_call_id, 否则历史里的
	//   "带 tool_calls 且 content 为空"的 assistant 退化成裸消息 → 400.
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

// ★ P0 FIX (2026-10-23): openAIToolCall 必须与 llm.ToolCall 字段集保持一致.
// 关联测试 TestOpenAIMessage_ToolCallShapeMatchesInternal 会在两者不一致时失败.
// (本类事故的教训: 靠"手抄字段"搬运会静默丢字段, 必须有形状一致性测试.)


// openAIToolCall 是 OpenAI 协议的 tool_calls 条目.
type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAITool struct {
	Type        string               `json:"type"`
	Function    openAIFunctionDef     `json:"function"`
}

type openAIFunctionDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

// openAIResponse maps OpenAI API response to llm.Response.
type openAIResponse struct {
	ID      string          `json:"id"`
	Object  string          `json:"object"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Choices []openAIChoice  `json:"choices"`
	Usage   openAIUsage     `json:"usage"`
}

type openAIChoice struct {
	Index        int             `json:"index"`
	Message      openAIMessage   `json:"message"`
	FinishReason string          `json:"finish_reason"`
}

type openAIUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Chat implements llm.Provider.Chat for OpenAI.
// toOpenAIMessages 把内部 Message 转成 OpenAI 协议的消息.
//
// ★ P0 FIX (2026-10-23, bug #llm-400-assistant-empty-content):
//   必须透传 tool_calls / tool_call_id, 否则历史里"带 tool_calls 且
//   content 为空"的 assistant 会退化成 {"role":"assistant"} → 400.
func toOpenAIMessages(msgs []Message) []openAIMessage {
	out := make([]openAIMessage, 0, len(msgs))
	for _, m := range msgs {
		om := openAIMessage{
			Role:       m.Role,
			Content:    m.Content,
			Name:       m.Name,
			ToolCallID: m.ToolCallID,
		}
		for _, tc := range m.ToolCalls {
			otc := openAIToolCall{ID: tc.ID, Type: tc.Type}
			otc.Function.Name = tc.Function.Name
			otc.Function.Arguments = tc.Function.Arguments
			om.ToolCalls = append(om.ToolCalls, otc)
		}
		out = append(out, om)
	}
	return out
}

func (p *OpenAIProvider) Chat(ctx context.Context, req *Request) (*Response, error) {
	model := req.Model
	if model == "" {
		model = p.defaultModel
	}
	if model == "" {
		model = "gpt-4o"
	}

	openReq := openAIRequest{
		Model:       model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
	}

	// ★ P0 FIX (2026-10-23): 走 toOpenAIMessages, 透传 tool_calls / tool_call_id.
	openReq.Messages = toOpenAIMessages(req.Messages)

	body, err := json.Marshal(openReq)
	if err != nil {
		return nil, fmt.Errorf("marshal openai request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openai status %d: %s", resp.StatusCode, string(respBody))
	}

	var openResp openAIResponse
	if err := json.Unmarshal(respBody, &openResp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	if len(openResp.Choices) == 0 {
		return nil, fmt.Errorf("no choices in response")
	}

	choice := openResp.Choices[0]
	return &Response{
		ID:           openResp.ID,
		Model:        openResp.Model,
		Content:      choice.Message.Content,
		FinishReason: choice.FinishReason,
		Usage: Usage{
			PromptTokens:     openResp.Usage.PromptTokens,
			CompletionTokens: openResp.Usage.CompletionTokens,
			TotalTokens:      openResp.Usage.TotalTokens,
		},
	}, nil
}

// Stream implements llm.Provider.Stream for OpenAI.
func (p *OpenAIProvider) Stream(ctx context.Context, req *Request) (<-chan *Chunk, error) {
	model := req.Model
	if model == "" {
		model = p.defaultModel
	}
	if model == "" {
		model = "gpt-4o"
	}

	openReq := openAIRequest{
		Model:       model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
		Stream:      true,
	}

	// ★ P0 FIX (2026-10-23): 走 toOpenAIMessages, 透传 tool_calls / tool_call_id.
	openReq.Messages = toOpenAIMessages(req.Messages)

	// ★ P0 FIX (2026-10-15, bug #llm-no-tool-calls):
	// 必须把 llm.Tool 转换为 OpenAI 格式的 openAITool, 否则 tools 被丢弃.
	// ★ 同步修复: llm.Tool 现已改为 nested 格式 (Type+Function),
	//              openAITool 也是 nested, 直接转换即可.
	if len(req.Tools) > 0 {
		for _, t := range req.Tools {
			openReq.Tools = append(openReq.Tools, openAITool{
				Type: t.Type,
				Function: openAIFunctionDef{
					Name:        t.Function.Name,
					Description: t.Function.Description,
					Parameters:  t.Function.Parameters,
				},
			})
		}
	}

	body, err := json.Marshal(openReq)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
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
				var delta struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
						FinishReason string `json:"finish_reason"`
					} `json:"choices"`
				}
				if err := dec.Decode(&delta); err != nil {
					if strings.Contains(err.Error(), "EOF") {
						return
					}
					ch <- &Chunk{Error: err}
					return
				}
				for _, c := range delta.Choices {
					chunk := &Chunk{DeltaContent: c.Delta.Content}
					if c.FinishReason != "" && c.FinishReason != "null" {
						chunk.FinishReason = c.FinishReason
						chunk.Done = true
					}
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

// SupportedModels returns the list of supported OpenAI models.
func (p *OpenAIProvider) SupportedModels() []string {
	return []string{
		"gpt-4o",
		"gpt-4o-mini",
		"gpt-4-turbo",
		"gpt-3.5-turbo",
	}
}
