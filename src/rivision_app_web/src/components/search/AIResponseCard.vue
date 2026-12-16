/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/AIResponseCard.vue
 * @Brief     :    Structured RAG response - summary / anomaly / advisory
 *                 report with structured timeline, stats, advice,
 *                 **structured follow-up chips** and action buttons.
 *
 * @History:
 *    2026-08-13 重新设计追问入口: 引入 quickFollowups 字段,
 *                提供 3-4 个明确的追问模板 (例如 "再深入 / 时间筛选 /
 *                同类比对 / 异常聚焦"), 用户点击即发送。
 *                增加 isStructuredJson 渲染路径, 当 timeline 仍含
 *                未剥干净的 JSON 片段时, 切到结构化视图避免再显示 JSON。
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface FollowupChip {
  label: string
  icon?: string
  /** 直接发送的 query (如 "今天 9 点到 11 点发生了什么") */
  query: string
}

interface StructuredStats {
  [category: string]: number
}

interface ResponseData {
  reportType: 'summary' | 'anomaly' | 'advisory' | 'general'
  subtitle: string
  events?: Array<{ time: string; text: string; alert?: boolean; tag?: string }>
  advice?: string
  actions?: Array<{ label: string; primary?: boolean; action: string }>
  suggestions?: string[]
  /** 2026-08-13 新增: 显式追问模板 (优于 suggestions 模糊匹配) */
  quickFollowups?: FollowupChip[]
  /** 2026-08-13 新增: LLM 生成的分类统计 */
  stats?: StructuredStats
  /** 2026-08-13 新增: LLM 生成的亮点 */
  highlights?: string[]
  /** 2026-08-13 新增: 时间范围元数据 (e.g. "最近 24 小时") */
  timeRange?: string
}

const props = defineProps<{
  data: ResponseData
}>()

const emit = defineEmits<{
  (e: 'actionClick', action: string): void
  (e: 'followupClick', query: string): void
}>()

const getIcon = (type: string) => {
  switch (type) {
    case 'summary': return '📋'
    case 'anomaly': return '⚠️'
    case 'advisory': return '💡'
    default: return '🤖'
  }
}

const getIconClass = (type: string) => {
  switch (type) {
    case 'anomaly': return 'warning'
    case 'advisory': return 'success'
    default: return ''
  }
}

const getTitle = (type: string) => {
  switch (type) {
    case 'summary': return '视频摘要报告'
    case 'anomaly': return '异常检测报告'
    case 'advisory': return '优化建议报告'
    default: return 'AI 分析结果'
  }
}

/**
 * 检测 event.text 是否含 JSON 片段
 * 当 LLM 把整段 JSON 错误塞进 timeline -> 我们切到 structured JSON view
 */
const isStructuredJsonEvent = (text: string): boolean => {
  if (!text) return false
  return /\{[\s\S]*?"timeline"[\s\S]*?\}/.test(text) || text.trim().startsWith('```json')
}

/**
 * 从 LLM 嵌套 JSON 中提取 timeline 字段 (后端 sanitizeTimeline 已做,
 * 这里兜底, 防止跨版本不一致)
 */
const extractTimelineFromNested = (text: string): string => {
  const m = /"timeline"\s*:\s*"((?:[^"\\]|\\.)*)"/.exec(text)
  return m ? m[1].replace(/\\n/g, '\n').replace(/\\"/g, '"') : text
}

/**
 * 主文本块: 处理 timeline 含 JSON 的情况
 */
const mainTimeline = computed(() => {
  if (!props.data.events?.length) return ''
  const first = props.data.events[0]
  if (isStructuredJsonEvent(first.text)) {
    return extractTimelineFromNested(first.text)
  }
  return first.text
})

const isStructured = computed(() =>
  props.data.events?.some(e => isStructuredJsonEvent(e.text)) ?? false
)

/**
 * 兜底追问: 如果后端没传 quickFollowups, 根据 reportType 生成默认追问模板
 */
