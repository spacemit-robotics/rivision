/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Badge/Badge.vue
 * @Brief     :    Numeric / status badge - content with optional max,
 *                 leading dot, pulse animation.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  type?: 'default' | 'primary' | 'success' | 'warning' | 'danger'
  content?: string | number
  max?: number
  dot?: boolean
  animated?: boolean
}

withDefaults(defineProps<Props>(), {
  type: 'primary',
  dot: false,
  animated: false,
})
</script>

<template>
  <span class="rv-badge" :class="[`rv-badge--${type}`, { 'rv-badge--dot': dot }]">
    <slot />
    <span v-if="!dot && (content || $slots.content)" class="rv-badge__content">
      <slot name="content">
        {{ max && typeof content === 'number' && content > max ? `${max}+` : content }}
      </slot>
    </span>
  </span>
</template>

<style scoped lang="scss">
.rv-badge {
  position: relative;
  display: inline-flex;
  align-items: center;

  &__content {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 18px;
    height: 18px;
    padding: 0 6px;
    background: var(--error);
    color: white;
    font-size: 0.7rem;
    font-weight: 600;
    border-radius: 9px;
    position: absolute;
    top: -6px;
    right: -10px;
    animation: badge-bounce 0.3s ease;
  }

  &--dot {
    .rv-badge__content {
      width: 8px;
      height: 8px;
      min-width: 8px;
      padding: 0;
      top: 0;
      right: 0;
      border-radius: 50%;
    }
  }

  &--default .rv-badge__content {
    background: var(--text-muted);
  }

  &--primary .rv-badge__content {
    background: var(--primary-500);
  }

  &--success .rv-badge__content {
    background: var(--success);
  }

  &--warning .rv-badge__content {
    background: var(--warning);
  }

  &--danger .rv-badge__content {
    background: var(--error);
  }
}

@keyframes badge-bounce {
  0% {
    transform: scale(0);
  }
  50% {
    transform: scale(1.2);
  }
  100% {
    transform: scale(1);
  }
}
</style>
