<script setup lang="ts">
import { computed } from 'vue'
import type { AdviceItem } from '@/types/plugin'
import Card from '@/components/ui/Card.vue'
import Tag from '@/components/ui/Tag.vue'
import Empty from '@/components/ui/Empty.vue'

interface Props {
  items: AdviceItem[]
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const emit = defineEmits<{
  (e: 'itemClick', item: AdviceItem): void
  (e: 'actionClick', item: AdviceItem, action: string): void
}>()

// Priority config
const priorityConfig: Record<string, { color: string; label: string }> = {
  low: { color: 'info', label: '低' },
  medium: { color: 'warning', label: '中' },
  high: { color: 'danger', label: '高' },
}

const getPriorityConfig = (priority: string) => {
  return priorityConfig[priority] || priorityConfig.low
}

const handleItemClick = (item: AdviceItem) => {
  emit('itemClick', item)
}

const handleActionClick = (item: AdviceItem, action: string, e: Event) => {
  e.stopPropagation()
  emit('actionClick', item, action)
}
</script>

<template>
  <div class="advice-list" :class="{ 'advice-list--compact': compact }">
    <!-- Header -->
    <div class="advice-list__header">
      <h3 class="advice-list__title">💡 优化建议</h3>
      <span class="advice-list__count">{{ items.length }} 条建议</span>
    </div>

    <!-- Empty State -->
    <Empty v-if="items.length === 0" height="150px" description="暂无建议" />

    <!-- Advice Items -->
    <div v-else class="advice-list__items">
      <div
        v-for="item in items"
        :key="item.id"
        class="advice-item"
        @click="handleItemClick(item)"
      >
        <!-- Priority Badge -->
        <div class="advice-item__header">
          <Tag
            :type="(getPriorityConfig(item.priority).color as any)"
            size="small"
          >
            {{ getPriorityConfig(item.priority).label }}优先级
          </Tag>
          <Tag v-if="item.category" type="default" size="small">
            {{ item.category }}
          </Tag>
        </div>

        <!-- Title -->
        <h4 class="advice-item__title">{{ item.title }}</h4>

        <!-- Description -->
        <p class="advice-item__description">{{ item.description }}</p>

        <!-- Actions -->
        <div v-if="item.actions?.length" class="advice-item__actions">
          <button
            v-for="action in item.actions"
            :key="action.label"
            class="advice-item__action"
            @click="handleActionClick(item, action.type, $event)"
          >
            {{ action.label }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.advice-list {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.advice-list__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}

.advice-list__title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
}

.advice-list__count {
  font-size: 0.85rem;
  color: var(--text-muted);
}

.advice-list__items {
  display: flex;
  flex-direction: column;
}

.advice-item {
  padding: 16px 20px;
  border-bottom: 1px solid var(--border-subtle);
  cursor: pointer;
  transition: background var(--transition-fast);
}

.advice-item:last-child {
  border-bottom: none;
}

.advice-item:hover {
  background: var(--bg-secondary);
}

.advice-item__header {
  display: flex;
  gap: 8px;
  margin-bottom: 8px;
}

.advice-item__title {
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 6px;
}

.advice-item__description {
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.5;
  margin-bottom: 8px;
}

.advice-item__actions {
  display: flex;
  gap: 8px;
}

.advice-item__action {
  padding: 6px 12px;
  background: transparent;
  border: 1px solid var(--border-default);
  border-radius: var(--radius-sm);
  color: var(--text-secondary);
  font-size: 0.8rem;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.advice-item__action:hover {
  background: var(--primary-600);
  border-color: var(--primary-600);
  color: white;
}

/* Compact mode */
.advice-list--compact .advice-item {
  padding: 12px 16px;
}

.advice-list--compact .advice-item__title {
  font-size: 0.9rem;
}

.advice-list--compact .advice-item__description {
  font-size: 0.8rem;
  -webkit-line-clamp: 2;
  display: -webkit-box;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
</style>
