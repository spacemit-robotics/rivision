/**
 * API Client for rivision_app_videochat
 * Axios instance with interceptors
 *
 * P0: 鉴权补齐
 *   - 统一从 'auth_token' 读 token, 兼容旧 'token' key
 *   - 401 跳 /login?redirect=<原路径>
 *   - 移除 videochat_user_id 自动生成 (改用真实登录用户)
 */

import axios, { type AxiosInstance, type AxiosRequestConfig, type AxiosResponse } from 'axios'

// Create axios instance
const client: AxiosInstance = axios.create({
  baseURL: '/api/v1',
  timeout: 60000,
  headers: {
    'Content-Type': 'application/json',
  },
})

// Request interceptor
client.interceptors.request.use(
  (config) => {
    // Add auth token if available
    // P0: 统一从 'auth_token' 取, 兼容旧 'token' key
    const token = localStorage.getItem('auth_token') || localStorage.getItem('token')
    if (token) {
      config.headers.Authorization = `Bearer ${token}`
    }

    // Add request ID for tracing
    try {
      config.headers['X-Request-ID'] = crypto.randomUUID()
    } catch {
      config.headers['X-Request-ID'] = 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, c => {
        const r = (Math.random() * 16) | 0
        const v = (c === 'x' ? r : (r & 0x3) | 0x8).toString(16)
        return v
      })
    }

    return config
  },
  (error) => {
    return Promise.reject(error)
  }
)

// Response interceptor
client.interceptors.response.use(
  (response: AxiosResponse) => response,
  (error) => {
    if (error.response) {
      switch (error.response.status) {
        case 401:
          // 清理 token + 跳 login (带 redirect)
          localStorage.removeItem('auth_token')
          localStorage.removeItem('token')
          localStorage.removeItem('user')
          if (window.location.pathname !== '/login') {
            window.location.href =
              '/login?redirect=' + encodeURIComponent(window.location.pathname)
          }
          break
        case 403:
          console.error('Forbidden:', error.response.data)
          break
        case 404:
          // ★ 2026-10-14: 404 不再 console.error
          //   原因: 业务层 404 是"资源未设置"的正常状态 (如 preferences.GET 未写入),
          //   真正的 NotFound 错误由调用方 try/catch 处理.
          //   改用 console.debug: 开发者可按需开启 verbose 排查, 不会污染用户控制台.
          // ★ 2026-10-22: 用户偏好已改为走 list() 一次性获取 (无 404),
          //   实际触发场景: 访问尚未初始化的其它资源 (如未创建的会话/文件).
          //   保留本分支供其它资源使用.
          console.debug('[404]', error.config?.url, '→', error.response.data)
          break
        case 500:
          console.error('Server error:', error.response.data)
          break
      }

      // ★ P0-A FIX (2026-11-03): 把后端返回的业务错误信息透传到 error.message.
      //
      //   原因: 后端在 400/502 时返回 {"error":"视频流地址不可达, 更新已取消 ..."},
      //   但 axios 默认的 error.message 只是 "Request failed with status code 400",
      //   UI 拿不到真正的原因 ⇒ 用户只看到"保存失败"这种无信息提示.
      //
      //   原理: error.response.data.error 是后端唯一的错误出口, 必须原样带到 UI 层.
      const data = error.response.data
      if (data && typeof data === 'object' && typeof data.error === 'string' && data.error) {
        error.message = data.error
      }
    }
    return Promise.reject(error)
  }
)

export default client

export { client as request }

// ============================================================================
// P0: User ID 解析
// ============================================================================

/**
 * P0: 从 localStorage 获取当前登录用户 ID
 *   - 之前用 videochat_user_id (匿名 UUID), 任何人都能伪装
 *   - 现在必须登录后才有 user.id
 *   - fallback: 'anonymous' (后端会拒, 401)
 */
function getCurrentUserId(): string {
  const userJson = localStorage.getItem('user')
  if (userJson) {
    try {
      const u = JSON.parse(userJson) as { id?: string }
      if (u.id) return u.id
    } catch {
      // ignore
    }
  }
  const legacy = localStorage.getItem('videochat_user_id')
  if (legacy) return legacy
  return 'anonymous'
}