const effectiveFollowups = computed<FollowupChip[]>(() => {
  if (props.data.quickFollowups?.length) return props.data.quickFollowups
  // 兜底: 按 reportType 给一组追问模板
  const followups: Record<string, FollowupChip[]> = {
    summary: [
      { icon: '📅', label: '最近 1 小时', query: '最近 1 小时发生了什么' },
      { icon: '🌙', label: '只看昨晚', query: '昨天 22:00-23:59 发生了什么' },
      { icon: '📊', label: '按类别看', query: '把今天的事件按类别分组' },
      { icon: '🔍', label: '查看原数据', query: '今天所有的检测记录' }
    ],
    anomaly: [
      { icon: '⏰', label: '今天的异常', query: '今天有哪些异常事件' },
      { icon: '👤', label: '陌生人', query: '今天出现了哪些陌生人' },
      { icon: '🚗', label: '车辆异常', query: '今天有没有车辆异常' },
      { icon: '📋', label: '查看告警', query: '查看当前未处理的告警' }
    ],
    advisory: [
      { icon: '🚶', label: '人流高峰', query: '今天几点人流量最多' },
      { icon: '📈', label: '本周趋势', query: '本周事件趋势如何' },
      { icon: '🎯', label: '重点关注', query: '下周最该关注什么' }
    ],
    general: [
      { icon: '📅', label: '今天', query: '今天发生了什么' },
      { icon: '📆', label: '昨天', query: '昨天发生了什么' },
      { icon: '⚠️', label: '异常', query: '有没有异常' }
    ]
  }
  return followups[props.data.reportType] ?? followups.general
})

/**
 * 渲染 LLM highlights (排除含 JSON 噪声的条目)
 */
const cleanHighlights = computed(() => {
  if (!props.data.highlights?.length) return []
  return props.data.highlights.filter(h => h && !/^[\s\{\}\[\]]*$/.test(h) && !isStructuredJsonEvent(h))
})

/**
 * 渲染 LLM stats: 转成 "人员 2 · 汽车 1" 形式
 */
const statsText = computed(() => {
  if (!props.data.stats) return ''
  return Object.entries(props.data.stats)
    .filter(([k, v]) => k && typeof v === 'number')
    .map(([k, v]) => `${k} ${v}`)
    .join(' · ')
})
</script>

