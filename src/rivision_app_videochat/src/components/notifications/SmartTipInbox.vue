<script setup lang="ts">
// =============================================================================
// P3-B (2026-10-16) 智能提示 - 侧栏收件箱 (极简版)
// 客观依据: 截图诊断显示, 智能提示与"最近对话"视觉密度相同 → 视觉混融.
//   原因: "最近对话"是用户主动操作, 需要完整信息; "智能提示"是系统通知,
//   绝大多数 (1-2 条 critical) 才重要, 其他 1 秒扫过 → 不应与对话同密度.
//
// 设计原则 (按权重):
//   1. 降权: 智能提示视觉密度 < 最近对话 (单行 vs 双行)
//   2. 极简: 紧急默认 2 条, 其余折叠 (header badge 显示总数)
//   3. 一致: 与"智能体"同样可折叠
//   4. 区分: 弱化背景 (浅灰), 让"最近对话"和"智能体"成为视觉主体
//
// 截图前 (复杂):
//   💬 紧急告警          •
//      陌生人滞留 8 分钟 · 📷 cam-0341 · 5分前
//   ⚠️ 高告警            •
//      翻越围栏检测 · 📷 cam-0225 · 30分前
//
// 截图后 (极简):
//   🚨 紧急告警 · cam-0341          •
//   ⚠️ 高告警 · cam-0225
//   [查看更多 3 条 →]
// =============================================================================
import { ref, computed, onMounted } from 'vue'
import { useTipsStore } from '@/stores/tips'
import type { SmartTip, SmartTipType, SmartTipLevel } from '@/types/smartTip'

const emit = defineEmits<{
  (e: 'navigate', url: string): void
  (e: 'tip-click', tip: SmartTip): void
}>()

const store = useTipsStore()

// ★ 2026-10-16: 默认折叠, 紧急时自动展开; 2 条默认上限
const COLLAPSED_LIMIT = 2
const expanded = ref(store.criticalUnread > 0) // 紧急未读 → 自动展开
const visibleTips = computed(() =>
  expanded.value ? store.sorted.slice(0, 8) : store.sorted.slice(0, COLLAPSED_LIMIT),
)
const hiddenCount = computed(() => Math.max(0, store.sorted.length - visibleTips.value.length))

const TYPE_ICONS: Record<SmartTipType, string> = {
  alert: '🚨',
  system: '⚙️',
  business: '📊',
  task: '✅',
  collab: '👥',
  learning: '🧠',
}

// ★ 2026-10-16: 标题紧凑化 - 优先显示摄像头名称而非编码
// 后端修复: Payload 增加了 camera_name (从 cameraDAO 查表, 不再只传 camera_id)
// 格式: "🚨 紧急 · 东门A" 或 "🚨 紧急 · cam-0341" (无 name 时降级到 id)
function compactTitle(tip: SmartTip): string {
  const name = tip.payload?.camera_name
  const id = tip.payload?.camera_id
  const label = name || id || ''
  if (!label) {
    // 无摄像头信息时, 用 type + level
    return `${TYPE_ICONS[tip.type] || '•'} ${tip.level === 'critical' ? '紧急' : tip.level === 'high' ? '高' : '提示'}`
  }
  return `${TYPE_ICONS[tip.type] || '•'} ${tip.level === 'critical' ? '紧急' : tip.level === 'high' ? '高' : '提示'} · ${label}`
}

function timeShort(ts: number): string {
  const diff = Date.now() / 1000 - ts
  if (diff < 60) return '刚刚'
  if (diff < 3600) return `${Math.floor(diff / 60)}分前`
  if (diff < 86400) return `${Math.floor(diff / 3600)}时前`
  return `${Math.floor(diff / 86400)}天前`
}

function onTipClick(tip: SmartTip) {
  store.markRead(tip.id)
  if (tip.action_url) {
    emit('navigate', tip.action_url)
  } else if (tip.action_query) {
    emit('tip-click', tip)
  }
}

function onToggleExpand() {
  expanded.value = !expanded.value
}

function onViewAll() {
  emit('navigate', '/tips')
}

onMounted(() => {
  // 首次进入拉历史
  if (Date.now() - store.lastFetchedAt > 60_000) {
    store.loadHistory(false)
  }
})
</script>

