/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent_loop_impl.go
 * @Brief     :    P4.1: AgentLoop 的具体实现.
 *                  从 ChatRouter.Run() 提取核心迭代循环逻辑.
 *
 *                  Loop 迭代模型:
 *                  1. 构造 LLM 上下文 (system + history + user query)
 *                  2. 调用 LLM (流式)
 *                  3. 处理 LLM 响应:
 *                     a. text: 流式返回
 *                     b. tool_calls: 执行 Agent, 收集结果, 回到步骤 1
 *                  4. 达到 maxIter 或无 tool_calls 时结束
 *
 * @History   :
 *    2026-10-13 Initial: P4.1 AgentLoop concrete implementation
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// AgentLoop 是迭代循环执行器.
type AgentLoop struct {
	registry AgentProvider
	llm      LLMClient
	config   *LoopConfig
	logger   *slog.Logger
}

// NewAgentLoop 构造 AgentLoop.
func NewAgentLoop(
	registry AgentProvider,
	llm LLMClient,
	config *LoopConfig,
) *AgentLoop {
	if config == nil {
		config = DefaultLoopConfig()
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &AgentLoop{
		registry: registry,
		llm:      llm,
		config:   config,
		logger:   config.Logger,
	}
}

// Run 执行一次完整的迭代循环.
//
// 直到:
//   - LLM 返回 text (无 tool_calls)
//   - 达到 maxIterations
//   - ctx 被取消
func (l *AgentLoop) Run(
	ctx context.Context,
	systemPrompt string,
	history []Message,
	query string,
	tools []Tool,
	role string,
	onEvent func(*LoopEvent),
) (*LoopStats, error) {
	startTime := time.Now()
	stats := &LoopStats{}

	emit := func(typ LoopEventType, agentName string, payload map[string]any) {
		if onEvent != nil {
			onEvent(&LoopEvent{
				Type:      typ,
				AgentName: agentName,
				Payload:   payload,
			})
		}
	}

	emit(LoopEventStart, "", map[string]any{"query": query})

	// 构建初始 LLM 消息
	llmMessages := buildLLMMessages(systemPrompt, history, query)

iterationLoop:
	for iter := 0; iter < l.config.MaxIterations; iter++ {
		stats.Iterations++
		emit(LoopEventIteration, "", map[string]any{"iteration": iter + 1})

		// 调用 LLM
		stats.LLMCalls++
		req := &LLMRequest{
			System:   systemPrompt,
			Messages: llmMessages,
			Tools:    tools,
		}

		emit(LoopEventLLMRequest, "", map[string]any{"iteration": iter + 1})

		streamCh, err := l.llm.CompleteStream(ctx, req)
		if err != nil {
			return stats, fmt.Errorf("llm stream: %w", err)
		}

		// 消费 LLM 流
		var accumulatedText string
		var toolCalls []ToolCallMsg

		for resp := range streamCh {
			if resp.Content != "" {
				accumulatedText += resp.Content
				emit(LoopEventTextDelta, "", map[string]any{"delta": resp.Content})
			}
			if len(resp.ToolCalls) > 0 {
				toolCalls = resp.ToolCalls
			}
		}

		emit(LoopEventLLMResponse, "", map[string]any{
			"text_len":   len(accumulatedText),
			"tool_calls": len(toolCalls),
		})

		// 无 tool_calls, 循环结束
		if len(toolCalls) == 0 {
			break iterationLoop
		}

		// 有 tool_calls: 添加工具消息
		assistantMsg := Message{
			Role:      "assistant",
			Content:   accumulatedText,
			Timestamp: time.Now().UTC(),
		}
		llmMessages = append(llmMessages, toLLMMessage(assistantMsg))

		// 执行每个 tool call
		for _, tc := range toolCalls {
			stats.ToolCalls++
			argsStr := ""
			if tc.Args != nil {
				argsStr = fmt.Sprintf("%v", tc.Args)
			}
			emit(LoopEventToolCall, tc.Name, map[string]any{
				"tool_call_id": tc.ID,
				"args":         argsStr,
			})

			// TODO: 执行 Agent (这里需要 ChatRouter 的 executeToolCall 逻辑)
			// 目前占位, 后续集成
			_ = role

			// 添加工具结果消息
			toolMsg := Message{
				Role:       "tool",
				Content:    fmt.Sprintf(`{"result": "agent %s executed"}`, tc.Name),
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Timestamp:  time.Now().UTC(),
			}
			llmMessages = append(llmMessages, toLLMMessage(toolMsg))
		}
	}

	stats.TotalDuration = time.Since(startTime).Milliseconds()
	emit(LoopEventEnd, "", map[string]any{"stats": stats})

	return stats, nil
}

// buildLLMMessages 构造 LLM 消息列表.
func buildLLMMessages(systemPrompt string, history []Message, query string) []LLMMessage {
	msgs := []LLMMessage{}

	if systemPrompt != "" {
		msgs = append(msgs, LLMMessage{Role: "system", Content: systemPrompt})
	}

	for _, m := range history {
		msgs = append(msgs, toLLMMessage(m))
	}

	if query != "" {
		msgs = append(msgs, LLMMessage{Role: "user", Content: query})
	}

	return msgs
}

// toLLMMessage 将 Message 转换为 LLMMessage.
func toLLMMessage(m Message) LLMMessage {
	return LLMMessage{
		Role:      m.Role,
		Content:   m.Content,
		ToolCalls: m.ToolCalls,
	}
}
