import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { UserInfo, LoginRequest } from '@/types'
import { authApi } from '@/api'
import {
  getToken as sharedGetToken,
  getUser as sharedGetUser,
  setAuth as sharedSetAuth,
  clearAuth as sharedClearAuth,
  migrateLegacyKeys,
  onAuthSync,
} from '@/utils/sharedAuth'

/**
 * P3: 统一跨应用认证
 *  - 主 key: 'auth_token' + 'auth_user' (新约定)
 *  - 兼容旧 key: 'token' + 'user' (rivision_app_web)
 *  - 通过 BroadcastChannel 跨 tab 实时同步
 */

export const useAuthStore = defineStore('auth', () => {
  // State
  const user = ref<UserInfo | null>(null)
  const token = ref<string | null>(null)
  const loading = ref(false)
  const error = ref<string | null>(null)

  // Getters
  const isAuthenticated = computed(() => !!token.value)
  const isAdmin = computed(() => user.value?.role === 'admin')

  // Actions
  async function login(credentials: LoginRequest): Promise<void> {
    loading.value = true
    error.value = null

    try {
      const response = await authApi.login(credentials)
      token.value = response.token
      user.value = response.user as UserInfo
      // P3: 写入主 key + 旧 key, 跨 app 共享
      sharedSetAuth(response.token, response.user)
    } catch (e: any) {
      // 提取后端错误信息
      const msg = e?.response?.data?.error || e?.message || '登录失败'
      error.value = msg
      throw new Error(msg)
    } finally {
      loading.value = false
    }
  }

  /**
   * ★ 演示模式: 后端返回临时 JWT, 直接写入 store
   * 无需账号, 30 分钟有效.
   */
  async function loginDemo(): Promise<void> {
    loading.value = true
    error.value = null
    try {
      const response = await authApi.demoLogin()
      token.value = response.token
      user.value = response.user as UserInfo
      sharedSetAuth(response.token, response.user)
    } catch (e: any) {
      const msg = e?.response?.data?.error || e?.message || '演示模式启动失败'
      error.value = msg
      throw new Error(msg)
    } finally {
      loading.value = false
    }
  }

  /**
   * ★ 扫码登录: 通过外部传入的 JWT 直接登录
   * (通常来自 QR 轮询, 状态变 confirmed 后 server 会把 JWT 一起返回).
   */
  function loginWithToken(jwt: string, userPayload: UserInfo): void {
    token.value = jwt
    user.value = userPayload
    sharedSetAuth(jwt, userPayload)
  }

  async function logout(): Promise<void> {
    try {
      await authApi.logout()
    } catch {
      // 即使后端失败, 也要清本地
    } finally {
      token.value = null
      user.value = null
      // P3: 清除主 key + 旧 key, 跨 app 登出
      sharedClearAuth()
    }
  }

  function initFromStorage(): void {
    // P3: 迁移旧 key 到新 key
    migrateLegacyKeys()

    const storedToken = sharedGetToken()
    const storedUser = sharedGetUser<UserInfo>()

    if (storedToken) {
      if (isTokenExpired(storedToken)) {
        // 过期 → 清掉
        sharedClearAuth()
        token.value = null
        user.value = null
      } else {
        token.value = storedToken
      }
    } else {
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
        // 跨 tab logout: 跳到登录页
        if (typeof window !== 'undefined' && window.location.pathname !== '/login') {
          window.location.href = '/login'
        }
      }
    })
  }

  function setUser(u: UserInfo) {
    user.value = u
    if (token.value) {
      sharedSetAuth(token.value, u)
    }
  }

  /**
   * Check if JWT is expired (client-side, for UX only).
   * 服务端会再次校验, 客户端只是减少无效请求.
   *
   * ★ 只按真实到期时间判断. 之前把 "剩余不足 30 分钟" 也判为过期, 而后端
   *   演示登录签发的令牌有效期正好是 30 分钟, 于是登录后刷新页面就会被
   *   清掉并跳回登录页; 普通令牌也会在最后 30 分钟被提前丢弃.
   *   需要提前续期时应单独调用刷新流程, 而不是在这里判死.
   */
  function isTokenExpired(tokenStr: string): boolean {
    try {
      const payload = JSON.parse(atob(tokenStr.split('.')[1] || ''))
      const exp = payload?.exp
      if (typeof exp !== 'number') return true
      return exp * 1000 <= Date.now()
    } catch {
      return true
    }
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
    // Actions
    login,
    loginDemo,
    loginWithToken,
    logout,
    initFromStorage,
    setUser,
  }
})
