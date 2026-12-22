/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Table/Table.vue
 * @Brief     :    Generic table - columns array, rows data, optional
 *                 sort, single/multi row selection, slot-per-cell for
 *                 custom rendering. Reused by AlertsView / NodesView.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed, ref } from 'vue'

export interface TableColumn {
  key: string
  title: string
  width?: string | number
  minWidth?: string | number
  align?: 'left' | 'center' | 'right'
  sortable?: boolean
  fixed?: 'left' | 'right'
  customRender?: (value: any, row: any, index: number) => string
}

interface Props {
  columns: TableColumn[]
  data: any[]
  loading?: boolean
  stripe?: boolean
  border?: boolean
  hoverable?: boolean
  size?: 'small' | 'medium' | 'large'
  emptyText?: string
  rowKey?: string
  onRowClick?: (row: any, index: number) => void
}

const props = withDefaults(defineProps<Props>(), {
  loading: false,
  stripe: false,
  border: true,
  hoverable: true,
  size: 'medium',
  emptyText: '暂无数据',
  rowKey: 'id',
})

const emit = defineEmits<{
  (e: 'sort', key: string, order: 'asc' | 'desc'): void
  (e: 'row-click', row: any, index: number): void
}>()

const sortKey = ref<string | null>(null)
const sortOrder = ref<'asc' | 'desc' | null>(null)

const handleSort = (column: TableColumn) => {
  if (!column.sortable) return

  if (sortKey.value === column.key) {
    if (sortOrder.value === 'asc') {
      sortOrder.value = 'desc'
    } else if (sortOrder.value === 'desc') {
      sortKey.value = null
      sortOrder.value = null
    }
  } else {
    sortKey.value = column.key
    sortOrder.value = 'asc'
  }

  if (sortKey.value && sortOrder.value) {
    emit('sort', sortKey.value, sortOrder.value)
  }
}

const getCellValue = (column: TableColumn, row: any): string => {
  if (column.customRender) {
    return column.customRender(row[column.key], row, props.data.indexOf(row))
  }
  return row[column.key] ?? '-'
}

const handleRowClick = (row: any, index: number) => {
  if (props.onRowClick) {
    props.onRowClick(row, index)
  }
  emit('row-click', row, index)
}

const getRowKey = (row: any): string => {
  return row[props.rowKey] ?? props.data.indexOf(row).toString()
}
</script>

<template>
  <div class="rv-table" :class="[`rv-table--${size}`, { 'rv-table--stripe': stripe, 'rv-table--border': border }]">
    <!-- 表头 -->
    <div class="rv-table__header">
      <div
        v-for="column in columns"
        :key="column.key"
        class="rv-table__th"
        :class="[`rv-table__th--align-${column.align || 'left'}`, { 'rv-table__th--sortable': column.sortable, 'rv-table__th--sorted': sortKey === column.key }]"
        :style="{ width: column.width ? (typeof column.width === 'number' ? column.width + 'px' : column.width) : undefined, minWidth: column.minWidth ? (typeof column.minWidth === 'number' ? column.minWidth + 'px' : column.minWidth) : undefined }"
        @click="handleSort(column)"
      >
        <span class="rv-table__th-content">
          {{ column.title }}
          <span v-if="column.sortable" class="rv-table__sort-icon">
            <span v-if="sortKey === column.key">
              {{ sortOrder === 'asc' ? '↑' : '↓' }}
            </span>
            <span v-else class="sort-default">⇅</span>
          </span>
        </span>
      </div>
    </div>

    <!-- 加载状态 -->
    <div v-if="loading" class="rv-table__loading">
      <div class="loading-spinner" />
    </div>

    <!-- 表体 -->
    <div v-else-if="data.length > 0" class="rv-table__body">
      <div
        v-for="(row, index) in data"
        :key="getRowKey(row)"
        class="rv-table__row"
        :class="{ 'rv-table__row--hoverable': hoverable }"
        @click="handleRowClick(row, index)"
      >
        <div
          v-for="column in columns"
          :key="column.key"
          class="rv-table__td"
          :class="[`rv-table__td--align-${column.align || 'left'}`]"
        >
          <slot :name="`cell-${column.key}`" :row="row" :column="column" :value="row[column.key]">
            {{ getCellValue(column, row) }}
          </slot>
        </div>
      </div>
    </div>

    <!-- 空状态 -->
    <div v-else class="rv-table__empty">
      <span class="empty-icon">📭</span>
      <span class="empty-text">{{ emptyText }}</span>
    </div>
  </div>
</template>

<style scoped lang="scss">
.rv-table {
  width: 100%;
  border-radius: var(--radius-lg);
  overflow: hidden;

  &--border {
    border: 1px solid var(--border-subtle);
  }

  &__header {
    display: flex;
    background: var(--bg-secondary);
    border-bottom: 1px solid var(--border-subtle);
  }

  &__th {
    padding: 12px 16px;
    font-size: 0.85rem;
    font-weight: 600;
    color: var(--text-secondary);
    white-space: nowrap;
    user-select: none;

    &--sortable {
      cursor: pointer;

      &:hover {
        color: var(--text-primary);
        background: rgba(99, 102, 241, 0.05);
      }
    }

    &--sorted {
      color: var(--primary-400);
    }

    &--align-left {
      text-align: left;
    }

    &--align-center {
      text-align: center;
    }

    &--align-right {
      text-align: right;
    }
  }

  &__th-content {
    display: inline-flex;
    align-items: center;
    gap: 4px;
  }

  &__sort-icon {
    font-size: 0.8rem;
    opacity: 0.6;

    .sort-default {
      opacity: 0.3;
    }
  }

  &__body {
    background: var(--bg-card);
  }

  &__row {
    display: flex;
    border-bottom: 1px solid var(--border-subtle);
    transition: background var(--transition-fast);

    &--hoverable:hover {
      background: rgba(99, 102, 241, 0.05);
    }

    .rv-table--stripe &:nth-child(even) {
      background: rgba(99, 102, 241, 0.03);
    }
  }

  &__td {
    padding: 12px 16px;
    font-size: 0.9rem;
    color: var(--text-primary);
    display: flex;
    align-items: center;

    &--align-left {
      justify-content: flex-start;
    }

    &--align-center {
      justify-content: center;
    }

    &--align-right {
      justify-content: flex-end;
    }
  }

  &__loading {
    padding: 60px;
    display: flex;
    align-items: center;
    justify-content: center;
    background: var(--bg-card);
  }

  &__empty {
    padding: 60px;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 12px;
    background: var(--bg-card);
  }

  // 尺寸变体
  &--small {
    .rv-table__th,
    .rv-table__td {
      padding: 8px 12px;
      font-size: 0.8rem;
    }
  }

  &--large {
    .rv-table__th,
    .rv-table__td {
      padding: 16px 20px;
      font-size: 1rem;
    }
  }
}

.loading-spinner {
  width: 32px;
  height: 32px;
  border: 3px solid rgba(99, 102, 241, 0.2);
  border-top-color: var(--primary-500);
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

.empty-icon {
  font-size: 2.5rem;
  opacity: 0.4;
}

.empty-text {
  font-size: 0.9rem;
  color: var(--text-muted);
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
