/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent.go
 * @Brief     :    Agent interface - the fundamental abstraction for VideoChat's
 *                  Chat-first × Agent-first architecture. All 17 Agents (5 general
 *                  + 3 ToB security + 2 ToB retail + 2 ToB industrial + 3 ToC home
 *                  + 2 ToC media) implement this interface.
 * @History   :
 *    2026-10-10 Initial: 4-element Agent (Name/Description/Parameters/Run)
 *------------------------------------------------------------------------------
 */

// Package agent defines the Agent interface, Registry, Tool description,
// Event model and Session abstraction that power VideoChat's Chat-first
// architecture.
//
// Design philosophy (源自 spec.md §2.2):
//  1. 自描述 (Self-describing): Description 供 LLM 决策, 无需硬编码路由
//  2. 标准化 (Standardized): Parameters 是 JSON Schema, 任何 OpenAI 兼容 LLM 都能调用
//  3. 流式 (Streaming): Run() 返回 channel, 不阻塞 ChatRouter
//  4. 事件驱动 (Event-driven): 一切交互通过 AgentEvent, 前端统一处理
package agent

import (
	"context"
	"encoding/json"
	"time"
)

// Agent 是所有 Agent 的基础接口.
//
// 实现此接口的 17 个 Agent:
//   - 通用 (5): search_events / summarize_events / analyze_trend /
//     generate_advice / generate_report
//   - ToB 安防 (3): manage_alert / manage_camera / security_audit
//   - ToB 零售 (2): customer_insight / sales_coach
//   - ToB 工业 (2): sop_monitor / analyze_efficiency
//   - ToC 家庭 (3): fall_detection / daily_life / frigate_bridge
//   - ToC 媒体 (2): media_search / video_edit
type Agent interface {
	// Name 返回 Agent 唯一标识 (小写蛇形命名, 用于 LLM tool_calls).
	// 例: "search_events", "manage_alert", "customer_insight"
	Name() string

	// Description 返回 Agent 的人类可读描述.
	// 必须清晰说明: 何时使用 (触发场景) + 能力范围 + 返回数据.
	// 这段文字是 LLM 决策使用哪个 Agent 的唯一依据, 必须精炼.
	Description() string

	// Parameters 返回 JSON Schema 格式的参数定义.
	// 供 LLM 生成结构化参数; ChatRouter 会原样转发到 Run() 的 args 参数.
	Parameters() json.RawMessage

	// Run 执行 Agent, 返回流式事件 channel.
	//
	// 实现约定:
	//   - 必须在 goroutine 中执行实际逻辑 (Run 立即返回 channel)
	//   - 完成后必须 close channel
	//   - 第一个事件应为 EventAgentStart, 最后一个为 EventAgentEnd
	//   - 错误必须通过 EventAgentError 推送, 而非返回 error
	//   - ctx 取消时, 应尽快停止并 close channel
	Run(ctx context.Context, args map[string]any,
		session *Session) (<-chan *AgentEvent, error)
}

// AgentEvent 是 Agent 执行过程中的事件 (前端 SSE 解析单元).
//
// 所有事件通过 ChatRouter → SSE 推送给前端. 前端根据 Type 字段分发到
// 不同的处理器 (text 流式输出 / 插件渲染 / 动作执行).
type AgentEvent struct {
	Type      string         `json:"type"`       // 事件类型 (见 EventType 常量)
	AgentName string         `json:"agent_name"` // 触发事件的 Agent
	Payload   map[string]any `json:"payload"`    // 事件数据
	Timestamp time.Time      `json:"timestamp"`  // 事件时间
}

// 事件类型常量 (与 spec.md §4.1 / §14.2 对齐).
//
// 设计要点:
//   - EventTextDelta: LLM 流式输出, 前端直接拼接到消息文本
//   - EventData: 结构化数据, 前端根据 payload.type 选插件
//   - EventImage/Video/Chart/Table: 多媒体数据
//   - EventAction: 可执行动作 (前端展示按钮)
//   - EventProgress: 进度更新 (0-100)
//   - EventAgentStart/End: Agent 生命周期
//   - EventAgentError: Agent 错误 (不中断 ChatRouter, 允许继续调用其他 Agent)
//   - EventDone: 整个 ChatRouter 流程结束
//   - EventError: 整体错误 (中断 ChatRouter)
const (
	EventTextDelta  = "text_delta"  // LLM 流式输出 (chunk)
	EventData       = "data"        // 结构化数据, payload 含 type 字段
	EventImage      = "image"       // 图片
	EventVideo      = "video"       // 视频片段
	EventChart      = "chart"       // 图表数据
	EventTable      = "table"       // 表格
	EventAction     = "action"      // 可执行动作
	EventProgress   = "progress"    // 进度
	EventAgentStart = "agent_start" // Agent 开始
	EventAgentEnd   = "agent_end"   // Agent 结束
	EventAgentError = "agent_error" // Agent 错误
	EventDone       = "done"        // 全部完成
	EventError      = "error"       // 整体错误
)

// NewEvent 构造一个带当前时间的 AgentEvent (工厂函数).
func NewEvent(eventType, agentName string, payload map[string]any) *AgentEvent {
	return &AgentEvent{
		Type:      eventType,
		AgentName: agentName,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
}

// NewTextDelta 构造文本增量事件.
func NewTextDelta(agentName, text string) *AgentEvent {
	return NewEvent(EventTextDelta, agentName, map[string]any{"text": text})
}

// NewDataEvent 构造结构化数据事件 (前端按 payload.type 渲染).
func NewDataEvent(agentName, dataType string, data any) *AgentEvent {
	return NewEvent(EventData, agentName, map[string]any{
		"type": dataType,
		"data": data,
	})
}

// NewActionEvent 构造可执行动作事件.
func NewActionEvent(agentName, label, actionType string, payload any) *AgentEvent {
	return NewEvent(EventAction, agentName, map[string]any{
		"label":       label,
		"type":        "default", // default / primary / warning / danger
		"action_type": actionType,
		"payload":     payload,
	})
}

// NewProgressEvent 构造进度更新事件.
func NewProgressEvent(agentName string, percent int, message string) *AgentEvent {
	return NewEvent(EventProgress, agentName, map[string]any{
		"percent": percent,
		"message": message,
	})
}

// NewAgentStart 构造 Agent 开始事件.
func NewAgentStart(agentName string, args map[string]any) *AgentEvent {
	return NewEvent(EventAgentStart, agentName, map[string]any{"args": args})
}

// NewAgentEnd 构造 Agent 结束事件.
func NewAgentEnd(agentName string) *AgentEvent {
	return NewEvent(EventAgentEnd, agentName, nil)
}

// NewAgentError 构造 Agent 错误事件.
func NewAgentError(agentName string, err error) *AgentEvent {
	return NewEvent(EventAgentError, agentName, map[string]any{
		"error": err.Error(),
	})
}
