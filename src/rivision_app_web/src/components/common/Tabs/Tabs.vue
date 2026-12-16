/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Tabs/Tabs.vue
 * @Brief     :    Generic tab bar - tabs array, v-model:activeKey,
 *                 optional icons + disabled state. Slot per tab.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed } from 'vue'

interface Tab {
  key: string
  label: string
  icon?: string
  disabled?: boolean
}

interface Props {
  modelValue: string
  tabs: Tab[]
  type?: 'line' | 'card' | 'pills'
  size?: 'small' | 'medium'
}

const props = withDefaults(defineProps<Props>(), {
  type: 'line',
  size: 'medium',
})

const emit = defineEmits<{
  (e: 'update:modelValue', value: string): void
  (e: 'change', value: string): void
}>()

const activeTab = computed({
  get: () => props.modelValue,
  set: (val) => {
    emit('update:modelValue', val)
    emit('change', val)
  },
})

const handleTabClick = (tab: Tab) => {
  if (!tab.disabled) {
    activeTab.value = tab.key
  }
}
</script>

<template>
  <div class="rv-tabs" :class="[`rv-tabs--${type}`, `rv-tabs--${size}`]">
    <div class="rv-tabs__header">
      <button
        v-for="tab in tabs"
        :key="tab.key"
        class="rv-tabs__tab"
        :class="{ 'rv-tabs__tab--active': activeTab === tab.key, 'rv-tabs__tab--disabled': tab.disabled }"
        :disabled="tab.disabled"
        @click="handleTabClick(tab)"
      >
        <span v-if="tab.icon" class="rv-tabs__tab-icon">{{ tab.icon }}</span>
        <span class="rv-tabs__tab-label">{{ tab.label }}</span>
      </button>

      <!-- 指示器 (仅 line 类型) -->
      <div v-if="type === 'line'" class="rv-tabs__indicator" :style="{ '--active-index': tabs.findIndex(t => t.key === activeTab) }" />
    </div>

    <div class="rv-tabs__content">
      <slot />
    </div>
  </div>
</template>

<style scoped lang="scss">
.rv-tabs {
  &__header {
    position: relative;
    display: flex;
    gap: 4px;
  }

  &__tab {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 10px 16px;
    background: transparent;
    border: none;
    color: var(--text-muted);
    font-size: 0.9rem;
    cursor: pointer;
    transition: all var(--transition-fast);
    white-space: nowrap;

    &:hover:not(.rv-tabs__tab--disabled) {
      color: var(--text-primary);
    }

    &--active {
      color: var(--primary-400);
    }

    &--disabled {
      opacity: 0.4;
      cursor: not-allowed;
    }
  }

  &__tab-icon {
    font-size: 1rem;
  }

  // Line 类型
  &--line {
    .rv-tabs__header {
      border-bottom: 1px solid var(--border-subtle);
    }

    .rv-tabs__tab {
      position: relative;
      margin-bottom: -1px;
      border-bottom: 2px solid transparent;

      &--active {
        border-bottom-color: var(--primary-500);
      }
    }
  }

  // Card 类型
  &--card {
    .rv-tabs__header {
      padding: 4px;
      background: var(--bg-secondary);
      border-radius: var(--radius-md);
    }

    .rv-tabs__tab {
      border-radius: var(--radius-sm);
      flex: 1;
      justify-content: center;

      &--active {
        background: var(--bg-card);
        color: var(--text-primary);
        box-shadow: 0 2px 4px rgba(0, 0, 0, 0.1);
      }
    }
  }

  // Pills 类型
  &--pills {
    .rv-tabs__header {
      gap: 8px;
    }

    .rv-tabs__tab {
      padding: 8px 16px;
      border-radius: 999px;
      background: transparent;
      border: 1px solid var(--border-subtle);

      &--active {
        background: var(--primary-500);
        border-color: var(--primary-500);
        color: white;
      }

      &:hover:not(.rv-tabs__tab--disabled):not(.rv-tabs__tab--active) {
        border-color: var(--primary-400);
        color: var(--primary-300);
      }
    }
  }

  // 尺寸
  &--small {
    .rv-tabs__tab {
      padding: 6px 12px;
      font-size: 0.8rem;
    }
  }

  &--large {
    .rv-tabs__tab {
      padding: 14px 20px;
      font-size: 1rem;
    }
  }

  &__content {
    padding: 16px 0;
  }
}
</style>
