/**
 * ECharts Composable
 * Easy chart rendering for Vue 3
 */

import { ref, onMounted, onUnmounted, watch, type Ref } from 'vue'
import * as echarts from 'echarts'

export interface UseEChartsOptions {
  renderer?: 'canvas' | 'svg'
  theme?: string | object
  initOptions?: echarts.EChartsInitOpts
}

export function useECharts(
  containerRef: Ref<HTMLElement | null>,
  options: Ref<echarts.EChartsCoreOption>,
  useOptions?: UseEChartsOptions
) {
  const chartInstance = ref<echarts.ECharts | null>(null)
  const isReady = ref(false)
  const isLoading = ref(false)

  const init = () => {
    if (!containerRef.value) return

    // Dispose existing chart
    if (chartInstance.value) {
      chartInstance.value.dispose()
    }

    // Create new chart instance
    chartInstance.value = echarts.init(
      containerRef.value,
      useOptions?.theme,
      {
        renderer: useOptions?.renderer || 'canvas',
        ...useOptions?.initOptions,
      }
    )

    // Set options
    if (options.value) {
      chartInstance.value.setOption(options.value, true)
    }

    isReady.value = true
  }

  const setOption = (newOptions: echarts.EChartsCoreOption, notMerge?: boolean) => {
    if (!chartInstance.value) return
    chartInstance.value.setOption(newOptions, notMerge ?? true)
  }

  const resize = () => {
    if (!chartInstance.value) return
    chartInstance.value.resize()
  }

  const dispose = () => {
    if (!chartInstance.value) return
    chartInstance.value.dispose()
    chartInstance.value = null
    isReady.value = false
  }

  const showLoading = (loadingOptions?: Record<string, any>) => {
    if (!chartInstance.value) return
    chartInstance.value.showLoading('default', loadingOptions)
    isLoading.value = true
  }

  const hideLoading = () => {
    if (!chartInstance.value) return
    chartInstance.value.hideLoading()
    isLoading.value = false
  }

  const getInstance = () => chartInstance.value

  // Auto-resize on window resize
  const handleResize = () => {
    resize()
  }

  onMounted(() => {
    init()
    window.addEventListener('resize', handleResize)
  })

  onUnmounted(() => {
    window.removeEventListener('resize', handleResize)
    dispose()
  })

  // Watch for option changes
  watch(options, (newOptions) => {
    if (isReady.value && newOptions) {
      setOption(newOptions)
    }
  }, { deep: true })

  return {
    chartInstance,
    isReady,
    isLoading,
    setOption,
    resize,
    init,
    dispose,
    showLoading,
    hideLoading,
    getInstance,
  }
}

// ============================================================================
// Chart Configuration Helpers
// ============================================================================

export function createLineChartOptions(
  title: string,
  xAxisData: string[],
  seriesData: { name: string; data: number[] }[],
  colors?: string[]
): Record<string, any> {
  return {
    title: {
      text: title,
      textStyle: {
        color: '#f1f5f9',
        fontSize: 16,
        fontWeight: 500,
      },
      left: 'center',
    },
    tooltip: {
      trigger: 'axis',
      backgroundColor: '#1e293b',
      borderColor: '#334155',
      textStyle: { color: '#f1f5f9' },
    },
    legend: {
      data: seriesData.map(s => s.name),
      textStyle: { color: '#94a3b8' },
      top: 40,
    },
    grid: {
      left: '3%',
      right: '4%',
      bottom: '3%',
      top: '80px',
      containLabel: true,
    },
    xAxis: {
      type: 'category',
      boundaryGap: false,
      data: xAxisData,
      axisLine: { lineStyle: { color: '#334155' } },
      axisLabel: { color: '#94a3b8' },
    },
    yAxis: {
      type: 'value',
      axisLine: { lineStyle: { color: '#334155' } },
      axisLabel: { color: '#94a3b8' },
      splitLine: { lineStyle: { color: '#1e293b' } },
    },
    series: seriesData.map((s, index) => ({
      name: s.name,
      type: 'line',
      smooth: true,
      data: s.data,
      lineStyle: {
        color: (colors && colors[index]) || `hsl(${240 + index * 30}, 70%, 60%)`,
        width: 2,
      },
      itemStyle: {
        color: (colors && colors[index]) || `hsl(${240 + index * 30}, 70%, 60%)`,
      },
      areaStyle: {
        color: {
          type: 'linear',
          x: 0,
          y: 0,
          x2: 0,
          y2: 1,
          colorStops: [
            { offset: 0, color: `hsla(${240 + index * 30}, 70%, 60%, 0.3)` },
            { offset: 1, color: 'transparent' },
          ],
        },
      },
    })),
    backgroundColor: 'transparent',
  }
}

export function createBarChartOptions(
  title: string,
  xAxisData: string[],
  seriesData: { name: string; data: number[] }[],
  colors?: string[]
): Record<string, any> {
  return {
    title: {
      text: title,
      textStyle: {
        color: '#f1f5f9',
        fontSize: 16,
        fontWeight: 500,
      },
      left: 'center',
    },
    tooltip: {
      trigger: 'axis',
      backgroundColor: '#1e293b',
      borderColor: '#334155',
      textStyle: { color: '#f1f5f9' },
    },
    legend: {
      data: seriesData.map(s => s.name),
      textStyle: { color: '#94a3b8' },
      top: 40,
    },
    grid: {
      left: '3%',
      right: '4%',
      bottom: '3%',
      top: '80px',
      containLabel: true,
    },
    xAxis: {
      type: 'category',
      data: xAxisData,
      axisLine: { lineStyle: { color: '#334155' } },
      axisLabel: { color: '#94a3b8' },
    },
    yAxis: {
      type: 'value',
      axisLine: { lineStyle: { color: '#334155' } },
      axisLabel: { color: '#94a3b8' },
      splitLine: { lineStyle: { color: '#1e293b' } },
    },
    series: seriesData.map((s, index) => ({
      name: s.name,
      type: 'bar',
      data: s.data,
      itemStyle: {
        color: (colors && colors[index]) || `hsl(${240 + index * 30}, 70%, 60%)`,
        borderRadius: [4, 4, 0, 0],
      },
      barWidth: '60%',
    })),
    backgroundColor: 'transparent',
  }
}