<template>
  <div class="ai-response-card">
    <!-- Header -->
    <div class="response-header">
      <div class="header-icon" :class="getIconClass(data.reportType)">
        {{ getIcon(data.reportType) }}
      </div>
      <div class="header-text">
        <div class="header-title">{{ getTitle(data.reportType) }}</div>
        <div class="header-subtitle">
          {{ data.subtitle }}
          <span v-if="data.timeRange" class="time-range-badge">{{ data.timeRange }}</span>
        </div>
      </div>
    </div>

    <!-- Body -->
    <div class="response-body">
      <!--
        === 主摘要区 (timeline) ===
        当 LLM 错误地把 JSON 塞进 timeline (Qwen 0.6B 偶发),
        isStructured=true 时切到结构化分块视图, 不再显示原始 JSON 文本
      -->
      <section v-if="isStructured" class="structured-view">
        <div class="sv-section">
          <div class="sv-section-title">📋 时间线</div>
          <div class="sv-section-content">{{ mainTimeline || '(LLM 未生成时间线，请查看下方数据)' }}</div>
        </div>
        <div v-if="cleanHighlights.length" class="sv-section">
          <div class="sv-section-title">🔆 亮点</div>
          <ul class="sv-list">
            <li v-for="(h, i) in cleanHighlights" :key="i">{{ h }}</li>
          </ul>
        </div>
        <div v-if="statsText" class="sv-section">
          <div class="sv-section-title">📊 分类统计</div>
          <div class="sv-stats">{{ statsText }}</div>
        </div>
        <div v-if="data.advice" class="sv-section">
          <div class="sv-section-title">💡 建议</div>
          <div class="sv-section-content">{{ data.advice }}</div>
        </div>
      </section>

      <!-- 普通 timeline / events 列表 -->
      <section v-else>
        <div v-if="data.events && data.events.length > 0" class="event-list">
          <div
            v-for="(event, index) in data.events"
            :key="index"
            class="event-item"
            :class="{ alert: event.alert }"
          >
            <span class="event-time">{{ event.time || '·' }}</span>
            <span class="event-text">{{ event.text }}</span>
            <span v-if="event.tag" class="event-tag">{{ event.tag }}</span>
          </div>
        </div>

        <div v-if="data.advice" class="advice-section">
          <div class="advice-header">💡 建议关注</div>
          <div class="advice-content">
            <template v-for="(line, index) in data.advice.split('\n')" :key="index">
              <p v-if="line.trim()">{{ line }}</p>
            </template>
          </div>
        </div>

        <!-- 统计/亮点小条 -->
        <div v-if="statsText || cleanHighlights.length" class="meta-row">
          <span v-if="statsText" class="meta-chip stats">{{ statsText }}</span>
          <span v-for="(h, i) in cleanHighlights" :key="i" class="meta-chip highlight">{{ h }}</span>
        </div>
      </section>

      <!--
        === 操作按钮区 ===
      -->
      <div v-if="data.actions && data.actions.length > 0" class="quick-actions">
        <button
          v-for="(action, index) in data.actions"
          :key="index"
          class="action-btn"
          :class="{ primary: action.primary }"
          @click="emit('actionClick', action.action)"
        >
          {{ action.label }}
        </button>
      </div>

      <!--
        === 快捷追问区 (核心改进) ===
        替代之前模糊的 suggestions chips, 这里提供明确语义:
        "你可以继续这样问"  — 每个 chip 点击即发送
      -->
      <div v-if="effectiveFollowups.length" class="followup-section">
        <div class="followup-header">
          <span class="followup-icon">💬</span>
          <span>你可以继续这样问</span>
        </div>
        <div class="followup-chips">
          <button
            v-for="(chip, index) in effectiveFollowups"
            :key="index"
            class="followup-chip"
            @click="emit('followupClick', chip.query)"
            :title="chip.query"
          >
            <span v-if="chip.icon" class="chip-icon">{{ chip.icon }}</span>
            <span class="chip-label">{{ chip.label }}</span>
          </button>
        </div>
      </div>

      <!-- 兼容老 suggestions (灰色 chip) -->
      <div v-if="data.suggestions && data.suggestions.length" class="suggest-list">
        <button
          v-for="(suggestion, index) in data.suggestions"
          :key="index"
          class="suggest-item"
          @click="emit('actionClick', 'suggest:' + suggestion)"
        >
          {{ suggestion }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.ai-response-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
  max-width: 600px;
}

.response-header {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 14px 18px;
  background: var(--bg-card-hover);
  border-bottom: 1px solid var(--border-subtle);
}

