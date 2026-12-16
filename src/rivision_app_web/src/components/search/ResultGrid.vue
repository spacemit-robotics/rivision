/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/ResultGrid.vue
 * @Brief     :    Grid view of SearchResult cards with skeleton loading
 *                 and an empty state. Clicking a card bubbles up so the
 *                 parent view can open the preview modal.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed } from 'vue'
import type { SearchResult } from '@/types'
import SearchResultCard from './SearchResult.vue'

interface Props {
  results: SearchResult[]
  loading?: boolean
  total?: number
  searchTimeMs?: number
}

const props = withDefaults(defineProps<Props>(), {
  loading: false,
  total: 0,
  searchTimeMs: 0,
})

const emit = defineEmits<{
  (e: 'resultClick', result: SearchResult): void
  (e: 'trajectory', result: SearchResult): void
  (e: 'detail', result: SearchResult): void
  (e: 'play', result: SearchResult): void
  (e: 'loadMore'): void
}>()

// 视图模式
type ViewMode = 'grid' | 'list' | 'map'
const viewMode = ref<ViewMode>('grid')

const viewModes: { id: ViewMode; icon: string; label: string }[] = [
  { id: 'grid', icon: '▦', label: '网格' },
  { id: 'list', icon: '☰', label: '列表' },
  { id: 'map', icon: '🗺️', label: '地图' },
]

// 生成唯一键：优先级 id > detectionId > cameraId+timestamp 组合
const getResultKey = (result: SearchResult): string => {
  if (result.id) return result.id
  if ((result as any).detectionId) return (result as any).detectionId
  return `${result.cameraId || 'unknown'}-${result.timestamp || 0}`
}

// 格式化搜索时间
const formattedSearchTime = computed(() => {
  if (props.searchTimeMs < 1000) {
    return `${props.searchTimeMs}ms`
  }
  return `${(props.searchTimeMs / 1000).toFixed(1)}s`
})

// 结果卡片点击
const handleResultClick = (result: SearchResult) => {
  emit('resultClick', result)
}

// 轨迹点击
const handleTrajectory = (result: SearchResult) => {
  emit('trajectory', result)
}

// 详情点击
const handleDetail = (result: SearchResult) => {
  emit('detail', result)
}

// 播放点击
const handlePlay = (result: SearchResult) => {
  emit('play', result)
}

// 加载更多
const handleLoadMore = () => {
  emit('loadMore')
}
</script>

<template>
  <div class="result-grid-container">
    <!-- 结果头部 -->
    <div class="results-header">
      <div class="results-meta">
        <span class="meta-label">搜索结果</span>
        <span class="meta-divider">·</span>
        <span class="meta-count highlight">{{ total || results.length }}</span>
        <span class="meta-unit">条</span>
        <template v-if="searchTimeMs > 0">
          <span class="meta-divider">·</span>
          <span class="meta-time">耗时</span>
          <span class="meta-time-value highlight">{{ formattedSearchTime }}</span>
        </template>
      </div>

      <div class="view-controls">
        <button
          v-for="mode in viewModes"
          :key="mode.id"
          class="view-btn"
          :class="{ active: viewMode === mode.id }"
          @click="viewMode = mode.id"
        >
          <span class="btn-icon">{{ mode.icon }}</span>
          <span class="btn-label">{{ mode.label }}</span>
        </button>
      </div>
    </div>

    <!-- 加载状态 -->
    <div v-if="loading" class="loading-state">
      <div class="loading-spinner" />
      <div class="loading-text">AI 正在理解您的查询...</div>
    </div>

    <!-- 结果网格 -->
    <div
      v-else-if="results.length > 0"
      class="results-content"
      :class="[`view-${viewMode}`]"
    >
      <SearchResultCard
        v-for="result in results"
        :key="getResultKey(result)"
        :result="result"
        :compact="viewMode === 'list'"
        @click="handleResultClick"
        @trajectory="handleTrajectory"
        @detail="handleDetail"
        @play="handlePlay"
      />
    </div>

    <!-- 空结果 -->
    <div v-else class="empty-state">
      <div class="empty-icon">🔍</div>
      <div class="empty-title">未找到相关结果</div>
      <div class="empty-desc">尝试调整搜索关键词或时间范围</div>
    </div>

    <!-- 加载更多 -->
    <div v-if="results.length > 0 && total > results.length" class="load-more">
      <button class="load-more-btn" :disabled="loading" @click="handleLoadMore">
        <span v-if="loading">加载中...</span>
        <span v-else>加载更多</span>
        <span class="btn-hint">({{ results.length }}/{{ total }})</span>
      </button>
    </div>
    <div v-else-if="results.length > 0 && total > 0" class="all-loaded">
      ✓ 已展示全部 {{ total }} 条结果
    </div>
  </div>
</template>

<style scoped lang="scss">
.result-grid-container {
  animation: fadeIn 0.3s ease-out;
}

.results-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 20px;
  padding-bottom: 16px;
  border-bottom: 1px solid var(--border-subtle);
}

.results-meta {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.9rem;
  color: var(--text-secondary);
}

.meta-label {
  font-weight: 500;
}

.meta-divider {
  color: var(--text-muted);
}

.meta-count {
  font-weight: 600;
  font-family: var(--font-mono);
}

.meta-unit {
  color: var(--text-muted);
}

.meta-time {
  color: var(--text-muted);
}

.meta-time-value {
  font-weight: 600;
  font-family: var(--font-mono);
}

.highlight {
  color: var(--gold-400);
  text-shadow: var(--glow-gold);
}

.view-controls {
  display: flex;
  gap: 8px;
}

.view-btn {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 6px 12px;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  font-size: 0.8rem;
  color: var(--text-muted);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    border-color: var(--primary-500);
    color: var(--primary-400);
  }

  &.active {
    background: rgba(99, 102, 241, 0.1);
    border-color: var(--primary-400);
    color: var(--primary-300);
  }
}

.btn-icon {
  font-size: 0.9rem;
}

.results-content {
  &.view-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
    gap: 16px;
  }

  &.view-list {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  &.view-map {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
    gap: 16px;
  }
}

.loading-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 80px 20px;
}

.loading-spinner {
  width: 48px;
  height: 48px;
  border: 3px solid var(--border-default);
  border-top-color: var(--primary-500);
  border-radius: 50%;
  animation: spin 1s linear infinite;
  margin-bottom: 16px;
}

.loading-text {
  font-size: 0.9rem;
  color: var(--text-secondary);
}

.empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 80px 20px;
  text-align: center;
}

.empty-icon {
  font-size: 4rem;
  margin-bottom: 16px;
  opacity: 0.5;
}

.empty-title {
  font-size: 1.2rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 8px;
}

.empty-desc {
  font-size: 0.9rem;
  color: var(--text-muted);
}

.load-more {
  display: flex;
  justify-content: center;
  margin-top: 24px;
}

.load-more-btn {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 12px 32px;
  background: transparent;
  border: 1px solid var(--border-default);
  border-radius: var(--radius-md);
  font-size: 0.9rem;
  color: var(--text-secondary);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover:not(:disabled) {
    border-color: var(--primary-500);
    color: var(--primary-400);
    background: rgba(99, 102, 241, 0.05);
  }

  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
}

.all-loaded {
  text-align: center;
  margin-top: 24px;
  font-size: 0.85rem;
  color: var(--text-muted);
}

.btn-hint {
  font-size: 0.8rem;
  color: var(--text-muted);
}

@keyframes fadeIn {
  from {
    opacity: 0;
    transform: translateY(10px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
