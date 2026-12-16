<script setup lang="ts">
import { computed, ref } from 'vue'
import type { EfficiencyAnalysisPayload, TrendValue } from '@/types/plugin'
import { useECharts, createLineChartOptions, createBarChartOptions } from '@/composables/useECharts'
import Button from '@/components/ui/Button.vue'
import Tag from '@/components/ui/Tag.vue'

interface Props {
  data: EfficiencyAnalysisPayload
  height?: string
}

const props = withDefaults(defineProps<Props>(), {
  height: '300px',
})

const emit = defineEmits<{
  (e: 'viewStation', stationId: string): void
  (e: 'applySuggestion', suggestion: string): void
}>()

// Efficiency status based on rate
const efficiencyStatus = computed(() => {
  const rate = props.data.current_rate || 0
  if (rate >= 80) return { label: '优秀', color: 'success', icon: '🌟' }
  if (rate >= 60) return { label: '良好', color: 'info', icon: '👍' }
  if (rate >= 40) return { label: '一般', color: 'warning', icon: '⚠️' }
  return { label: '需改善', color: 'danger', icon: '🚨' }
})

// Compare to baseline
const baselineDiff = computed(() => {
  const current = props.data.current_rate || 0
  const baseline = props.data.baseline_rate || 0
  if (baseline === 0) return 0
  return current - baseline
})

const baselineDiffPercent = computed(() => {
  const baseline = props.data.baseline_rate || 0
  if (baseline === 0) return 0
  return (baselineDiff.value / baseline) * 100
})

const baselineTrend = computed(() => {
  if (baselineDiff.value > 0) return 'up'
  if (baselineDiff.value < 0) return 'down'
  return 'neutral'
})

// Chart data
const chartContainer = ref<HTMLElement | null>(null)

const chartData = computed(() => {
  if (!props.data.trend_data || props.data.trend_data.length === 0) {
    return createLineChartOptions('效率趋势', [], [{ name: '效率', data: [] }])
  }

  const labels = props.data.trend_data.map((v: TrendValue) => v.label)
  const values = props.data.trend_data.map((v: TrendValue) => v.value)

  return createLineChartOptions(
    `${props.data.station || '工位'} 效率趋势`,
    labels,
    [{ name: '效率 (%)', data: values }]
  )
})

const chartOptions = ref<Record<string, any>>(chartData.value)

// Initialize chart
const { chartInstance, isReady } = useECharts(chartContainer, chartOptions)

// Priority colors
const priorityConfig: Record<string, { color: string; bg: string; icon: string }> = {
  high: { color: 'danger', bg: 'rgba(239, 68, 68, 0.15)', icon: '🔴' },
  medium: { color: 'warning', bg: 'rgba(245, 158, 11, 0.15)', icon: '🟡' },
  low: { color: 'success', bg: 'rgba(34, 197, 94, 0.15)', icon: '🟢' },
}

const getPriorityConfig = (priority: string) => priorityConfig[priority] || priorityConfig.low

const handleViewStation = () => emit('viewStation', props.data.station_id || '')
const handleApplySuggestion = (suggestion: string) => emit('applySuggestion', suggestion)
</script>

