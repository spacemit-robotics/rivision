/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/SearchResultDetail.vue
 * @Brief     :    Detail side-panel for a single SearchResult - preview
 *                 video, detection bounding boxes, trajectory, recall
 *                 paths, similar-result links.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import type { SearchResult, Detection, TrajectoryPoint } from '@/types'

const props = defineProps<{
  visible: boolean
  result: SearchResult | null
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'play', result: SearchResult): void
}>()

// 格式化时间
const formatTime = (timestamp: number) => {
  const date = new Date(timestamp)
  return date.toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

// 格式化时长
const formatDuration = (seconds: number) => {
  const mins = Math.floor(seconds / 60)
  const secs = seconds % 60
  return `${mins}:${secs.toString().padStart(2, '0')}`
}

// 检测类型标签
const getDetectionTypeLabel = (type: string) => {
  const labels: Record<string, string> = {
    person: '人员',
    vehicle: '车辆',
    object: '物体',
    behavior: '行为',
  }
  return labels[type] || type
}

// 复制内容
const copyToClipboard = (text: string) => {
  navigator.clipboard.writeText(text)
}
</script>

<template>
  <Teleport to="body">
    <Transition name="modal">
      <div v-if="visible && result" class="modal-overlay" @click.self="emit('close')">
        <div class="modal-content">
          <!-- Header -->
          <div class="modal-header">
            <div class="header-left">
              <h3>搜索结果详情</h3>
              <span class="camera-badge">{{ result.cameraName }}</span>
            </div>
            <button class="close-btn" @click="emit('close')">&times;</button>
          </div>

          <!-- Body -->
          <div class="modal-body">
            <!-- 视频/图片区域 -->
            <div class="media-section">
              <div class="thumbnail-container">
                <img
                  v-if="result.thumbnailUrl"
                  :src="result.thumbnailUrl"
                  :alt="result.cameraName"
                  class="thumbnail"
                />
                <div v-else class="thumbnail-placeholder">
                  <span>📹</span>
                </div>
                <!-- 播放按钮 -->
                <button
                  v-if="result.videoUrl"
                  class="play-btn"
                  @click="emit('play', result)"
                >
                  <span>▶</span>
                </button>
              </div>
              <div class="media-info">
                <div class="info-item">
                  <span class="label">时间</span>
                  <span class="value">{{ formatTime(result.timestamp) }}</span>
                </div>
                <div v-if="result.duration" class="info-item">
                  <span class="label">时长</span>
                  <span class="value">{{ formatDuration(result.duration) }}</span>
                </div>
                <div class="info-item">
                  <span class="label">位置</span>
                  <span class="value">{{ result.location }}</span>
                </div>
                <div class="info-item">
                  <span class="label">置信度</span>
                  <span class="value confidence">{{ (result.score * 100).toFixed(1) }}%</span>
                </div>
              </div>
            </div>

            <!-- 检测结果 -->
            <div v-if="result.detections?.length" class="detections-section">
              <h4>检测结果</h4>
              <div class="detections-grid">
                <div
                  v-for="detection in result.detections"
                  :key="detection.id"
                  class="detection-item"
                >
                  <div class="detection-header">
                    <span class="type-badge" :class="detection.type">
                      {{ getDetectionTypeLabel(detection.type) }}
                    </span>
                    <span class="confidence">{{ (detection.confidence * 100).toFixed(0) }}%</span>
                  </div>
                  <div class="detection-label">{{ detection.label }}</div>
                  <div v-if="detection.attributes" class="detection-attrs">
                    <span
                      v-for="(value, key) in detection.attributes"
                      :key="key"
                      class="attr-tag"
                    >
                      {{ key }}: {{ value }}
                    </span>
                  </div>
                </div>
              </div>
            </div>

            <!-- 标签 -->
            <div v-if="result.tags?.length" class="tags-section">
              <h4>标签</h4>
              <div class="tags-list">
                <span v-for="tag in result.tags" :key="tag" class="tag">{{ tag }}</span>
              </div>
            </div>

            <!-- 轨迹 -->
            <div v-if="result.trajectory?.length" class="trajectory-section">
              <h4>轨迹信息</h4>
              <div class="trajectory-preview">
                <div
                  v-for="(point, index) in result.trajectory.slice(0, 5)"
                  :key="index"
                  class="trajectory-item"
                >
                  <span class="traj-camera">{{ point.cameraName }}</span>
                  <span class="traj-time">{{ formatTime(point.timestamp) }}</span>
                </div>
                <div v-if="result.trajectory.length > 5" class="trajectory-more">
                  还有 {{ result.trajectory.length - 5 }} 个轨迹点
                </div>
              </div>
            </div>

            <!-- 操作按钮 -->
            <div class="actions-section">
              <button class="action-btn primary" @click="emit('play', result)">
                <span>▶</span> 播放视频
              </button>
              <button class="action-btn secondary" @click="copyToClipboard(result.id)">
                <span>📋</span> 复制 ID
              </button>
            </div>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped lang="scss">
.modal-overlay {
  position: fixed;
  top: 0;
  left: 0;
  right: 0;
  bottom: 0;
  background: rgba(0, 0, 0, 0.7);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 1000;
  padding: 20px;
}

.modal-content {
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-lg);
  width: 100%;
  max-width: 700px;
  max-height: 90vh;
  overflow-y: auto;
  animation: slideUp 0.3s ease;
}

