/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/ws.ts
 * @Brief     :    WebSocket glue store — owns the singleton connection,
 *                 fans messages out to the domain stores (alert / node /
 *                 model / camera) by WsEventType.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref } from 'vue'
import { wsClient } from '@/api/ws'
import type { WsEventType, WsMessage } from '@/types'
import { useCameraStore } from './camera'
import { useNodeStore } from './node'
import { useModelStore } from './model'
import { useAlertStore } from './alert'

export const useWsStore = defineStore('ws', () => {
  // State
  const connected = ref(false)
  const reconnecting = ref(false)
  const subscriptions = ref<Map<string, Set<Function>>>(new Map())

  // ★ FIX: 存储全局订阅的取消函数，用于disconnect时清理
  const globalUnsubscribers: (() => void)[] = []

  // Actions
  async function connect() {
    if (connected.value) return

    try {
      await wsClient.connect()
      connected.value = true
      reconnecting.value = false
      subscribeToEvents()
    } catch (error) {
      console.error('WebSocket connection failed:', error)
      connected.value = false
    }
  }

  function disconnect() {
    wsClient.disconnect()
    connected.value = false
    // ★ FIX: 断开连接时清空所有订阅，防止重复订阅
    subscriptions.value.clear()
    // ★ FIX: 调用全局订阅的取消函数
    globalUnsubscribers.forEach(unsub => unsub())
    globalUnsubscribers.length = 0
    unsubscribeFromEvents()
  }

  function subscribe(type: WsEventType, handler: Function) {
    if (!subscriptions.value.has(type)) {
      subscriptions.value.set(type, new Set())
    }
    // ★ FIX: 检查handler是否已存在，避免重复添加
    const handlers = subscriptions.value.get(type)!
    if (handlers.has(handler)) {
      return // 已存在，跳过
    }
    handlers.add(handler)
    wsClient.on(type, handler as any)
  }

  function unsubscribe(type: WsEventType, handler: Function) {
    subscriptions.value.get(type)?.delete(handler)
    wsClient.off(type, handler as any)
  }

  function send(type: WsEventType, data?: any) {
    wsClient.send(type, data)
  }

  function subscribeToEvents() {
    const cameraStore = useCameraStore()
    const nodeStore = useNodeStore()
    const modelStore = useModelStore()
    const alertStore = useAlertStore()

    // ★ FIX: 存储取消函数，用于disconnect时清理
    // 摄像头上线/下线 (Hub 后端实际广播为 camera_status, 同时兼容 camera_online/camera_offline)
    const unsubCameraStatus = wsClient.on('camera_status', (data: { id?: string; camera_id?: string; status: string }) => {
      const cid = data.id || data.camera_id
      if (!cid) return
      const status = data.status === 'online' ? 'online' : (data.status === 'streaming' ? 'online' : 'offline')
      cameraStore.updateCameraStatus(cid, status as any)
    })
    globalUnsubscribers.push(unsubCameraStatus)

    const unsubCameraOnline = wsClient.on('camera_online', (data: { cameraId: string; camera_id?: string }) => {
      const cid = data.cameraId || (data as any).camera_id
      if (cid) cameraStore.updateCameraStatus(cid, 'online')
    })
    globalUnsubscribers.push(unsubCameraOnline)

    const unsubCameraOffline = wsClient.on('camera_offline', (data: { cameraId: string; camera_id?: string }) => {
      const cid = data.cameraId || (data as any).camera_id
      if (cid) cameraStore.updateCameraStatus(cid, 'offline')
    })
    globalUnsubscribers.push(unsubCameraOffline)

    // 节点状态更新（Hub 广播 node_id snake_case）
    const unsubNodeStatus = wsClient.on('node_status', (data: { node_id?: string; nodeId?: string; status?: string; metrics?: { cpu_percent?: number; mem_percent?: number; npu_percent?: number } }) => {
      const nodeId = data.node_id || data.nodeId
      if (!nodeId) return
      if (data.status) {
        nodeStore.updateNodeStatus(nodeId, data.status as any)
      }
      if (data.metrics) {
        nodeStore.updateNodeMetrics(nodeId, {
          cpuUsage: data.metrics.cpu_percent ?? 0,
          memoryUsage: data.metrics.mem_percent ?? 0,
          npuUsage: data.metrics.npu_percent ?? 0,
        })
      }
    })
    globalUnsubscribers.push(unsubNodeStatus)

    // 模型加载状态
    const unsubModelLoaded = wsClient.on('model_loaded', (data: { modelId: string }) => {
      modelStore.updateModelStatus(data.modelId, 'active')
    })
    globalUnsubscribers.push(unsubModelLoaded)

    const unsubModelUnloaded = wsClient.on('model_unloaded', (data: { modelId: string }) => {
      modelStore.updateModelStatus(data.modelId, 'unloaded')
    })
    globalUnsubscribers.push(unsubModelUnloaded)

    // 告警推送
    alertStore.subscribeToAlerts()
  }

  function unsubscribeFromEvents() {
    const alertStore = useAlertStore()
    alertStore.unsubscribeFromAlerts()
  }

  // 监听 WebSocket 连接状态
  wsClient.on('*', (msg: WsMessage) => {
    if (msg.type === 'heartbeat') {
      connected.value = true
    }
  })

  return {
    // State
    connected,
    reconnecting,
    // Actions
    connect,
    disconnect,
    subscribe,
    unsubscribe,
    send,
    subscribeToEvents,
  }
})
