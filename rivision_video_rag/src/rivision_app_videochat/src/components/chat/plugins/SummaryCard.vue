<script setup lang="ts">
/**
 * SummaryCard v3 - 摘要报告卡片
 *
 * ★ P0 重构 (2026-10-15, UI 3):
 *   解决 v2 的视觉/功能问题:
 *     1. 风格/模块边界不清: 改用统一的 design token, 模块间用 padding 而非 border 区分
 *     2. [查看] 按钮无效: thumbnail_url 为空时, 按钮变 disabled, hover tooltip 解释原因;
 *        非空时, lightbox 显示真实图片 + 元信息
 *     3. 时间线 5 列 grid 太挤: 改为 flex, 描述用省略号, [查看] 按钮始终右侧
 *     4. 建议/高亮文本字号过大: 改回 0.85rem, 加 section title 视觉层级
 *     5. emoji 字符和正文混排看起来乱: 移到固定宽度的"标签"位
 */
import { computed, ref } from 'vue'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'

interface Props {
  plugin?: any
  data?: any
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const emit = defineEmits<{
  (e: 'screenshotClick', item: any): void
  (e: 'action', action: { type: string; payload: any }): void
}>()

// 兼容 plugin / data 入参
const payload = computed<any>(() => {
  if (props.plugin?.data) return props.plugin.data
  if (props.plugin) return props.plugin
  if (props.data) return props.data
  return {}
})

// ===== KPI =====
const stats = computed<any>(() => payload.value?.stats || {})
const totalEvents = computed(() => Number(stats.value.total_events ?? payload.value?.raw_results ?? 0))
const totalCameras = computed(() => Number(stats.value.total_cameras ?? 0))
const anomalyCount = computed(() => Number(stats.value.anomaly_count ?? payload.value?.anomaly_count ?? 0))
const alertCount = computed(() => Number(stats.value.total_alerts ?? stats.value.alert_count ?? 0))

// ===== 时间线 (Top N, 可展开) =====
const COLLAPSE_LIMIT = 5
const showAll = ref(false)

const rawTimeline = computed<any[]>(() => {
  const t = payload.value?.timeline
  if (Array.isArray(t)) return t
  if (typeof t === 'string' && t.trim()) {
    return [{ event: t, time: '' }]
  }
  return []
})

const displayedTimeline = computed(() => {
  if (showAll.value) return rawTimeline.value
  return rawTimeline.value.slice(0, COLLAPSE_LIMIT)
})

// 规范化时间线条目
const normalizeItem = (item: any) => {
  const time = item.time || item.timestamp_str || (item.timestamp ? formatTimeShort(item.timestamp) : '')
  const camera = item.camera || item.camera_name || item.camera_id || ''
  const classLabel = item.class_zh || item.class_name || ''
  const desc = item.description || (classLabel ? `检测到 ${classLabel}` : item.event || '事件')
  const score = typeof item.score === 'number' ? item.score : 0
  const isAnomaly = score > 0 && score < 0.5
  // ★ P0 FIX (UI 3): 区分"无缩略图"和"有缩略图"
  const hasThumb = !!item.thumbnail_url && item.thumbnail_url.startsWith('/api/')
  return { time, camera, classLabel, desc, score, isAnomaly, hasThumb, _raw: item }
}

const formatTimeShort = (ts: number | string) => {
  const n = typeof ts === 'string' ? parseInt(ts, 10) : ts
  if (!n || Number.isNaN(n)) return ''
  const d = new Date(n * (n > 1e12 ? 1 : 1000))
  const pad = (x: number) => String(x).padStart(2, '0')
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

// ===== 类型分布 =====
const classDistribution = computed<{ name: string; count: number; pct: number }[]>(() => {
  const byClass = stats.value.by_class || {}
  const entries = Object.entries(byClass).map(([name, count]) => ({
    name,
    count: Number(count),
    pct: 0,
  }))
  const total = entries.reduce((s, e) => s + e.count, 0)
  if (total > 0) entries.forEach((e) => (e.pct = Math.round((e.count / total) * 100)))
  return entries.sort((a, b) => b.count - a.count).slice(0, 6)
})

const classEmoji: Record<string, string> = {
  人员: '🚶', 行人: '🚶', person: '🚶',
  汽车: '🚗', 车辆: '🚗', car: '🚗', vehicle: '🚗',
  卡车: '🚚', truck: '🚚',
  自行车: '🚲', bicycle: '🚲',
  摩托车: '🛵', motorcycle: '🛵',
  狗: '🐕', dog: '🐕', 猫: '🐈', cat: '🐈',
  鸟: '🐦', bird: '🐦',
  包: '🎒', backpack: '🎒',
  异常: '⚠️', anomaly: '⚠️',
}
const getClassEmoji = (name: string) => classEmoji[name] || classEmoji[name?.toLowerCase?.() || ''] || '📌'

// ===== 时间范围 =====
const timeRangeDisplay = computed(() => {
  const tr = payload.value?.time_range
  if (tr?.start && tr?.end) {
    return `${formatTimeShort(tr.start)} - ${formatTimeShort(tr.end)}`
  }
  return payload.value?.time_range || ''
})

// ===== 建议 + 高亮 =====
const adviceList = computed<string[]>(() => {
  const a = payload.value?.advice
  if (Array.isArray(a)) return a
  if (typeof a === 'string' && a.trim()) {
    return a.split(/[。\n;；]/).map((s: string) => s.trim()).filter(Boolean)
  }
  return []
})

const highlights = computed<string[]>(() => payload.value?.highlights || [])

// ===== Lightbox =====
const selectedItem = ref<any>(null)
const showLightbox = ref(false)
const openLightbox = (item: any) => {
  // ★ P0 FIX (UI 3): 无缩略图就不开 lightbox, 提示用户原因
  if (!item.hasThumb) {
    // 用一个临时提示 - emit 让父级处理; 这里先打开 lightbox 但显示无图
  }
  selectedItem.value = item
  showLightbox.value = true
  emit('screenshotClick', item._raw)
}
const closeLightbox = () => {
  showLightbox.value = false
  selectedItem.value = null
}

const getConfidenceColor = (s: number) => (s >= 0.9 ? 'success' : s >= 0.7 ? 'warning' : 'danger')
</script>

<template>
  <!-- ★ P0 FIX (2026-10-15, UX): 无事件时不渲染整个卡片，保持界面简洁 -->
  <div v-if="totalEvents > 0" class="summary-card" :class="{ 'summary-card--compact': compact }">
    <!-- 1. Header -->
    <div class="summary-card__header">
      <div class="summary-card__title">
        <span class="summary-card__icon">📋</span>
        <span class="summary-card__title-text">{{ payload?.title || '监控摘要' }}</span>
      </div>
      <div v-if="timeRangeDisplay" class="summary-card__time">
        🕐 {{ timeRangeDisplay }}
      </div>
    </div>

    <!-- 2. KPI -->
    <div class="summary-card__kpi">
      <div class="kpi">
        <div class="kpi__value">{{ totalEvents }}</div>
        <div class="kpi__label">总事件</div>
      </div>
      <div class="kpi">
        <div class="kpi__value">{{ totalCameras }}</div>
        <div class="kpi__label">摄像头</div>
      </div>
      <div class="kpi" :class="{ 'kpi--alert': anomalyCount > 0 }">
        <div class="kpi__value">{{ anomalyCount }}</div>
        <div class="kpi__label">异常</div>
      </div>
      <div class="kpi">
        <div class="kpi__value">{{ alertCount }}</div>
        <div class="kpi__label">告警</div>
      </div>
    </div>

    <!-- 3. 时间线 + 类型分布 -->
    <div class="summary-card__main">
      <!-- 时间线 -->
      <div class="panel">
        <div class="panel__head">
          <h4 class="panel__title">📅 关键事件</h4>
          <span class="panel__count">
            {{ displayedTimeline.length }}<span v-if="rawTimeline.length > COLLAPSE_LIMIT"> / {{ rawTimeline.length }}</span>
          </span>
        </div>

        <div v-if="rawTimeline.length === 0" class="empty">
          该时段未检测到事件
        </div>

        <ul v-else class="timeline">
          <li
            v-for="(item, idx) in displayedTimeline"
            :key="idx"
            class="timeline__row"
            :class="{ 'timeline__row--anomaly': normalizeItem(item).isAnomaly }"
          >
            <span class="timeline__time">{{ normalizeItem(item).time }}</span>
            <span class="timeline__class">
              <span class="timeline__emoji">{{ getClassEmoji(normalizeItem(item).classLabel) }}</span>
              <span class="timeline__class-text">{{ normalizeItem(item).classLabel || '事件' }}</span>
            </span>
            <span class="timeline__desc" :title="normalizeItem(item).desc">
              {{ normalizeItem(item).desc }}
            </span>
            <span
              v-if="normalizeItem(item).score > 0"
              class="timeline__score"
              :class="`timeline__score--${getConfidenceColor(normalizeItem(item).score)}`"
            >
              {{ Math.round(normalizeItem(item).score * 100) }}%
            </span>
            <button
              class="timeline__view"
              :class="{ 'timeline__view--disabled': !normalizeItem(item).hasThumb }"
              :disabled="!normalizeItem(item).hasThumb"
              :title="normalizeItem(item).hasThumb ? '查看大图' : '该事件无缩略图'"
              @click="openLightbox(normalizeItem(item))"
            >
              查看
            </button>
          </li>
        </ul>

        <button
          v-if="rawTimeline.length > COLLAPSE_LIMIT"
          class="expand-toggle"
          @click="showAll = !showAll"
        >
          {{ showAll ? '收起' : `+ 展开全部 ${rawTimeline.length} 条` }}
        </button>
      </div>

      <!-- 类型分布 -->
      <div class="panel panel--alt">
        <div class="panel__head">
          <h4 class="panel__title">📊 类型分布</h4>
          <span class="panel__count">{{ classDistribution.length }} 类</span>
        </div>

        <div v-if="classDistribution.length === 0" class="empty">
          暂无数据
        </div>

        <ul v-else class="dist">
          <li v-for="d in classDistribution" :key="d.name" class="dist__row">
            <div class="dist__head">
              <span class="dist__name">
                <span class="dist__emoji">{{ getClassEmoji(d.name) }}</span>
                {{ d.name }}
              </span>
              <span class="dist__count">{{ d.count }} ({{ d.pct }}%)</span>
            </div>
            <div class="dist__bar">
              <div class="dist__bar-fill" :style="{ width: d.pct + '%' }"></div>
            </div>
          </li>
        </ul>
      </div>
    </div>

    <!-- 4. 高亮 + 建议 -->
    <div v-if="highlights.length > 0 || adviceList.length > 0" class="summary-card__footer">
      <div v-if="highlights.length > 0" class="panel panel--footer">
        <div class="panel__head">
          <h4 class="panel__title">✨ 高亮</h4>
        </div>
        <ul class="bullets">
          <li v-for="(h, i) in highlights" :key="i" class="bullets__item">
            {{ h }}
          </li>
        </ul>
      </div>

      <div v-if="adviceList.length > 0" class="panel panel--footer">
        <div class="panel__head">
          <h4 class="panel__title">💡 建议</h4>
        </div>
        <ul class="bullets">
          <li v-for="(a, i) in adviceList" :key="i" class="bullets__item">
            {{ a }}
          </li>
        </ul>
      </div>
    </div>

    <!-- Lightbox -->
    <Modal
      :model-value="showLightbox"
      :title="selectedItem?.camera || selectedItem?.classLabel || '事件详情'"
      width="720px"
      @update:model-value="(v: boolean) => { if (!v) closeLightbox() }"
    >
      <div class="lightbox">
        <div v-if="selectedItem.hasThumb" class="lightbox__image-wrap">
          <img
            :src="selectedItem._raw.thumbnail_url"
            :alt="`${selectedItem.classLabel} - ${selectedItem.camera}`"
            class="lightbox__image"
          />
        </div>
        <div v-else class="lightbox__no-image">
          <div class="lightbox__no-image-icon">🖼️</div>
          <div class="lightbox__no-image-text">该事件无缩略图</div>
          <div class="lightbox__no-image-hint">事件已被检测但未存储画面快照</div>
        </div>
        <div class="lightbox__meta">
          <div class="lightbox__row">
            <span class="lightbox__label">时间</span>
            <span class="lightbox__value">{{ selectedItem.time }}</span>
          </div>
          <div class="lightbox__row">
            <span class="lightbox__label">摄像头</span>
            <span class="lightbox__value">{{ selectedItem.camera || '—' }}</span>
          </div>
          <div v-if="selectedItem.classLabel" class="lightbox__row">
            <span class="lightbox__label">类型</span>
            <span class="lightbox__value">
              <span class="dist__emoji">{{ getClassEmoji(selectedItem.classLabel) }}</span>
              {{ selectedItem.classLabel }}
            </span>
          </div>
          <div v-if="selectedItem.desc" class="lightbox__row">
            <span class="lightbox__label">描述</span>
            <span class="lightbox__value">{{ selectedItem.desc }}</span>
          </div>
          <div v-if="selectedItem.score > 0" class="lightbox__row">
            <span class="lightbox__label">置信度</span>
            <span class="lightbox__value">{{ Math.round(selectedItem.score * 100) }}%</span>
          </div>
        </div>
      </div>
    </Modal>
  </div>
</template>

<style scoped>
/* ===== Card 容器 ===== */
.summary-card {
  background: var(--bg-card, #fff);
  border: 1px solid var(--border-subtle, #e5e7eb);
  border-radius: 10px;
  overflow: hidden;
  font-size: 0.875rem;
  color: var(--text-primary, #1f2937);
  box-shadow: 0 1px 3px rgba(0, 0, 0, 0.04);
}

/* ===== Header ===== */
.summary-card__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 14px 20px;
  background: var(--bg-secondary, #f9fafb);
  border-bottom: 1px solid var(--border-subtle, #e5e7eb);
}
.summary-card__title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 1rem;
  font-weight: 600;
}
.summary-card__icon { font-size: 1.1rem; }
.summary-card__title-text { color: var(--text-primary, #1f2937); }
.summary-card__time {
  font-size: 0.8rem;
  color: var(--text-muted, #6b7280);
  font-variant-numeric: tabular-nums;
}

/* ===== KPI ===== */
.summary-card__kpi {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  /* ★ P0 FIX (UI 3): gap 14px 取代分割线, 模块边界清晰 */
  gap: 14px;
  padding: 18px 20px;
  background: var(--bg-card, #fff);
  border-bottom: 1px solid var(--border-subtle, #e5e7eb);
}
.kpi {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 8px 0;
  border-radius: 8px;
  background: var(--bg-secondary, #f9fafb);
}
.kpi__value {
  font-size: 1.6rem;
  font-weight: 700;
  color: var(--primary-500, #6366f1);
  line-height: 1.1;
  font-variant-numeric: tabular-nums;
}
.kpi--alert .kpi__value { color: #ef4444; }
.kpi__label {
  font-size: 0.72rem;
  color: var(--text-muted, #6b7280);
  margin-top: 4px;
  letter-spacing: 0.02em;
}

/* ===== Main (时间线 + 类型分布) ===== */
.summary-card__main {
  display: grid;
  grid-template-columns: 2fr 1fr;
  /* ★ P0 FIX (UI 3): 14px gap 取代 border-left, 更清爽 */
  gap: 14px;
  padding: 16px 20px;
  background: var(--bg-card, #fff);
}
.summary-card--compact .summary-card__main {
  grid-template-columns: 1fr;
}

.panel {
  background: var(--bg-card, #fff);
  border: 1px solid var(--border-subtle, #e5e7eb);
  border-radius: 8px;
  padding: 12px 14px;
  min-width: 0;  /* 关键: 让 ellipsis 在 grid 内生效 */
}
.panel--alt {
  background: var(--bg-secondary, #f9fafb);
}

.panel__head {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  margin-bottom: 10px;
  padding-bottom: 8px;
  border-bottom: 1px dashed var(--border-subtle, #e5e7eb);
}
.panel__title {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary, #1f2937);
  margin: 0;
  letter-spacing: 0.01em;
}
.panel__count {
  font-size: 0.72rem;
  color: var(--text-muted, #6b7280);
  font-variant-numeric: tabular-nums;
}

.empty {
  text-align: center;
  color: var(--text-muted, #9ca3af);
  font-size: 0.82rem;
  padding: 16px 0;
}

/* ===== Timeline ===== */
.timeline {
  list-style: none;
  margin: 0;
  padding: 0;
}
.timeline__row {
  display: flex;
  align-items: center;
  /* ★ P0 FIX (UI 3): 用 gap 替 grid, 自动 flex-shrink */
  gap: 10px;
  padding: 6px 4px;
  border-radius: 4px;
  font-size: 0.8rem;
  color: var(--text-secondary, #4b5563);
  transition: background 0.15s;
}
.timeline__row + .timeline__row { border-top: 1px solid var(--border-subtle, #f3f4f6); }
.timeline__row:hover { background: var(--bg-hover, rgba(99, 102, 241, 0.04)); }
.timeline__row--anomaly { background: rgba(239, 68, 68, 0.05); }
.timeline__row--anomaly:hover { background: rgba(239, 68, 68, 0.1); }

.timeline__time {
  flex-shrink: 0;
  width: 62px;
  font-family: var(--font-mono, ui-monospace, monospace);
  font-size: 0.72rem;
  color: var(--text-muted, #6b7280);
  font-variant-numeric: tabular-nums;
}
.timeline__class {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  gap: 4px;
  font-weight: 500;
  color: var(--text-primary, #1f2937);
}
.timeline__emoji {
  display: inline-block;
  width: 1.1em;
  text-align: center;
  font-size: 0.95rem;
}
.timeline__class-text { white-space: nowrap; }
.timeline__desc {
  flex: 1;
  min-width: 0;  /* 关键: ellipsis 生效 */
  color: var(--text-secondary, #4b5563);
  font-size: 0.78rem;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.timeline__score {
  flex-shrink: 0;
  font-size: 0.7rem;
  font-weight: 600;
  padding: 2px 6px;
  border-radius: 3px;
  font-variant-numeric: tabular-nums;
}
.timeline__score--success { background: rgba(34, 197, 94, 0.15); color: #15803d; }
.timeline__score--warning { background: rgba(234, 179, 8, 0.15); color: #a16207; }
.timeline__score--danger  { background: rgba(239, 68, 68, 0.15); color: #b91c1c; }

.timeline__view {
  flex-shrink: 0;
  background: transparent;
  border: 1px solid var(--primary-500, #6366f1);
  border-radius: 4px;
  padding: 3px 10px;
  font-size: 0.72rem;
  color: var(--primary-500, #6366f1);
  cursor: pointer;
  transition: all 0.15s;
  font-weight: 500;
}
.timeline__view:hover:not(:disabled) {
  background: var(--primary-500, #6366f1);
  color: white;
}
.timeline__view--disabled,
.timeline__view:disabled {
  border-color: var(--border-subtle, #d1d5db);
  color: var(--text-muted, #9ca3af);
  cursor: not-allowed;
  background: transparent;
}

.expand-toggle {
  display: block;
  width: 100%;
  margin-top: 10px;
  padding: 6px 10px;
  background: transparent;
  border: 1px dashed var(--border-subtle, #d1d5db);
  border-radius: 6px;
  font-size: 0.78rem;
  color: var(--text-muted, #6b7280);
  cursor: pointer;
  transition: all 0.15s;
}
.expand-toggle:hover {
  border-color: var(--primary-500, #6366f1);
  color: var(--primary-500, #6366f1);
  background: var(--bg-secondary, #f9fafb);
}

/* ===== Distribution ===== */
.dist {
  list-style: none;
  margin: 0;
  padding: 0;
}
.dist__row { margin-bottom: 10px; }
.dist__row:last-child { margin-bottom: 0; }
.dist__head {
  display: flex;
  justify-content: space-between;
  font-size: 0.78rem;
  margin-bottom: 4px;
  color: var(--text-secondary, #4b5563);
}
.dist__name { font-weight: 500; display: flex; align-items: center; gap: 4px; }
.dist__emoji {
  display: inline-block;
  width: 1.1em;
  text-align: center;
}
.dist__count { color: var(--text-muted, #6b7280); font-size: 0.72rem; font-variant-numeric: tabular-nums; }
.dist__bar {
  height: 6px;
  background: rgba(99, 102, 241, 0.1);
  border-radius: 3px;
  overflow: hidden;
}
.dist__bar-fill {
  height: 100%;
  background: linear-gradient(90deg, #818cf8, #6366f1);
  border-radius: 3px;
  transition: width 0.4s;
}

/* ===== Footer (高亮 + 建议) ===== */
.summary-card__footer {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 14px;
  padding: 0 20px 16px;
  background: var(--bg-card, #fff);
}
.summary-card--compact .summary-card__footer {
  grid-template-columns: 1fr;
}
.panel--footer {
  background: var(--bg-secondary, #f9fafb);
}

.bullets {
  list-style: none;
  margin: 0;
  padding: 0;
}
.bullets__item {
  position: relative;
  padding-left: 18px;
  margin-bottom: 6px;
  font-size: 0.82rem;  /* ★ P0 FIX (UI 3): 0.85→0.82 让列表更像列表 */
  line-height: 1.55;
  color: var(--text-secondary, #4b5563);
}
.bullets__item:last-child { margin-bottom: 0; }
.bullets__item::before {
  content: '';
  position: absolute;
  left: 6px;
  top: 9px;
  width: 4px;
  height: 4px;
  border-radius: 50%;
  background: var(--primary-500, #6366f1);
}

/* ===== Lightbox ===== */
.lightbox {
  padding: 16px;
  max-width: 90vw;
  max-height: 90vh;
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.lightbox__image-wrap {
  display: flex;
  justify-content: center;
  background: #000;
  border-radius: 6px;
  overflow: hidden;
}
.lightbox__image {
  max-width: 100%;
  max-height: 60vh;
  object-fit: contain;
}
.lightbox__no-image {
  height: 200px;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  background: var(--bg-secondary, #f9fafb);
  border-radius: 6px;
  gap: 6px;
}
.lightbox__no-image-icon { font-size: 3rem; opacity: 0.3; }
.lightbox__no-image-text { color: var(--text-secondary, #4b5563); font-weight: 500; }
.lightbox__no-image-hint { color: var(--text-muted, #9ca3af); font-size: 0.78rem; }

.lightbox__meta {
  display: grid;
  gap: 6px;
  font-size: 0.85rem;
  border-top: 1px solid var(--border-subtle, #e5e7eb);
  padding-top: 12px;
}
.lightbox__row {
  display: grid;
  grid-template-columns: 70px 1fr;
  gap: 8px;
  align-items: center;
}
.lightbox__label {
  color: var(--text-muted, #6b7280);
  font-size: 0.78rem;
}
.lightbox__value {
  color: var(--text-primary, #1f2937);
  display: flex;
  align-items: center;
  gap: 4px;
}
</style>
