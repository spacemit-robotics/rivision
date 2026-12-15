/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent_loop.go
 * @Brief     :    P4.1: AgentLoop 接口抽象 - 从 ChatRouter 剥离循环执行逻辑.
 *
 *                  设计参考 Koishi/Cordis:
 *                  - AgentLoop: 迭代循环 (LLM → tool_calls → agent → result)
 *                  - EventEmitter: 事件发射接口
 *
 *                  接口定义:
 *                  - Loop: 迭代执行器 (ChatRouter 使用)
 *                  - EventEmitter: 事件发射
 *
 * @History   :
 *    2026-10-13 Initial: P4.1 AgentLoop interface abstraction
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"log/slog"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// LoopEvent 是 AgentLoop 产生的事件类型.
type LoopEventType string

const (
	LoopEventStart       LoopEventType = "loop_start"
	LoopEventEnd         LoopEventType = "loop_end"
	LoopEventIteration   LoopEventType = "loop_iteration"
	LoopEventLLMRequest  LoopEventType = "llm_request"
	LoopEventLLMResponse LoopEventType = "llm_response"
	LoopEventToolCall    LoopEventType = "tool_call"
	LoopEventAgentStart  LoopEventType = "agent_start"
	LoopEventAgentEnd    LoopEventType = "agent_end"
	LoopEventTextDelta   LoopEventType = "text_delta"
	LoopEventError       LoopEventType = "error"
)

// LoopEvent 是从 AgentLoop 发射的事件.
type LoopEvent struct {
	Type      LoopEventType
	AgentName string
	Payload   map[string]any
}

// EventEmitter 是事件发射接口.
type EventEmitter interface {
	Emit(event *LoopEvent)
	Events() <-chan *LoopEvent
	Close()
}

// BasicEmitter 是 EventEmitter 的基础实现.
type BasicEmitter struct {
	ch   chan *LoopEvent
	done chan struct{}
}

// NewBasicEmitter 创建事件发射器.
func NewBasicEmitter(bufferSize int) *BasicEmitter {
	if bufferSize <= 0 {
		bufferSize = 64
	}
	return &BasicEmitter{
		ch:   make(chan *LoopEvent, bufferSize),
		done: make(chan struct{}),
	}
}

func (e *BasicEmitter) Emit(event *LoopEvent) {
	select {
	case e.ch <- event:
	default:
		// buffer full, skip
	}
}

func (e *BasicEmitter) Events() <-chan *LoopEvent {
	return e.ch
}

func (e *BasicEmitter) Close() {
	close(e.done)
	close(e.ch)
}

// Tool 是 LLM 可调用的工具 (等同于 agent.Tool).
type Tool = agent.Tool

// Agent 是可执行的 Agent (等同于 agent.Agent).
type Agent = agent.Agent

// AgentProvider 是 Agent 提供者接口.
type AgentProvider interface {
	Get(name string) (Agent, bool)
	All() []Agent
	Names() []string
	IsEnabled(name string) bool
}

// LLMClient 是 LLM 调用接口.
type LLMClient interface {
	Complete(ctx context.Context, req *LLMRequest) (*LLMResponse, error)
	CompleteStream(ctx context.Context, req *LLMRequest) (<-chan *LLMResponse, error)
}

// LLMRequest 是发给 LLM 的请求.
type LLMRequest struct {
	System   string
	Messages []LLMMessage
	Tools    []Tool
}

// LLMMessage 是 LLM 消息.
type LLMMessage struct {
	Role      string        `json:"role"`
	Content   string        `json:"content,omitempty"`
	ToolCalls []ToolCallMsg `json:"tool_calls,omitempty"`
}

// LLMResponse 是 LLM 的响应.
type LLMResponse struct {
	Content    string        `json:"content,omitempty"`
	ToolCalls  []ToolCallMsg `json:"tool_calls,omitempty"`
	StopReason string        `json:"stop_reason,omitempty"`
}

// LoopConfig 配置 AgentLoop.
type LoopConfig struct {
	MaxIterations int
	TimeoutMs     int64
	EnableCache   bool
	Logger        *slog.Logger
}

// DefaultLoopConfig 返回默认配置.
func DefaultLoopConfig() *LoopConfig {
	return &LoopConfig{
		MaxIterations: 5,
		TimeoutMs:     60000,
		EnableCache:   true,
		Logger:        slog.Default(),
	}
}

// LoopStats 是 Loop 统计信息.
type LoopStats struct {
	Iterations    int
	LLMCalls      int
	ToolCalls     int
	TotalDuration int64
}
