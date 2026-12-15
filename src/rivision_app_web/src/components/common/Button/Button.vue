/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Button/Button.vue
 * @Brief     :    Design-system button - primary/secondary/danger/ghost
 *                 variants, three sizes, loading spinner, optional icon.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  type?: 'primary' | 'secondary' | 'danger' | 'ghost'
  size?: 'small' | 'medium' | 'large'
  disabled?: boolean
  loading?: boolean
  block?: boolean
  icon?: string
}

const props = withDefaults(defineProps<Props>(), {
  type: 'primary',
  size: 'medium',
  disabled: false,
  loading: false,
  block: false,
})

const emit = defineEmits<{
  (e: 'click', event: MouseEvent): void
}>()

const classes = computed(() => [
  'rv-button',
  `rv-button--${props.type}`,
  `rv-button--${props.size}`,
  {
    'rv-button--disabled': props.disabled || props.loading,
    'rv-button--loading': props.loading,
    'rv-button--block': props.block,
  },
])

const handleClick = (e: MouseEvent) => {
  if (!props.disabled && !props.loading) {
    emit('click', e)
  }
}
</script>

<template>
  <button :class="classes" :disabled="disabled || loading" @click="handleClick">
    <span v-if="loading" class="rv-button__spinner" />
    <span v-else-if="icon" class="rv-button__icon">{{ icon }}</span>
    <span class="rv-button__text"><slot /></span>
  </button>
</template>

<style scoped lang="scss">
.rv-button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  border: none;
  border-radius: var(--radius-md);
  font-weight: 500;
  cursor: pointer;
  transition: all var(--transition-fast);
  white-space: nowrap;

  &:focus {
    outline: none;
  }

  &:focus-visible {
    outline: 2px solid var(--primary-500);
    outline-offset: 2px;
  }

  // 类型
  &--primary {
    background: linear-gradient(135deg, var(--primary-600), var(--primary-700));
    color: white;
    box-shadow: 0 4px 12px rgba(99, 102, 241, 0.3);

    &:hover:not(:disabled) {
      transform: translateY(-2px);
      box-shadow: 0 6px 20px rgba(99, 102, 241, 0.4);
    }

    &:active:not(:disabled) {
      transform: translateY(0);
    }
  }

  &--secondary {
    background: rgba(99, 102, 241, 0.1);
    border: 1px solid var(--border-default);
    color: var(--text-primary);

    &:hover:not(:disabled) {
      background: rgba(99, 102, 241, 0.2);
      border-color: var(--primary-400);
    }
  }

  &--danger {
    background: rgba(239, 68, 68, 0.1);
    border: 1px solid rgba(239, 68, 68, 0.3);
    color: var(--error);

    &:hover:not(:disabled) {
      background: rgba(239, 68, 68, 0.2);
      border-color: var(--error);
    }
  }

  &--ghost {
    background: transparent;
    color: var(--text-secondary);

    &:hover:not(:disabled) {
      background: rgba(99, 102, 241, 0.1);
      color: var(--text-primary);
    }
  }

  // 尺寸
  &--small {
    padding: 6px 12px;
    font-size: 0.8rem;
  }

  &--medium {
    padding: 10px 20px;
    font-size: 0.9rem;
  }

  &--large {
    padding: 14px 28px;
    font-size: 1rem;
  }

  // 状态
  &--disabled,
  &--loading {
    opacity: 0.5;
    cursor: not-allowed;
    transform: none !important;
  }

  &--block {
    width: 100%;
  }

  &__spinner {
    width: 16px;
    height: 16px;
    border: 2px solid rgba(255, 255, 255, 0.3);
    border-top-color: white;
    border-radius: 50%;
    animation: spin 0.8s linear infinite;
  }

  &__icon {
    font-size: 1.1em;
  }

  &__text {
    display: inline-flex;
  }
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
