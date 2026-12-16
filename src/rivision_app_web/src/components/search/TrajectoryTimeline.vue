/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/TrajectoryTimeline.vue
 * @Brief     :    Vertical timeline alternative to Trajectory.vue - best
 *                 for long tracklets where camera switches form the
 *                 narrative arc.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'
import type { TrajectoryPoint } from '@/types'

interface Props {
  points?: TrajectoryPoint[]
  title?: string
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  title: '目标轨迹追踪 (时空对齐)',
  compact: false,
})

const emit = defineEmits<{
  (e: 'pointClick', point: TrajectoryPoint): void
  (e: 'viewDetails'): void
}>()

// P2-FIX: 改进空状态处理 - 无轨迹数据时显示明确的空状态提示，不再使用假数据误导用户
const hasTrajectory = computed(() => props.points && props.points.length > 0)
const trajectoryPoints = computed(() => props.points ?? [])

// 格式化时间
const formatTime = (timestamp: number) => {
  const date = new Date(timestamp)
  return date.toLocaleTimeString('zh-CN', {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

// 计算时间间隔
const getTimeGap = (index: number) => {
  if (index === 0) return null
  const current = trajectoryPoints.value[index].timestamp
  const previous = trajectoryPoints.value[index - 1].timestamp
  const gapMs = current - previous
  const minutes = Math.floor(gapMs / 60000)
  return minutes > 0 ? `+${minutes}分钟` : `+${Math.floor(gapMs / 1000)}秒`
}

// 处理节点点击
const handlePointClick = (point: TrajectoryPoint) => {
  emit('pointClick', point)
}
</script>

<template>
  <div class="trajectory-timeline" :class="{ 'timeline--compact': compact }">
    <!-- 头部 -->
    <div class="timeline-header">
      <div class="header-title">
        <span class="title-icon">🛤️</span>
        <span>{{ title }}</span>
      </div>
      <button class="header-action" @click="emit('viewDetails')">
        <span>查看详情</span>
        <span class="action-arrow">→</span>
      </button>
    </div>

    <!-- P2-FIX: 空状态提示 - 无轨迹数据时明确显示 -->
    <div v-if="!hasTrajectory" class="timeline-empty">
      <div class="empty-icon">📍</div>
      <div class="empty-title">暂无轨迹数据</div>
      <div class="empty-desc">在搜索结果中点击目标查看其跨摄像头轨迹</div>
    </div>

    <!-- 时间线（有数据时显示） -->
    <div v-else class="timeline-track">
      <!-- 连接线 -->
      <div class="timeline-line" />

      <!-- 轨迹节点 -->
      <div
        v-for="(point, index) in trajectoryPoints"
        :key="point.cameraId"
        class="timeline-node"
        @click="handlePointClick(point)"
      >
        <!-- 缩略图 -->
        <div class="node-thumb">
          <img :src="point.thumbnailUrl" :alt="point.cameraName" />
          <div class="thumb-overlay">
            <span class="play-icon">▶</span>
          </div>
        </div>

        <!-- 节点点 -->
        <div class="node-dot" :class="{ last: index === trajectoryPoints.length - 1 }">
          <span class="dot-inner" />
        </div>

        <!-- 摄像头名称 -->
        <div class="node-camera">{{ point.cameraName }}</div>

        <!-- 时间 -->
        <div class="node-time">{{ formatTime(point.timestamp) }}</div>

        <!-- 时间间隔 -->
        <div class="time-gap" v-if="getTimeGap(index)">
          <span class="gap-text">{{ getTimeGap(index) }}</span>
        </div>
      </div>
    </div>

    <!-- 底部说明 -->
    <div class="timeline-footer">
      <div class="footer-label">
        <span class="label-icon">→</span>
        <span>同一目标轨迹</span>
        <span class="label-icon">←</span>
      </div>
      <div class="footer-info">
        <span class="info-item">
          <span class="info-dot dot-start" />
          <span>起点</span>
        </span>
        <span class="info-item">
          <span class="info-dot dot-end" />
          <span>终点</span>
        </span>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.trajectory-timeline {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-xl);
  padding: 24px;
  margin-top: 24px;

  &.timeline--compact {
    padding: 16px;

    .timeline-track {
      padding: 10px 20px;
    }

    .node-thumb {
      width: 80px;
      height: 50px;
    }

    .timeline-line {
      top: 40px;
    }

    .node-dot {
      top: 35px;
    }
  }
}

.timeline-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 24px;
}

.header-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);

  .title-icon {
    font-size: 1.1rem;
  }

  .demo-badge {
    margin-left: 4px;
    padding: 2px 8px;
    background: rgba(245, 158, 11, 0.15);
    color: #f59e0b;
    border: 1px solid rgba(245, 158, 11, 0.4);
    border-radius: 999px;
    font-size: 0.7rem;
    font-weight: 700;
    letter-spacing: 0.5px;
  }
}