<template>
  <div class="smart-tip-inbox" :class="{ 'smart-tip-inbox--expanded': expanded }">
    <div class="smart-tip-inbox__header" @click="onToggleExpand">
      <span class="smart-tip-inbox__icon">🔔</span>
      <span class="smart-tip-inbox__title">智能提示</span>
      <span v-if="store.unreadCount > 0" class="smart-tip-inbox__badge">
        {{ store.unreadCount }}
      </span>
      <span
        v-if="store.sorted.length > COLLAPSED_LIMIT"
        class="smart-tip-inbox__toggle"
        :title="expanded ? '折叠' : '展开'"
      >{{ expanded ? '▴' : '▾' }}</span>
    </div>

    <div v-if="visibleTips.length === 0" class="smart-tip-inbox__empty">
      暂无提示
    </div>

    <div v-else class="smart-tip-inbox__list">
      <div
        v-for="tip in visibleTips"
        :key="tip.id"
        class="smart-tip-inbox__item"
        :class="{
          [`smart-tip-inbox__item--${tip.level}`]: true,
          'smart-tip-inbox__item--unread': tip.status === 'unread',
        }"
        @click="onTipClick(tip)"
      >
        <span class="smart-tip-inbox__text">{{ compactTitle(tip) }}</span>
        <span class="smart-tip-inbox__time">{{ timeShort(tip.created_at) }}</span>
      </div>

      <div
        v-if="hiddenCount > 0 && expanded"
        class="smart-tip-inbox__more"
        @click.stop="onViewAll"
      >查看全部 {{ store.sorted.length }} 条 →</div>

      <div
        v-else-if="hiddenCount > 0 && !expanded"
        class="smart-tip-inbox__more"
        @click.stop="onToggleExpand"
      >展开 {{ hiddenCount }} 条 →</div>
    </div>
  </div>
</template>

<style scoped>
/* ★ 2026-10-16 极简设计:
   - 弱化背景 (--v18-bg-muted), 视觉上与"最近对话"区分
   - 紧凑单行布局 (24px 高 vs 之前 56px)
   - 卡片化: 左 3px 色条 + 单行文字
   - unread: 背景深一点 (var(--primary) 5% 透明) */
.smart-tip-inbox {
  margin: 0 0 12px 0;
  padding: 0;
  background: var(--v18-bg-muted, rgba(0, 0, 0, 0.02));
  border-radius: var(--v18-radius-sm, 6px);
}
.smart-tip-inbox__header {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 8px 12px;
  font-size: 12px;
  font-weight: 500;
  color: var(--v18-text-muted);
  cursor: pointer;
  user-select: none;
}
.smart-tip-inbox__icon { font-size: 14px; }
.smart-tip-inbox__title { flex: 1; }
.smart-tip-inbox__badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 18px;
  height: 18px;
  padding: 0 6px;
  background: rgb(239, 68, 68);
  color: #fff;
  border-radius: 9px;
  font-size: 11px;
  font-weight: 600;
}
.smart-tip-inbox__toggle {
  font-size: 10px;
  color: var(--v18-text-muted);
  margin-left: 2px;
  width: 14px;
  text-align: center;
}
.smart-tip-inbox__empty {
  padding: 8px 12px 10px;
  font-size: 11px;
  color: var(--v18-text-muted);
  text-align: center;
  font-style: italic;
}
.smart-tip-inbox__list {
  display: flex;
  flex-direction: column;
  padding: 0 4px 4px;
}
/* ★ 极简 item: 单行 28px (vs 之前 56px) */
.smart-tip-inbox__item {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 8px;
  border-radius: 4px;
  cursor: pointer;
  transition: background 0.12s;
  border-left: 3px solid transparent;
  min-height: 24px;
}
.smart-tip-inbox__item:hover { background: rgba(0, 0, 0, 0.04); }
.smart-tip-inbox__item--unread { background: rgba(99, 102, 241, 0.06); }

.smart-tip-inbox__item--critical { border-left-color: rgb(239, 68, 68); }
.smart-tip-inbox__item--high     { border-left-color: rgb(245, 158, 11); }
.smart-tip-inbox__item--medium   { border-left-color: rgb(59, 130, 246); }
.smart-tip-inbox__item--low      { border-left-color: var(--v18-text-muted, #999); }
.smart-tip-inbox__item--info     { border-left-color: transparent; }

.smart-tip-inbox__text {
  flex: 1;
  font-size: 12px;
  color: var(--v18-text-primary, #111);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  line-height: 1.4;
}
.smart-tip-inbox__item--unread .smart-tip-inbox__text { font-weight: 500; }
.smart-tip-inbox__time {
  font-size: 10px;
  color: var(--v18-text-muted);
  flex-shrink: 0;
}
.smart-tip-inbox__more {
  padding: 4px 8px 2px;
  font-size: 11px;
  color: var(--primary, #6366f1);
  cursor: pointer;
  text-align: left;
}
.smart-tip-inbox__more:hover { text-decoration: underline; }
</style>
