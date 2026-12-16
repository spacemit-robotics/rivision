/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/live/Toolbar.vue
 * @Brief     :    LiveView toolbar - grid mode switcher (1/4/9/16) and
 *                 refresh actions. Keeps presentational concerns out of
 *                 LiveView itself.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
/**
 * Toolbar - 实时监控工具栏组件
 * 
 * 功能：
 * - 分屏切换 (1/4/9/16)
 */
import type { GridMode } from '@/types/live'

// ============ Props & Emits ============
interface Props {
  gridMode: GridMode
  gridButtons: Array<{ mode: GridMode; label: string }>
}

interface Emits {
  (e: 'update:gridMode', value: GridMode): void
  (e: 'set-grid', mode: GridMode): void
}

const props = defineProps<Props>()
const emit = defineEmits<Emits>()
</script>

<template>
  <div class="toolbar">
    <!-- 分屏切换 -->
    <div class="toolbar-section">
      <span class="toolbar-label">分屏</span>
      <div class="grid-buttons">
        <button
          v-for="btn in gridButtons"
          :key="btn.mode"
          class="grid-btn"
          :class="{ active: gridMode === btn.mode }"
          @click="emit('set-grid', btn.mode)"
          :title="`${btn.label} 分屏`"
        >
          {{ btn.label }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.toolbar {
  display: flex;
  align-items: center;
  gap: 16px;
  padding: 12px 16px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 12px;
}

// 分屏按钮组
.grid-buttons {
  display: flex;
  gap: 2px;
  background: var(--bg-secondary);
  padding: 3px;
  border-radius: 8px;
  border: 1px solid var(--border);
}

.toolbar-label {
  font-size: 0.8rem;
  color: var(--text-secondary);
  font-weight: 500;
  white-space: nowrap;
}

.toolbar-section {
  display: flex;
  align-items: center;
  gap: 8px;
}

.grid-btn {
  padding: 6px 14px;
  border: none;
  border-radius: 6px;
  background: transparent;
  color: var(--text-secondary);
  font-size: 0.8rem;
  font-weight: 600;
  cursor: pointer;
  transition: all 0.2s;

  &:hover {
    color: var(--text-primary);
    background: rgba(255, 255, 255, 0.1);
  }

  &.active {
    background: var(--primary);
    color: white;
    box-shadow: 0 2px 4px rgba(99, 102, 241, 0.3);
  }
}

// 图标按钮
.btn-icon {
  width: 36px;
  height: 36px;
  display: flex;
  align-items: center;
  justify-content: center;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--bg-secondary);
  cursor: pointer;
  transition: all 0.2s;
  font-size: 16px;

  &:hover {
    border-color: var(--primary);
    background: rgba(99, 102, 241, 0.1);
  }

  &.recording {
    border-color: var(--error);
    background: rgba(239, 68, 68, 0.1);
    animation: pulse 1.5s infinite;
  }
}

@keyframes pulse {
  0%, 100% {
    opacity: 1;
  }
  50% {
    opacity: 0.6;
  }
}

// 录像指示器
.recording-indicator {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 12px;
  background: rgba(239, 68, 68, 0.15);
  border: 1px solid var(--error);
  border-radius: 6px;
  font-size: 0.85rem;
  font-weight: 500;
  color: var(--error);
}

.recording-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--error);
  animation: blink 1s infinite;
}

@keyframes blink {
  0%, 100% {
    opacity: 1;
  }
  50% {
    opacity: 0.3;
  }
}
</style>