.header-action {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 8px 16px;
  background: rgba(99, 102, 241, 0.1);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-md);
  color: var(--text-primary);
  font-size: 0.85rem;
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    background: rgba(99, 102, 241, 0.2);
    border-color: var(--primary-400);
    color: var(--primary-300);
  }
}

.action-arrow {
  font-size: 0.9rem;
}

.timeline-track {
  position: relative;
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  padding: 20px 40px;
  overflow-x: auto;
}

.timeline-line {
  position: absolute;
  top: 60px;
  left: 80px;
  right: 80px;
  height: 3px;
  background: linear-gradient(90deg, var(--primary-500), var(--accent-500));
  border-radius: 2px;
  z-index: 0;

  &::before,
  &::after {
    content: '';
    position: absolute;
    top: -4px;
    width: 11px;
    height: 11px;
    border-radius: 50%;
    background: var(--primary-500);
  }

  &::before {
    left: 0;
    box-shadow: 0 0 10px var(--primary-500);
  }

  &::after {
    right: 0;
    background: var(--accent-500);
    box-shadow: 0 0 10px var(--accent-500);
  }
}

// P2-FIX: 空状态样式
.timeline-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 48px 24px;
  color: var(--text-muted);

  .empty-icon {
    font-size: 48px;
    margin-bottom: 16px;
    opacity: 0.5;
  }

  .empty-title {
    font-size: 16px;
    font-weight: 500;
    color: var(--text-secondary);
    margin-bottom: 8px;
  }

  .empty-desc {
    font-size: 14px;
    color: var(--text-muted);
    text-align: center;
    max-width: 280px;
  }
}

.timeline-node {
  display: flex;
  flex-direction: column;
  align-items: center;
  position: relative;
  z-index: 1;
  cursor: pointer;
  transition: transform 0.2s ease;

  &:hover {
    transform: translateY(-4px);

    .node-thumb {
      border-color: var(--primary-500);
      transform: scale(1.05);
      box-shadow: 0 8px 24px rgba(99, 102, 241, 0.3);
    }

    .node-dot {
      transform: scale(1.2);
    }

    .thumb-overlay {
      opacity: 1;
    }
  }
}

.node-thumb {
  width: 100px;
  height: 60px;
  border-radius: var(--radius-md);
  overflow: hidden;
  border: 2px solid var(--border-default);
  margin-bottom: 12px;
  transition: all 0.2s ease;
  position: relative;

  img {
    width: 100%;
    height: 100%;
    object-fit: cover;
  }
}

.thumb-overlay {
  position: absolute;
  inset: 0;
  background: rgba(0, 0, 0, 0.5);
  display: flex;
  align-items: center;
  justify-content: center;
  opacity: 0;
  transition: opacity 0.2s ease;
}

.play-icon {
  width: 32px;
  height: 32px;
  background: var(--primary-500);
  border-radius: 50%;
  display: flex;
  align-items: center;
  justify-content: center;
  color: white;
  font-size: 0.8rem;
  padding-left: 3px;
}

.node-dot {
  width: 18px;
  height: 18px;
  border-radius: 50%;
  background: var(--primary-500);
  border: 3px solid var(--bg-card);
  box-shadow: 0 0 15px var(--primary-500);
  display: flex;
  align-items: center;
  justify-content: center;
  position: absolute;
  top: 52px;
  left: 50%;
  transform: translateX(-50%);
  transition: all 0.2s ease;
  z-index: 2;

  &.last {
    background: var(--accent-500);
    box-shadow: 0 0 15px var(--accent-500);

    .dot-inner {
      background: var(--accent-300);
    }
  }
}

.dot-inner {
  width: 6px;
  height: 6px;
  background: var(--primary-300);
  border-radius: 50%;
}

.node-camera {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 4px;
  margin-top: 16px;
}

.node-time {
  font-family: var(--font-mono);
  font-size: 0.75rem;
  color: var(--accent-400);
}

.time-gap {
  position: absolute;
  top: 68px;
  left: 50%;
  transform: translateX(-50%);
  padding: 2px 8px;
  background: rgba(99, 102, 241, 0.1);
  border-radius: var(--radius-sm);
  margin-top: 4px;
}

.gap-text {
  font-size: 0.7rem;
  color: var(--primary-400);
  font-family: var(--font-mono);
}

.timeline-footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-top: 24px;
  padding-top: 16px;
  border-top: 1px solid var(--border-subtle);
}

.footer-label {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.85rem;
  color: var(--accent-400);
}

.label-icon {
  font-size: 1rem;
}

.footer-info {
  display: flex;
  gap: 16px;
}

.info-item {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.8rem;
  color: var(--text-muted);
}

.info-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;

  &.dot-start {
    background: var(--primary-500);
  }

  &.dot-end {
    background: var(--accent-500);
  }
}
</style>
