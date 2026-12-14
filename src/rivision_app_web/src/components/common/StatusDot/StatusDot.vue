/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/StatusDot/StatusDot.vue
 * @Brief     :    Coloured status badge - online / offline / warning /
 *                 error, with optional pulse animation.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  status?: 'online' | 'offline' | 'warning' | 'error'
  size?: 'small' | 'medium' | 'large'
  pulse?: boolean
  color?: string
}

const props = withDefaults(defineProps<Props>(), {
  status: 'online',
  size: 'medium',
  pulse: false,
})

const statusColors: Record<string, string> = {
  online: 'var(--success)',
  offline: 'var(--text-muted)',
  warning: 'var(--warning)',
  error: 'var(--error)',
}

const dotColor = computed(() => props.color || statusColors[props.status])

const sizeMap = {
  small: '8px',
  medium: '10px',
  large: '12px',
}
</script>

<template>
  <span
    class="status-dot"
    :class="[`status-dot--${size}`, { 'status-dot--pulse': pulse }]"
    :style="{ '--dot-color': dotColor, '--dot-size': sizeMap[size] }"
  />
</template>

<style scoped lang="scss">
.status-dot {
  display: inline-block;
  width: var(--dot-size, 10px);
  height: var(--dot-size, 10px);
  border-radius: 50%;
  background: var(--dot-color, var(--success));
  flex-shrink: 0;

  &--pulse {
    animation: pulse 2s ease-in-out infinite;

    &::after {
      content: '';
      position: absolute;
      inset: -4px;
      border-radius: 50%;
      background: inherit;
      opacity: 0.4;
    }
  }
}

@keyframes pulse {
  0% {
    box-shadow: 0 0 0 0 var(--dot-color);
  }
  70% {
    box-shadow: 0 0 0 8px transparent;
  }
  100% {
    box-shadow: 0 0 0 0 transparent;
  }
}
</style>

<script lang="ts">
import { computed } from 'vue'
export default {}
</script>
