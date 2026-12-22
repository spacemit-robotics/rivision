<!--
  P0 FIX (2026-10-21, bug #tips-404-no-route):
    修复"查看全部 N 条 →"点击后 404 Not Found.
    加 /tips 路由 + 此视图, 把全部未读/已读 tips 列出, 支持分页 + 按 level 筛选.

  设计目标:
    - 完整列出全部 tips (突破 inbox 8 条上限)
    - 按 level 筛 (critical/high/medium/low/info)
    - 按 status 筛 (unread/read/dismissed)
    - 加载更多 (后端 /api/v1/tips 支持 offset)
    - 点击单条 → 触发原始 action (navigate URL or chat preset)
-->
<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useRouter } from 'vue-router'
import { storeToRefs } from 'pinia'
import { useTipsStore } from '@/stores/tips'
import type { SmartTip, SmartTipLevel, SmartTipStatus } from '@/types/smartTip'
// ★ P0 FIX (2026-10-21): tip → chat 入口参数统一构造
import { buildTipChatRoute } from '@/utils/tipChat'

const router = useRouter()
const store = useTipsStore()
const { sorted, loading, hasMore, total } = storeToRefs(store)

const LEVEL_ICONS: Record<SmartTipLevel, string> = {
  critical: '🚨',
  high: '⚠️',
  medium: '📌',
  low: 'ℹ️',
  info: '💬',
}

const LEVEL_LABEL: Record<SmartTipLevel, string> = {
  critical: '紧急',
  high: '高',
  medium: '中',
  low: '低',
  info: '信息',
}

// 筛选
type LevelFilter = SmartTipLevel | 'all'
type StatusFilter = SmartTipStatus | 'all'
const levelFilter = ref<LevelFilter>('all')
const statusFilter = ref<StatusFilter>('all')

const filteredTips = computed(() => {
  let list = sorted.value
  if (levelFilter.value !== 'all') {
    list = list.filter((t) => t.level === levelFilter.value)
  }
  if (statusFilter.value !== 'all') {
    list = list.filter((t) => t.status === statusFilter.value)
  }
  return list
})

// 单条点击 → 按原始 action 路由
// ★ P0 FIX (2026-10-21): 复用 buildTipChatRoute, 与侧栏/AppLayout 行为一致
//   (ctx 走 route state, 避免 LLM 抽不到 alert_id)
function onTipClick(tip: SmartTip) {
  store.markRead(tip.id)
  if (tip.action_url) {
    if (tip.action_url.startsWith('/')) {
      router.push(tip.action_url)
    } else {
      window.location.href = tip.action_url
    }
  } else if (tip.action_query) {
    const route = buildTipChatRoute(tip)
    if (route) router.push(route)
  }
}

function timeStr(ts: number): string {
  const d = new Date(ts * 1000)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

function title(tip: SmartTip): string {
  const name = tip.payload?.camera_name || tip.payload?.camera_id || tip.title || ''
  if (name) return `${LEVEL_LABEL[tip.level]} · ${name}`
  return tip.title || LEVEL_LABEL[tip.level] || '提示'
}

async function onLoadMore() {
  await store.loadMore(false)
}

async function onRefresh() {
  await store.loadHistory(false, true)
}

onMounted(() => {
  store.loadHistory(false, true)
})
</script>

<template>
  <div class="tips-view">
    <div class="tips-view__header">
      <button class="tips-view__back" @click="router.push('/chat')">
        ← 返回
      </button>
      <h2 class="tips-view__title">
        智能提示
        <span v-if="total" class="tips-view__count">共 {{ total }} 条</span>
      </h2>
      <button class="tips-view__refresh" :disabled="loading" @click="onRefresh">
        {{ loading ? '加载中...' : '刷新' }}
      </button>
    </div>

    <div class="tips-view__filters">
      <div class="filter-row">
        <span class="filter-label">级别:</span>
        <button
          v-for="opt in (['all','critical','high','medium','low','info'] as const)"
          :key="opt"
          class="filter-chip"
          :class="{ 'filter-chip--active': levelFilter === opt }"
          @click="levelFilter = opt"
        >
          {{ opt === 'all' ? '全部' : (LEVEL_ICONS[opt] + ' ' + LEVEL_LABEL[opt]) }}
        </button>
      </div>
      <div class="filter-row">
        <span class="filter-label">状态:</span>
        <button
          v-for="opt in (['all','unread','read','dismissed'] as const)"
          :key="opt"
          class="filter-chip"
          :class="{ 'filter-chip--active': statusFilter === opt }"
          @click="statusFilter = opt"
        >
          {{ ({ all: '全部', unread: '未读', read: '已读', dismissed: '已忽略' } as const)[opt] }}
        </button>
      </div>
    </div>

    <div v-if="loading && filteredTips.length === 0" class="tips-view__empty">
      加载中...
    </div>
    <div v-else-if="filteredTips.length === 0" class="tips-view__empty">
      当前筛选无提示
    </div>

    <ul v-else class="tips-list">
      <li
        v-for="tip in filteredTips"
        :key="tip.id"
        class="tips-list__item"
        :class="{
          [`tips-list__item--${tip.level}`]: true,
          'tips-list__item--unread': tip.status === 'unread',
        }"
        @click="onTipClick(tip)"
      >
        <span class="tips-list__icon">{{ LEVEL_ICONS[tip.level] }}</span>
        <div class="tips-list__body">
          <div class="tips-list__title">{{ title(tip) }}</div>
          <div v-if="tip.payload?.description || tip.body" class="tips-list__desc">
            {{ tip.payload?.description || tip.body }}
          </div>
        </div>
        <span class="tips-list__time">{{ timeStr(tip.created_at) }}</span>
      </li>
    </ul>

    <div v-if="hasMore" class="tips-view__more">
      <button :disabled="loading" @click="onLoadMore" class="tips-view__more-btn">
        {{ loading ? '加载中...' : '加载更多' }}
      </button>
    </div>
    <div v-else-if="filteredTips.length > 0" class="tips-view__end">
      — 已加载全部 {{ filteredTips.length }} 条 —
    </div>
  </div>
