/**
 * useRecentAgents - 最近使用 Agent 持久化
 *
 * 维护一个固定大小 (默认 3) 的最近使用列表, 持久化到 localStorage。
 * SSR-safe: 在非浏览器环境 (如未来 vite-plugin-ssr 场景) 不报错。
 */

import { ref, watch } from 'vue'

const STORAGE_KEY = 'videochat_recent_agents'
const MAX_RECENT = 3

/** SSR-safe 浏览器检测 */
const isBrowser = typeof window !== 'undefined' && typeof localStorage !== 'undefined'

function loadFromStorage(): string[] | null {
  if (!isBrowser) return null
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    return raw ? JSON.parse(raw) : null
  } catch {
    return null
  }
}

function saveToStorage(val: string[]): void {
  if (!isBrowser) return
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(val))
  } catch {
    // 配额满 / 隐私模式 / 序列化异常 → 静默失败
  }
}

export function useRecentAgents(defaults: string[]) {
  const recentAgents = ref<string[]>(loadFromStorage() ?? defaults)

  watch(recentAgents, (val) => saveToStorage(val), { deep: true })

  /**
   * 记录一次使用, 把目标 name 移到队首, 去重, 截断到 MAX_RECENT
   */
  const trackUse = (name: string) => {
    if (!name) return
    const filtered = recentAgents.value.filter(n => n !== name)
    recentAgents.value = [name, ...filtered].slice(0, MAX_RECENT)
  }

  /**
   * 清空最近列表, 恢复默认
   */
  const clearRecent = () => {
    recentAgents.value = [...defaults]
  }

  return { recentAgents, trackUse, clearRecent }
}
