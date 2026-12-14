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

type MessageHandler = (data: any) => void

class WsClient {
  private ws: WebSocket | null = null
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
    return new Promise((resolve, reject) => {
      if (this.ws?.readyState === WebSocket.OPEN) {
        resolve()
        return
      }

      this.isManualClose = false

      try {
        this.ws = new WebSocket(this.url)

        this.ws.onopen = () => {
          console.log('[WS] Connected')
          this.reconnectAttempts = 0
          this.startHeartbeat()
          resolve()
        }

        this.ws.onmessage = (event) => {
          try {
            const message: WsMessage = JSON.parse(event.data)
            this.dispatch(message.type, message.data)
          } catch (e) {
            console.error('[WS] Parse message error:', e)
          }
        }

        this.ws.onerror = (error) => {
          console.error('[WS] Error:', error)
          reject(error)
        }

        this.ws.onclose = () => {
          console.log('[WS] Closed')
          this.stopHeartbeat()

          if (!this.isManualClose && this.reconnectAttempts < this.maxReconnectAttempts) {
            this.scheduleReconnect()
          }
        }
      } catch (error) {
        reject(error)
      }
    })
  }

  disconnect(): void {
    this.isManualClose = true
    this.stopHeartbeat()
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
