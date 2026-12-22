<script setup lang="ts">
// =============================================================================
// AlertListCard - alert_list plugin 容器 (P0 FIX 2026-10-21, bug #alert-list-no-card)
// =============================================================================
// 客观依据 / 为什么需要这个文件:
//   后端 manage_alert(action=query) emit 的 data 事件是:
//     { type: "alert_list", data: { alerts: [23 条], total: 23, by_level: {...}, ... } }
//   而 pluginRegistry 把 "alert_list" 注册到了 AlertCard —— AlertCard 是**单条**卡片
//   (props.alert: Alert), 且 PluginRenderer 只传 :plugin, 不传 :alert.
//   结果: 用户提问"查询最近告警", 后端确实返回 23 条告警, 前端却一张卡都渲染不出来,
//         界面只剩 LLM 的 markdown 摘要 "过去 1 小时共 23 条告警…".
//
//   修复: 本组件作为列表容器, 负责:
//     1) 从 plugin 里取到 alerts[] (兼容 plugin.alerts / plugin.data.alerts / plugin.payload.alerts)
//     2) 渲染统计头部 (总数 / level 分布 / 折叠数)
//     3) v-for 逐条渲染 AlertCard
//     4) 把 AlertCard 的 action 事件冒泡给 PluginRenderer → chat store
// =============================================================================
import { computed } from 'vue'
import AlertCard from './AlertCard.vue'

interface Props {
  /** PluginRenderer 传入的整个 plugin 对象 (可能是 {type,data:{...}} 或平铺的 {...}) */
  plugin?: any
  compact?: boolean
  isLastConv?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
  isLastConv: false,
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// ★ 三层兼容取值: 后端历史上有过 3 种 payload 形状
//   1) { type, data: { alerts } }        ← NewDataEvent 当前格式 (chat_stream.go → component_delta)
//   2) { type, payload: { alerts } }     ← 部分旧 agent
//   3) { type, alerts }                  ← 理想平铺 (AlertGroupCard 就是按这个读的)
const data = computed<any>(() => {
  const p = props.plugin
  if (!p) return {}
  return p.data ?? p.payload ?? p
})

const alerts = computed<any[]>(() => {
  const list = data.value?.alerts
  return Array.isArray(list) ? list : []
})

const total = computed<number>(() => data.value?.total ?? alerts.value.length)
const displayed = computed<number>(() => data.value?.displayed ?? alerts.value.length)
const totalAll = computed<number>(() => data.value?.total_all ?? 0)
const hiddenCount = computed<number>(() => {
  // 优先用后端算好的 hidden_count, 否则用 total - displayed
  const hc = data.value?.hidden_count
  if (typeof hc === 'number') return hc
  return Math.max(0, total.value - displayed.value)
})
const hasMore = computed<boolean>(() => !!data.value?.has_more)
const groupingApplied = computed<boolean>(() => !!data.value?.grouping_applied)
const groupCount = computed<number>(() => data.value?.group_count ?? 0)

const byLevel = computed<Record<string, number>>(() => data.value?.by_level ?? {})

// ★ P0 根治 (2026-10-21): 等级顺序从单一权威源取, 不再硬编码.
//   历史 levelOrder 漏了 warning (DB 里有 566 条), 导致警告等级不出现在统计头部.
import { ALERT_LEVELS } from '@/constants/alertLevel'
const levelOrder = ALERT_LEVELS as unknown as string[]

const levelStats = computed(() => {
  return levelOrder
    .filter((lv) => (byLevel.value[lv] ?? 0) > 0)
    .map((lv) => ({ level: lv, count: byLevel.value[lv] }))
})

const levelLabel: Record<string, string> = {
  critical: '紧急',
  high: '高',
  medium: '中',
  low: '低',
  info: '信息',
  warning: '警告',
}

const timeWindowStr = computed(() => {
  const s = data.value?.time_start
  const e = data.value?.time_end
  if (!s || !e) return ''
  const fmt = (ts: number) =>
    new Date(ts * 1000).toLocaleString('zh-CN', {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
    })
  return `${fmt(s)} ~ ${fmt(e)}`
})

// 空态: 后端查到了但当前时间窗内无可展示条目
const isEmpty = computed(() => alerts.value.length === 0)

// AlertCard 的 action 冒泡 (确认/升级/推送/忽略)
const onCardAction = (action: { type: string; payload: any }) => {
  emit('action', action)
}
</script>

<template>
  <div class="alert-list" :class="{ 'alert-list--compact': compact }">
    <!-- 统计头部 -->
    <div v-if="!isEmpty" class="alert-list__summary">
      <div class="alert-list__summary-top">
        <span class="alert-list__count">
          {{ displayed }}<span v-if="hiddenCount > 0" class="alert-list__count-sub">/{{ total }}</span>
        </span>
        <span class="alert-list__count-label">条告警</span>
        <span v-if="timeWindowStr" class="alert-list__window">🕐 {{ timeWindowStr }}</span>
      </div>

