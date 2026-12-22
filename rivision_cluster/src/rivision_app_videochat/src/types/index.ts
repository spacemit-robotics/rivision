/**
 * Common types for rivision_app_videochat
 */

// Re-export plugin types first to avoid circular dependencies
export * from './plugin'

import type { PluginPayload } from './plugin'

// ============================================================================
// User & Auth Types
// ============================================================================

export interface User {
  id: string
  name: string
  email: string
  avatar?: string
  username?: string
  role?: string
  created_at: string
}

export interface UserInfo extends User {
  role?: string
}

export interface LoginRequest {
  username: string
  password: string
}

export interface LoginResponse {
  token: string
  user: User
}

// ============================================================================
// Session Types
// ============================================================================

export interface Session {
  id: string
  user_id: string
  name?: string
  created_at: number
  updated_at: number
  messages_count?: number
}

// ============================================================================
// Agent Types
// ============================================================================

export interface Agent {
  id: string
  name: string
  description: string
  enabled: boolean
  tags: string[]
  parameters?: Record<string, any>
}

// ============================================================================
// Chat Message Types
// ============================================================================

export interface ChatMessageMetadata {
  tool_calls?: Array<{
    id: string
    name: string
    args?: Record<string, any>
  }>
  total_time_ms?: number
  [key: string]: any
}

export interface ChatMessage {
  id: string
  role: 'user' | 'assistant' | 'system' | 'error' | 'tool'  // tool: 工具调用结果消息 (含 plugins)
  content: string
  timestamp: Date | number
  plugins?: PluginPayload[]
  isStreaming?: boolean
  metadata?: ChatMessageMetadata
  /**
   * Agent 执行轨迹 (Agent Trail)
   * 由 SSE 的 agent_start / agent_end / agent_error 事件累积
   * 类似 Director 的 ChatMessageSteps (Director/ChatMessage.vue:36-40)
   */
  agentSteps?: AgentStep[]
  /**
   * 独立进度信息 (P1-FIX)
   * 独立于 plugins, 避免 progress 事件在 plugin 数据到达前被丢弃
   */
  progress?: {
    percent: number
    message: string
  }
}

/** Agent 执行步骤 (P0-3 Agent Trail) */
export interface AgentStep {
  /** 唯一 id */
  id: string
  /** Agent 名称 (@search_events 等) */
  agentName: string
  /** 状态
   * - pending: PreRouter 已规划, 等 onAgentStart 触发 (P3-1, intent SSE 事件)
   * - running: Agent 实际执行中
   * - success: Agent 成功结束
   * - error: Agent 执行失败
   */
  status: 'pending' | 'running' | 'success' | 'error'
  /** 开始时间戳 (ms) */
  startTime: number
  /** 结束时间戳 (ms) */
  endTime?: number
  /** 调用参数 */
  args?: Record<string, any>
  /** 错误信息 (仅 error 状态) */
  errorMessage?: string
}
