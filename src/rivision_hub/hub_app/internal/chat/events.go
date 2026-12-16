/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    events.go
 * @Brief     :    Chat event types and SSE format conversion utilities.
 *                  Provides backward compatibility with existing chatStream.ts
 *                  protocol while supporting new event types.
 * @History   :
 *    2026-10-10 Initial: event types + SSE format conversion for Week 2
 *------------------------------------------------------------------------------
 */

package chat

import (
	"encoding/json"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// ChatEvent 是 Chat 层的统一事件类型 (发送给前端 SSE).
//
// 设计要点 (spec.md §2.5 + §6.2):
//   - 统一的事件格式, 同时支持新事件和旧 SSE 协议的 backward-compatible 格式
//   - Type 字段区分事件类型 (前端按 type 分发处理器)
//   - Payload 携带事件数据 (map[string]any 灵活扩展)
type ChatEvent struct {
	Type      string         `json:"type"`       // 事件类型 (见 EventType 常量)
	AgentName string         `json:"agent_name"` // 触发事件的 Agent (可选)
	Payload   map[string]any `json:"payload"`    // 事件数据
	Timestamp time.Time      `json:"timestamp"`  // 事件时间
}

// NewChatEvent 构造一个带当前时间的 ChatEvent (工厂函数).
func NewChatEvent(eventType string, payload map[string]any) *ChatEvent {
	return &ChatEvent{
		Type:      eventType,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
}

// NewChatEventWithAgent 构造带 Agent 名称的 ChatEvent.
func NewChatEventWithAgent(eventType, agentName string, payload map[string]any) *ChatEvent {
	return &ChatEvent{
		Type:      eventType,
		AgentName: agentName,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
}

// EventType 事件类型常量 (与 spec.md §6.2 对齐).
//
// 设计要点:
//   - 新事件 (agent_start/agent_end/data/progress): 新的统一格式
//   - 旧事件 (session/intent/text_delta/tool_call_start/tool_call_end/component_delta/done/error):
//     保持与 chatStream.ts 的 backward-compatible 格式
//   - 旧前端 (rivision_app_web) 只能解析旧事件格式, 新前端 (rivision_app_videochat) 用新格式
const (
	// === 新事件 (统一格式, 规范) ===
	EventAgentStart = "agent_start" // Agent 开始执行
	EventAgentEnd   = "agent_end"   // Agent 执行结束
	EventAgentError = "agent_error" // Agent 执行出错
	EventData       = "data"        // 结构化数据
	EventProgress   = "progress"    // 进度更新
	EventImage      = "image"       // 图片
	EventVideo      = "video"       // 视频
	EventChart      = "chart"       // 图表
	EventTable      = "table"       // 表格
	EventAction     = "action"      // 可执行动作

	// === 旧事件 (backward-compatible with chatStream.ts) ===
	// 对应 event_type 字段值, 保持与 rivision_app_web 的 chatStream.ts 完全兼容
	EventSession        = "session"         // 会话开始
	EventIntent         = "intent"          // 意图解析
	EventTextDelta      = "text_delta"      // 文本增量
	EventToolCallStart  = "tool_call_start" // 工具调用开始
	EventToolCallEnd    = "tool_call_end"   // 工具调用结束
	EventComponentDelta = "component_delta" // 组件数据
	EventDone           = "done"            // 完成
	EventError          = "error"           // 错误
	// EventNotice 提示 (v2.0 WP4): 内容被部分省略等元信息.
	//
	// ★ 与 EventTextDelta 分开: 提示不是结论.
	EventNotice = "notice"
)

// === 便捷构造函数 ===

// NewTextDeltaEvent 构造文本增量事件 (新旧两种格式).
func NewTextDeltaEvent(text string) *ChatEvent {
	return NewChatEvent(EventTextDelta, map[string]any{"text": text})
}

// NewNoticeEvent 构造"提示"事件 (v2.0 WP4).
//
// ★ 用途: 告知用户**内容被部分省略** (接地校验剔除了无证据的句子).
//
//	★ 为什么必须用独立事件而不是混进正文:
//	  正文是"结论", 提示是"元信息".
//	  混在一起会让用户把"省略说明"当成一条结论 ⇒ 语义污染.
//	  且前端可以把它渲染成灰色小字, 与正文清晰区分.
//
//	★ 为什么必须有这个事件 (而不是静默省略):
//	  静默省略 ⇒ 用户以为"这就是全部" ⇒ 缺失被误读为"没有发生".
//	  这比说错话更危险. 必须显式告知.
func NewNoticeEvent(text string) *ChatEvent {
	return NewChatEvent(EventNotice, map[string]any{"text": text})
}

// NewDataEvent 构造结构化数据事件.
func NewDataEvent(dataType string, data any) *ChatEvent {
	return NewChatEvent(EventData, map[string]any{
		"type": dataType,
		"data": data,
	})
}

// NewProgressEvent 构造进度更新事件.
func NewProgressEvent(percent int, message string) *ChatEvent {
	return NewChatEvent(EventProgress, map[string]any{
		"percent": percent,
		"message": message,
	})
}

// NewAgentStartEvent 构造 Agent 开始事件 (新旧格式).
func NewAgentStartEvent(agentName string, args map[string]any) *ChatEvent {
	return NewChatEventWithAgent(EventAgentStart, agentName, map[string]any{"args": args})
}

// NewAgentEndEvent 构造 Agent 结束事件.
func NewAgentEndEvent(agentName string) *ChatEvent {
	return NewChatEventWithAgent(EventAgentEnd, agentName, nil)
}

// NewAgentErrorEvent 构造 Agent 错误事件.
func NewAgentErrorEvent(agentName string, errMsg string) *ChatEvent {
	return NewChatEventWithAgent(EventAgentError, agentName, map[string]any{
		"error": errMsg,
	})
}

// NewAgentErrorEventWithCode 构造带稳定 error_code 的 Agent 错误事件.
//
// ★ P1-2 (2026-10-23): 与 NewErrorEventWithCode 同理 —— errMsg 应是
//
//	经 userFacingError() 映射后的可读文案, 而不是内部 err.Error().
//	保留 "error" 字段以兼容旧前端.
func NewAgentErrorEventWithCode(agentName, code, message string) *ChatEvent {
	if code == "" {
		code = CodeAgentFailed
	}
	if message == "" {
		message = userErrorMessages[CodeAgentFailed]
	}
	return NewChatEventWithAgent(EventAgentError, agentName, map[string]any{
		"error":   message,
		"message": message,
		"code":    code,
	})
}

// NewDoneEvent 构造完成事件 (新旧格式).
func NewDoneEvent(sessionID string, iter, totalMs int64) *ChatEvent {
	return NewChatEvent(EventDone, map[string]any{
		"session_id": sessionID,
		"iter":       iter,
		"total_ms":   totalMs,
	})
}

// NewErrorEvent 构造错误事件 (新旧格式).
//
// ★ P1-2 (2026-10-23): 这是**无 code 的便捷版本**, 仅用于调用点已经
//
//	持有用户可读文案的场景 (如 "模型未返回内容, 请重试").
//	凡是把**内部错误**转成用户可见文案的路径, 必须先用
//	userFacingError() 映射, 再用 NewErrorEventWithCode() —— 避免泄露内部细节.
func NewErrorEvent(message string) *ChatEvent {
	return NewChatEvent(EventError, map[string]any{
		"error":   message,
		"message": message, // 兼容旧格式
	})
}

// NewErrorEventWithCode 构造带稳定 error_code 的错误事件 (新旧格式兼容).
//
// ★ P1-2 (2026-10-23): message **必须是用户可读文案** (见 userFacingError),
//
//	不要直接塞 err.Error() —— 那会把 IP/端口/内部结构泄露给用户.
//
// payload 同时带:
//   - error   : 旧前端 (app_web) 读
//   - message : 新前端 (app_videochat) 读
//   - code    : 稳定错误码, 供前端差异化 UI / i18n / 埋点
func NewErrorEventWithCode(code, message string) *ChatEvent {
	if code == "" {
		code = CodeInternalError
	}
	if message == "" {
		message = userErrorMessages[CodeInternalError]
	}
	return NewChatEvent(EventError, map[string]any{
		"error":   message, // 兼容旧格式
		"message": message, // 新前端
		"code":    code,
	})
}

// NewSessionEvent 构造会话开始事件 (旧格式, backward-compatible).
func NewSessionEvent(sessionID string) *ChatEvent {
	return NewChatEvent(EventSession, map[string]any{
		"session_id": sessionID,
	})
}

// NewIntentEvent 构造意图解析事件 (旧格式).
func NewIntentEvent(intent map[string]any) *ChatEvent {
	return NewChatEvent(EventIntent, map[string]any{
		"intent": intent,
	})
}

// NewToolCallStartEvent 构造工具调用开始事件 (旧格式).
func NewToolCallStartEvent(agentName string, args map[string]any) *ChatEvent {
	return NewChatEvent(EventToolCallStart, map[string]any{
		"tool": map[string]any{
			"name": agentName,
			"args": args,
		},
	})
}

// NewToolCallEndEvent 构造工具调用结束事件 (旧格式).
func NewToolCallEndEvent(agentName string, result any) *ChatEvent {
	return NewChatEvent(EventToolCallEnd, map[string]any{
		"tool": map[string]any{
			"name":   agentName,
			"result": result,
		},
	})
}

// NewComponentDeltaEvent 构造组件数据事件 (旧格式).
func NewComponentDeltaEvent(component map[string]any) *ChatEvent {
	return NewChatEvent(EventComponentDelta, map[string]any{
		"component": component,
	})
}

// === SSE 格式转换 ===

// SSEEvent 是旧 SSE 协议的事件格式 (chatStream.ts).
// 当 backward-compatible = true 时, ChatRouter 同时输出这个格式.
type SSEEvent struct {
	EventType   string         `json:"event_type,omitempty"`
	SessionID   string         `json:"session_id,omitempty"`
	Intent      map[string]any `json:"intent,omitempty"`
	Delta       string         `json:"delta,omitempty"`
	Text        string         `json:"text,omitempty"`
	Tool        map[string]any `json:"tool,omitempty"`
	Component   map[string]any `json:"component,omitempty"`
	Summary     string         `json:"summary,omitempty"`
	TotalTimeMs int64          `json:"total_time_ms,omitempty"`
	Message     string         `json:"message,omitempty"`
	Code        string         `json:"code,omitempty"`
	// ★ P0 FIX (2026-10-22, bug #alert-action-buttons-never-reach-frontend):
	//   action 事件载荷容器. agent.NewActionEvent 的 payload 形状是
	//     { label, type, action_type, payload }
	//   前端 chatStream.ts 的 case 'action' 读的正是
	//     event.payload.label / .action_type / .payload
	//   之前无此字段 → Agent 发出的确认/升级/忽略按钮无处承载.
	Payload map[string]any `json:"payload,omitempty"`
}

// ToSSEEvent 把 ChatEvent 转换为旧 SSE 格式 (backward-compatible).
//
// 转换规则 (spec.md §11.4):
//   - agent_start → tool_call_start (旧格式)
//   - agent_end → tool_call_end (旧格式)
//   - agent_error → error (旧格式)
//   - text_delta → text_delta (相同)
//   - data → component_delta (旧格式)
//   - done → done (相同)
//   - error → error (相同)
//   - progress/image/video/chart/table/action → 仅新格式, 旧前端忽略
func (e *ChatEvent) ToSSEEvent() *SSEEvent {
	switch e.Type {
	case EventAgentStart:
		args := make(map[string]any)
		if e.Payload != nil {
			if a, ok := e.Payload["args"].(map[string]any); ok {
				args = a
			}
		}
		return &SSEEvent{
			EventType: EventToolCallStart,
			Tool: map[string]any{
				"name": e.AgentName,
				"args": args,
			},
		}

	case EventSession:
		// ★ P0 FIX (2026-10-15, bug #session-id-lost-in-sse): 显式处理 session 事件,
		//   将 Payload["session_id"] 透传到 SSEEvent.SessionID 字段, 否则前端拿不到 session_id,
		//   导致 onSession("") → store.sessionId = "" → 下一次请求传空 → 后端创建新 session.
		sessionID := ""
		if e.Payload != nil {
			if s, ok := e.Payload["session_id"].(string); ok {
				sessionID = s
			}
		}
		return &SSEEvent{
			EventType: EventSession,
			SessionID: sessionID,
		}

	case EventAgentEnd:
		return &SSEEvent{
			EventType: EventToolCallEnd,
			Tool: map[string]any{
				"name": e.AgentName,
			},
		}

	case EventAgentError:
		errMsg := ""
		code := "agent_error"
		if e.Payload != nil {
			if err, ok := e.Payload["error"].(string); ok {
				errMsg = err
			}
			// ★ P1-2 FIX (2026-10-23): 透传更精确的 code (如 confirm_token_mismatch),
			//   缺省才回落到笼统的 "agent_error".
			if c, ok := e.Payload["code"].(string); ok && c != "" {
				code = c
			}
		}
		return &SSEEvent{
			EventType: EventError,
			Message:   errMsg,
			Code:      code,
		}

	case EventTextDelta:
		text := ""
		if e.Payload != nil {
			if t, ok := e.Payload["text"].(string); ok {
				text = t
			}
		}
		return &SSEEvent{
			EventType: EventTextDelta,
			Delta:     text,
			Text:      text,
		}

	case EventData:
		// data 事件转 component_delta (旧格式)
		return &SSEEvent{
			EventType: EventComponentDelta,
			Component: e.Payload,
		}

	case EventProgress:
		// 仅新格式, 旧前端忽略
		return nil

	// ★ P0 FIX (2026-10-22, bug #alert-action-buttons-never-reach-frontend):
	//   之前 EventAction 与 EventImage/Video/Chart/Table 一起落进 "旧前端忽略" → nil,
	//   即主 /chat 路径**从不下发 action 事件**.
	//   后果: AlertAgent.handleAnalyze 发出的 3 个 action 按钮
	//   (acknowledge_alert / escalate_alert / ignore_alert)
	//   在主聊天路径上永远到不了前端 —— 用户只能看到卡片, 没有可点按钮.
	//   现在: 透传 action 事件, 前端 chatStream.ts case 'action' 可正常消费.
	case EventAction:
		return &SSEEvent{
			EventType: EventAction,
			Payload:   e.Payload,
		}

	case EventImage, EventVideo, EventChart, EventTable:
		// 仅新格式, 旧前端忽略
		return nil

	case EventDone:
		sessionID := ""
		var totalMs int64
		if e.Payload != nil {
			if s, ok := e.Payload["session_id"].(string); ok {
				sessionID = s
			}
			if t, ok := e.Payload["total_ms"].(int64); ok {
				totalMs = t
			}
		}
		return &SSEEvent{
			EventType:   EventDone,
			SessionID:   sessionID,
			TotalTimeMs: totalMs,
		}

	case EventError:
		message := ""
		code := ""
		if e.Payload != nil {
			if m, ok := e.Payload["message"].(string); ok {
				message = m
			} else if m, ok := e.Payload["error"].(string); ok {
				message = m
			}
			// ★ P1-2 FIX (2026-10-23, bug #error-code-dropped-in-sse):
			//   NewErrorEventWithCode 辛苦加上的稳定 error_code 到这里被丢掉了
			//   ⇒ 前端拿不到 code, 无法做差异化 UI / 埋点, P1-2 等于白做.
			if c, ok := e.Payload["code"].(string); ok {
				code = c
			}
		}
		if code == "" {
			code = "error"
		}
		return &SSEEvent{
			EventType: EventError,
			Message:   message,
			Code:      code,
		}

	case EventIntent:
		// ★ P0 FIX (2026-10-16, bug #intent-event-missing):
		//   PreRouter 命中后 emit NewIntentEvent, 转换成 SSE intent 事件推给前端.
		//   透传 source / agent_names / confidence / reason 字段.
		//
		// ★ P0 FIX (2026-10-22, bug #intent-double-nesting):
		//   NewIntentEvent() 把调用方传入的**扁平** map 包成 {"intent": {...}},
		//   而这里如果原样再拷一层, SSE 里就会变成
		//       "intent": {"intent": {"source": ..., "agent_names": [...]}}
		//   前端 chatStream.ts 的 case 'intent' 读的是
		//       event.intent.source / event.intent.agent_names
		//   于是全部拿到 undefined → 前端日志显示
		//       { source: undefined, agentNames: [], confidence: undefined }
		//   → PreRouter 的命中信息(以及"未识别意图"提示)全部丢失.
		//
		//   修复: 如果 payload 里存在 "intent" 子 map, 就把它**解包**作为
		//   顶层意图字段, 保证 SSE 形状恒为扁平的
		//       "intent": {"source":..., "agent_names":[...], ...}
		intentPayload := map[string]any{}
		if e.Payload != nil {
			for k, v := range e.Payload {
				intentPayload[k] = v
			}
		}
		// 解包: {"intent": {...}} → {...}
		if inner, ok := intentPayload["intent"].(map[string]any); ok {
			intentPayload = inner
		}
		return &SSEEvent{
			EventType: EventIntent,
			Intent:    intentPayload,
		}

	default:
		// 透传未知事件
		return &SSEEvent{
			EventType: e.Type,
		}
	}
}

// ToSSEEventJSON 把 ChatEvent 转换为 SSE 格式的 JSON bytes.
func (e *ChatEvent) ToSSEEventJSON() ([]byte, error) {
	sse := e.ToSSEEvent()
	if sse == nil {
		return nil, nil // 新格式事件, 旧前端不需要
	}
	return json.Marshal(sse)
}

// FromAgentEvent 把 AgentEvent 转换为 ChatEvent.
//
// Agent 层事件 → Chat 层事件的简单转发.
// ChatRouter 在 runAgent() 中调用此函数.
func FromAgentEvent(ae *agent.AgentEvent) *ChatEvent {
	return &ChatEvent{
		Type:      ae.Type,
		AgentName: ae.AgentName,
		Payload:   ae.Payload,
		Timestamp: ae.Timestamp,
	}
}
