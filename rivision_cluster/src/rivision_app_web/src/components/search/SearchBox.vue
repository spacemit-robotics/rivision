/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/SearchBox.vue
 * @Brief     :    Reusable search input row - mode tabs, free-text field,
 *                 call-to-action. Debounced so rapid typing only fires one
 *                 search.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, watch, computed } from 'vue'
import { useSearchStore } from '@/stores'
import { debounce } from 'lodash-es'
import type { SearchMode } from '@/types'

const emit = defineEmits<{
  (e: 'search', query: string): void
}>()

const searchStore = useSearchStore()
const inputRef = ref<HTMLTextAreaElement | null>(null)
const localQuery = ref('')
const activeMode = ref<SearchMode>('smart')

const modes = [
  { id: 'smart' as SearchMode, label: '文本', icon: '📝' },
  { id: 'image' as SearchMode, label: '图片', icon: '🖼️' },
  { id: 'behavior' as SearchMode, label: '行为', icon: '🎯' },
]

const placeholder = computed(() => {
  switch (activeMode.value) {
    case 'image':
      return '上传图片或输入描述...'
    case 'behavior':
      return '描述您要检测的行为，例如：徘徊、摔倒、打架...'
    default:
      return '用自然语言描述您要搜索的内容，例如：今天下午3点到5点，穿红色衣服的男人在仓库门口徘徊...'
  }
})

// 防抖解析意图
const debouncedParseIntent = debounce(async (query: string) => {
  if (query.length > 5) {
    await searchStore.parseIntent(query)
  }
}, 500)

// 监听输入
watch(localQuery, (newQuery) => {
  searchStore.setQuery(newQuery)
  if (newQuery.length > 5 && activeMode.value === 'smart') {
    debouncedParseIntent(newQuery)
  }
})

// 自动调整高度
const autoResize = () => {
  if (inputRef.value) {
    inputRef.value.style.height = 'auto'
    inputRef.value.style.height = Math.min(inputRef.value.scrollHeight, 200) + 'px'
  }
}

// 发送搜索
const handleSubmit = () => {
  if (localQuery.value.trim()) {
    searchStore.setMode(activeMode.value)
    emit('search', localQuery.value)
  }
}

// 键盘事件
const handleKeyDown = (e: KeyboardEvent) => {
  if (e.key === 'Enter' && (e.ctrlKey || !e.shiftKey)) {
    e.preventDefault()
    handleSubmit()
  }
}

// 选择模式
const selectMode = (mode: SearchMode) => {
  activeMode.value = mode
  searchStore.setMode(mode)
}

// 上传文件
const triggerUpload = (type: 'image') => {
  const input = document.createElement('input')
  input.type = 'file'
  input.accept = 'image/*'
  input.onchange = async (e) => {
    const file = (e.target as HTMLInputElement).files?.[0]
    if (!file) return

    activeMode.value = 'image'
    searchStore.setMode('image')
    localQuery.value = localQuery.value || `图片搜索 ${file.name}`
    searchStore.setQuery(localQuery.value)
    await searchStore.imageSearch(file, localQuery.value)
    emit('search', localQuery.value)
  }
  input.click()
}

// 快捷示例
const quickExamples = [
  '找一个穿红色衣服的男人',
  '找一辆蓝色SUV',
  '下午3点仓库门口的人员活动',
  '检测是否有烟火异常',
  '员工考勤异常记录',
]

const setExample = (example: string) => {
  localQuery.value = example
  searchStore.setQuery(example)
}

// 暴露方法给父组件
defineExpose({
  focus: () => inputRef.value?.focus(),
  clear: () => {
    localQuery.value = ''
    searchStore.setQuery('')
  },
  getQuery: () => localQuery.value,
})
</script>

