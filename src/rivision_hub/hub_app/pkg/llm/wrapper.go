/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    wrapper.go
 * @Brief     :    LLM interface wrapper for backward compatibility.
 *                  Wraps LLMManager to provide ExtendedLLMManager interface.
 * @History   :
 *    2026-10-10 Initial: Week 8 wrapper
 *------------------------------------------------------------------------------
 */

package llm

import (
	"context"
	"encoding/json"
	"log/slog"
)

// wrapperLLMManager wraps an LLMManager to provide ExtendedLLMManager interface.
// This allows the Chat Router to work with HubAIManager directly.
type wrapperLLMManager struct {
	LLMManager
	logger *slog.Logger
}

// NewWrapper creates a new wrapper that provides ExtendedLLMManager from LLMManager.
func NewWrapper(base LLMManager, logger *slog.Logger) *wrapperLLMManager {
	if logger == nil {
		logger = slog.Default()
	}
	return &wrapperLLMManager{
		LLMManager: base,
		logger:     logger,
	}
}

// Chat implements ExtendedLLMManager.Chat using Client.ChatCompletion.
func (w *wrapperLLMManager) Chat(ctx context.Context, req *Request, taskCtx *TaskContext) (*Response, error) {
	// Convert Request to hub_ai format
	chatReq := &ChatRequest{
		Model:       taskCtx.Tier, // Use tier as model hint
		Messages:    convertMessages(req.Messages),
		Stream:      false,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Tools:       req.Tools, // ★ P0 FIX: 透传 tools
	}

	resp, err := w.LLMManager.Client().ChatCompletion(ctx, chatReq)
	if err != nil {
		return nil, err
	}

	return convertChatResponse(resp), nil
}

