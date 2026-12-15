/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/live/SelectionPanel.vue
 * @Brief     :    Action panel for the currently selected camera inside
 *                 LiveView - quick-jump to search/trajectory/playback,
 *                 YOLO/VLM toggles, live detection stats.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
/**
 * SelectionPanel - 选中摄像头操作面板
 * 
 * 功能：
 * - 显示选中摄像头信息
 * - 检测统计
 * - 快捷操作按钮
 * - AI 模型状态显示
 */
import { ref, computed, watch } from 'vue'
import type { Camera } from '@/types'
import type { CameraLiveStatus } from '@/types/live'

// ============ Props & Emits ============
interface Props {
  camera: Camera
  status?: CameraLiveStatus | null
}

interface Emits {
  (e: 'action', type: string): void
}

const props = defineProps<Props>()
const emit = defineEmits<Emits>()

// ============ 计算属性 ============

// 检测统计
const detectionStats = computed(() => {
  if (!props.status?.detections) {
    return { person: 0, vehicle: 0, abandoned: 0 }
  }
  
  const stats = { person: 0, vehicle: 0, abandoned: 0 }
  
  props.status.detections.forEach(d => {
    switch (d.type) {
      case 'person':
        stats.person++
        break
      case 'vehicle':
        stats.vehicle++
        break
      case 'abandoned':
        stats.abandoned++
        break
    }
  })
  
  return stats
})

// 摄像头是否已配置（有关联节点和流地址）
const isCameraConfigured = computed(() => {
  return !!props.camera.workerId && !!props.camera.streamUrl
})

// 操作按钮配置
const actionButtons = [
  { type: 'search', label: '搜索此人', icon: '🔎' },
  { type: 'trajectory', label: '查看轨迹', icon: '📍' },
  { type: 'playback', label: '录像回放', icon: '⏱️' },
  { type: 'rule', label: '添加规则', icon: '📋' },
  { type: 'fullscreen', label: '全屏', icon: '🎯' },
]

// 触发操作
function triggerAction(type: string) {
  emit('action', type)
}
</script>

<template>
  <div class="selection-panel">
    <!-- 头部 -->
    <div class="panel-header">
      <div class="header-info">
        <h3 class="camera-name">{{ camera.name }}</h3>
        <span v-if="camera.location" class="camera-location">{{ camera.location }}</span>
      </div>
      <span :class="['status-badge', camera.status]">
        <template v-if="!camera.workerId">未关联节点</template>
        <template v-else-if="!camera.streamUrl">未配置流</template>
        <template v-else-if="camera.status === 'online'">在线</template>
        <template v-else>离线</template>
      </span>
    </div>

    <!-- 检测统计 -->
    <div class="panel-section">
      <div class="section-title">检测统计</div>
      <div class="stats-grid">
        <div class="stat-item">
          <span class="stat-icon">👤</span>
          <span class="stat-value">{{ detectionStats.person }}</span>
          <span class="stat-label">人</span>
        </div>
        <div class="stat-item">
          <span class="stat-icon">🚗</span>
          <span class="stat-value">{{ detectionStats.vehicle }}</span>
          <span class="stat-label">辆</span>
        </div>
        <div class="stat-item">
          <span class="stat-icon">📦</span>
          <span class="stat-value">{{ detectionStats.abandoned }}</span>
          <span class="stat-label">遗留物</span>
        </div>
      </div>
    </div>

    <!-- 快捷操作 -->
    <div class="panel-section">
      <div class="section-title">快捷操作</div>
      <div class="action-buttons">
        <button
          v-for="action in actionButtons"
          :key="action.type"
          class="action-btn"
          @click="triggerAction(action.type)"
        >
          <span class="action-icon">{{ action.icon }}</span>
          <span class="action-label">{{ action.label }}</span>
        </button>
      </div>
    </div>

    <!-- AI 模型状态 -->
    <div v-if="isCameraConfigured" class="panel-section">
      <div class="section-title">AI 模型状态</div>
      <div class="model-status">
        <!-- YOLO 状态 -->
        <div class="model-item">
          <span :class="['model-indicator', status?.modelStatus?.yolo ? 'active' : 'inactive']"></span>
          <span class="model-name">YOLO 目标检测</span>
          <span class="model-state">{{ status?.modelStatus?.yolo ? '运行中' : '已关闭' }}</span>
        </div>
        
        <!-- VLM 状态 -->
        <div class="model-item">
          <span :class="['model-indicator', status?.modelStatus?.vlm ? 'active' : 'inactive']"></span>
          <span class="model-name">VLM 场景理解</span>
          <span class="model-state">{{ status?.modelStatus?.vlm ? '运行中' : '已关闭' }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.selection-panel {
  width: 280px;
  flex-shrink: 0;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 12px;
  overflow: hidden;
}

// 面板头部
.panel-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  padding: 16px;
  background: var(--bg-secondary);
  border-bottom: 1px solid var(--border);
}