</template>

<style scoped>
.tips-view {
  max-width: 880px;
  margin: 0 auto;
  padding: 24px 20px;
  color: var(--text-primary, #111);
}
.tips-view__header {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 16px;
}
.tips-view__back {
  background: transparent;
  border: 1px solid var(--border, #ddd);
  padding: 6px 10px;
  border-radius: 4px;
  cursor: pointer;
  font-size: 13px;
  color: var(--text-secondary, #555);
}
.tips-view__back:hover { background: var(--bg-muted, rgba(0,0,0,0.04)); }
.tips-view__title {
  flex: 1;
  font-size: 18px;
  font-weight: 600;
  margin: 0;
  display: flex;
  align-items: center;
  gap: 10px;
}
.tips-view__count {
  font-size: 12px;
  color: var(--text-muted, #888);
  font-weight: 400;
}
.tips-view__refresh {
  background: var(--primary, #6366f1);
  color: #fff;
  border: none;
  padding: 6px 14px;
  border-radius: 4px;
  cursor: pointer;
  font-size: 13px;
}
.tips-view__refresh:disabled { opacity: 0.5; cursor: not-allowed; }

.tips-view__filters {
  background: var(--bg-secondary, rgba(0,0,0,0.02));
  padding: 12px;
  border-radius: 6px;
  margin-bottom: 16px;
}
.filter-row {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  margin-bottom: 8px;
}
.filter-row:last-child { margin-bottom: 0; }
.filter-label {
  font-size: 12px;
  color: var(--text-muted, #888);
  margin-right: 4px;
}
.filter-chip {
  border: 1px solid var(--border, #ddd);
  background: transparent;
  padding: 4px 10px;
  border-radius: 12px;
  font-size: 12px;
  cursor: pointer;
  color: var(--text-secondary, #555);
}
.filter-chip--active {
  background: var(--primary, #6366f1);
  color: #fff;
  border-color: var(--primary, #6366f1);
}

.tips-list {
  list-style: none;
  padding: 0;
  margin: 0;
}
.tips-list__item {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 12px 14px;
  border-bottom: 1px solid var(--border, #eee);
  cursor: pointer;
  transition: background 0.12s;
  border-left: 3px solid transparent;
}
.tips-list__item:hover { background: var(--bg-muted, rgba(0,0,0,0.03)); }
.tips-list__item--unread { background: var(--bg-secondary, rgba(99,102,241,0.04)); }
.tips-list__item--critical { border-left-color: rgb(239, 68, 68); }
.tips-list__item--high     { border-left-color: rgb(245, 158, 11); }
.tips-list__item--medium   { border-left-color: rgb(59, 130, 246); }
.tips-list__item--low      { border-left-color: var(--text-muted, #999); }
.tips-list__item--info     { border-left-color: transparent; }
.tips-list__icon { font-size: 18px; flex-shrink: 0; line-height: 1.4; }
.tips-list__body { flex: 1; min-width: 0; }
.tips-list__title { font-size: 14px; font-weight: 500; margin-bottom: 2px; }
.tips-list__item--unread .tips-list__title { font-weight: 600; }
.tips-list__desc {
  font-size: 12px;
  color: var(--text-secondary, #555);
  overflow: hidden;
  text-overflow: ellipsis;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
}
.tips-list__time {
  font-size: 11px;
  color: var(--text-muted, #888);
  flex-shrink: 0;
  white-space: nowrap;
}

.tips-view__empty {
  text-align: center;
  padding: 60px 0;
  color: var(--text-muted, #888);
  font-size: 13px;
}

.tips-view__more {
  text-align: center;
  padding: 16px 0;
}
.tips-view__more-btn {
  background: transparent;
  border: 1px solid var(--border, #ddd);
  padding: 8px 24px;
  border-radius: 4px;
  cursor: pointer;
  font-size: 13px;
  color: var(--text-secondary, #555);
}
.tips-view__more-btn:hover { background: var(--bg-muted, rgba(0,0,0,0.03)); }
.tips-view__more-btn:disabled { opacity: 0.5; cursor: not-allowed; }

.tips-view__end {
  text-align: center;
  padding: 16px 0;
  font-size: 12px;
  color: var(--text-muted, #888);
}
</style>
