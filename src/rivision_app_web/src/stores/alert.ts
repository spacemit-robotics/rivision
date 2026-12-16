/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/alert.ts
 * @Brief     :    Alert store — list / ack / resolve / subscribe.
 *                 Subscribes to the WebSocket `alert` event and prepends
 *                 new arrivals to the list so the toast + badge update
 *                 without polling.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { Alert, AlertLevel, AlertStatus } from '@/types'
import { alertsApi, transformAlert } from '@/api/modules/alerts'
import { wsClient } from '@/api/ws'

export const useAlertStore = defineStore('alert', () => {
  // State
  const alerts = ref<Alert[]>([])
  const unreadCount = ref(0)
  const loading = ref(false)
  const error = ref<string | null>(null)

  // WebSocket 取消订阅函数引用
  let wsUnsubscribe: (() => void) | null = null

  // Getters
  const unresolvedAlerts = computed(() => (alerts.value || []).filter((a) => a.status === 'pending'))
  const processingAlerts = computed(() => (alerts.value || []).filter((a) => a.status === 'processing'))
  const criticalAlerts = computed(() => (alerts.value || []).filter((a) => a.level === 'critical' && a.status === 'pending'))
  const todayAlerts = computed(() => {
    const today = new Date()
    today.setHours(0, 0, 0, 0)
    return (alerts.value || []).filter((a) => new Date(a.createdAt) >= today)
  })

  const alertsByLevel = computed(() => {
    const grouped: Record<AlertLevel, number> = {
      info: 0,
      warning: 0,
      error: 0,
      critical: 0,
    }
    unresolvedAlerts.value.forEach((alert) => {
      grouped[alert.level]++
    })
    return grouped
  })

  // Actions
  async function fetchAlerts(params?: Parameters<typeof alertsApi.getAlerts>[0]) {
    loading.value = true
    error.value = null

    try {
      const result = await alertsApi.getAlerts(params)
      alerts.value = result.items
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  async function fetchUnresolved() {
    try {
      const result = await alertsApi.getUnresolvedAlerts()
      alerts.value = result
      updateUnreadCount()
    } catch (e) {
      console.error('Failed to fetch unresolved alerts:', e)
    }
  }

  async function acknowledgeAlert(id: string) {
    await alertsApi.acknowledgeAlert(id)
    const alert = alerts.value.find((a) => a.id === id)
    if (alert) {
      alert.status = 'acknowledged'
      alert.acknowledgedAt = new Date().toISOString()
      updateUnreadCount()
    }
  }

  async function startProcessingAlert(id: string) {
    await alertsApi.updateAlertStatus(id, 'processing')
    const alert = alerts.value.find((a) => a.id === id)
    if (alert) {
      alert.status = 'processing'
      updateUnreadCount()
    }
  }

  async function resolveAlert(id: string, comment?: string) {
    await alertsApi.resolveAlert(id, comment)
    const alert = alerts.value.find((a) => a.id === id)
    if (alert) {
      alert.status = 'resolved'
      alert.resolvedAt = new Date().toISOString()
      if (comment) {
        alert.processingComment = comment
      }
      updateUnreadCount()
    }
  }

  async function batchAcknowledge(ids: string[]) {
    await alertsApi.acknowledgeAlerts(ids)
    ids.forEach((id) => {
      const alert = alerts.value.find((a) => a.id === id)
      if (alert && alert.status === 'pending') {
        alert.status = 'acknowledged'
        alert.acknowledgedAt = new Date().toISOString()
      }
    })
    updateUnreadCount()
  }

  async function batchResolve(ids: string[]) {
    await alertsApi.resolveAlerts(ids)
    ids.forEach((id) => {
      const alert = alerts.value.find((a) => a.id === id)
      if (alert) {
        alert.status = 'resolved'
        alert.resolvedAt = new Date().toISOString()
      }
    })
    updateUnreadCount()
  }

  function addAlert(alert: Alert) {
    // 去重
    const existingIndex = alerts.value.findIndex((a) => a.id === alert.id)
    if (existingIndex !== -1) {
      alerts.value[existingIndex] = alert
    } else {
      alerts.value.unshift(alert)
    }
    updateUnreadCount()
  }

  function updateUnreadCount() {
    unreadCount.value = unresolvedAlerts.value.length
  }

  function subscribeToAlerts() {
    // 如果已订阅，先取消
    if (wsUnsubscribe) {
      wsUnsubscribe()
    }
    // P2-FIX: WebSocket 推送的 alert 是 Go 序列化后的 snake_case 原始数据
    // (如 timestamp: Unix秒, camera_id, thumbnail_url)，
    // 必须通过 transformAlert 转为前端期望的 camelCase 格式 (毫秒时间戳等)
    wsUnsubscribe = wsClient.on('alert', (data) => {
      addAlert(transformAlert(data.alert))
    })
  }

  function unsubscribeFromAlerts() {
    // 使用保存的取消函数
    if (wsUnsubscribe) {
      wsUnsubscribe()
      wsUnsubscribe = null
    }
  }

  return {
    // State
    alerts,
    unreadCount,
    loading,
    error,
    // Getters
    unresolvedAlerts,
    processingAlerts,
    criticalAlerts,
    todayAlerts,
    alertsByLevel,
    // Actions
    fetchAlerts,
    fetchUnresolved,
    acknowledgeAlert,
    startProcessingAlert,
    resolveAlert,
    batchAcknowledge,
    batchResolve,
    addAlert,
    subscribeToAlerts,
    unsubscribeFromAlerts,
  }
})