<template>
  <div class="search-box-v2">
    <!-- 搜索头部 -->
    <div class="search-header">
      <div class="search-title">
        <span class="title-icon">🔍</span>
        <span>智能视频内容搜索</span>
      </div>
      <div class="mode-tabs">
        <button
          v-for="mode in modes"
          :key="mode.id"
          class="mode-tab"
          :class="{ active: activeMode === mode.id }"
          @click="selectMode(mode.id)"
        >
          <span class="mode-icon">{{ mode.icon }}</span>
          <span class="mode-label">{{ mode.label }}</span>
        </button>
      </div>
    </div>

    <!-- 搜索输入区 -->
    <div class="search-input-area">
      <textarea
        ref="inputRef"
        v-model="localQuery"
        class="search-textarea"
        :placeholder="placeholder"
        rows="3"
        @input="autoResize"
        @keydown="handleKeyDown"
      />
      <div class="search-toolbar">
        <div class="toolbar-left">
          <button class="toolbar-btn" title="上传图片" @click="triggerUpload('image')">
            <span>📎</span>
            <span>上传图片</span>
          </button>
        </div>
        <button class="search-action-btn" :disabled="!localQuery.trim()" @click="handleSubmit">
          <span>🔍</span>
          <span>开始搜索</span>
        </button>
      </div>
    </div>

    <!-- 快捷示例 -->
    <div class="quick-examples">
      <span class="examples-label">试试这样问：</span>
      <div class="examples-list">
        <button
          v-for="example in quickExamples"
          :key="example"
          class="example-chip"
          @click="setExample(example)"
        >
          {{ example }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.search-box-v2 {
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-xl);
  padding: 24px;
  margin-bottom: 24px;
  animation: fadeIn 0.3s ease-out;
}

.search-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 20px;
}

.search-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 1.1rem;
  font-weight: 600;
  color: var(--text-primary);

  .title-icon {
    font-size: 1.2rem;
  }
}

.mode-tabs {
  display: flex;
  gap: 8px;
}

.mode-tab {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 8px 16px;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  font-size: 0.85rem;
  color: var(--text-secondary);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    border-color: var(--primary-500);
    color: var(--primary-400);
  }

  &.active {
    background: var(--primary-600);
    border-color: var(--primary-600);
    color: white;
  }

  .mode-icon {
    font-size: 1rem;
  }
}

.search-input-area {
  background: var(--bg-secondary);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-lg);
  padding: 16px;
  margin-bottom: 20px;
  transition: border-color 0.15s ease;

  &:focus-within {
    border-color: var(--primary-500);
  }
}

.search-textarea {
  width: 100%;
  background: transparent;
  border: none;
  outline: none;
  font-size: 1.05rem;
  color: var(--text-primary);
  resize: none;
  min-height: 80px;
  font-family: var(--font-family);
  line-height: 1.6;

  &::placeholder {
    color: var(--text-muted);
  }
}

.search-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid var(--border-subtle);
}

.toolbar-left {
  display: flex;
  gap: 8px;
}

.toolbar-btn {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 8px 12px;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  font-size: 0.8rem;
  color: var(--text-secondary);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    border-color: var(--primary-500);
    color: var(--primary-400);
  }
}

.search-action-btn {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 24px;
  background: linear-gradient(135deg, var(--primary-600), var(--primary-700));
  color: white;
  border: none;
  border-radius: var(--radius-md);
  font-size: 0.95rem;
  font-weight: 600;
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover:not(:disabled) {
    transform: translateY(-1px);
    box-shadow: 0 4px 16px rgba(99, 102, 241, 0.4);
  }

  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
}

.quick-examples {
  text-align: center;
}

.examples-label {
  display: block;
  font-size: 0.9rem;
  color: var(--text-muted);
  margin-bottom: 12px;
}

.examples-list {
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 10px;
}

.example-chip {
  padding: 8px 16px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: 50px;
  font-size: 0.85rem;
  color: var(--text-secondary);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    border-color: var(--primary-400);
    color: var(--primary-400);
    background: rgba(99, 102, 241, 0.08);
    transform: translateY(-2px);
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