// Stream implements ExtendedLLMManager.Stream using Client.StreamChat.
func (w *wrapperLLMManager) Stream(ctx context.Context, req *Request, taskCtx *TaskContext) (<-chan *Chunk, error) {
	// ★ P0 FIX (2026-10-15, bug #llm-no-tool-calls):
	// 之前 chatReq 缺失 Tools 字段, parseChunk 丢弃 tool_calls → LLM 永不调工具.
	// 现在: 把 req.Tools 透传给 chatReq, parseChunk 完整解析 tool_calls.
	chatReq := &ChatRequest{
		Model:       taskCtx.Tier,
		Messages:    convertMessages(req.Messages),
		Stream:      true,
		Temperature: req.Temperature,
		MaxTokens:    req.MaxTokens,
		Tools:        req.Tools, // ★ 透传 tools
	}

	// Create chunk channel
	ch := make(chan *Chunk, 100)

	// Start streaming
	go func() {
		defer close(ch)

		// ★ P0 FIX (2026-10-15, bug #stitched-tool-call):
		// parseChunk 改用 parseState 按 index 合并 streaming tool_calls.
		// 每次 chat 流开始时新建 state.
		state := &parseState{toolCallsByIndex: make(map[int]*ToolCall)}

		err := w.LLMManager.Client().StreamChat(ctx, chatReq, func(line []byte) error {
			// Parse line and send chunk
			chunk := parseChunk(line, state)
			if chunk != nil {
				select {
				case ch <- chunk:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})

		if err != nil {
			ch <- &Chunk{Error: err}
		}
	}()

	return ch, nil
}

// RegisterProvider implements ExtendedLLMManager.RegisterProvider (no-op for wrapper).
func (w *wrapperLLMManager) RegisterProvider(p Provider) {
	// No-op for wrapper
}

// GetProvider implements ExtendedLLMManager.GetProvider (returns nil).
func (w *wrapperLLMManager) GetProvider(name string) (Provider, bool) {
	return nil, false
}

// DefaultProvider implements ExtendedLLMManager.DefaultProvider (returns nil).
func (w *wrapperLLMManager) DefaultProvider() Provider {
	return nil
}

// convertMessages converts from Request format to Client format
//
// ★★★ P0 FIX (2026-10-23, bug #llm-400-assistant-empty-content):
//   ChatMessage 现在是 Message 的类型别名, 所以这里是整体拷贝,
//   **不可能漏字段**. 之前这里手抄 Role/Content, 丢掉了
//   ToolCalls/ToolCallID/Name (与 toChatMessages 同一 bug 的两个副本).
func convertMessages(msgs []Message) []ChatMessage {
	result := make([]ChatMessage, len(msgs))
	copy(result, msgs)
	return result
}

// convertChatResponse converts from Client format to Response format
func convertChatResponse(r *ChatResponse) *Response {
	if r == nil {
		return nil
	}
	content := ""
	if len(r.Choices) > 0 {
		content = r.Choices[0].Message.Content
	}
	return &Response{
		Content: content,
	}
}

// parseChunk parses a streaming chunk from Client
//
// ★ P0 FIX (2026-10-15, bug #llm-tool-calls-dropped + bug #stitched-tool-call):
// 1. 之前 parseChunk 不解析 tool_calls → 即使 LLM 决定调工具,
//    上层 Router 收不到 → 永远走 general-knowledge 闲聊路径.
// 2. 之前 parseChunk 对每个 chunk 都 append tool_calls (即使 LLM 是发纯文本),
//    且 streaming 续接 chunks 被当作独立 ToolCall → 上层 args 不完整 + 多余 tool_call.
// 现在: 完整解析 content + tool_calls, 并按 OpenAI streaming 协议 "按 index 合并":
//   - 每个 ToolCall 用 index 标识
//   - 同一 index 的多个 chunks 共享一个 ToolCall
//   - name 只在 "建立" chunk 中设置; 后续 args 续接 chunk 把 args 拼接到已建立 ToolCall
//   - 纯文本 (content 非空) 不生成 ToolCall
func parseChunk(line []byte, state *parseState) *Chunk {
	// Try to parse as SSE format: data: {"..."}
	if len(line) < 6 {
		return nil
	}

	// Look for JSON after "data: "
	data := line
	if len(line) > 6 && string(line[:6]) == "data: " {
		data = line[6:]
	}

	var parsed struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id,omitempty"`
					Type     string `json:"type,omitempty"`
					Function struct {
						Name      string `json:"name,omitempty"`
						Arguments string `json:"arguments,omitempty"`
					} `json:"function"`
				} `json:"tool_calls,omitempty"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}

	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}

	if len(parsed.Choices) == 0 {
		return nil
	}

	choice := parsed.Choices[0]
	chunk := &Chunk{
		Done:         choice.FinishReason != "" && choice.FinishReason != "null",
		FinishReason:  choice.FinishReason,
		DeltaContent:  choice.Delta.Content,
		DeltaToolCalls: nil,
	}
	// 按 index 合并 tool_calls
	// ★ 关键设计:
	//   - "建立" chunk (name 有值) → 只记录到 state, 不 push 到 DeltaToolCalls
	//     (避免 router 收到不完整 args 的 ToolCall, 报 "parse args" 错)
	//   - 续接 chunk (name 空) → args 拼接到 state
	//   - Done=true chunk → 把 state 中所有 ToolCall 完整版 push 到 DeltaToolCalls
	//     (router 在循环 break 之后执行 toolCalls, 拿到完整 args)
	for _, tc := range choice.Delta.ToolCalls {
		if state == nil {
			continue
		}
		if tc.Function.Name == "" {
			// 续接 chunk
			if existing, ok := state.toolCallsByIndex[tc.Index]; ok {
				existing.Function.Arguments += tc.Function.Arguments
			}
			continue
		}
		// "建立" chunk: 仅记录到 state
		newTC := ToolCall{
			ID:   tc.ID,
			Type: tc.Type,
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		}
		state.toolCallsByIndex[tc.Index] = &newTC
	}
	// Done=true: 输出所有完整 ToolCall
	if chunk.Done && len(state.toolCallsByIndex) > 0 {
		maxIdx := -1
		for idx := range state.toolCallsByIndex {
			if idx > maxIdx {
				maxIdx = idx
			}
		}
		for i := 0; i <= maxIdx; i++ {
			if tc, ok := state.toolCallsByIndex[i]; ok {
				chunk.DeltaToolCalls = append(chunk.DeltaToolCalls, *tc)
			}
		}
	}
	return chunk
}

// parseState tracks streaming tool_calls state across chunks (按 index 合并).
// 必须由 caller (wrapperLLMManager.Stream) 持有, 每次 chat 流开始时新建.
type parseState struct {
	toolCallsByIndex map[int]*ToolCall
}