<template>
  <div class="efficiency-card">
    <!-- Header -->
    <div class="efficiency-card__header">
      <div class="efficiency-card__title">
        <span>📊</span>
        <span>{{ data.station || '工位' }} 效率分析</span>
      </div>
      <div class="efficiency-card__status">
        <Tag :type="(efficiencyStatus.color as any)" size="small">
          {{ efficiencyStatus.icon }} {{ efficiencyStatus.label }}
        </Tag>
      </div>
    </div>

    <!-- Metrics Summary -->
    <div class="efficiency-card__metrics">
      <div class="efficiency-card__metric">
        <div class="efficiency-card__metric-label">当前效率</div>
        <div class="efficiency-card__metric-value">{{ data.current_rate?.toFixed(1) || 0 }}%</div>
      </div>
      <div class="efficiency-card__metric">
        <div class="efficiency-card__metric-label">基线效率</div>
        <div class="efficiency-card__metric-value">{{ data.baseline_rate?.toFixed(1) || 0 }}%</div>
      </div>
      <div class="efficiency-card__metric">
        <div class="efficiency-card__metric-label">差异</div>
        <div 
          class="efficiency-card__metric-value"
          :class="{
            'efficiency-card__metric-value--positive': baselineTrend === 'up',
            'efficiency-card__metric-value--negative': baselineTrend === 'down'
          }"
        >
          <span v-if="baselineTrend === 'up'">↑</span>
          <span v-else-if="baselineTrend === 'down'">↓</span>
          {{ baselineDiff >= 0 ? '+' : '' }}{{ baselineDiff.toFixed(1) }}%
        </div>
      </div>
    </div>

    <!-- Trend Chart -->
    <div v-if="data.trend_data && data.trend_data.length > 0" class="efficiency-card__chart">
      <div ref="chartContainer" class="efficiency-card__chart-container" :style="{ height }"></div>
    </div>

    <!-- Causes -->
    <div v-if="data.causes && data.causes.length > 0" class="efficiency-card__section">
      <div class="efficiency-card__section-header">
        <span>⚠️</span>
        <span>效率影响原因</span>
      </div>
      <ul class="efficiency-card__causes">
        <li v-for="(cause, index) in data.causes" :key="index" class="efficiency-card__cause">
          {{ cause }}
        </li>
      </ul>
    </div>

    <!-- Bottleneck Highlights -->
    <div v-if="data.bottlenecks && data.bottlenecks.length > 0" class="efficiency-card__section">
      <div class="efficiency-card__section-header">
        <span>🔍</span>
        <span>瓶颈分析</span>
      </div>
      <div class="efficiency-card__bottlenecks">
        <div 
          v-for="bottleneck in data.bottlenecks" 
          :key="bottleneck.workstation_id"
          class="efficiency-card__bottleneck"
        >
          <div class="efficiency-card__bottleneck-header">
            <span class="efficiency-card__bottleneck-name">{{ bottleneck.workstation_name || bottleneck.workstation_id }}</span>
            <Tag 
              v-if="bottleneck.severity" 
              :type="(getPriorityConfig(bottleneck.severity).color as any)" 
              size="small"
            >
              {{ getPriorityConfig(bottleneck.severity).icon }} {{ bottleneck.severity }}
            </Tag>
          </div>
          <div class="efficiency-card__bottleneck-details">
            <span>利用率: {{ bottleneck.utilization_rate?.toFixed(1) || 0 }}%</span>
            <span v-if="bottleneck.violations"> | 违规: {{ bottleneck.violations }}次</span>
          </div>
        </div>
      </div>
    </div>

    <!-- Optimization Suggestions -->
    <div v-if="data.suggestions && data.suggestions.length > 0" class="efficiency-card__section">
      <div class="efficiency-card__section-header">
        <span>💡</span>
        <span>优化建议</span>
      </div>
      <div class="efficiency-card__suggestions">
        <div 
          v-for="(suggestion, index) in data.suggestions" 
          :key="index"
          class="efficiency-card__suggestion"
        >
          <div class="efficiency-card__suggestion-header">
            <Tag
              v-if="suggestion.priority"
              :type="(getPriorityConfig(suggestion.priority).color as any)"
              size="small"
            >
              {{ getPriorityConfig(suggestion.priority).icon }} {{ suggestion.priority }}
            </Tag>
            <span v-if="suggestion.target" class="efficiency-card__suggestion-target">
              {{ suggestion.target }}
            </span>
          </div>
          <p class="efficiency-card__suggestion-issue">{{ suggestion.issue }}</p>
          <p class="efficiency-card__suggestion-text">{{ suggestion.suggestion }}</p>
          <Button
            variant="ghost"
            size="small"
            @click="handleApplySuggestion(suggestion.suggestion)"
          >
            应用建议
          </Button>
        </div>
      </div>
    </div>

    <!-- Footer Actions -->
    <div class="efficiency-card__footer">
      <Button variant="primary" size="small" @click="handleViewStation">
        查看工位详情
      </Button>
      <Button variant="ghost" size="small">
        导出报告
      </Button>
    </div>
  </div>
</template>

<style scoped>
.efficiency-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.efficiency-card__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px;
  border-bottom: 1px solid var(--border-subtle);
}

.efficiency-card__title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
}

.efficiency-card__status {
  display: flex;
  align-items: center;
  gap: 8px;
}

.efficiency-card__metrics {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 1px;
  background: var(--border-subtle);
  border-bottom: 1px solid var(--border-subtle);
}

.efficiency-card__metric {
  padding: 16px;
  background: var(--bg-card);
  text-align: center;
}

.efficiency-card__metric-label {
  font-size: 0.75rem;
  color: var(--text-muted);
  margin-bottom: 4px;
}

.efficiency-card__metric-value {
  font-size: 1.25rem;
  font-weight: 600;
  color: var(--text-primary);
}

.efficiency-card__metric-value--positive {
  color: var(--success);
}

.efficiency-card__metric-value--negative {
  color: var(--error);
}

.efficiency-card__chart {
  padding: 16px;
  border-bottom: 1px solid var(--border-subtle);
}

.efficiency-card__chart-container {
  width: 100%;
}

.efficiency-card__section {
  padding: 16px;
  border-bottom: 1px solid var(--border-subtle);
}

.efficiency-card__section:last-of-type {
  border-bottom: none;
}

.efficiency-card__section-header {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.9rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 12px;
}

.efficiency-card__causes {
  list-style: none;
  padding: 0;
  margin: 0;
}

.efficiency-card__cause {
  position: relative;
  padding-left: 16px;
  margin-bottom: 8px;
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.4;
}

.efficiency-card__cause::before {
  content: '•';
  position: absolute;
  left: 0;
  color: var(--warning);
}

.efficiency-card__bottlenecks {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.efficiency-card__bottleneck {
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.efficiency-card__bottleneck-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 4px;
}

.efficiency-card__bottleneck-name {
  font-size: 0.9rem;
  font-weight: 600;
  color: var(--text-primary);
}

.efficiency-card__bottleneck-details {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.efficiency-card__suggestions {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.efficiency-card__suggestion {
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.efficiency-card__suggestion-header {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
}

.efficiency-card__suggestion-target {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary);
}

.efficiency-card__suggestion-issue {
  font-size: 0.85rem;
  color: var(--text-secondary);
  margin-bottom: 4px;
}

.efficiency-card__suggestion-text {
  font-size: 0.85rem;
  color: var(--text-primary);
  font-weight: 500;
  margin-bottom: 8px;
}

.efficiency-card__footer {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  padding: 12px 16px;
  background: var(--bg-secondary);
  border-top: 1px solid var(--border-subtle);
}
</style>
