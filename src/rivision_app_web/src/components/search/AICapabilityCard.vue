/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/AICapabilityCard.vue
 * @Brief     :    Marketing-style card spotlighting an AI capability
 *                 (text search, image search, RAG, etc.). Used on the
 *                 HomeView "AI 能力" carousel.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
defineProps<{
  icon: string
  title: string
  desc: string
  color?: 'primary' | 'warning' | 'success'
}>()

const emit = defineEmits<{
  (e: 'click'): void
}>()
</script>

<template>
  <div class="cap-card" :class="[`cap-${color || 'primary'}`]" @click="emit('click')">
    <div class="cap-icon">{{ icon }}</div>
    <div class="cap-title">{{ title }}</div>
    <div class="cap-desc">{{ desc }}</div>
  </div>
</template>

<style scoped lang="scss">
.cap-card {
  padding: 18px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  cursor: pointer;
  transition: all 0.15s ease;
  text-align: left;

  &:hover {
    transform: translateY(-2px);
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.15);
  }

  &.cap-primary {
    &:hover {
      border-color: var(--primary-500);
      background: var(--bg-card-hover);
    }

    .cap-icon {
      background: rgba(99, 102, 241, 0.15);
    }
  }

  &.cap-warning {
    &:hover {
      border-color: var(--warning);
      background: rgba(245, 158, 11, 0.05);
    }

    .cap-icon {
      background: rgba(245, 158, 11, 0.15);
    }
  }

  &.cap-success {
    &:hover {
      border-color: var(--success);
      background: rgba(16, 185, 129, 0.05);
    }

    .cap-icon {
      background: rgba(16, 185, 129, 0.15);
    }
  }
}

.cap-icon {
  width: 36px;
  height: 36px;
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  margin-bottom: 12px;
  font-size: 1.1rem;
}

.cap-title {
  font-size: 0.85rem;
  font-weight: 600;
  margin-bottom: 4px;
  color: var(--text-primary);
}

.cap-desc {
  font-size: 0.75rem;
  color: var(--text-muted);
  line-height: 1.4;
}
</style>
