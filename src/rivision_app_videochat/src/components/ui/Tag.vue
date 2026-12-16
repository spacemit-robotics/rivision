<script setup lang="ts">
import { computed } from 'vue'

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

const tagType = computed(() => props.type as string)

const emit = defineEmits<{
  (e: 'close'): void
}>()
</script>

<template>
  <span
    class="rv-tag"
    :class="[`rv-tag--${tagType}`, `rv-tag--${size}`, { 'rv-tag--round': round }]"
  >
    <slot />
    <button v-if="props.closable" class="rv-tag__close" @click="emit('close')">
      ×
    </button>
  </span>
</template>

<style scoped>
.rv-tag {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 0.8rem;
  font-weight: 500;
  border-radius: var(--radius-sm);
  white-space: nowrap;
}

.rv-tag--round {
  border-radius: 999px;
}

/* Types */
.rv-tag--default {
  background: rgba(100, 116, 139, 0.15);
  color: var(--text-secondary);
}

.rv-tag--primary {
  background: rgba(99, 102, 241, 0.15);
  color: var(--primary-300);
}

.rv-tag--success {
  background: rgba(16, 185, 129, 0.15);
  color: var(--success);
}

.rv-tag--warning {
  background: rgba(245, 158, 11, 0.15);
  color: var(--warning);
}

.rv-tag--danger {
  background: rgba(239, 68, 68, 0.15);
  color: var(--error);
}

.rv-tag--info {
  background: rgba(59, 130, 246, 0.15);
  color: var(--info);
}

/* Sizes */
.rv-tag--small {
  padding: 2px 8px;
  font-size: 0.7rem;
}

.rv-tag--medium {
  padding: 4px 10px;
  font-size: 0.8rem;
}

.rv-tag__close {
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
}

.rv-tag__close:hover {
  opacity: 1;
  background: rgba(0, 0, 0, 0.2);
}
</style>
