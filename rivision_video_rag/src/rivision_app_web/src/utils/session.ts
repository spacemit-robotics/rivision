/**
 * 会话失效回调 (Session invalidation hook)
 *
 * 为什么需要:
 *   axios 的 401 处理器位于 api/client.ts, 而会话状态在 Pinia 的 auth store.
 *   若 client.ts 直接 import auth store, 就会形成
 *   stores/auth → api → client → stores/auth 的循环依赖.
 *
 * 做法:
 *   由 main.ts 在 Pinia 安装后注册一个回调, client.ts 只调用
 *   invalidateSession(), 内存状态与持久化状态即可一起清除.
 */

type SessionInvalidator = () => void

let invalidator: SessionInvalidator | null = null

export function setSessionInvalidator(fn: SessionInvalidator) {
  invalidator = fn
}

export function invalidateSession() {
  if (invalidator) invalidator()
}
