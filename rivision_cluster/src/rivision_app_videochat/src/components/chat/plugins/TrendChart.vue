<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import type { TrendPayload } from '@/types/plugin'
import { useECharts, createLineChartOptions, createBarChartOptions } from '@/composables/useECharts'

interface Props {
  data: TrendPayload
  height?: string
}

const props = withDefaults(defineProps<Props>(), {
  height: '300px',
})

const emit = defineEmits<{
  (e: 'dataPointClick', value: { label: string; value: number }): void
}>()

const chartContainer = ref<HTMLElement | null>(null)

// Determine chart type based on data
const chartType = computed(() => {
  if (!props.data?.values || props.data.values.length === 0) return 'line'
  
  const hasMultipleSeries = props.data.values.some(v => 
    typeof v.value === 'object' && v.value !== null
  )
  
  return hasMultipleSeries ? 'bar' : 'line'
})

// Get metric display name
const metricDisplayName = computed(() => {
  const metricNames: Record<string, string> = {
    detection_count: '检测数量',
    alert_count: '告警数量',
    person_count: '人员数量',
    vehicle_count: '车辆数量',
  }
  return metricNames[props.data?.metric || ''] || '数据趋势'
})

// Get group by display name
const groupByDisplayName = computed(() => {
  const groupNames: Record<string, string> = {
    hour: '小时',
    day: '天',
    camera: '摄像头',
    object_type: '对象类型',
  }
  return groupNames[props.data?.group_by || ''] || ''
})

// Prepare chart data
const chartData = computed(() => {
  if (!props.data?.values || props.data.values.length === 0) {
    return createLineChartOptions('', [], [{ name: '', data: [] }])
  }

  const values = props.data.values
  const labels = values.map(v => v.label)
  
  if (chartType.value === 'line') {
    const seriesData = values.map(v => v.value as number)
    return createLineChartOptions(
      `${metricDisplayName.value} (按${groupByDisplayName.value})`,
      labels,
      [{ name: metricDisplayName.value, data: seriesData }]
    )
  } else {
    const seriesData = values.map(v => v.value as number)
    return createBarChartOptions(
      `${metricDisplayName.value} (按${groupByDisplayName.value})`,
      labels,
      [{ name: metricDisplayName.value, data: seriesData }]
    )
  }
})

const chartOptions = ref<Record<string, any>>(chartData.value)

watch(chartData, (newData) => {
  chartOptions.value = newData
}, { deep: true })

// Initialize ECharts
const { chartInstance, isReady } = useECharts(chartContainer, chartOptions)

// Handle data point click
const handleDataPointClick = (params: any) => {
  if (params.name !== undefined && props.data?.values?.[params.dataIndex]) {
    const value = props.data.values[params.dataIndex]
    emit('dataPointClick', { label: value.label, value: value.value as number })
  }
}

// Attach click handler when chart is ready
watch(isReady, (ready) => {
  if (ready && chartInstance.value) {
    chartInstance.value.on('click', handleDataPointClick)
  }
})
</script>

<template>
  <div class="trend-chart">
    <!-- Header -->
    <div class="trend-chart__header">
      <h3 class="trend-chart__title">📈 {{ metricDisplayName }} 趋势</h3>
      <span class="trend-chart__subtitle">按 {{ groupByDisplayName }} 分组</span>
    </div>

    <!-- Chart Container -->
    <div
      ref="chartContainer"
      class="trend-chart__container"
      :style="{ height }"
    />

    <!-- Empty State -->
    <div v-if="!data?.values?.length" class="trend-chart__empty">
      暂无趋势数据
    </div>
  </div>
</template>

<style scoped>
.trend-chart {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.trend-chart__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}

.trend-chart__title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
}

.trend-chart__subtitle {
  font-size: 0.85rem;
  color: var(--text-muted);
}

.trend-chart__container {
  width: 100%;
  min-height: 200px;
}

.trend-chart__empty {
  display: flex;
  align-items: center;
  justify-content: center;
  height: 200px;
  color: var(--text-muted);
  font-size: 0.9rem;
}
</style>
