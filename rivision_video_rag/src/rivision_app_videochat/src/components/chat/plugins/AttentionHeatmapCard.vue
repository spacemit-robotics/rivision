<script setup lang="ts">
/**
 * AttentionHeatmapCard - 关注热力图卡片 (S-D, 2026-10-28)
 *
 * 为什么必须是专用组件 (而不是 DataCard):
 *   heatmap 的 payload 里, `hotspots` 是 [{x, y, intensity, count, label}],
 *   其中 x/y 是**归一化坐标** (0..1), 不是文本 —— 通用表格渲染出来是
 *   无意义的数字, 用户看不出"画面哪个位置热".
 *   专用 canvas 才能把坐标还原成空间分布.
 *
 * 数据来源 (S7 修复后):
 *   - hotspots: 真实 bbox 中心点 8×8 网格 occupancy
 *   - peak_hours: 真实按小时聚合
 *   - spatial_available / temporal_available: 明确标记该维度是否可用
 *   - 无数据时**不编造**, 显示"暂无数据"并保留 note.
 *
 * ★ 契约 (后端 heatmap.go 注释):
 *   sample_size (空间样本数, 上限 2000) 与 peak_hours 的 count (全类别检测数)
 *   **统计口径不同** —— 前者是 person 类的 bbox 采样, 后者是该摄像头全部检测.
 *   因此 UI 必须分别标注, 不能让用户误以为二者可相加.
 */
import { computed, onMounted, ref, watch, nextTick } from 'vue'

interface Hotspot {
  x: number
  y: number
  intensity: number
  count: number
  label: string
}

interface HourCount {
  hour: string
  count: number
}

interface Props {
  plugin?: any
  data?: any
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const payload = computed<any>(() => {
  if (props.plugin?.data) return props.plugin.data
  if (props.plugin?.payload) return props.plugin.payload
  if (props.plugin) return props.plugin
  if (props.data) return props.data
  return {}
})

const hotspots = computed<Hotspot[]>(() => {
  const raw = payload.value?.hotspots
  return Array.isArray(raw) ? (raw as Hotspot[]) : []
})
const peakHours = computed<HourCount[]>(() => {
  const raw = payload.value?.peak_hours
  return Array.isArray(raw) ? (raw as HourCount[]) : []
})
const sampleSize = computed<number>(() => Number(payload.value?.sample_size ?? 0))
const spatialAvailable = computed<boolean>(() => payload.value?.spatial_available === true)
const temporalAvailable = computed<boolean>(() => payload.value?.temporal_available === true)
const cameraId = computed<string>(() => payload.value?.camera_id ?? '')
const cameraName = computed<string>(() => payload.value?.camera_name ?? '')
const note = computed<string>(() => payload.value?.note ?? '')

const canvas = ref<HTMLCanvasElement | null>(null)

function draw() {
  const el = canvas.value
  if (!el) return
  const ctx = el.getContext('2d')
  if (!ctx) return

  const w = el.width
  const h = el.height
  ctx.clearRect(0, 0, w, h)

  // 背景网格 (8×8, 与后端 HeatmapGrid 一致)
  ctx.strokeStyle = 'rgba(128,128,128,0.18)'
  ctx.lineWidth = 1
  for (let i = 1; i < 8; i++) {
    const gx = (w / 8) * i
    const gy = (h / 8) * i
    ctx.beginPath(); ctx.moveTo(gx, 0); ctx.lineTo(gx, h); ctx.stroke()
    ctx.beginPath(); ctx.moveTo(0, gy); ctx.lineTo(w, gy); ctx.stroke()
  }

  // 热点: 径向渐变, 半径随强度
  for (const spot of hotspots.value) {
    const x = spot.x * w
    const y = spot.y * h
    const radius = 24 + spot.intensity * 46
    const grad = ctx.createRadialGradient(x, y, 0, x, y, radius)
    const alpha = Math.min(0.85, 0.25 + spot.intensity * 0.6)
    grad.addColorStop(0, `rgba(255, 92, 0, ${alpha})`)
    grad.addColorStop(0.5, `rgba(255, 170, 0, ${alpha * 0.5})`)
    grad.addColorStop(1, 'rgba(255, 200, 0, 0)')
    ctx.fillStyle = grad
    ctx.beginPath(); ctx.arc(x, y, radius, 0, Math.PI * 2); ctx.fill()
  }
}

onMounted(async () => {
  await nextTick()
  draw()
})
watch(() => payload.value, async () => {
  await nextTick()
  draw()
}, { deep: true })
</script>

<template>
  <div class="heatmap-card" :class="{ 'heatmap-card--compact': compact }">
    <header class="heatmap-card__header">
      <span class="heatmap-card__title">📊 关注热力图</span>
      <span v-if="cameraName || cameraId" class="heatmap-card__camera">
        {{ cameraName || cameraId }}
      </span>
    </header>