@keyframes slideUp {
  from {
    opacity: 0;
    transform: translateY(20px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}

.modal-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 20px 24px;
  border-bottom: 1px solid var(--border-subtle);

  .header-left {
    display: flex;
    align-items: center;
    gap: 12px;

    h3 {
      margin: 0;
      font-size: 1.1rem;
      font-weight: 600;
    }

    .camera-badge {
      padding: 4px 12px;
      background: var(--primary-500);
      color: white;
      border-radius: 20px;
      font-size: 0.8rem;
    }
  }

  .close-btn {
    background: none;
    border: none;
    color: var(--text-muted);
    font-size: 1.5rem;
    cursor: pointer;
    padding: 4px 8px;

    &:hover {
      color: var(--text-primary);
    }
  }
}

.modal-body {
  padding: 24px;
}

.media-section {
  display: flex;
  gap: 24px;
  margin-bottom: 24px;

  .thumbnail-container {
    position: relative;
    width: 320px;
    flex-shrink: 0;

    .thumbnail {
      width: 100%;
      height: 200px;
      object-fit: cover;
      border-radius: var(--radius-md);
    }

    .thumbnail-placeholder {
      width: 100%;
      height: 200px;
      background: var(--bg-secondary);
      border-radius: var(--radius-md);
      display: flex;
      align-items: center;
      justify-content: center;
      font-size: 3rem;
    }

    .play-btn {
      position: absolute;
      top: 50%;
      left: 50%;
      transform: translate(-50%, -50%);
      width: 60px;
      height: 60px;
      background: rgba(0, 0, 0, 0.6);
      border: none;
      border-radius: 50%;
      color: white;
      font-size: 1.5rem;
      cursor: pointer;
      transition: all 0.2s;

      &:hover {
        background: var(--primary-500);
        transform: translate(-50%, -50%) scale(1.1);
      }
    }
  }

  .media-info {
    flex: 1;
    display: flex;
    flex-direction: column;
    gap: 12px;

    .info-item {
      display: flex;
      justify-content: space-between;
      padding: 8px 0;
      border-bottom: 1px solid var(--border-subtle);

      .label {
        color: var(--text-muted);
        font-size: 0.9rem;
      }

      .value {
        font-weight: 500;

        &.confidence {
          color: var(--success);
        }
      }
    }
  }
}

.detections-section,
.tags-section,
.trajectory-section {
  margin-bottom: 20px;

  h4 {
    margin: 0 0 12px 0;
    font-size: 0.95rem;
    color: var(--text-secondary);
  }
}

.detections-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(150px, 1fr));
  gap: 12px;
}

.detection-item {
  background: var(--bg-secondary);
  padding: 12px;
  border-radius: var(--radius-md);

  .detection-header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 8px;

    .type-badge {
      padding: 2px 8px;
      border-radius: 10px;
      font-size: 0.75rem;
      font-weight: 500;

      &.person {
        background: var(--primary-500);
        color: white;
      }
      &.vehicle {
        background: var(--warning);
        color: #1a1f2e;
      }
      &.object {
        background: var(--info);
        color: white;
      }
      &.behavior {
        background: var(--error);
        color: white;
      }
    }

    .confidence {
      font-size: 0.8rem;
      color: var(--success);
    }
  }

  .detection-label {
    font-weight: 500;
    margin-bottom: 4px;
  }

  .detection-attrs {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;

    .attr-tag {
      padding: 2px 6px;
      background: var(--bg-card);
      border-radius: 4px;
      font-size: 0.75rem;
      color: var(--text-muted);
    }
  }
}

.tags-list {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;

  .tag {
    padding: 6px 14px;
    background: var(--bg-secondary);
    border-radius: 20px;
    font-size: 0.85rem;
  }
}

.trajectory-preview {
  background: var(--bg-secondary);
  padding: 12px;
  border-radius: var(--radius-md);

  .trajectory-item {
    display: flex;
    justify-content: space-between;
    padding: 8px 0;
    border-bottom: 1px solid var(--border-subtle);

    &:last-child {
      border-bottom: none;
    }

    .traj-camera {
      font-weight: 500;
    }

    .traj-time {
      color: var(--text-muted);
      font-size: 0.85rem;
    }
  }

  .trajectory-more {
    text-align: center;
    padding: 8px;
    color: var(--text-muted);
    font-size: 0.85rem;
  }
}

.actions-section {
  display: flex;
  gap: 12px;
  margin-top: 24px;

  .action-btn {
    flex: 1;
    padding: 12px 20px;
    border-radius: var(--radius-md);
    font-size: 0.9rem;
    font-weight: 500;
    cursor: pointer;
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 8px;
    border: none;
    transition: all 0.2s;

    &.primary {
      background: var(--primary-500);
      color: white;

      &:hover {
        background: var(--primary-600);
      }
    }

    &.secondary {
      background: var(--bg-secondary);
      color: var(--text-primary);
      border: 1px solid var(--border-default);

      &:hover {
        border-color: var(--primary-500);
      }
    }
  }
}

.modal-enter-active,
.modal-leave-active {
  transition: opacity 0.3s ease;
}

.modal-enter-from,
.modal-leave-to {
  opacity: 0;
}

@media (max-width: 768px) {
  .media-section {
    flex-direction: column;

    .thumbnail-container {
      width: 100%;
    }
  }
}
</style>
