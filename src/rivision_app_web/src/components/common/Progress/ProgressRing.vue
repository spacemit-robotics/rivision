/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Progress/ProgressRing.vue
 * @Brief     :    SVG ring progress - three sizes, optional central
 *                 label, stroke-width + colour customisation.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  value: number
  max?: number
  size?: 'small' | 'medium' | 'large'
  showLabel?: boolean
  color?: string
  strokeWidth?: number
}

const props = withDefaults(defineProps<Props>(), {
  max: 100,
  size: 'medium',
  showLabel: true,
  strokeWidth: 4,
})

const percentage = computed(() => Math.round((props.value / props.max) * 100))

const sizes = {
  small: { width: 60, fontSize: '0.7rem' },
  medium: { width: 100, fontSize: '0.85rem' },
  large: { width: 160, fontSize: '1rem' },
}

const config = computed(() => sizes[props.size])
</script>

<template>
  <div class="rv-progress" :style="{ width: config.width + 'px' }">
    <div class="rv-progress__ring">
      <svg :width="config.width" :height="config.width" :viewBox="`0 0 ${config.width} ${config.width}`">
        <!-- 背景圆 -->
        <circle
          :cx="config.width / 2"
          :cy="config.width / 2"
          :r="(config.width - strokeWidth) / 2"
          fill="none"
          :stroke-width="strokeWidth"
          class="rv-progress__bg"
        />
        <!-- 进度圆 -->
        <circle
          :cx="config.width / 2"
          :cy="config.width / 2"
          :r="(config.width - strokeWidth) / 2"
          fill="none"
          :stroke="color || 'var(--primary-500)'"
          :stroke-width="strokeWidth"
          :stroke-dasharray="`${percentage} ${100 - percentage}`"
          :stroke-dashoffset="25"
          class="rv-progress__value"
        />
      </svg>
    </div>
    <div v-if="showLabel" class="rv-progress__label" :style="{ fontSize: config.fontSize }">
      {{ percentage }}%
    </div>
  </div>
</template>

<style scoped lang="scss">
.rv-progress {
  position: relative;
  display: inline-flex;
  align-items: center;
  justify-content: center;

  &__ring {
    transform: rotate(-90deg);
  }

  &__bg {
    stroke: var(--bg-elevated);
  }

  &__value {
    stroke-linecap: round;
    transition: stroke-dasharray 0.6s ease;
  }

  &__label {
    position: absolute;
    font-weight: 600;
    color: var(--text-primary);
  }
}
</style>
