<script setup lang="ts">
// =============================================================================
// P3-B (2026-10-16) 智能提示 - 顶部 toast (新 tip 临时浮窗)
// 客观依据: 侧栏收件箱是稳定列表, 顶部 toast 是新 tip 即时弹窗.
//   二者共存: toast 提示"新提示来了", 用户可立即点; 关闭 toast 后侧栏仍有记录.
//   优先级: critical/high 才弹 toast, medium/low 只进收件箱不打扰.
// =============================================================================
import { ref, computed, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useTipsStore } from '@/stores/tips'
import type { SmartTip, SmartTipType, SmartTipLevel } from '@/types/smartTip'
// ★ P0 FIX (2026-10-21): tip → chat 入口参数统一构造
import { buildTipChatRoute } from '@/utils/tipChat'

const store = useTipsStore()
const router = useRouter()

const currentTip = ref<SmartTip | null>(null)
const visible = ref(false)
const lastShownTipId = ref<string | null>(null) // ★ 2026-10-16 fix: 记录已展示过的 tip.id, 防重弹
let autoCloseTimer: number | null = null

const TYPE_ICONS: Record<SmartTipType, string> = {
  alert: '🚨', system: '⚙️', business: '📊', task: '✅', collab: '👥', learning: '🧠',
}

// ★ 2026-10-16 fix: 监听 store.tips 变化
// 原 bug: (t, i) => !oldTips[i]?.id 用 index 对比, 错的; newTip 总在 index=0, oldTips[i] 取不到新条目.
// 新逻辑: 找"未展示过 + critical/high + unread"的最新 tip, 用 lastShownTipId 去重.
watch(() => store.tips, (newTips) => {
  if (newTips.length === 0) return
  // 找最新一条 (排第一) 且未展示过的 critical/high unread
  const candidate = newTips.find(
    (t) =>
      t.status === 'unread' &&
      (t.level === 'critical' || t.level === 'high') &&
      t.id !== lastShownTipId.value,
  )
  if (candidate) {
    lastShownTipId.value = candidate.id
    show(candidate)
  }
}, { deep: true })

function show(tip: SmartTip) {
  currentTip.value = tip
  visible.value = true
  store.markRead(tip.id)
  if (autoCloseTimer !== null) clearTimeout(autoCloseTimer)
  // critical 不自动关, high 8s 自动关
  autoCloseTimer = window.setTimeout(() => {
    visible.value = false
  }, tip.level === 'critical' ? 30_000 : 8_000)
}

function close() {
  visible.value = false
  if (currentTip.value) store.dismiss(currentTip.value.id)
  if (autoCloseTimer !== null) clearTimeout(autoCloseTimer)
}

function onView() {
  if (currentTip.value) {
    if (currentTip.value.action_url) {
      window.location.href = currentTip.value.action_url
    }
    if (currentTip.value) store.markActed(currentTip.value.id)
  }
  visible.value = false
}

function onChat() {
  const tip = currentTip.value
  if (!tip?.action_query) {
    visible.value = false
    return
  }
  // ★ P0 FIX (2026-10-21, bug #tip-query-not-consumed-when-on-chat):
  //   原实现 dispatchEvent('smart-tip-chat') 是死代码, ChatView 完全没有监听,
  //   点 toast 的"分析"按钮毫无反应. 改为真正的路由跳转.
  //   ctx (结构化 alert_id) 走 route state, 见 utils/tipChat.ts.
  const route = buildTipChatRoute(tip)
  if (route) {
    router.push(route)
  }
  store.markActed(tip.id)
  visible.value = false
}
</script>

<template>
  <Teleport to="body">
    <Transition name="toast">
      <div
        v-if="visible && currentTip"
        class="smart-tip-toast"
        :class="`smart-tip-toast--${currentTip.level}`"
      >
        <span class="smart-tip-toast__icon">{{ TYPE_ICONS[currentTip.type] }}</span>
        <div class="smart-tip-toast__body">
          <div class="smart-tip-toast__title">{{ currentTip.title }}</div>
          <div v-if="currentTip.body" class="smart-tip-toast__text">{{ currentTip.body }}</div>
        </div>
        <div class="smart-tip-toast__actions">
          <button v-if="currentTip.action_query" class="btn btn--ghost" @click="onChat">💬 问 AI</button>
          <button v-if="currentTip.action_url" class="btn btn--primary" @click="onView">📋 查看</button>
          <button class="btn btn--icon" @click="close">✕</button>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.smart-tip-toast {
  position: fixed;
  top: 16px;
  right: 16px;
  z-index: 9999;
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 16px;
  background: var(--bg-card, #fff);
  border: 2px solid var(--border-default, #e5e7eb);
  border-radius: var(--radius-md, 8px);
  box-shadow: 0 8px 24px rgba(0,0,0,0.15);
  max-width: 480px;
}
.smart-tip-toast--critical {
  border-color: rgb(239, 68, 68);
  background: linear-gradient(135deg, rgba(239, 68, 68, 0.15), var(--bg-card, #fff));
  animation: pulse-bg 2s ease-in-out infinite;
}
.smart-tip-toast--high {
  border-color: rgb(245, 158, 11);
  background: linear-gradient(135deg, rgba(245, 158, 11, 0.12), var(--bg-card, #fff));
}
.smart-tip-toast--medium {
  border-color: rgb(59, 130, 246);
}
.smart-tip-toast__icon { font-size: 1.5rem; line-height: 1; }
.smart-tip-toast__body { flex: 1; }
.smart-tip-toast__title { font-size: 0.95rem; font-weight: 500; color: var(--text-primary); }
.smart-tip-toast__text {
  font-size: 0.8rem;
  color: var(--text-secondary);
  margin-top: 2px;
  overflow: hidden;
  text-overflow: ellipsis;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
}
.smart-tip-toast__actions {
  display: flex;
  gap: 6px;
  align-items: center;
}
.btn {
  padding: 4px 10px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm, 4px);
  background: transparent;
  color: var(--text-primary);
  font-size: 0.8rem;
  cursor: pointer;
}
.btn:hover { background: var(--bg-hover, rgba(0,0,0,0.05)); }
.btn--primary {
  background: var(--primary, #6366f1);
  color: #fff;
  border-color: var(--primary, #6366f1);
}
.btn--primary:hover { opacity: 0.9; }
.btn--icon {
  padding: 4px 8px;
  font-size: 0.9rem;
}

@keyframes pulse-bg {
  0%, 100% { box-shadow: 0 8px 24px rgba(239, 68, 68, 0.2); }
  50%      { box-shadow: 0 8px 24px rgba(239, 68, 68, 0.6); }
}
.toast-enter-active, .toast-leave-active { transition: all 0.25s ease; }
.toast-enter-from { transform: translateX(120%); opacity: 0; }
.toast-leave-to   { transform: translateX(120%); opacity: 0; }
</style>
