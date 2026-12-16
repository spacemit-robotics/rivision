/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Tag/Tag.vue
 * @Brief     :    Colour-coded tag - used for intent pills, model
 *                 categories, status flags. Optional close button.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  type?: 'default' | 'primary' | 'success' | 'warning' | 'danger' | 'info'
  size?: 'small' | 'medium'
  closable?: boolean
  round?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  type: 'default',
  size: 'medium',
  closable: false,
  round: true,
})

const emit = defineEmits<{
  (e: 'close'): void
}>()
</script>

<template>
  <span
    class="rv-tag"
    :class="[`rv-tag--${type}`, `rv-tag--${size}`, { 'rv-tag--round': round }]"
  >
    <slot />
    <button v-if="closable" class="rv-tag__close" @click="emit('close')">×</button>
  </span>
</template>

<style scoped lang="scss">
.rv-tag {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 0.8rem;
  font-weight: 500;
  border-radius: var(--radius-sm);
  white-space: nowrap;

  &--round {
    border-radius: 999px;
  }

  // 类型
  &--default {
    background: rgba(100, 116, 139, 0.15);
    color: var(--text-secondary);
  }

  &--primary {
    background: rgba(99, 102, 241, 0.15);
    color: var(--primary-300);
  }

  &--success {
    background: rgba(16, 185, 129, 0.15);
    color: var(--success);
  }

  &--warning {
    background: rgba(245, 158, 11, 0.15);
    color: var(--warning);
  }

  &--danger {
    background: rgba(239, 68, 68, 0.15);
    color: var(--error);
  }

  &--info {
    background: rgba(59, 130, 246, 0.15);
    color: var(--info);
  }

  // 尺寸
  &--small {
    padding: 2px 8px;
    font-size: 0.7rem;
  }

  &--medium {
    padding: 4px 10px;
    font-size: 0.8rem;
  }

  &__close {
    width: 14px;
    height: 14px;
    background: transparent;
    border: none;
    color: inherit;
    font-size: 0.9rem;
    cursor: pointer;
    display: flex;
    align-items: center;
    justify-content: center;
    border-radius: 50%;
    opacity: 0.7;
    transition: all var(--transition-fast);

    &:hover {
      opacity: 1;
      background: rgba(0, 0, 0, 0.2);
    }
  }
}
</style>
