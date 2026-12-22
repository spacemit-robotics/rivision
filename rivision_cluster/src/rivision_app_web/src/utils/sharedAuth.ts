/**
 * P3: 统一跨应用认证 (SharedAuth)
 *
 * 解决问题:
 *   - rivision_app_web 用 localStorage key: 'token', 'user'
 *   - rivision_app_videochat 用 localStorage key: 'auth_token', 'user'
 *   - 两个 app 在同一个浏览器中各自登录, 无法共享会话
 *
 * 设计:
 *   - 主 key: 'auth_token' + 'auth_user' (新约定)
 *   - 兼容旧 key: 'token' + 'user' (rivision_app_web 历史)
 *   - 写入时同步两套 key, 读取时优先主 key, 然后回退到旧 key
 *   - 通过 BroadcastChannel 实时同步, 跨 tab 也生效
 *
 * P3 收益:
 *   - 用户在 videochat 登录后, 切到 web tab 自动已登录
 *   - 反之亦然
 *   - 一个 tab 登出, 其他 tab 同步登出
 */

// ===== 存储 key 定义 =====
const PRIMARY_TOKEN_KEY = 'auth_token'
const PRIMARY_USER_KEY = 'auth_user'
const LEGACY_TOKEN_KEY = 'token'  // rivision_app_web 历史 key
const LEGACY_USER_KEY = 'user'   // rivision_app_web 历史 key

// ===== 跨 tab 广播 =====
const BROADCAST_CHANNEL = 'rivision_auth_sync'

let _channel: BroadcastChannel | null = null
function getChannel(): BroadcastChannel | null {
  if (_channel) return _channel
  if (typeof BroadcastChannel === 'undefined') return null
  _channel = new BroadcastChannel(BROADCAST_CHANNEL)
  return _channel
}

export interface AuthSyncMessage {
  type: 'login' | 'logout'
  token?: string
  user?: any
  ts: number
}

export function broadcastLogin(token: string, user: any) {
  const ch = getChannel()
  if (!ch) return
  ch.postMessage({ type: 'login', token, user, ts: Date.now() } as AuthSyncMessage)
}

export function broadcastLogout() {
  const ch = getChannel()
  if (!ch) return
  ch.postMessage({ type: 'logout', ts: Date.now() } as AuthSyncMessage)
}

export function onAuthSync(handler: (msg: AuthSyncMessage) => void): () => void {
  const ch = getChannel()
  if (!ch) return () => {}
  const listener = (e: MessageEvent) => handler(e.data as AuthSyncMessage)
  ch.addEventListener('message', listener)
  return () => ch.removeEventListener('message', listener)
}

// ===== 读写 token / user =====

/**
 * 读取 token (优先主 key, 然后回退旧 key)
 */
export function getToken(): string | null {
  return localStorage.getItem(PRIMARY_TOKEN_KEY) || localStorage.getItem(LEGACY_TOKEN_KEY)
}

/**
 * 读取 user (优先主 key, 然后回退旧 key)
 */
export function getUser<T = any>(): T | null {
  const raw = localStorage.getItem(PRIMARY_USER_KEY) || localStorage.getItem(LEGACY_USER_KEY)
  if (!raw) return null
  try {
    return JSON.parse(raw) as T
  } catch {
    return null
  }
}

/**
 * 写入 token 和 user 到主 key + 旧 key (兼容 web)
 * 跨 tab 广播
 */
export function setAuth(token: string, user: any) {
  localStorage.setItem(PRIMARY_TOKEN_KEY, token)
  localStorage.setItem(PRIMARY_USER_KEY, JSON.stringify(user))
  // 同步写入旧 key (供 rivision_app_web 读取)
  localStorage.setItem(LEGACY_TOKEN_KEY, token)
  localStorage.setItem(LEGACY_USER_KEY, JSON.stringify(user))
  broadcastLogin(token, user)
}

/**
 * 清除所有 token 和 user (主 key + 旧 key)
 * 跨 tab 广播
 */
export function clearAuth() {
  localStorage.removeItem(PRIMARY_TOKEN_KEY)
  localStorage.removeItem(PRIMARY_USER_KEY)
  localStorage.removeItem(LEGACY_TOKEN_KEY)
  localStorage.removeItem(LEGACY_USER_KEY)
  broadcastLogout()
}

/**
 * 启动时同步: 把旧 key 迁移到主 key
 * 应该在 app 启动时调用一次
 */
export function migrateLegacyKeys() {
  // token: 旧 → 新
  if (!localStorage.getItem(PRIMARY_TOKEN_KEY) && localStorage.getItem(LEGACY_TOKEN_KEY)) {
    const t = localStorage.getItem(LEGACY_TOKEN_KEY)!
    localStorage.setItem(PRIMARY_TOKEN_KEY, t)
  }
  // user: 旧 → 新
  if (!localStorage.getItem(PRIMARY_USER_KEY) && localStorage.getItem(LEGACY_USER_KEY)) {
    const u = localStorage.getItem(LEGACY_USER_KEY)!
    localStorage.setItem(PRIMARY_USER_KEY, u)
  }
}
