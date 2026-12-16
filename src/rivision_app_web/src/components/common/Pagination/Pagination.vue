/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Pagination/Pagination.vue
 * @Brief     :    Page-number pagination - total, current, page size,
 *                 jump-to-page, configurable layout string.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  total: number
  current: number
  pageSize?: number
  layout?: string
}

const props = withDefaults(defineProps<Props>(), {
  pageSize: 20,
  layout: 'prev, pager, next, jumper, total',
})

const emit = defineEmits<{
  (e: 'update:current', value: number): void
  (e: 'change', page: number): void
}>()

const pageCount = computed(() => Math.ceil(props.total / props.pageSize))

const handlePageChange = (page: number) => {
  if (page >= 1 && page <= pageCount.value && page !== props.current) {
    emit('update:current', page)
    emit('change', page)
  }
}

const handleInputChange = (e: Event) => {
  const value = parseInt((e.target as HTMLInputElement).value)
  if (!isNaN(value)) {
    handlePageChange(value)
  }
}
</script>

<template>
  <div class="rv-pagination">
    <span class="rv-pagination__total">共 {{ total }} 条</span>

    <div class="rv-pagination__controls">
      <button
        class="rv-pagination__btn"
        :disabled="current <= 1"
        @click="handlePageChange(current - 1)"
      >
        ‹
      </button>

      <template v-for="page in pageCount" :key="page">
        <span
          v-if="Math.abs(page - current) <= 2 || page === 1 || page === pageCount"
          class="rv-pagination__page"
          :class="{ active: page === current }"
          @click="handlePageChange(page)"
        >
          {{ page }}
        </span>
        <span
          v-else-if="
            (page === 2 && current > 4) ||
            (page === pageCount - 1 && current < pageCount - 3)
          "
          class="rv-pagination__ellipsis"
        >
          ...
        </span>
      </template>

      <button
        class="rv-pagination__btn"
        :disabled="current >= pageCount"
        @click="handlePageChange(current + 1)"
      >
        ›
      </button>
    </div>

    <div class="rv-pagination__jumper">
      <span>跳至</span>
      <input
        type="number"
        class="rv-pagination__input"
        :value="current"
        :min="1"
        :max="pageCount"
        @change="handleInputChange"
      />
      <span>页</span>
    </div>
  </div>
</template>

<style scoped lang="scss">
.rv-pagination {
  display: flex;
  align-items: center;
  gap: 16px;

  &__total {
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  &__controls {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  &__btn {
    width: 32px;
    height: 32px;
    background: var(--bg-secondary);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    color: var(--text-secondary);
    font-size: 1rem;
    cursor: pointer;
    transition: all var(--transition-fast);

    &:hover:not(:disabled) {
      background: rgba(99, 102, 241, 0.1);
      border-color: var(--primary-400);
      color: var(--primary-300);
    }

    &:disabled {
      opacity: 0.4;
      cursor: not-allowed;
    }
  }

  &__page {
    min-width: 32px;
    height: 32px;
    padding: 0 10px;
    background: var(--bg-secondary);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    color: var(--text-secondary);
    font-size: 0.85rem;
    cursor: pointer;
    display: flex;
    align-items: center;
    justify-content: center;
    transition: all var(--transition-fast);

    &:hover {
      background: rgba(99, 102, 241, 0.1);
      border-color: var(--primary-400);
      color: var(--primary-300);
    }

    &.active {
      background: var(--primary-500);
      border-color: var(--primary-500);
      color: white;
    }
  }

  &__ellipsis {
    color: var(--text-muted);
    padding: 0 8px;
  }

  &__jumper {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  &__input {
    width: 50px;
    padding: 6px 8px;
    background: var(--bg-secondary);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    color: var(--text-primary);
    font-size: 0.85rem;
    text-align: center;
    outline: none;

    &:focus {
      border-color: var(--primary-500);
    }
  }
}
</style>
