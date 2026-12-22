<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  variant?: 'default' | 'primary' | 'warning' | 'danger' | 'ghost'
  size?: 'small' | 'medium' | 'large'
  disabled?: boolean
  loading?: boolean
  block?: boolean
  icon?: string
}

const props = withDefaults(defineProps<Props>(), {
  variant: 'default',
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
  `rv-button--${props.variant}`,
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
  <button
    :class="classes"
    :disabled="disabled || loading"
    @click="handleClick"
  >
    <span v-if="loading" class="rv-button__spinner" />
    <span v-else-if="icon" class="rv-button__icon">{{ icon }}</span>
    <span class="rv-button__text"><slot /></span>
  </button>
</template>

<style scoped>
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
  font-family: inherit;
}

.rv-button:focus {
  outline: none;
}

.rv-button:focus-visible {
  outline: 2px solid var(--primary-500);
  outline-offset: 2px;
}

/* Variants */
.rv-button--default {
  background: rgba(100, 116, 139, 0.15);
  border: 1px solid var(--border-default);
  color: var(--text-primary);
}

.rv-button--default:hover:not(:disabled) {
  background: rgba(100, 116, 139, 0.25);
  border-color: var(--border-hover);
}

.rv-button--primary {
  background: linear-gradient(135deg, var(--primary-600), var(--primary-700));
  color: white;
  box-shadow: 0 4px 12px rgba(99, 102, 241, 0.3);
}

.rv-button--primary:hover:not(:disabled) {
  transform: translateY(-2px);
  box-shadow: 0 6px 20px rgba(99, 102, 241, 0.4);
}

.rv-button--primary:active:not(:disabled) {
  transform: translateY(0);
}

.rv-button--warning {
  background: rgba(245, 158, 11, 0.15);
  border: 1px solid rgba(245, 158, 11, 0.4);
  color: var(--warning);
}

.rv-button--warning:hover:not(:disabled) {
  background: rgba(245, 158, 11, 0.25);
  border-color: var(--warning);
}

.rv-button--danger {
  background: rgba(239, 68, 68, 0.15);
  border: 1px solid rgba(239, 68, 68, 0.3);
  color: var(--error);
}

.rv-button--danger:hover:not(:disabled) {
  background: rgba(239, 68, 68, 0.25);
  border-color: var(--error);
}

.rv-button--ghost {
  background: transparent;
  color: var(--text-secondary);
}

.rv-button--ghost:hover:not(:disabled) {
  background: rgba(99, 102, 241, 0.1);
  color: var(--text-primary);
}

/* Sizes */
.rv-button--small {
  padding: 6px 12px;
  font-size: 0.8rem;
}

.rv-button--medium {
  padding: 10px 20px;
  font-size: 0.9rem;
}

.rv-button--large {
  padding: 14px 28px;
  font-size: 1rem;
}

/* States */
.rv-button--disabled,
.rv-button--loading {
  opacity: 0.5;
  cursor: not-allowed;
  transform: none !important;
}

.rv-button--block {
  width: 100%;
}

.rv-button__spinner {
  width: 16px;
  height: 16px;
  border: 2px solid rgba(255, 255, 255, 0.3);
  border-top-color: white;
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

.rv-button__icon {
  font-size: 1.1em;
}

.rv-button__text {
  display: inline-flex;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