// ============================================================================
// API Methods
// ============================================================================

/**
 * Chat API
 */
export const chatApi = {
  /**
   * Send chat message and get SSE stream
   *
   * 路径: POST /api/v1/chat (spec §13.1.1)
   * 双模式: stream=true (SSE) | stream=false (JSON), 由 body.stream 字段控制
   *
   * P0: 不再传 user_id (后端从 JWT 注入, 防伪)
   */
  sendMessage: (params: {
    query: string
    session_id?: string
    camera_ids?: string[]
    // ★ 方案 B (2026-10-21): 位置范围 (业务位置名, 如 "前区").
    //   与 camera_ids 并存, Hub 端展开成 camera_ids. 老客户端不传 → 行为不变.
    locations?: string[]
    time_range?: { start: number; end: number } // ★ FIX (2026-10-21): 时间范围透传
    stream?: boolean
    agent_names?: string[]
    attachments?: Array<{ url: string; type: string; name: string; media_id: string }>
    // ★ P1: 旧确认协议 (保留兼容; 实际因 args 无法复现而不可用)
    confirm_tokens?: Record<string, string>
    // ★★★ P0-3 (2026-10-23): 直执行通道.
    //   用户确认后把 (agent_name, args, confirm_key) 原样回传, 后端直接执行,
    //   不再让 LLM 重新推断参数 (那条路径实测永远匹配不上 confirm key).
    confirmed_tool_calls?: Array<{
      agent_name: string
      args: Record<string, any>
      confirm_key: string
    }>
    // ★ P0 (2026-11-10, bug #stop-button-ineffective): 中断信号.
    //
    //   让"停止"能**真正中断** fetch 与流读取.
    //   修复前是裸 fetch + reader.read(), 没有任何中断手段 ⇒ 停止按钮无效.
    signal?: AbortSignal
    // ★ P0 (2026-11-10): 请求标识 —— 供 /chat/cancel 定向取消.
    //
    //   为什么不能只靠 AbortController:
    //     AbortController 依赖 TCP 断开; 在 nginx 缓冲 / 企业网络半开 /
    //     SSE 心跳维持连接等场景下, 客户端断开不一定传到 Hub.
    request_id?: string
  }): Promise<Response> => {
    return fetch('/api/v1/chat', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'text/event-stream',
        // P0: 传 Bearer token
        ...(localStorage.getItem('auth_token') || localStorage.getItem('token')
          ? { Authorization: 'Bearer ' + (localStorage.getItem('auth_token') || localStorage.getItem('token')) }
          : {}),
      },
      // ★ P0 (2026-11-10): 让 fetch 响应 AbortSignal ⇒ 停止按钮能中断请求.
      signal: params.signal,
      body: JSON.stringify({
        query: params.query,
        session_id: params.session_id || undefined,
        // user_id 留给后端从 JWT 注入, 不传
        camera_ids: params.camera_ids || [],
        locations: params.locations || [], // ★ 方案 B (2026-10-21): 位置范围透传
        time_range: params.time_range, // ★ 透传给 Hub (覆盖后端 IntentParser 自然语言解析)
        stream: params.stream ?? true,
        agent_names: params.agent_names ?? [],
        attachments: params.attachments ?? [],
        confirm_tokens: params.confirm_tokens ?? {},
        // ★ P0-3: 直执行通道. 空数组是安全的 —— 后端判定用的是
        //   len(ConfirmedToolCalls) > 0, 故未确认时不会被误入直执行分支.
        confirmed_tool_calls: params.confirmed_tool_calls ?? [],
        // ★ P0 (2026-11-10): 请求标识 —— 供 /chat/cancel 定向取消.
        request_id: params.request_id,
      }),
    })
  },

  /**
   * 取消一个进行中的 chat 请求 (P0, 2026-11-10).
   *
   * 路径: POST /api/v1/chat/cancel
   *
   * ★ 为什么需要这个端点 (前端 AbortController 之外):
   *   AbortController 依赖 TCP 断开. 在 nginx 缓冲 / 企业网络半开 /
   *   SSE 心跳维持连接等场景下, 客户端断开不一定传到 Hub
   *   ⇒ 需要一条**服务端主动取消**通道, 不依赖 TCP 状态.
   *
   * 返回:
   *   { cancelled: true }  — 已取消
   *   { cancelled: false } — 未找到 (已完成/已取消/request_id 无效) ⇒ 视为成功
   *
   * ⚠️ 本端点的失败**不应**影响 UI:
   *   用户点"停止"的心愿是"别再跑了". 若请求其实已跑完, 心愿已达成.
   *   ⇒ 调用方应忽略错误, 只根据"是否仍在流式中"决定 UI 表现.
   */
  cancelMessage: async (requestId: string): Promise<{ cancelled: boolean }> => {
    const response = await client.post('/chat/cancel', { request_id: requestId })
    return response.data
  },

  /**
   * Send chat message (non-streaming)
   */
  sendMessageSync: async (params: {
    query: string
    session_id?: string
    camera_ids?: string[]
  }) => {
    const response = await client.post('/chat/sync', {
      query: params.query,
      session_id: params.session_id,
      camera_ids: params.camera_ids,
    })
    return response.data
  },
}