      <!-- level 分布 -->
      <div v-if="levelStats.length > 0" class="alert-list__levels">
        <span
          v-for="s in levelStats"
          :key="s.level"
          class="alert-list__level-chip"
          :class="`alert-list__level-chip--${s.level}`"
        >
          {{ levelLabel[s.level] || s.level }} {{ s.count }}
        </span>
      </div>

      <!-- 归并/折叠提示 -->
      <div v-if="hiddenCount > 0 || groupingApplied || hasMore" class="alert-list__meta">
        <span v-if="groupingApplied && groupCount > 0">
          🔁 已归并 {{ groupCount }} 组重复告警
        </span>
        <span v-if="hiddenCount > 0">另有 {{ hiddenCount }} 条已折叠</span>
        <span v-if="totalAll > total">全库累计 {{ totalAll }} 条</span>
      </div>
    </div>

    <!-- 空态 -->
    <div v-else class="alert-list__empty">
      <span class="alert-list__empty-icon">📭</span>
      <span class="alert-list__empty-text">
        当前时间窗口内没有可展示的告警
        <template v-if="timeWindowStr">（{{ timeWindowStr }}）</template>
      </span>
    </div>

    <!-- 卡片列表 -->
    <div v-if="!isEmpty" class="alert-list__items">
      <AlertCard
        v-for="(al, i) in alerts"
        :key="al.id || al.group_id || `${al.camera_id}-${al.timestamp}-${i}`"
        :alert="al"
        :index="i"
        :compact="compact"
        @action="onCardAction"
      />
    </div>
  </div>
</template>

<style scoped>
.alert-list {
  width: 100%;
  max-width: 100%;
  min-width: 0;
}

/* ── 统计头部 ── */
.alert-list__summary {
  margin-bottom: 12px;
  padding: 12px 16px;
  background: var(--bg-secondary, rgba(99, 102, 241, 0.06));
  border: 1px solid var(--border-color, rgba(99, 102, 241, 0.18));
  border-radius: var(--radius-md, 8px);
}

.alert-list__summary-top {
  display: flex;
  align-items: baseline;
  gap: 8px;
  flex-wrap: wrap;
}

.alert-list__count {
  font-size: 28px;
  font-weight: 700;
  color: var(--primary-600, #6366f1);
  line-height: 1;
}

.alert-list__count-sub {
  font-size: 16px;
  color: var(--text-secondary, #94a3b8);
}

.alert-list__count-label {
  font-size: 14px;
  color: var(--text-secondary, #64748b);
}

.alert-list__window {
  margin-left: auto;
  font-size: 12px;
  color: var(--text-tertiary, #94a3b8);
}

.alert-list__levels {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 10px;
}

.alert-list__level-chip {
  padding: 2px 8px;
  font-size: 12px;
  font-weight: 500;
  border-radius: 999px;
  border: 1px solid transparent;
}

.alert-list__level-chip--critical,
.alert-list__level-chip--high {
  color: #dc2626;
  background: rgba(239, 68, 68, 0.12);
  border-color: rgba(239, 68, 68, 0.3);
}
.alert-list__level-chip--medium {
  color: #d97706;
  background: rgba(245, 158, 11, 0.12);
  border-color: rgba(245, 158, 11, 0.3);
}
.alert-list__level-chip--low,
.alert-list__level-chip--info,
.alert-list__level-chip--warning {
  color: #2563eb;
  background: rgba(59, 130, 246, 0.1);
  border-color: rgba(59, 130, 246, 0.25);
}

.alert-list__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-top: 8px;
  font-size: 12px;
  color: var(--text-tertiary, #94a3b8);
}

/* ── 空态 ── */
.alert-list__empty {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 20px 16px;
  color: var(--text-secondary, #94a3b8);
  font-size: 14px;
  background: var(--bg-secondary, rgba(148, 163, 184, 0.06));
  border: 1px dashed var(--border-color, rgba(148, 163, 184, 0.3));
  border-radius: var(--radius-md, 8px);
}

.alert-list__empty-icon {
  font-size: 20px;
}

/* ── 卡片网格 ── */
.alert-list {
  /* ★ FIX (2026-10-21): 明确不撑破父容器宽度.
     之前 grid 在侧栏布局下算出过多列, 卡片被压到 ~380px 以下,
     标题/描述/按钮挤成多行错乱. minmax 下限 + min-width:0 兜底. */
  max-width: 100%;
  overflow-x: hidden;
}

.alert-list__items {
  display: grid;
  /* 下限抬到 460px: 一张卡片要放下 "标题 + VLM 描述 + 4 个操作按钮" 的最小可读宽度 */
  grid-template-columns: repeat(auto-fill, minmax(min(460px, 100%), 1fr));
  gap: 12px;
  width: 100%;
}

/* grid 子项默认 min-width:auto, 会被长文本撑破列宽 — 必须显式归零 */
.alert-list__items > * {
  min-width: 0;
}

.alert-list--compact .alert-list__items {
  grid-template-columns: 1fr;
}

/* 窄屏降级为单列 */
@media (max-width: 1100px) {
  .alert-list__items {
    grid-template-columns: 1fr;
  }
  .alert-list__window {
    margin-left: 0;
    width: 100%;
  }
}
</style>