// =============================================================================
// P3-B (2026-10-16) 智能提示 store
// 客观依据: 智能提示是系统主动推送的通用信息, 需独立 store 管理.
//   不与 chat store 混 (chat 是用户主动对话, tip 是系统主动推送).
//   不与 notifications store 混 (notifications 走 notify.NotificationEngine,
//   smart_tip 是 hub 主流程的轻量级通知, 性能/延迟/可观测性不同).
//
// 数据流:
//   PUSH:  WS → useSmartTipSocket → onNewTip → add(tip)
//   PULL:  mount → loadHistory (拉最近 20 条未读/已读)
//   状态:  mark as read / dismissed / acted (同步后端)
// =============================================================================

import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { SmartTip, SmartTipType, SmartTipLevel } from '@/types/smartTip'
import { request as api } from '@/api/client'

// ★ P0 FIX (2026-10-21, bug #tips-100-cap):
//   后端 /api/v1/tips 默认 limit=20, > 100 强制降级到 20 (见 hub_app/internal/api/tips_api.go P0 FIX).
//   前端同步放宽: PULL_LIMIT=500 (一次拉满单页), MAX_TIPS=2000 (in-memory cache 上限),
//   加 offset 分页 + hasMore + loadMore().
// 设计权衡:
//   - 500/页: 90% 单页足够, 不卡顿
//   - 2000 in-memory: 防内存爆炸 + 分页可控
//   - 仍依赖后端 500 上限兜底 (单次请求最多 500)
const MAX_TIPS = 2000
const PULL_LIMIT = 500

export const useTipsStore = defineStore('tips', () => {
  // 状态
  const tips = ref<SmartTip[]>([])
  const loading = ref(false)
  const error = ref<string | null>(null)
  const lastFetchedAt = ref(0)
  // ★ P0 FIX 2026-10-21: 加分页状态
  const hasMore = ref(true)
  const total = ref(0) // 后端返回的总数 (若有), 用于 UI 显示 "N+ 条"

  // 计算
  const unreadCount = computed(() => tips.value.filter(t => t.status === 'unread').length)
  const criticalUnread = computed(() =>
    tips.value.filter(t => t.status === 'unread' && (t.level === 'critical' || t.level === 'high')).length
  )
  const sorted = computed(() => {
    // unread first, then by level desc, then created_at desc
    const levelOrder: Record<SmartTipLevel, number> = {
      critical: 0, high: 1, medium: 2, low: 3, info: 4,
    }
    return [...tips.value].sort((a, b) => {
      if (a.status === 'unread' && b.status !== 'unread') return -1
      if (a.status !== 'unread' && b.status === 'unread') return 1
      const la = levelOrder[a.level] ?? 9
      const lb = levelOrder[b.level] ?? 9
      if (la !== lb) return la - lb
      return b.created_at - a.created_at
    })
  })

  // Actions
  /**
   * 新增一个 tip (WS 推送回调)
   * 去重: 同 id 不重复添加
   */
  function add(tip: SmartTip) {
    if (tips.value.find(t => t.id === tip.id)) return
    tips.value = [tip, ...tips.value].slice(0, MAX_TIPS)
  }

  /**
   * 拉取历史 tip (PULL 模式)
   * @param unreadOnly 仅拉未读
   * @param reset true=从头拉 (清空已有), false=追加 (分页)
   */
  async function loadHistory(unreadOnly = false, reset = true) {
    if (loading.value) return
    loading.value = true
    error.value = null
    try {
      const offset = reset ? 0 : tips.value.length
      const res = await api.get('/tips', {
        params: {
          unread_only: unreadOnly,
          limit: PULL_LIMIT,
          offset,
        },
      })
      const list: SmartTip[] = res.data?.tips || []
      // 后端可选返回 total (后端 tips_api.go 暂未实现, 先用 list.length 兜底)
      if (typeof res.data?.total === 'number') {
        total.value = res.data.total
      }
      // 合并, 去重
      const map = new Map<string, SmartTip>()
      if (!reset) {
        for (const t of tips.value) map.set(t.id, t)
      }
      for (const t of list) map.set(t.id, t)
      tips.value = Array.from(map.values()).slice(0, MAX_TIPS)
      // ★ P0 FIX 2026-10-21: hasMore 判定
      //   - 拉到满 limit (说明可能还有)
      //   - 后端返回 total 时以 total 为准
      if (typeof res.data?.total === 'number') {
        hasMore.value = tips.value.length < total.value
      } else {
        hasMore.value = list.length >= PULL_LIMIT
      }
      lastFetchedAt.value = Date.now()
    } catch (e: any) {
      error.value = e?.message || '拉取智能提示失败'
      console.warn('[tips] loadHistory failed', e)
    } finally {
      loading.value = false
    }
  }

  /**
   * 加载更多 (分页追加)
   */
  async function loadMore(unreadOnly = false) {
    if (loading.value || !hasMore.value) return
    await loadHistory(unreadOnly, false)
  }

  /**
   * 标记已读
   */
  async function markRead(tipId: string) {
    const tip = tips.value.find(t => t.id === tipId)
    if (tip) {
      tip.status = 'read'
      // 触发响应式 (Pinia 浅层可能不响应, 用 nextTick 或直接赋)
      tips.value = [...tips.value]
    }
    try {
      await api.post(`/tips/${tipId}/read`)
    } catch (e) {
      console.warn('[tips] markRead failed', e)
    }
  }

  /**
   * 标记已处理 (用户点击跳转/触发 chat 后)
   */
  async function markActed(tipId: string) {
    const tip = tips.value.find(t => t.id === tipId)
    if (tip) {
      tip.status = 'acted'
      tips.value = [...tips.value]
    }
    try {
      await api.post(`/tips/${tipId}/act`)
    } catch (e) {
      console.warn('[tips] markActed failed', e)
    }
  }

  /**
   * 关闭/忽略 (用户主动关闭, 不算 acted)
   */
  async function dismiss(tipId: string) {
    const tip = tips.value.find(t => t.id === tipId)
    if (tip) {
      tip.status = 'dismissed'
      tips.value = [...tips.value]
    }
    try {
      await api.post(`/tips/${tipId}/dismiss`)
    } catch (e) {
      console.warn('[tips] dismiss failed', e)
    }
  }

  /**
   * 清空所有 (logout 时)
   */
  function clear() {
    tips.value = []
    lastFetchedAt.value = 0
  }

  return {
    tips,
    loading,
    error,
    lastFetchedAt,
    unreadCount,
    criticalUnread,
    sorted,
    add,
    loadHistory,
    loadMore, // ★ P0 FIX 2026-10-21
    hasMore,  // ★ P0 FIX 2026-10-21
    total,    // ★ P0 FIX 2026-10-21
    markRead,
    markActed,
    dismiss,
    clear,
  }
})
