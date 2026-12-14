/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/system.ts
 * @Brief     :    System health store — backs the HomeView badge and the
 *                 top-bar status dot. Lightweight; polls `/system/health`
 *                 on demand rather than continuously.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref } from 'vue'
import type { SystemHealth, SystemVersion } from '@/api/modules/system'
import { systemApi } from '@/api'

/**
 * 系统健康 store
 *
 * 用于首页徽章 / 顶部状态指示
 * - 状态: health (SystemHealth|null), version (SystemVersion|null), loading, error
 * - 后端: GET /api/v1/system/health, /api/v1/system/version
 */
export const useSystemStore = defineStore('system', () => {
  // State
  const health = ref<SystemHealth | null>(null)
  const version = ref<SystemVersion | null>(null)
  const loading = ref(false)
  const error = ref<string | null>(null)
  const lastFetchedAt = ref(0)

  /** 缓存 TTL 30s，避免频繁请求 */
  const CACHE_TTL = 30 * 1000

  // Actions
  async function fetchHealth(force = false): Promise<SystemHealth | null> {
    if (!force && health.value && Date.now() - lastFetchedAt.value < CACHE_TTL) {
      return health.value
    }
    loading.value = true
    error.value = null
    try {
      health.value = await systemApi.getHealth()
      lastFetchedAt.value = Date.now()
      return health.value
    } catch (e) {
      error.value = (e as Error)?.message ?? '获取系统健康失败'
      // 不抛错，保持 UI 可用
      return null
    } finally {
      loading.value = false
    }
  }

  async function fetchVersion(): Promise<SystemVersion | null> {
    try {
      version.value = await systemApi.getVersion()
      return version.value
    } catch (e) {
      console.warn('fetchVersion failed:', e)
      return null
    }
  }

  return {
    health,
    version,
    loading,
    error,
    lastFetchedAt,
    fetchHealth,
    fetchVersion,
  }
})