/**
 * Session API
 */
export const sessionApi = {
  list: async () => {
    const response = await client.get('/sessions')
    return response.data
  },
  get: async (id: string) => {
    const response = await client.get(`/sessions/${id}`)
    return response.data
  },
  delete: async (id: string) => {
    await client.delete(`/sessions/${id}`)
  },
}

/**
 * Agent API
 */
export const agentApi = {
  list: async () => {
    const response = await client.get('/agents')
    return response.data
  },
  get: async (name: string) => {
    const response = await client.get(`/agents/${name}`)
    return response.data
  },
  invoke: (
    name: string,
    args: Record<string, any>,
    sessionId?: string,
    confirmTokens?: Record<string, string>,
    // ★ G-17 (2026-10-30): 确认票据 (后端 confirm_required 事件下发的 confirm_key).
    //
    //   危险操作第一次调用时后端不下发执行结果, 而是下发 confirm_required
    //   + confirm_key; 前端弹确认框, 用户点确认后把 confirm_key 原样带回来.
    //   后端校验票据 (绑定 agent/args/session/user, 一次性) 通过后才执行.
    //
    //   ★ 不能用 confirm_tokens (旧协议): 那个 key 是公开可算的哈希,
    //     客户端能自算 ⇒ 等于没有确认环节.
    confirmKey?: string
  ): Promise<Response> => {
    return fetch(`/api/v1/agents/${name}/invoke`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'text/event-stream',
        ...(localStorage.getItem('auth_token') || localStorage.getItem('token')
          ? {
              Authorization:
                'Bearer ' + (localStorage.getItem('auth_token') || localStorage.getItem('token')),
            }
          : {}),
      },
      body: JSON.stringify({
        args,
        session_id: sessionId,
        confirm_tokens: confirmTokens,
        confirm_key: confirmKey,
      }),
    })
  },
  enable: async (name: string) => {
    const response = await client.post(`/agents/${name}/enable`)
    return response.data
  },
  disable: async (name: string) => {
    const response = await client.post(`/agents/${name}/disable`)
    return response.data
  },
}

/**
 * Notification API
 */
export const notifyApi = {
  list: async (params?: { limit?: number; offset?: number }) => {
    const response = await client.get('/notifications', { params })
    return response.data
  },
  markAsRead: async (id: string) => {
    await client.post(`/notifications/${id}/read`)
  },
  trigger: async (params: {
    user_id: string
    type: string
    data: Record<string, any>
    channels: string[]
  }) => {
    await client.post('/notifications', params)
  },
}

/**
 * ★ 2026-10-14: 跨设备用户偏好 (替代 localStorage)
 * 摄像头范围 / 主题 / 最近 agent 等都走这里
 */
export { preferencesApi } from './preferences'

// Re-export the helper for use in components (e.g. user display)
export { getCurrentUserId }
