/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/node/ResourceGauge.vue
 * @Brief     :    Tiny circular gauge for CPU/memory/NPU usage. Used inside
 *                 NodeCard and NodeDetailPanel.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  value: number
  max?: number
  label?: string
  size?: 'small' | 'medium' | 'large'
  showValue?: boolean
  color?: string
  type?: 'cpu' | 'memory' | 'gpu' | 'npu' | 'custom'
}

const props = withDefaults(defineProps<Props>(), {
  max: 100,
  label: '',
  size: 'medium',
  showValue: true,
  type: 'custom',
})

const percent = computed(() => Math.min((props.value / props.max) * 100, 100))

// 根据类型和值选择颜色
const barColor = computed(() => {
  if (props.color) return props.color

  if (props.type === 'cpu') return '#6366f1'
  if (props.type === 'memory') return '#22d3ee'
  if (props.type === 'gpu') return '#f59e0b'
  if (props.type === 'npu') return '#10b981'

  // 根据使用率自动变色
  if (percent.value >= 90) return '#ef4444'
  if (percent.value >= 70) return '#f59e0b'
  return '#10b981'
})

const sizeConfig = computed(() => {
  const configs = {
    small: { width: 80, height: 6 },
    medium: { width: 120, height: 8 },
    large: { width: 160, height: 12 },
  }
  return configs[props.size]
})
</script>

<template>
  <div class="resource-gauge" :class="`resource-gauge--${size}`">
    <div v-if="label || showValue" class="gauge-label">
      <span v-if="label" class="label-text">{{ label }}</span>
      <span v-if="showValue" class="label-value">{{ Math.round(percent) }}%</span>
    </div>

    <div class="gauge-bar" :style="{ width: sizeConfig.width + 'px' }">
      <div
        class="gauge-fill"
        :style="{
          width: percent + '%',
          background: barColor,
          height: sizeConfig.height + 'px',
        }"
      />
    </div>
  </div>
</template>

<style scoped lang="scss">
.resource-gauge {
  display: flex;
  flex-direction: column;
  gap: 6px;

  &--small {
    .gauge-label {
      font-size: 0.75rem;
    }
  }

  &--medium {
    .gauge-label {
      font-size: 0.8rem;
    }
  }

  &--large {
    .gauge-label {
      font-size: 0.9rem;
    }
  }
}

.gauge-label {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
}

.label-text {
  color: var(--text-muted);
}

.label-value {
  font-family: var(--font-mono);
  font-weight: 600;
  color: var(--text-primary);
}

.gauge-bar {
  height: 8px;
  background: var(--bg-elevated);
  border-radius: 4px;
  overflow: hidden;
}

.gauge-fill {
  height: 100%;
  border-radius: 4px;
  transition: width 0.6s ease, background 0.3s ease;
}
</style>