.header-info {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.camera-name {
  font-size: 1rem;
  font-weight: 600;
  margin: 0;
}

.camera-location {
  font-size: 0.85rem;
  color: var(--text-secondary);
}

.status-badge {
  padding: 4px 10px;
  border-radius: 10px;
  font-size: 0.75rem;
  font-weight: 600;
  color: white;

  &.online {
    background: rgba(16, 185, 129, 0.9);
  }

  &.offline {
    background: rgba(239, 68, 68, 0.9);
  }
}

// 配置警告
.config-warning {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 12px;
  background: rgba(245, 158, 11, 0.1);
  border: 1px solid rgba(245, 158, 11, 0.3);
  border-radius: 8px;
  
  .warning-icon {
    font-size: 16px;
  }
  
  .warning-text {
    font-size: 0.85rem;
    color: var(--warning);
  }
}

// 面板区块
.panel-section {
  padding: 16px;
  border-bottom: 1px solid var(--border);

  &:last-child {
    border-bottom: none;
  }
}

.section-title {
  font-size: 0.8rem;
  font-weight: 600;
  color: var(--text-secondary);
  text-transform: uppercase;
  letter-spacing: 0.5px;
  margin-bottom: 12px;
}

// 统计网格
.stats-grid {
  display: flex;
  gap: 12px;
}

.stat-item {
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 4px;
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: 8px;
}

.stat-icon {
  font-size: 20px;
}

.stat-value {
  font-size: 1.4rem;
  font-weight: 700;
  color: var(--text-primary);
}

.stat-label {
  font-size: 0.75rem;
  color: var(--text-secondary);
}

// 操作按钮
.action-buttons {
  display: grid;
  grid-template-columns: repeat(2, 1fr);
  gap: 8px;
}

.action-btn {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  padding: 12px 8px;
  background: var(--bg-secondary);
  border: 1px solid var(--border);
  border-radius: 8px;
  cursor: pointer;
  transition: all 0.2s;

  &:hover {
    border-color: var(--primary);
    background: rgba(99, 102, 241, 0.1);
  }
}

.action-icon {
  font-size: 18px;
}

.action-label {
  font-size: 0.75rem;
  color: var(--text-secondary);
}

// 模型控制
.model-status {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.model-item {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 12px;
  background: var(--bg-secondary);
  border-radius: 8px;
}

.model-indicator {
  width: 8px;
  height: 8px;
  border-radius: 50%;

  &.active {
    background: var(--success);
    box-shadow: 0 0 6px var(--success);
  }

  &.inactive {
    background: var(--text-muted);
  }
}

.model-name {
  flex: 1;
  font-size: 0.85rem;
  color: var(--text-primary);
}

// 模型状态文本
.model-state {
  font-size: 0.75rem;
  font-weight: 600;
  padding: 2px 8px;
  border-radius: 4px;
  background: rgba(100, 116, 139, 0.15);
  color: var(--text-muted);
}
</style>
