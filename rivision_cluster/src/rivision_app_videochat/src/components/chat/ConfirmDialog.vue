<script setup lang="ts">
/**
 * P1: 通用确认对话框
 * 用途: 危险操作 (delete/disable/reset_password) 弹出, 用户点确认后回调 onConfirm.
 * P0.5 后端 pre-execute waterfall 也会要求 confirm_token, 此 dialog 是 UX 层.
 */
import { ref, watch } from 'vue'

const props = defineProps<{
  visible: boolean
  title?: string
  message: string
  details?: string
  critical?: boolean
  confirmText?: string
  cancelText?: string
}>()

const emit = defineEmits<{
  (e: 'confirm'): void
  (e: 'cancel'): void
}>()

const internalVisible = ref(props.visible)
watch(
  () => props.visible,
  (v) => {
    internalVisible.value = v
  }
)

function onConfirm() {
  emit('confirm')
  internalVisible.value = false
}
function onCancel() {
  emit('cancel')
  internalVisible.value = false
}
</script>

<template>
  <Teleport to="body">
    <Transition name="fade">
      <div v-if="internalVisible" class="confirm-overlay" @click.self="onCancel">
        <div class="confirm-dialog" :class="{ 'confirm-dialog--critical': critical }">
          <div class="confirm-dialog__icon">
            {{ critical ? '🚨' : '⚠️' }}
          </div>
          <h3 class="confirm-dialog__title">
            {{ title || (critical ? '危险操作' : '请确认') }}
          </h3>
          <p class="confirm-dialog__message">{{ message }}</p>
          <p v-if="details" class="confirm-dialog__details">{{ details }}</p>

          <div class="confirm-dialog__actions">
            <button class="confirm-dialog__btn confirm-dialog__btn--cancel" @click="onCancel">
              {{ cancelText || '取消' }}
            </button>
            <button
              class="confirm-dialog__btn confirm-dialog__btn--confirm"
              :class="{ 'confirm-dialog__btn--critical': critical }"
              @click="onConfirm"
            >
              {{ confirmText || '确认' }}
            </button>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.confirm-overlay {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.5);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 10000;
  padding: 16px;
}

.confirm-dialog {
  width: 100%;
  max-width: 440px;
  padding: 32px 28px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-xl);
  box-shadow: 0 12px 40px rgba(0, 0, 0, 0.25);
  text-align: center;
}

.confirm-dialog--critical {
  border-color: rgba(239, 68, 68, 0.4);
  box-shadow: 0 12px 40px rgba(239, 68, 68, 0.2);
}

.confirm-dialog__icon {
  font-size: 2.5rem;
  margin-bottom: 12px;
}

.confirm-dialog__title {
  font-size: 1.15rem;
  font-weight: 700;
  color: var(--text-primary);
  margin: 0 0 12px 0;
}

.confirm-dialog--critical .confirm-dialog__title {
  color: #ef4444;
}

.confirm-dialog__message {
  font-size: 0.95rem;
  color: var(--text-primary);
  line-height: 1.5;
  margin: 0 0 8px 0;
}

.confirm-dialog__details {
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.4;
  margin: 8px 0 0 0;
  padding: 8px 12px;
  background: var(--bg-subtle);
  border-radius: var(--radius-sm);
  font-family: var(--font-mono, monospace);
  word-break: break-all;
}

.confirm-dialog__actions {
  display: flex;
  gap: 12px;
  margin-top: 24px;
  justify-content: center;
}

.confirm-dialog__btn {
  flex: 1;
  padding: 10px 20px;
  border: none;
  border-radius: var(--radius-md);
  font-size: 0.92rem;
  font-weight: 600;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.confirm-dialog__btn--cancel {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.confirm-dialog__btn--cancel:hover {
  background: var(--border-subtle);
}

.confirm-dialog__btn--confirm {
  background: linear-gradient(135deg, var(--primary-600), var(--primary-700));
  color: white;
}
.confirm-dialog__btn--confirm:hover {
  transform: translateY(-1px);
  box-shadow: 0 4px 12px rgba(99, 102, 241, 0.35);
}

.confirm-dialog__btn--critical {
  background: linear-gradient(135deg, #ef4444, #dc2626);
}
.confirm-dialog__btn--critical:hover {
  box-shadow: 0 4px 12px rgba(239, 68, 68, 0.4);
}

.fade-enter-active,
.fade-leave-active {
  transition: opacity 0.2s ease;
}
.fade-enter-from,
.fade-leave-to {
  opacity: 0;
}
</style>