    <!-- 空间维度 -->
    <section class="heatmap-card__section">
      <div class="heatmap-card__label">
        空间分布
        <span class="heatmap-card__meta">
          {{ spatialAvailable ? `${sampleSize} 个采样目标（人）` : '暂无数据' }}
        </span>
      </div>
      <canvas
        v-if="spatialAvailable && hotspots.length"
        ref="canvas"
        class="heatmap-card__canvas"
        width="640"
        height="360"
      />
      <div v-else class="heatmap-card__empty">该时段内没有可用于空间分布的目标检测数据</div>
    </section>

    <!-- 时间维度 -->
    <section class="heatmap-card__section">
      <div class="heatmap-card__label">
        时间分布
        <span class="heatmap-card__meta">
          {{ temporalAvailable ? '按小时聚合（与空间维度同为「人」类检测）' : '暂无数据' }}
        </span>
      </div>
      <ul v-if="temporalAvailable && peakHours.length" class="heatmap-card__hours">
        <li v-for="h in peakHours" :key="h.hour" class="heatmap-card__hour">
          <span class="heatmap-card__hour-label">{{ h.hour }}</span>
          <span class="heatmap-card__hour-count">{{ h.count }}</span>
        </li>
      </ul>
      <div v-else class="heatmap-card__empty">该时段内没有可用的按小时聚合数据</div>
    </section>

    <!-- 热点明细 -->
    <section v-if="!compact && spatialAvailable && hotspots.length" class="heatmap-card__section">
      <div class="heatmap-card__label">热点明细</div>
      <table class="heatmap-card__table">
        <thead>
          <tr><th>位置</th><th>坐标</th><th>占比</th><th>次数</th></tr>
        </thead>
        <tbody>
          <tr v-for="(s, i) in hotspots" :key="i">
            <td>{{ s.label }}</td>
            <td>({{ s.x.toFixed(3) }}, {{ s.y.toFixed(3) }})</td>
            <td>{{ (s.intensity * 100).toFixed(1) }}%</td>
            <td>{{ s.count }}</td>
          </tr>
        </tbody>
      </table>
    </section>

    <footer v-if="note" class="heatmap-card__note">说明：{{ note }}</footer>
  </div>
</template>

<style scoped>
.heatmap-card {
  display: flex;
  flex-direction: column;
  gap: 14px;
  padding: 14px 16px;
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-lg);
}

.heatmap-card--compact { padding: 8px 12px; gap: 8px; }

.heatmap-card__header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.heatmap-card__title { font-size: 0.95rem; font-weight: 600; color: var(--text-primary); }
.heatmap-card__camera { font-size: 0.78rem; color: var(--text-secondary); }

.heatmap-card__section { display: flex; flex-direction: column; gap: 8px; }

.heatmap-card__label {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  font-size: 0.82rem;
  font-weight: 600;
  color: var(--text-secondary);
}

.heatmap-card__meta { font-size: 0.72rem; font-weight: 400; color: var(--text-tertiary); }

.heatmap-card__canvas {
  width: 100%;
  height: auto;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.heatmap-card__empty { font-size: 0.8rem; color: var(--text-tertiary); padding: 10px 0; }

.heatmap-card__hours { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 4px; }

.heatmap-card__hour {
  display: flex;
  justify-content: space-between;
  font-size: 0.8rem;
  color: var(--text-primary);
  padding: 3px 0;
  border-bottom: 1px dashed var(--border-default);
}

.heatmap-card__hour-count { font-variant-numeric: tabular-nums; color: var(--text-secondary); }

.heatmap-card__table { width: 100%; border-collapse: collapse; font-size: 0.78rem; }
.heatmap-card__table th, .heatmap-card__table td {
  padding: 4px 8px; text-align: left;
  border-bottom: 1px solid var(--border-default); color: var(--text-primary);
}
.heatmap-card__table th { color: var(--text-secondary); font-size: 0.72rem; }

.heatmap-card__note { font-size: 0.75rem; color: var(--text-tertiary); }
</style>
