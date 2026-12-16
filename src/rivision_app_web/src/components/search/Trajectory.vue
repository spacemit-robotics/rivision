/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/Trajectory.vue
 * @Brief     :    Renders a list of trajectory points as a mini-map or
 *                 timeline. Used in the SearchResultDetail panel.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'
import type { TrajectoryPoint } from '@/types'

interface Props {
  points: TrajectoryPoint[]
  height?: string
  showThumbnails?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  height: '120px',
  showThumbnails: true,
})

const emit = defineEmits<{
  (e: 'point-click', point: TrajectoryPoint): void
}>()

// 格式化时间
const formatTime = (timestamp: number) => {
  return new Date(timestamp).toLocaleTimeString('zh-CN', {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

// 获取时间跨度
const timeRange = computed(() => {
  if (props.points.length < 2) return { start: 0, end: 0 }
  const times = props.points.map((p) => p.timestamp)
  return {
    start: Math.min(...times),
    end: Math.max(...times),
  }
})

// 计算点的位置百分比
const getPointPosition = (point: TrajectoryPoint) => {
  const range = timeRange.value
  if (range.end === range.start) return 0
  return ((point.timestamp - range.start) / (range.end - range.start)) * 100
}

// 获取点的颜色
const getPointColor = (index: number) => {
  const colors = ['#10b981', '#3b82f6', '#f59e0b', '#ef4444', '#8b5cf6']
  return colors[index % colors.length]
}
</script>

<template>
  <div class="trajectory" :style="{ height }">
    <!-- 时间刻度 -->
    <div class="trajectory__timeline">
      <span class="timeline-label">{{ formatTime(timeRange.start) }}</span>
      <div class="timeline-bar">
        <div
          v-for="(point, index) in points"
          :key="point.cameraId + point.timestamp"
          class="timeline-point"
          :style="{
            left: getPointPosition(point) + '%',
            backgroundColor: getPointColor(index),
          }"
          @click="emit('point-click', point)"
        >
          <div class="point-tooltip">
            <div class="tooltip-time">{{ formatTime(point.timestamp) }}</div>
            <div class="tooltip-camera">{{ point.cameraName }}</div>
          </div>
        </div>
      </div>
      <span class="timeline-label">{{ formatTime(timeRange.end) }}</span>
    </div>

    <!-- 缩略图列表 -->
    <div v-if="showThumbnails && points.length > 0" class="trajectory__thumbnails">
      <div
        v-for="(point, index) in points"
        :key="point.cameraId + point.timestamp"
        class="thumbnail-item"
        @click="emit('point-click', point)"
      >
        <img v-if="point.thumbnailUrl" :src="point.thumbnailUrl" :alt="point.cameraName" />
        <div v-else class="thumbnail-placeholder">
          <span>{{ point.cameraName[0] }}</span>
        </div>
        <div class="thumbnail-label">{{ point.cameraName }}</div>
        <div class="thumbnail-time">{{ formatTime(point.timestamp) }}</div>
        <div class="thumbnail-connector" :style="{ borderColor: getPointColor(index) }" />
      </div>
    </div>

    <!-- 摄像头标签 -->
    <div class="trajectory__cameras">
      <span v-for="(point, index) in points" :key="point.cameraId" class="camera-tag">
        <span class="camera-dot" :style="{ backgroundColor: getPointColor(index) }" />
        {{ point.cameraName }}
      </span>
    </div>
  </div>
</template>

<style scoped lang="scss">
.trajectory {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 16px;
  background: var(--bg-secondary);
  border-radius: var(--radius-lg);

  &__timeline {
    display: flex;
    align-items: center;
    gap: 12px;
  }

  &__thumbnails {
    display: flex;
    gap: 8px;
    overflow-x: auto;
    padding: 8px 0;
  }

  &__cameras {
    display: flex;
    flex-wrap: wrap;
    gap: 12px;
  }
}

.timeline-label {
  font-size: 0.8rem;
  font-family: var(--font-mono);
  color: var(--text-muted);
  white-space: nowrap;
}

.timeline-bar {
  flex: 1;
  position: relative;
  height: 4px;
  background: var(--bg-elevated);
  border-radius: 2px;
}

.timeline-point {
  position: absolute;
  top: 50%;
  width: 12px;
  height: 12px;
  border-radius: 50%;
  transform: translate(-50%, -50%);
  cursor: pointer;
  transition: all var(--transition-fast);

  &:hover {
    transform: translate(-50%, -50%) scale(1.3);

    .point-tooltip {
      opacity: 1;
      visibility: visible;
      transform: translateX(-50%) translateY(-8px);
    }
  }
}

.point-tooltip {
  position: absolute;
  bottom: 100%;
  left: 50%;
  transform: translateX(-50%) translateY(0);
  padding: 6px 10px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  box-shadow: 0 4px 12px rgba(0, 0, 0, 0.2);
  white-space: nowrap;
  opacity: 0;
  visibility: hidden;
  transition: all 0.2s;
  z-index: 10;
}

.tooltip-time {
  font-size: 0.8rem;
  font-family: var(--font-mono);
  color: var(--text-primary);
}

.tooltip-camera {
  font-size: 0.75rem;
  color: var(--text-muted);
}

.thumbnail-item {
  position: relative;
  flex-shrink: 0;
  cursor: pointer;

  img,
  .thumbnail-placeholder {
    width: 80px;
    height: 60px;
    border-radius: var(--radius-md);
    object-fit: cover;
  }

  &:hover img,
  &:hover .thumbnail-placeholder {
    border-color: var(--primary-500);
  }
}

.thumbnail-placeholder {
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-elevated);
  border: 1px solid var(--border-subtle);
  font-size: 1.2rem;
  color: var(--text-muted);
}

.thumbnail-label {
  margin-top: 4px;
  font-size: 0.7rem;
  color: var(--text-secondary);
  text-align: center;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.thumbnail-time {
  font-size: 0.65rem;
  font-family: var(--font-mono);
  color: var(--text-muted);
  text-align: center;
}

.thumbnail-connector {
  position: absolute;
  top: 30px;
  right: -8px;
  width: 8px;
  height: 2px;
  border-top: 2px dashed;

  &:last-child {
    display: none;
  }
}

.camera-tag {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 10px;
  background: var(--bg-card);
  border-radius: var(--radius-sm);
  font-size: 0.8rem;
  color: var(--text-secondary);
}

.camera-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
}
</style>
