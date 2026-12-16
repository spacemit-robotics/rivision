/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Drawer/Drawer.vue
 * @Brief     :    Side drawer - slides in from any edge, used for
 *                 NodeDetailPanel and SearchResultDetail.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, watch, onMounted, onUnmounted } from 'vue'

interface Props {
  modelValue: boolean
  title?: string
  width?: string | number
  position?: 'left' | 'right' | 'top' | 'bottom'
  size?: 'small' | 'medium' | 'large'
  closeOnOverlay?: boolean
  closeOnEscape?: boolean
  showClose?: boolean
  maskClosable?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  title: '',
  width: 400,
  position: 'right',
  size: 'medium',
  closeOnOverlay: true,
  closeOnEscape: true,
  showClose: true,
  maskClosable: true,
})

const emit = defineEmits<{
  (e: 'update:modelValue', value: boolean): void
  (e: 'close'): void
}>()

const drawerRef = ref<HTMLDivElement | null>(null)

const close = () => {
  emit('update:modelValue', false)
  emit('close')
}

const handleOverlayClick = (e: MouseEvent) => {
  if (props.closeOnOverlay && e.target === e.currentTarget) {
    close()
  }
}

const handleKeydown = (e: KeyboardEvent) => {
  if (props.closeOnEscape && e.key === 'Escape' && props.modelValue) {
    close()
  }
}

watch(
  () => props.modelValue,
  (val) => {
    if (val) {
      document.body.style.overflow = 'hidden'
    } else {
      document.body.style.overflow = ''
    }
  }
)

onMounted(() => {
  document.addEventListener('keydown', handleKeydown)
})

onUnmounted(() => {
  document.removeEventListener('keydown', handleKeydown)
  document.body.style.overflow = ''
})

const sizeWidth = {
  small: '320px',
  medium: '420px',
  large: '560px',
}
</script>

<template>
  <Teleport to="body">
    <Transition name="drawer">
      <div v-if="modelValue" class="drawer-overlay" @click="handleOverlayClick">
        <div
          ref="drawerRef"
          class="drawer"
          :class="[`drawer--${position}`, `drawer--${size}`]"
          :style="{ width: typeof width === 'number' ? width + 'px' : width }"
        >
          <div v-if="title || showClose" class="drawer__header">
            <h3 v-if="title" class="drawer__title">{{ title }}</h3>
            <button v-if="showClose" class="drawer__close" @click="close">✕</button>
          </div>

          <div class="drawer__body">
            <slot />
          </div>

          <div v-if="$slots.footer" class="drawer__footer">
            <slot name="footer" />
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped lang="scss">
.drawer-overlay {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.6);
  backdrop-filter: blur(2px);
  z-index: 1000;
}

.drawer {
  position: fixed;
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  box-shadow: 0 20px 60px rgba(0, 0, 0, 0.4);
  display: flex;
  flex-direction: column;

  &--left {
    top: 0;
    left: 0;
    height: 100%;
    border-radius: 0 var(--radius-xl) var(--radius-xl) 0;
  }

  &--right {
    top: 0;
    right: 0;
    height: 100%;
    border-radius: var(--radius-xl) 0 0 var(--radius-xl);
  }

  &--top {
    top: 0;
    left: 0;
    width: 100%;
    border-radius: 0 0 var(--radius-xl) var(--radius-xl);
  }

  &--bottom {
    bottom: 0;
    left: 0;
    width: 100%;
    border-radius: var(--radius-xl) var(--radius-xl) 0 0;
  }

  &__header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 16px 20px;
    border-bottom: 1px solid var(--border-subtle);
    flex-shrink: 0;
  }

  &__title {
    font-size: 1rem;
    font-weight: 600;
    color: var(--text-primary);
  }

  &__close {
    width: 28px;
    height: 28px;
    background: transparent;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    color: var(--text-muted);
    cursor: pointer;
    display: flex;
    align-items: center;
    justify-content: center;
    transition: all var(--transition-fast);

    &:hover {
      background: rgba(239, 68, 68, 0.1);
      border-color: var(--error);
      color: var(--error);
    }
  }

  &__body {
    flex: 1;
    padding: 20px;
    overflow-y: auto;
  }

  &__footer {
    display: flex;
    justify-content: flex-end;
    gap: 12px;
    padding: 16px 20px;
    border-top: 1px solid var(--border-subtle);
    background: var(--bg-secondary);
    flex-shrink: 0;
  }
}

// Transition
.drawer-enter-active,
.drawer-leave-active {
  transition: all 0.3s ease;

  .drawer {
    transition: transform 0.3s ease;
  }
}

.drawer-enter-from,
.drawer-leave-to {
  opacity: 0;

  &.drawer--left .drawer {
    transform: translateX(-100%);
  }

  &.drawer--right .drawer {
    transform: translateX(100%);
  }

  &.drawer--top .drawer {
    transform: translateY(-100%);
  }

  &.drawer--bottom .drawer {
    transform: translateY(100%);
  }
}
</style>
