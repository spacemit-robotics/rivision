/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Progress/ProgressBar.vue
 * @Brief     :    Linear progress bar - striped/animated, optional
 *                 label, height & colour customisation.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  value: number
  max?: number
  showLabel?: boolean
  color?: string
  height?: string
  striped?: boolean
  animated?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  max: 100,
  showLabel: false,
  height: '8px',
  striped: false,
  animated: false,
})

const percentage = computed(() => Math.min((props.value / props.max) * 100, 100))
</script>

<template>
  <div class="rv-progress-bar">
    <div class="rv-progress-bar__track" :style="{ height }">
      <div
        class="rv-progress-bar__fill"
        :class="{ 'rv-progress-bar__fill--striped': striped, 'rv-progress-bar__fill--animated': animated }"
        :style="{
          width: percentage + '%',
          background: color || 'linear-gradient(90deg, var(--primary-500), var(--accent-500))',
        }"
      />
    </div>
    <div v-if="showLabel" class="rv-progress-bar__label">{{ Math.round(percentage) }}%</div>
  </div>
</template>

<style scoped lang="scss">
.rv-progress-bar {
  display: flex;
  align-items: center;
  gap: 12px;

  &__track {
    flex: 1;
    background: var(--bg-elevated);
    border-radius: 4px;
    overflow: hidden;
  }

  &__fill {
    height: 100%;
    border-radius: 4px;
    transition: width 0.6s ease;

    &--striped {
      background-image: linear-gradient(
        45deg,
        rgba(255, 255, 255, 0.1) 25%,
        transparent 25%,
        transparent 50%,
        rgba(255, 255, 255, 0.1) 50%,
        rgba(255, 255, 255, 0.1) 75%,
        transparent 75%,
        transparent
      );
      background-size: 20px 20px;
    }

    &--animated {
      &.rv-progress-bar__fill--striped {
        animation: stripes 1s linear infinite;
      }
    }
  }

  &__label {
    font-size: 0.85rem;
    font-family: var(--font-mono);
    color: var(--text-secondary);
    min-width: 40px;
    text-align: right;
  }
}

@keyframes stripes {
  from {
    background-position: 0 0;
  }
  to {
    background-position: 20px 0;
  }
}
</style>
