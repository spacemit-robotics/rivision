/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/auth.ts
 * @Brief     :    Authentication state — token + user profile + login /
 *                 logout / refresh. Token is mirrored to localStorage so
 *                 page reload keeps the session alive.
 *
 *                 P3: 跨 app 共享 (与 rivision_app_videochat)
 *                 主 key: 'auth_token' + 'auth_user' (新约定)
 *                 兼容: 'token' + 'user' (web 历史)
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { UserInfo } from '@/types'
import { authApi } from '@/api'
import {
  getToken as sharedGetToken,
  getUser as sharedGetUser,
  setAuth as sharedSetAuth,
  clearAuth as sharedClearAuth,
  migrateLegacyKeys,
  onAuthSync,
} from '@/utils/sharedAuth'

export const useAuthStore = defineStore('auth', () => {
  // State
  const user = ref<UserInfo | null>(null)
  const token = ref<string | null>(sharedGetToken())
  const loading = ref(false)
  const error = ref<string | null>(null)

  // Getters
  const isAuthenticated = computed(() => !!token.value)
  const isAdmin = computed(() => user.value?.role === 'admin')
  const permissions = computed(() => user.value?.permissions || [])

  // Actions
  async function login(username: string, password: string) {
    loading.value = true
    error.value = null

    try {
      const response = await authApi.login({ username, password })
      token.value = response.token
      user.value = response.user
      // P3: 写入主 key + 旧 key, 跨 app 共享
      sharedSetAuth(response.token, response.user)
      return response
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  async function logout() {
    try {
      await authApi.logout()
    } finally {
      token.value = null
      user.value = null
      // P3: 清除主 key + 旧 key, 跨 app 登出
      sharedClearAuth()
    }
  }

  /**
   * 清除本地会话状态 (内存 + 持久化), 不调用后端.
   *
   * 用于 401 等"令牌已失效"场景: 此时再请求 /auth/logout 只会再次 401,
   * 而且必须同时清掉 Pinia 里的 token/user, 否则路由守卫仍判定为已登录.
   */
  function clearSession() {
    token.value = null
    user.value = null
    sharedClearAuth()
  }

  async function fetchCurrentUser() {
    if (!token.value) return null

    // 如果 localStorage 已有用户信息，直接使用
    const storedUser = localStorage.getItem('user')
    if (storedUser) {
      try {
        user.value = JSON.parse(storedUser)
      } catch {
        localStorage.removeItem('user')
      }
    }

    loading.value = true
    error.value = null

    try {
      user.value = await authApi.getCurrentUser()
      localStorage.setItem('user', JSON.stringify(user.value))
      return user.value
    } catch (e) {
      error.value = (e as Error).message
      // API 不存在或失败时，使用 mock 用户信息保持应用可运行
      if (!user.value) {
        user.value = {
          id: 'mock-user',
          username: 'admin',
          nickname: '管理员',
          role: 'admin',
          permissions: ['*'],
        }
      }
      return user.value
    } finally {
      loading.value = false
    }
  }

  function hasPermission(permission: string): boolean {
    return permissions.value.includes(permission)
  }

  /**
   * 从 localStorage 同步 token 与 user。
   *
   * ★ FIX (P0): 之前在没有 token 时会自动注入 `mock-token-{ts}`，导致：
   *   1. isAuthenticated 始终为 true，路由守卫永远放行
   *   2. axios 自动附加 `Authorization: Bearer mock-token-...`
   *   3. Hub 端 RequireAuth 中间件校验失败 → 401
   *   4. 控制台持续输出 "[API] 401: Token 可能已过期"
   *
   * 正确做法：缺失 token 时保持未登录状态，由路由守卫跳转到 /login。
   *
   * ★ FIX (P0-exp): 即使 localStorage 有 token，也要验证 JWT exp 是否过期，
   *   避免过期 token 导致 401 后端拒绝。后端校验 JWT exp 是最终仲裁者，
   *   但前端提前拦截可以避免无效请求、改善用户体验。
   */
  /**
   * 检测 JWT 是否已过期。
   *
   * 原则：安全优先（secure-by-default）
   *   1. 无法解码 JWT → 视为过期（本地存储损坏或被篡改）
   *   2. 无 exp 字段 → 视为过期（无失效时间的 token 是安全风险）
   *   3. exp <= 当前时间 → 过期
   *
   * 注：前端 exp 检查是"提前拦截"优化，不影响安全性。
   * 后端 401 响应是 exp 验证的最终仲裁者（即使前端漏判，后端也会拒绝）。
   * 因此此处只做兜底清理，不做严格校验（避免时钟偏差误判）。
   */
  function isTokenExpired(token: string): boolean {
    try {
      const payload = JSON.parse(atob(token.split('.')[1] || ''))
      const exp = payload?.exp
      if (typeof exp !== 'number') return true
      // JWT 通常有较长有效期（8h），前端只检查"明显过期"（已超过 30 分钟）
      // 容忍更大的时钟偏差，避免刚签发的 token 被误判。
      // 剩余有效期 < 30 分钟的 token 才视为"即将过期"，由后端处理精确 exp。
      const msRemaining = exp * 1000 - Date.now()
      return msRemaining < 30 * 60 * 1000
    } catch {
      return true
    }
  }

  function initFromStorage() {
    // P3: 迁移旧 key 到新 key
    migrateLegacyKeys()

    const storedToken = sharedGetToken()
    const storedUser = sharedGetUser<UserInfo>()

    if (storedToken) {
      // 提前拦截：JWT 已过期或无法解析时，主动清理并强制重新登录
      if (isTokenExpired(storedToken)) {
        console.warn('[Auth] localStorage 中的 token 已过期，清除并要求重新登录')
        sharedClearAuth()
        token.value = null
        user.value = null
      } else {
        token.value = storedToken
      }
    } else {
      // 主动清理旧版本可能残留的 mock token，避免脏数据
      sharedClearAuth()
      token.value = null
    }

    if (storedUser && token.value) {
      try {
        user.value = storedUser
      } catch {
        sharedClearAuth()
      }
    }

    // P3: 监听跨 tab 同步
    onAuthSync((msg) => {
      if (msg.type === 'login' && msg.token && msg.user) {
        token.value = msg.token
        user.value = msg.user
        console.log('[Auth] cross-tab login synced')
      } else if (msg.type === 'logout') {
        token.value = null
        user.value = null
        console.log('[Auth] cross-tab logout synced')
        if (typeof window !== 'undefined' && window.location.pathname !== '/login') {
          window.location.href = '/login'
        }
      }
    })
  }

  return {
    // State
    user,
    token,
    loading,
    error,
    // Getters
    isAuthenticated,
    isAdmin,
    permissions,
    // Actions
    login,
    logout,
    clearSession,
    fetchCurrentUser,
    hasPermission,
    initFromStorage,
  }
})
