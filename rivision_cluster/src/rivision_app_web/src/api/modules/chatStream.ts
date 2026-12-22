/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/chatStream.ts
 * @Brief     :    SSE event parser for the Hub /api/v1/agent/stream end-
 *                 point. Yields HubStreamEvent tokens into an async
 *                 generator so callers (RAGChat) can render deltas live.
 *------------------------------------------------------------------------------
 */
/**
 * @file chatStream.ts
 * @brief P3: V2 SSE 流式聊天 - 解析 Hub /api/v1/agent/stream 事件
 */
export interface HubStreamEvent {
  event_type?: string
  session_id?: string
  delta?: string
  text?: string
  intent?: Record<string, any>
  tool?: Record<string, any>
  component?: Record<string, any>
  summary?: string
  total_time_ms?: number
  message?: string
  code?: string
}

/** SSE event type discriminators */
export type StreamEventType =
  | "session"
  | "intent"
  | "text_delta"
  | "tool_call_start"
  | "tool_call_end"
  | "component_delta"
  | "error"
  | "unknown"
  | "unknown"


export function parseStreamEventType(ev: HubStreamEvent): StreamEventType {
  return (ev.event_type as StreamEventType) || "unknown"
}

export interface StreamCallbacks {
  onSession?: (sessionId: string) => void
  onIntent?: (intent: Record<string, any>) => void
  onTextDelta?: (delta: string) => void
  onToolCallStart?: (tool: Record<string, any>) => void
  onToolCallEnd?: (tool: Record<string, any>) => void
  onComponentDelta?: (component: Record<string, any>) => void
  onDone?: (summary: string, totalTimeMs?: number) => void
  onError?: (message: string) => void
}


/**
 * Parse SSE stream from Hub /api/v1/agent/stream
 * P3: V2 SSE streaming - matches Kai SseEventParser logic
 */
export async function* parseSSEStream(response: Response): AsyncGenerator<HubStreamEvent> {
  const reader = response.body!.getReader()
  const decoder = new TextDecoder()
  let buffer = ""
  try {
    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      const lines = buffer.split("\n")
      buffer = lines.pop() ?? ""
      for (const line of lines) {
        if (line.startsWith("data: ")) {
          try {
            const event = JSON.parse(line.slice(6)) as HubStreamEvent
            yield event
          } catch {
            // skip malformed JSON
          }
        }
      }
    }
  } finally {
    reader.releaseLock()
  }
}


/**
 * Dispatch SSE events to typed callbacks
 */
export async function dispatchSSEEvents(
  response: Response,
  callbacks: StreamCallbacks
): Promise<{ answer: string; sessionId: string }> {
  let answer = ""
  let sessionId = ""
  let intent: Record<string, any> | undefined
  let totalTimeMs: number | undefined
  
  try {
    for await (const event of parseSSEStream(response)) {
      switch (event.event_type) {
        case "session":
          sessionId = event.session_id || ""
          callbacks.onSession?.(sessionId)
          break
        case "intent":
          intent = event.intent
          callbacks.onIntent?.(event.intent || {})
          break
        case "text_delta":
          if (event.delta) {
            answer += event.delta
            callbacks.onTextDelta?.(event.delta)
          }
          break
        case "tool_call_start":
          callbacks.onToolCallStart?.(event.tool || {})
          break
        case "tool_call_end":
          callbacks.onToolCallEnd?.(event.tool || {})
          break
        case "component_delta":
          callbacks.onComponentDelta?.(event.component || {})
          break
        case "done":
          totalTimeMs = event.total_time_ms
          callbacks.onDone?.(event.summary || answer, totalTimeMs)
          break
        case "error":
          callbacks.onError?.(event.message || "Unknown error")
          break
      }
    }
  } catch (e) {
    callbacks.onError?.(String(e))
  }
  
  return { answer, sessionId }
}
