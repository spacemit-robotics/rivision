/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Toast/Toast.vue
 * @Brief     :    Single toast notification - type, message, duration,
 *                 auto-dismiss or click-to-close.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  type?: 'info' | 'success' | 'warning' | 'error'
  message: string
  duration?: number
  closable?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  type: 'info',
  duration: 3000,
  closable: true,
})

const emit = defineEmits<{
  (e: 'close'): void
}>()

const visible = ref(true)

const typeIcons: Record<string, string> = {
  info: 'ℹ️',
  success: '✅',
  warning: '⚠️',
  error: '❌',
}

const typeColors: Record<string, string> = {
  info: 'var(--info)',
  success: 'var(--success)',
  warning: 'var(--warning)',
  error: 'var(--error)',
}

if (props.duration > 0) {
  setTimeout(() => {
    visible.value = false
    emit('close')
  }, props.duration)
}

const close = () => {
  visible.value = false
  emit('close')
}
</script>

<template>
  <Transition name="toast">
    <div v-if="visible" class="toast" :class="`toast--${type}`">
      <span class="toast__icon">{{ typeIcons[type] }}</span>
      <span class="toast__message">{{ message }}</span>
      <button v-if="closable" class="toast__close" @click="close">✕</button>
    </div>
  </Transition>
</template>

<style scoped lang="scss">
.toast {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 12px 16px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.3);
  min-width: 240px;
  max-width: 400px;

  &--info {
    border-left: 3px solid var(--info);
  }

  &--success {
    border-left: 3px solid var(--success);
  }

  &--warning {
    border-left: 3px solid var(--warning);
  }

  &--error {
    border-left: 3px solid var(--error);
  }

  &__icon {
    font-size: 1.1rem;
  }

  &__message {
    flex: 1;
    font-size: 0.9rem;
    color: var(--text-primary);
  }

  &__close {
    width: 20px;
    height: 20px;
    background: transparent;
    border: none;
    color: var(--text-muted);
    cursor: pointer;
    display: flex;
    align-items: center;
    justify-content: center;
    border-radius: 50%;
    font-size: 0.7rem;
    transition: all var(--transition-fast);

    &:hover {
      background: rgba(0, 0, 0, 0.1);
      color: var(--text-primary);
    }
  }
}

.toast-enter-active,
.toast-leave-active {
  transition: all 0.3s ease;
}

.toast-enter-from {
  opacity: 0;
  transform: translateX(100%);
}

.toast-leave-to {
  opacity: 0;
  transform: translateX(100%);
}
</style>

<script lang="ts">
import { ref } from 'vue'
export default {}
</script>