.header-icon {
  width: 28px;
  height: 28px;
  border-radius: var(--radius-sm);
  display: flex;
  align-items: center;
  justify-content: center;
  background: linear-gradient(135deg, var(--primary-500), #a855f7);
  font-size: 0.85rem;
  flex-shrink: 0;

  &.warning {
    background: linear-gradient(135deg, var(--warning), #e67e00);
  }

  &.success {
    background: linear-gradient(135deg, var(--success), #1fa032);
  }
}

.header-text {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.header-title {
  font-size: 0.9rem;
  font-weight: 600;
  color: var(--text-primary);
}

.header-subtitle {
  font-size: 0.75rem;
  color: var(--text-muted);
  display: flex;
  align-items: center;
  gap: 8px;
}

.time-range-badge {
  padding: 1px 8px;
  background: rgba(99, 102, 241, 0.12);
  border-radius: 10px;
  font-size: 0.7rem;
  color: var(--primary-400);
}

.response-body {
  padding: 16px;
}

// ====== Structured JSON fallback view ======
.structured-view {
  display: flex;
  flex-direction: column;
  gap: 12px;
  margin-bottom: 16px;
  padding: 12px;
  background: rgba(99, 102, 241, 0.04);
  border: 1px dashed rgba(99, 102, 241, 0.25);
  border-radius: var(--radius-md);
}

.sv-section {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.sv-section-title {
  font-size: 0.78rem;
  font-weight: 600;
  color: var(--text-secondary);
}

.sv-section-content {
  font-size: 0.85rem;
  color: var(--text-primary);
  line-height: 1.6;
  white-space: pre-wrap;
}

.sv-list {
  margin: 0;
  padding-left: 20px;
  font-size: 0.85rem;
  color: var(--text-primary);
  line-height: 1.6;
}

.sv-stats {
  font-size: 0.85rem;
  color: var(--primary-400);
  font-weight: 500;
}

// ====== Events ======
.event-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-bottom: 16px;
}

.event-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px 14px;
  background: var(--bg-card-hover);
  border-radius: var(--radius-md);
  font-size: 0.85rem;

  &.alert {
    background: rgba(245, 158, 11, 0.08);
    border: 1px solid rgba(245, 158, 11, 0.2);
  }
}

.event-time {
  font-size: 0.75rem;
  color: var(--text-muted);
  font-weight: 500;
  min-width: 44px;
}

.event-text {
  flex: 1;
  line-height: 1.5;
}

.event-tag {
  font-size: 0.65rem;
  padding: 2px 8px;
  border-radius: 10px;
  font-weight: 500;
  background: var(--warning);
  color: #000;
}

// ====== Advice ======
.advice-section {
  padding: 12px;
  background: rgba(16, 185, 129, 0.08);
  border: 1px solid rgba(16, 185, 129, 0.2);
  border-radius: var(--radius-md);
  margin-bottom: 12px;
}

.advice-header {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--success);
  margin-bottom: 8px;
}

.advice-content {
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.6;

  p {
    margin: 0;
    &:not(:last-child) { margin-bottom: 4px; }
  }
}

// ====== Meta row (stats + highlights inline) ======
.meta-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 8px;
  margin-bottom: 12px;
}

.meta-chip {
  font-size: 0.72rem;
  padding: 3px 9px;
  border-radius: 10px;
  background: var(--bg-card-hover);
  color: var(--text-secondary);
  border: 1px solid var(--border-subtle);

  &.stats {
    background: rgba(99, 102, 241, 0.1);
    border-color: rgba(99, 102, 241, 0.3);
    color: var(--primary-400);
    font-weight: 500;
  }

  &.highlight {
    background: rgba(245, 158, 11, 0.08);
    border-color: rgba(245, 158, 11, 0.2);
  }
}

// ====== Quick actions ======
.quick-actions {
  display: flex;
  gap: 10px;
  margin-bottom: 12px;
}

.action-btn {
  flex: 1;
  padding: 10px 14px;
  border-radius: var(--radius-md);
  background: transparent;
  border: 1px solid var(--border-subtle);
  color: var(--text-secondary);
  font-size: 0.8rem;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.15s ease;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;

  &:hover {
    background: var(--bg-card-hover);
    border-color: var(--border-hover);
    color: var(--text-primary);
  }

  &.primary {
    background: rgba(99, 102, 241, 0.15);
    border-color: var(--primary-500);
    color: var(--primary-400);

    &:hover {
      background: var(--primary-500);
      color: white;
    }
  }
}

// ====== Followup chips (核心改进) ======
.followup-section {
  margin-top: 16px;
  padding: 12px;
  background: rgba(99, 102, 241, 0.04);
  border-radius: var(--radius-md);
  border: 1px solid rgba(99, 102, 241, 0.15);
}

.followup-header {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.78rem;
  color: var(--text-secondary);
  margin-bottom: 10px;
  font-weight: 500;
}

.followup-icon {
  font-size: 0.85rem;
}

.followup-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.followup-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 7px 12px;
  background: var(--bg-card);
  border: 1px solid rgba(99, 102, 241, 0.3);
  border-radius: 18px;
  color: var(--primary-400);
  font-size: 0.78rem;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    background: var(--primary-500);
    border-color: var(--primary-500);
    color: white;
    transform: translateY(-1px);
    box-shadow: 0 2px 8px rgba(99, 102, 241, 0.25);
  }

  .chip-icon {
    font-size: 0.85rem;
  }
}

// ====== Suggest (legacy) ======
.suggest-list {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 8px;
}

.suggest-item {
  padding: 6px 12px;
  background: var(--bg-card-hover);
  border: 1px solid var(--border-subtle);
  border-radius: 20px;
  color: var(--text-secondary);
  font-size: 0.75rem;
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    background: rgba(99, 102, 241, 0.1);
    border-color: var(--primary-500);
    color: var(--primary-400);
  }
}
</style>