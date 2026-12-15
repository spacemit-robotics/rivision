/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/ws.ts
 * @Brief     :    WebSocket client — single long-lived connection to
 *                 Hub /ws/events with exponential-backoff reconnect and
 *                 per-event-type subscription handlers.
 *------------------------------------------------------------------------------
 */
import type { WsEventType, WsMessage } from '@/types'
import { getToken } from '@/utils/sharedAuth'

/**
 * Append the bearer token to a WebSocket URL.
 *
 * Why: the browser WebSocket API cannot set request headers, and Hub's
 * /ws/events now requires authentication. The Hub therefore accepts
 * ?token= on that single route only (see RequireAuthWS on the backend).
 */
function withAuthToken(url: string): string {
  const token = getToken()
  if (!token) return url
  const sep = url.includes('?') ? '&' : '?'
  return `${url}${sep}token=${encodeURIComponent(token)}`
}

type MessageHandler = (data: any) => void

class WsClient {
  private ws: WebSocket | null = null
  // pendingConnect 是进行中的握手 (见 connect 的并发合并说明).
  private pendingConnect: Promise<void> | null = null
  private url: string
  private reconnectAttempts = 0
  private maxReconnectAttempts = 5
  private reconnectDelay = 3000
  private heartbeatInterval: number | null = null
  private handlers: Map<WsEventType | '*', Set<MessageHandler>> = new Map()
  private isManualClose = false

  constructor(url?: string) {
    // P0-FIX: Hub 后端实际只提供 /ws/events 端点（见 WebSocketController.h:52,65）
    // 之前默认 /ws/stream 路径不存在，导致前端所有 WS 事件推送失败
    this.url = url || import.meta.env.VITE_WS_URL || `ws://${window.location.host}/ws/events`
  }

  connect(): Promise<void> {
    // ★ 复用进行中的握手:
    //   已登录用户直接打开首页时, App.vue 与 HomeView.vue 的挂载都会调用
    //   connect(). 若第二次调用发生在首次握手完成前, 旧实现只判断 OPEN,
    //   于是新建连接并覆盖 this.ws ⇒ 旧连接仍在接收事件, 但 disconnect()
    //   只能关闭新连接 (泄漏 + 无法真正断开).
    if (this.ws?.readyState === WebSocket.OPEN) {
      return Promise.resolve()
    }
    if (this.pendingConnect) {
      return this.pendingConnect
    }

    this.pendingConnect = new Promise<void>((resolve, reject) => {
      this.isManualClose = false

      try {
        const ws = new WebSocket(withAuthToken(this.url))
        this.ws = ws
        // 回调只对"当前连接"生效, 避免旧连接的迟到事件污染心跳/重连状态.
        const isCurrent = () => this.ws === ws

        ws.onopen = () => {
          if (!isCurrent()) return
          console.log('[WS] Connected')
          this.reconnectAttempts = 0
          this.startHeartbeat()
          resolve()
        }

        ws.onmessage = (event) => {
          try {
            const message: WsMessage = JSON.parse(event.data)
            this.dispatch(message.type, message.data)
          } catch (e) {
            console.error('[WS] Parse message error:', e)
          }
        }

        ws.onerror = (error) => {
          console.error('[WS] Error:', error)
          reject(error)
        }

        ws.onclose = () => {
          if (!isCurrent()) return
          console.log('[WS] Closed')
          this.stopHeartbeat()

          if (!this.isManualClose && this.reconnectAttempts < this.maxReconnectAttempts) {
            this.scheduleReconnect()
          }
        }
      } catch (error) {
        reject(error)
      }
    }).finally(() => {
      this.pendingConnect = null
    })

    return this.pendingConnect
  }

  disconnect(): void {
    this.isManualClose = true
    this.stopHeartbeat()
    // 进行中的握手也必须作废: 否则它完成后会把 this.ws 重新填上.
    this.pendingConnect = null
    this.ws?.close()
    this.ws = null
    // ★ FIX: 断开连接时清空所有handlers，防止内存泄漏和重复执行
    this.handlers.clear()
  }

  send(type: WsEventType, data?: any): void {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify({ type, data, timestamp: Date.now() }))
    } else {
      console.warn('[WS] Cannot send, connection not open')
    }
  }

  on(event: WsEventType | '*', handler: MessageHandler): () => void {
    if (!this.handlers.has(event)) {
      this.handlers.set(event, new Set())
    }
    this.handlers.get(event)!.add(handler)

    // 返回取消订阅函数
    return () => {
      this.handlers.get(event)?.delete(handler)
    }
  }

  off(event: WsEventType | '*', handler: MessageHandler): void {
    this.handlers.get(event)?.delete(handler)
  }

  isConnected(): boolean {
    return this.ws?.readyState === WebSocket.OPEN
  }

  private dispatch(event: WsEventType, data: any): void {
    // 触发特定事件处理器
    const handlers = this.handlers.get(event)
    handlers?.forEach((handler) => handler(data))

    // 触发通配符处理器
    const wildcardHandlers = this.handlers.get('*')
    wildcardHandlers?.forEach((handler) => handler({ type: event, data }))
  }

  private startHeartbeat(): void {
    this.heartbeatInterval = window.setInterval(() => {
      this.send('heartbeat', { client: 'web-v2' })
    }, 30000)
  }

  private stopHeartbeat(): void {
    if (this.heartbeatInterval) {
      clearInterval(this.heartbeatInterval)
      this.heartbeatInterval = null
    }
  }

  private scheduleReconnect(): void {
    this.reconnectAttempts++
    const delay = this.reconnectDelay * Math.pow(1.5, this.reconnectAttempts - 1)
    console.log(`[WS] Reconnecting in ${delay}ms (attempt ${this.reconnectAttempts})`)

    setTimeout(() => {
      this.connect().catch(console.error)
    }, delay)
  }
}

// 导出单例和类
export const wsClient = new WsClient()
export { WsClient }
export default WsClient
