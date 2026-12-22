/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/IntentTags.vue
 * @Brief     :    Renders the parsed ParsedIntent as a pill row so users
 *                 see what the LLM understood (time range, location,
 *                 object types, behaviour). Clicking a pill removes it.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'
import { useSearchStore } from '@/stores'

const searchStore = useSearchStore()

// 意图标签配置
interface IntentTag {
  key: string
  icon: string
  label: string
  value: string
  color?: string
}

const intentTags = computed<IntentTag[]>(() => {
  const tags: IntentTag[] = []
  const intent = searchStore.intent

  if (!intent) return tags

  // 时间范围
  if (intent.timeRange) {
    const start = new Date(intent.timeRange.start)
    const end = new Date(intent.timeRange.end)
    const startStr = `${start.getHours()}:${String(start.getMinutes()).padStart(2, '0')}`
    const endStr = `${end.getHours()}:${String(end.getMinutes()).padStart(2, '0')}`
    tags.push({
      key: 'time',
      icon: '⏰',
      label: '时间',
      value: `${startStr}-${endStr}`,
      color: 'time',
    })
  }

  // 性别
  if (intent.person?.gender) {
    const genderLabel = intent.person.gender === 'male' ? '男性' : '女性'
    tags.push({
      key: 'gender',
      icon: intent.person.gender === 'male' ? '👨' : '👩',
      label: '性别',
      value: genderLabel,
      color: 'gender',
    })
  }

  // 衣物颜色
  if (intent.person?.clothing?.length) {
    tags.push({
      key: 'clothing',
      icon: '👕',
      label: '衣物',
      value: intent.person.clothing.join('、'),
      color: 'clothing',
    })
  }

  // 年龄范围
  if (intent.person?.ageRange) {
    const [min, max] = intent.person.ageRange
    tags.push({
      key: 'age',
      icon: '👤',
      label: '年龄',
      value: `${min}-${max}岁`,
      color: 'age',
    })
  }

  // 位置
  if (intent.location?.length) {
    tags.push({
      key: 'location',
      icon: '📍',
      label: '位置',
      value: intent.location.join('、'),
      color: 'location',
    })
  }

  // 行为
  if (intent.behavior?.length) {
    tags.push({
      key: 'behavior',
      icon: '🚶',
      label: '行为',
      value: intent.behavior.join('、'),
      color: 'behavior',
    })
  }

  // 车辆类型
  if (intent.vehicle?.type) {
    tags.push({
      key: 'vehicleType',
      icon: '🚗',
      label: '车辆',
      value: intent.vehicle.type,
      color: 'vehicle',
    })
  }

  // 车辆颜色
  if (intent.vehicle?.color) {
    tags.push({
      key: 'vehicleColor',
      icon: '🎨',
      label: '颜色',
      value: intent.vehicle.color,
      color: 'vehicle',
    })
  }

  // 物体
  if (intent.objects?.length) {
    tags.push({
      key: 'objects',
      icon: '📦',
      label: '物体',
      value: intent.objects.join('、'),
      color: 'objects',
    })
  }

  return tags
})

const emit = defineEmits<{ (e: 'intent-change'): void }>()

// 移除某个意图标签后自动重新发起搜索（意图标签可否定）
const removeTag = async (key: string) => {
  const intent = searchStore.intent
  if (!intent) return

  const newIntent = { ...intent }
  switch (key) {
    case 'time':
      newIntent.timeRange = undefined
      break
    case 'gender':
      if (newIntent.person) {
        newIntent.person = { ...newIntent.person, gender: undefined }
      }
      break
    case 'clothing':
      if (newIntent.person) {
        newIntent.person = { ...newIntent.person, clothing: [] }
      }
      break
    case 'age':
      if (newIntent.person) {
        newIntent.person = { ...newIntent.person, ageRange: undefined }
      }
      break
    case 'location':
      newIntent.location = []
      break
    case 'behavior':
      newIntent.behavior = []
      break
    case 'vehicleType':
    case 'vehicleColor':
      if (newIntent.vehicle) {
        newIntent.vehicle = { ...newIntent.vehicle, type: undefined, color: undefined }
      }
      break
    case 'objects':
      newIntent.objects = []
      break
  }

  searchStore.setIntent(newIntent)
  emit('intent-change')
}

