/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/SearchResult.vue
 * @Brief     :    Single search result card - thumbnail, score, camera,
 *                 timestamp, recall path badges. Has a `compact` mode
 *                 for use in dense result lists.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed, ref } from 'vue'
import { useSearchStore } from '@/stores'
import type { SearchResult } from '@/types'

interface Props {
  result: SearchResult
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const emit = defineEmits<{
  (e: 'click', result: SearchResult): void
  (e: 'trajectory', result: SearchResult): void
  (e: 'detail', result: SearchResult): void
  (e: 'play', result: SearchResult): void
  (e: 'feedback', result: SearchResult, helpful: boolean): void
}>()

const searchStore = useSearchStore()
const feedbackState = ref<'idle' | 'positive' | 'negative'>('idle')

async function handleFeedback(helpful: boolean) {
  if (feedbackState.value !== 'idle') return
  feedbackState.value = helpful ? 'positive' : 'negative'
  try {
    await searchStore.submitFeedback(props.result.id, helpful)
  } catch { /* 反馈失败不阻塞 UI */ }
  emit('feedback', props.result, helpful)
}

// 格式化时间
const formatTime = (timestamp: number) => {
  const date = new Date(timestamp)
  return date.toLocaleTimeString('zh-CN', {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

// 格式化日期
const formatDate = (timestamp: number) => {
  const date = new Date(timestamp)
  return date.toLocaleDateString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
  })
}

// 置信度百分比
const confidencePercent = computed(() => Math.round(props.result.score * 100))

// 置信度颜色
const confidenceColor = computed(() => {
  const percent = confidencePercent.value
  if (percent >= 90) return 'high'
  if (percent >= 70) return 'medium'
  return 'low'
})

// 召回路径配置：路径 → 图标 + 颜色
const recallPathConfig: Record<string, { icon: string; label: string; color: string }> = {
  semantic: { icon: '🧠', label: '语义', color: '#ec4899' },
  image_similarity: { icon: '📹', label: '图像相似', color: '#06b6d4' },
  text_match: { icon: '📝', label: '文本匹配', color: '#22c55e' },
  reid: { icon: '👤', label: 'ReID', color: '#f59e0b' },
  behavior: { icon: '🏃', label: '行为', color: '#8b5cf6' },
  face: { icon: '🔐', label: '人脸', color: '#3b82f6' },
}

// UX2-FIX: 六路召回路径标签
const recallPathTags = computed(() => {
  const paths = props.result.recallPaths ?? []
  return paths.map(p => recallPathConfig[p] ?? { icon: '🔍', label: p, color: '#94a3b8' })
})

// 生成唯一键：优先级 id > detectionId > cameraId+timestamp 组合
const getResultKey = (result: SearchResult): string => {
  if (result.id) return result.id
  if ((result as any).detectionId) return (result as any).detectionId
  return `${result.cameraId || 'unknown'}-${result.timestamp || 0}`
}

// 获取主要检测标签
const mainTags = computed(() => {
  if (!props.result.detections || props.result.detections.length === 0) {
    return props.result.tags.slice(0, 3)
  }
  return props.result.detections.slice(0, 2).map((d) => d.label)
})
</script>

<template>
  <div
    class="search-result-card"
    :class="{ 'search-result-card--compact': compact }"
    @click="emit('click', result)"
  >
    <!-- 缩略图 -->
    <div class="card-thumbnail">
      <img :src="result.thumbnailUrl" :alt="result.cameraName" loading="lazy" />
      <!-- 摄像头标签 -->
      <span class="camera-tag">{{ result.cameraName }}</span>
      <!-- 时间标签 -->
      <span class="time-tag">
        <span class="date">{{ formatDate(result.timestamp) }}</span>
        <span class="time">{{ formatTime(result.timestamp) }}</span>
      </span>
      <!-- 置信度标签 -->
      <span class="score-tag" :class="[`score-${confidenceColor}`]">
        {{ confidencePercent }}%
      </span>
      <!-- 播放按钮 -->
      <button class="play-btn" @click.stop="emit('play', result)" v-if="result.videoUrl">
        ▶
      </button>
    </div>

    <!-- 信息区域 -->
    <div class="card-info">
      <!-- 位置 -->
      <div class="info-location">
        <span class="location-icon">📍</span>
        <span class="location-text">{{ result.location || result.cameraName }}</span>
      </div>

      <!-- 置信度进度条 -->
      <div class="confidence-section">
        <div class="confidence-bar">
          <div
            class="confidence-fill"
            :class="[`fill-${confidenceColor}`]"
            :style="{ width: `${confidencePercent}%` }"
          />
        </div>
        <span class="confidence-value" :class="[`text-${confidenceColor}`]">
          {{ confidencePercent }}%
        </span>
      </div>

      <!-- UX2-FIX: 六路召回路径标签 -->
      <div class="recall-section" v-if="recallPathTags.length > 0">
        <span
          v-for="tag in recallPathTags"
          :key="tag.label"
          class="recall-tag"
          :style="{ borderColor: tag.color + '60', background: tag.color + '15', color: tag.color }"
          :title="`通过 ${tag.label} 召回`"
        >
          {{ tag.icon }} {{ tag.label }}
        </span>
      </div>

      <!-- 标签 -->
      <div class="tags-section" v-if="mainTags.length > 0">
        <span v-for="tag in mainTags" :key="tag" class="tag">
          {{ tag }}
        </span>
      </div>

      <!-- 操作按钮 -->
      <div class="actions-section">
        <button class="action-btn" @click.stop="emit('trajectory', result)">
          <span>🛤️</span>
          <span>轨迹</span>
        </button>
        <button class="action-btn" @click.stop="emit('detail', result)">
          <span>📋</span>
          <span>详情</span>
        </button>
        <button
          class="action-btn feedback-btn"
          :class="{ 'feedback-positive': feedbackState === 'positive' }"
          :disabled="feedbackState !== 'idle'"
          @click.stop="handleFeedback(true)"
          title="反馈有用"
        >
          <span>{{ feedbackState === 'positive' ? '✓' : '👍' }}</span>
        </button>
        <button
          class="action-btn feedback-btn"
          :class="{ 'feedback-negative': feedbackState === 'negative' }"
          :disabled="feedbackState !== 'idle'"
          @click.stop="handleFeedback(false)"
          title="反馈无用"
        >
          <span>{{ feedbackState === 'negative' ? '✗' : '👎' }}</span>
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.search-result-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
  cursor: pointer;
  transition: all 0.2s ease;

  &:hover {
    border-color: var(--primary-500);
    transform: translateY(-4px);
    box-shadow: 0 8px 24px rgba(0, 0, 0, 0.3), 0 0 20px rgba(99, 102, 241, 0.15);

    .card-thumbnail img {
      transform: scale(1.05);
    }

    .play-btn {
      opacity: 1;
      transform: scale(1);
    }
  }

  &--compact {
    .card-thumbnail {
      height: 80px;
    }

    .card-info {
      padding: 10px;
    }

    .confidence-section,
    .tags-section,
    .actions-section {
      display: none;
    }
  }
}

.card-thumbnail {
  position: relative;
  aspect-ratio: 16 / 9;
  background: var(--bg-elevated);
  overflow: hidden;

  img {
    width: 100%;
    height: 100%;
    object-fit: cover;
    transition: transform 0.3s ease;
  }
}

.camera-tag {
  position: absolute;
  top: 8px;
  left: 8px;
  padding: 4px 8px;
  background: rgba(99, 102, 241, 0.9);
  border-radius: var(--radius-sm);
  font-size: 0.7rem;
  color: white;
  font-weight: 500;
}

.time-tag {
  position: absolute;
  bottom: 8px;
  left: 8px;
  display: flex;
  gap: 4px;
  padding: 4px 8px;
  background: rgba(0, 0, 0, 0.75);
  backdrop-filter: blur(4px);
  border-radius: var(--radius-sm);
  font-size: 0.7rem;
  font-family: var(--font-mono);
  color: white;

  .date {
    color: var(--accent-400);
  }

  .time {
    color: var(--accent-300);
    font-weight: 500;
  }
}

.score-tag {
  position: absolute;
  top: 8px;
  right: 8px;
  padding: 4px 8px;
  border-radius: var(--radius-sm);
  font-size: 0.75rem;
  font-weight: 600;
  color: white;

  &.score-high {
    background: rgba(16, 185, 129, 0.9);
    box-shadow: 0 0 10px rgba(16, 185, 129, 0.4);
  }

  &.score-medium {
    background: rgba(245, 158, 11, 0.9);
    box-shadow: 0 0 10px rgba(245, 158, 11, 0.4);
  }

  &.score-low {
    background: rgba(239, 68, 68, 0.9);
  }
}

.play-btn {
  position: absolute;
  inset: 0;
  margin: auto;
  width: 48px;
  height: 48px;
  background: rgba(99, 102, 241, 0.9);
  border: none;
  border-radius: 50%;
  color: white;
  font-size: 1.2rem;
  cursor: pointer;
  opacity: 0;
  transform: scale(0.8);
  transition: all 0.2s ease;
  display: flex;
  align-items: center;
  justify-content: center;

  &:hover {
    background: var(--primary-500);
    box-shadow: 0 0 20px rgba(99, 102, 241, 0.5);
  }
}

.card-info {
  padding: 14px;
}

.info-location {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-bottom: 10px;
}

.location-icon {
  font-size: 0.9rem;
}

.location-text {
  font-size: 0.9rem;
  font-weight: 600;
  color: var(--text-primary);
}

.confidence-section {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 10px;
}

.confidence-bar {
  flex: 1;
  height: 4px;
  background: var(--bg-elevated);
  border-radius: 2px;
  overflow: hidden;
}

.confidence-fill {
  height: 100%;
  border-radius: 2px;
  transition: width 0.3s ease;

  &.fill-high {
    background: linear-gradient(90deg, var(--success), var(--accent-500));
  }

  &.fill-medium {
    background: linear-gradient(90deg, var(--warning), var(--gold-400));
  }

  &.fill-low {
    background: linear-gradient(90deg, var(--error), #f87171);
  }
}

.confidence-value {
  font-size: 0.75rem;
  font-weight: 600;
  font-family: var(--font-mono);
  min-width: 40px;
  text-align: right;

  &.text-high {
    color: var(--success);
  }

  &.text-medium {
    color: var(--warning);
  }

  &.text-low {
    color: var(--error);
  }
}

// UX2-FIX: 六路召回路径标签
.recall-section {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
  margin-bottom: 8px;
}

.recall-tag {
  padding: 2px 6px;
  border-radius: 4px;
  border: 1px solid;
  font-size: 0.65rem;
  font-weight: 600;
  cursor: default;
}

.tags-section {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 10px;
}

.tag {
  padding: 3px 8px;
  background: rgba(99, 102, 241, 0.1);
  border-radius: var(--radius-sm);
  font-size: 0.7rem;
  color: var(--primary-300);
}

.actions-section {
  display: flex;
  gap: 8px;
}

.action-btn {
  flex: 1;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 4px;
  padding: 8px 0;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  font-size: 0.75rem;
  color: var(--text-secondary);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover:not(:disabled) {
    border-color: var(--primary-500);
    color: var(--primary-400);
    background: rgba(99, 102, 241, 0.05);
  }

  &:disabled {
    opacity: 0.6;
    cursor: not-allowed;
  }
}

.feedback-btn {
  flex: 0 0 36px;
  padding: 6px 0;
  font-size: 0.95rem;

  &.feedback-positive {
    background: rgba(16, 185, 129, 0.15);
    border-color: var(--success);
    color: var(--success);
  }

  &.feedback-negative {
    background: rgba(239, 68, 68, 0.15);
    border-color: var(--error);
    color: var(--error);
  }
}
</style>