const editIntent = () => {
  const searchBox = document.querySelector('.search-textarea') as HTMLTextAreaElement
  if (searchBox) {
    searchBox.focus()
    if (typeof searchBox.select === 'function') {
      try { searchBox.select() } catch { /* textarea 不支持 select */ }
    }
    const len = searchBox.value.length
    searchBox.setSelectionRange?.(len, len)
  }
}

// 全部清除
const clearAll = () => {
  searchStore.reset()
  emit('intent-change')
}
</script>

<template>
  <div class="intent-tags" v-if="searchStore.hasIntent && intentTags.length > 0">
    <div class="tags-header">
      <div class="tags-title">
        <span class="title-icon">🧠</span>
        <span>AI 意图解析</span>
        <span class="confidence" v-if="searchStore.intent?.confidence">
          ({{ (searchStore.intent.confidence * 100).toFixed(0) }}%)
        </span>
      </div>
      <div class="tags-actions">
        <button class="tags-clear" @click="clearAll">
          <span>🗑️</span>
          <span>清除</span>
        </button>
        <button class="tags-edit" @click="editIntent">
          <span>✏️</span>
          <span>编辑</span>
        </button>
      </div>
    </div>

    <div class="tags-list">
      <div
        v-for="tag in intentTags"
        :key="tag.key"
        class="intent-tag"
        :class="[`intent-tag--${tag.color}`]"
      >
        <span class="tag-icon">{{ tag.icon }}</span>
        <span class="tag-text">{{ tag.value }}</span>
        <button class="tag-remove" @click="removeTag(tag.key)" title="移除">
          ×
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.intent-tags {
  background: rgba(99, 102, 241, 0.05);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  padding: 16px 20px;
  margin-bottom: 20px;
  animation: fadeIn 0.3s ease-out;
}

.tags-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 16px;
}

.tags-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.9rem;
  font-weight: 600;
  color: var(--text-primary);

  .title-icon {
    font-size: 1rem;
  }

  .confidence {
    font-size: 0.8rem;
    color: var(--success);
    font-weight: normal;
  }
}

.tags-actions {
  display: flex;
  gap: 8px;
}

.tags-clear,
.tags-edit {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 6px 12px;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  font-size: 0.8rem;
  color: var(--text-muted);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    border-color: var(--primary-500);
    color: var(--primary-400);
  }
}

.tags-list {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
}

.intent-tag {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 8px 14px;
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: 50px;
  font-size: 0.9rem;
  color: var(--text-primary);
  transition: all 0.15s ease;

  &:hover {
    transform: translateY(-2px);

    .tag-remove {
      opacity: 1;
    }
  }

  &--time {
    border-color: rgba(6, 182, 212, 0.4);
    background: rgba(6, 182, 212, 0.1);

    .tag-icon {
      color: var(--accent-400);
    }
  }

  &--gender {
    border-color: rgba(168, 85, 247, 0.4);
    background: rgba(168, 85, 247, 0.1);

    .tag-icon {
      color: #a855f7;
    }
  }

  &--clothing,
  &--vehicle {
    border-color: rgba(239, 68, 68, 0.4);
    background: rgba(239, 68, 68, 0.1);

    .tag-icon {
      color: var(--error);
    }
  }

  &--location {
    border-color: rgba(245, 158, 11, 0.4);
    background: rgba(245, 158, 11, 0.1);

    .tag-icon {
      color: var(--gold-400);
    }
  }

  &--behavior {
    border-color: rgba(16, 185, 129, 0.4);
    background: rgba(16, 185, 129, 0.1);

    .tag-icon {
      color: var(--success);
    }
  }

  &--objects,
  &--age {
    border-color: rgba(99, 102, 241, 0.4);
    background: rgba(99, 102, 241, 0.1);

    .tag-icon {
      color: var(--primary-400);
    }
  }
}

.tag-icon {
  font-size: 1rem;
}

.tag-text {
  max-width: 200px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.tag-remove {
  width: 20px;
  height: 20px;
  border-radius: 50%;
  background: rgba(255, 255, 255, 0.1);
  border: none;
  color: var(--text-muted);
  font-size: 1rem;
  cursor: pointer;
  opacity: 0;
  transition: all 0.15s ease;
  display: flex;
  align-items: center;
  justify-content: center;

  &:hover {
    background: rgba(239, 68, 68, 0.3);
    color: var(--error);
  }
}

@keyframes fadeIn {
  from {
    opacity: 0;
    transform: translateY(-10px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}
</style>
