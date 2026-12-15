<script setup lang="ts">
/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/node/NodeDetailPanel.vue
 * @Brief     :    Slide-in panel with full per-node telemetry - status,
 *                 version, uptime, model capabilities, resource usage,
 *                 attached cameras.
 *------------------------------------------------------------------------------
 */
/**
 * 节点详情面板
 * 
 * 功能:
 * - 节点基本信息（状态、版本、运行时长、心跳）
 * - 模型能力展示
 * - 资源使用情况（CPU、内存、NPU）
 * - 关联摄像头列表
 */

import { computed } from 'vue'
import type { Node, Camera } from '@/types'
import { useNodeGroupStore } from '@/stores/nodeGroup'

// ============================================
// Props & Emits
// ============================================
interface Props {
  node: Node
  cameras?: Camera[]
  loading?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  cameras: () => [],
  loading: false
})

const emit = defineEmits<{
  (e: 'close'): void
}>()

// 分组 store，用于解析 groupId -> 分组名
const nodeGroupStore = useNodeGroupStore()

// ============================================
// 计算属性
// ============================================

// 解析 groupId -> 分组名称
function getGroupName(groupId?: string): string {
  if (!groupId) return ''
  return nodeGroupStore.getGroupNameById(groupId) || ''
}

/** 状态标签 */
const statusLabel = computed(() => {
  const labels: Record<string, string> = {
    online: '在线',
    degraded: '降级',
    offline: '离线'
  }
  return labels[props.node.status] || '未知'
})

/** 节点类型标签 */
const nodeTypeLabel = computed(() => {
  return props.node.type === 'hub' ? 'Hub 主节点' : 'Worker 计算节点'
})

/** 节点区域 */
const nodeArea = computed(() => {
  return props.node.area || '未知区域'
})

/** 心跳时间描述 */
const heartbeatText = computed(() => {
  if (!props.node.lastHeartbeat) return '未知'
  const diff = Date.now() - new Date(props.node.lastHeartbeat).getTime()
  const seconds = Math.floor(diff / 1000)
  if (seconds < 60) return '刚刚'
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return `${minutes}分钟前`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `${hours}小时前`
  const days = Math.floor(hours / 24)
  return `${days}天前`
})

/** 格式化运行时间 */
const formatUptime = (seconds?: number): string => {
  if (!seconds) return '-'
  const days = Math.floor(seconds / 86400)
  const hours = Math.floor((seconds % 86400) / 3600)
  const mins = Math.floor((seconds % 3600) / 60)
  if (days > 0) return `${days}天 ${hours}小时`
  if (hours > 0) return `${hours}小时 ${mins}分钟`
  return `${mins}分钟`
}

/** 资源进度条颜色 */
const getResourceClass = (percent: number): string => {
  const v = Math.round(percent)
  if (v > 80) return 'high'
  if (v > 60) return 'medium'
  return 'low'
}

/**
 * 格式化使用率百分比：取整并夹在 0~100，避免 17.162115694468759 这种爆长小数
 * 也避免 NaN/越界导致的进度条宽度错乱
 */
const formatPercent = (value?: number) => Math.max(0, Math.min(100, Math.round(value ?? 0)))
const formatPercentText = (value?: number) => `${formatPercent(value)}%`
const formatMetricWidth = (value?: number) => `${formatPercent(value)}%`

/** 模型能力映射（兼容新旧格式）*/
const modelCapabilityMap = computed(() => {
  const map: Record<string, { label: string; models: string[]; enabled: boolean }> = {}
  const labels: Record<string, string> = {
    yolo: 'YOLO',
    clip: 'CLIP',
    vlm: 'VLM',
    audio: 'Audio',
    reid: 'ReID',
    detection: 'YOLO',
    embedding: 'Embedding',
    face: 'Face',
    pose: 'Pose',
    segmentation: 'Segmentation',
    scene: 'Scene',
    behavior: 'Behavior',
    classification: 'Classification',
    emotion: 'Emotion',
    tracking: 'Tracking'
  }

  if (!props.node.models) return map

  // 遍历模型列表
  props.node.models.forEach((cap: any) => {
    // 新格式: NodeModelCapability (有 model_id 字段)
    if ('model_id' in cap) {
      const model = cap
      const category = model.category || model.type || 'detection'
      const type = model.type || category

      if (!map[type]) {
        map[type] = {
          label: labels[type] || labels[category] || type,
          models: [],
          enabled: model.enabled || false
        }
      }
      // 添加到模型列表
      const modelName = model.display_name || model.model_id || ''
      if (modelName && !map[type].models.includes(modelName)) {
        map[type].models.push(modelName)
      }
    }
    // 旧格式: ModelCapability (有 type 字段)
    else if ('type' in cap) {
      const model = cap
      map[model.type] = {
        label: labels[model.type] || model.type,
        models: model.models || [],
        enabled: model.enabled
      }
    }
  })

  return map
})

/** 节点模型列表（优化格式）*/
const nodeModelList = computed(() => {
  if (!props.node.models) return []

  // 检查是否为新格式
  const first = props.node.models[0] as any
  if (first && 'model_id' in first) {
    return props.node.models
  }

  // 旧格式转换为新格式
  return []
})

/** 分类图标映射 */
const categoryIcons: Record<string, string> = {
  yolo: '🎯',
  detection: '🎯',
  clip: '🔍',
  embedding: '🔍',
  vlm: '🧠',
  audio: '🔊',
  reid: '👤',
  face: '👤',
  pose: '🧍',
  segmentation: '✂️',
  scene: '🚨',
  behavior: '🏃',
  classification: '🗂️',
  emotion: '😊',
  tracking: '🎯'
}

/** 模型运行时状态文本 */
const getRuntimeStatusText = (status: string): string => {
  const texts: Record<string, string> = {
    active: '活跃',
    standby: '备用',
    loading: '加载中',
    unloaded: '未加载'
  }
  return texts[status] || status
}

/** 模型运行时状态样式类 */
const getRuntimeStatusClass = (status: string): string => {
  return status === 'active' ? 'active' : status === 'standby' ? 'standby' : 'unloaded'
}

/** 分类标签映射 */
const getCategoryLabel = (category: string): string => {
  const labels: Record<string, string> = {
    detection: '检测',
    embedding: '嵌入',
    vlm: '视觉理解',
    face: '人脸',
    pose: '姿态',
    segmentation: '分割',
    scene: '场景',
    behavior: '行为',
    classification: '分类',
    emotion: '情绪',
    tracking: '跟踪'
  }
  return labels[category] || category
}

/** NPU 使用率样式 */
const getNpuUsageClass = (percent: number): string => {
  if (percent >= 90) return 'critical'
  if (percent >= 70) return 'warning'
  return 'normal'
}

/** 分类图标 */
const modelIcons: Record<string, string> = {
  yolo: '🎯',
  clip: '🔍',
  vlm: '🧠',
  audio: '🔊',
  reid: '👤'
}

/** 摄像头统计 */
const cameraStats = computed(() => {
  const total = props.cameras.length
  const online = props.cameras.filter(c => c.status === 'online').length
  const offline = props.cameras.filter(c => c.status === 'offline').length
  const warning = props.cameras.filter(c => c.status === 'error' || c.status === 'degraded').length
  return { total, online, offline, warning }
})

/** 显示的摄像头列表（最多4个） */
const visibleCameras = computed(() => props.cameras.slice(0, 4))
const moreCameraCount = computed(() => Math.max(0, props.cameras.length - 4))

/** 获取摄像头状态类 */
const getCameraStatusClass = (status: string): string => {
  switch (status) {
    case 'online': return 'online'
    case 'offline': return 'offline'
    case 'error':
    case 'degraded': return 'warning'
    default: return 'offline'
  }
}

/** 获取摄像头状态标签 */
const getCameraStatusLabel = (status: string): string => {
  const labels: Record<string, string> = {
    online: '在线',
    offline: '离线',
    error: '错误',
    degraded: '降级'
  }
  return labels[status] || '未知'
}
</script>

<template>
  <div class="node-detail-panel">
    <!-- Panel Header -->
    <header class="panel-header">
      <div class="panel-header-left">
        <div class="panel-avatar" :class="node.type">
          {{ node.type === 'hub' ? '🏠' : '⚙️' }}
        </div>
        <div class="panel-title-group">
          <div class="panel-title">{{ node.name || node.id }}</div>
          <div class="panel-subtitle">{{ nodeArea }} · {{ nodeTypeLabel }}</div>
        </div>
      </div>
      <button class="close-btn" @click="emit('close')" title="关闭">
        ✕
      </button>
    </header>

    <!-- Panel Content -->
    <div class="panel-content">
      <!-- Quick Status -->
      <section class="panel-section">
        <div class="quick-status">
          <div class="quick-status-item">
            <span class="label">状态</span>
            <span class="status-pill" :class="node.status">
              <span class="dot"></span>
              {{ statusLabel }}
            </span>
          </div>
          <div class="quick-status-item">
            <span class="label">版本</span>
            <span class="value">{{ node.version || '-' }}</span>
          </div>
          <div class="quick-status-item">
            <span class="label">运行时长</span>
            <span class="value">{{ formatUptime(node.uptime) }}</span>
          </div>
          <div class="quick-status-item">
            <span class="label">心跳</span>
            <span class="value">{{ heartbeatText }}</span>
          </div>
        </div>
      </section>

      <!-- Model Capability -->
      <section v-if="Object.keys(modelCapabilityMap).length > 0" class="panel-section">
        <div class="section-header">
          <span class="section-title">
            🤖 模型能力
            <span class="section-badge">{{ Object.keys(modelCapabilityMap).length }} 种类型</span>
          </span>
        </div>
        <div class="model-grid">
          <div 
            v-for="(cap, type) in modelCapabilityMap" 
            :key="type" 
            class="model-card"
          >
            <div class="model-card-header">
              <div class="model-icon" :class="type">
                {{ modelIcons[type] || '📦' }}
              </div>
              <div class="model-indicator" :class="{ enabled: cap.enabled, disabled: !cap.enabled }"></div>
            </div>
            <div class="model-name">{{ cap.label }}</div>
            <div class="model-count">{{ cap.models.length }} 个模型</div>
            <div v-if="cap.models.length > 0" class="model-tags">
              <span v-for="model in cap.models" :key="model" class="model-tag">
                {{ model }}
              </span>
            </div>
          </div>
        </div>
      </section>

      <!-- Resource Usage -->
      <section v-if="node.status !== 'offline'" class="panel-section">
        <div class="section-header">
          <span class="section-title">📊 资源使用</span>
        </div>
        <div class="resource-compact">
          <div class="resource-item">
            <div class="resource-header">
              <span class="resource-label">🖥️ CPU</span>
              <span class="resource-value">{{ formatPercentText(node.cpuUsage) }}</span>
            </div>
            <div class="resource-bar">
              <div
                class="resource-fill"
                :class="getResourceClass(node.cpuUsage)"
                :style="{ width: formatMetricWidth(node.cpuUsage) }"
              ></div>
            </div>
          </div>

          <div class="resource-item">
            <div class="resource-header">
              <span class="resource-label">💾 内存</span>
              <span class="resource-value">{{ formatPercentText(node.memoryUsage) }}</span>
            </div>
            <div class="resource-bar">
              <div
                class="resource-fill"
                :class="getResourceClass(node.memoryUsage)"
                :style="{ width: formatMetricWidth(node.memoryUsage) }"
              ></div>
            </div>
          </div>

          <div v-if="formatPercent(node.npu_usage_percent || node.npuUsage) > 0" class="resource-item">
            <div class="resource-header">
              <span class="resource-label">🔲 NPU</span>
              <span class="resource-value">{{ formatPercentText(node.npu_usage_percent || node.npuUsage) }}</span>
            </div>
            <div class="resource-bar">
              <div
                class="resource-fill npu"
                :style="{ width: formatMetricWidth(node.npu_usage_percent || node.npuUsage) }"
              ></div>
            </div>
            <div v-if="node.npu_usage_total" class="resource-detail">
              已用 {{ node.npu_usage_total }} TOPS
              <span v-if="node.defaults?.default_npu_budget_tops">
                / {{ node.defaults.default_npu_budget_tops }} TOPS
              </span>
            </div>
          </div>
        </div>
      </section>

      <!-- Camera List (Worker nodes) -->
      <section v-if="node.type === 'worker'" class="panel-section">
        <div class="section-header">
          <span class="section-title">
            📷 关联摄像头
            <span class="section-badge">{{ cameraStats.total }} 个</span>
          </span>
        </div>

        <!-- Loading -->
        <div v-if="loading" class="camera-loading">
          <div class="loading-spinner"></div>
          <span>加载摄像头...</span>
        </div>

        <!-- Camera list -->
        <div v-else-if="cameras.length > 0" class="camera-list">
          <div 
            v-for="camera in visibleCameras" 
            :key="camera.id"
            class="camera-item"
          >
            <div class="camera-thumb">
              <img v-if="camera.snapshotUrl" :src="camera.snapshotUrl" :alt="camera.name" />
              <span v-else class="thumb-placeholder">CAM</span>
            </div>
            <div class="camera-info">
              <div class="camera-name">{{ camera.name }}</div>
              <div class="camera-meta">{{ camera.location || getGroupName(camera.groupId) || '-' }}</div>
            </div>
            <div class="camera-status">
              <span class="status-dot" :class="getCameraStatusClass(camera.status)"></span>
              <span class="status-text">{{ getCameraStatusLabel(camera.status) }}</span>
            </div>
          </div>

          <div v-if="moreCameraCount > 0" class="camera-more">
            + {{ moreCameraCount }} 个摄像头
          </div>
        </div>

        <!-- Empty -->
        <div v-else class="camera-empty">
          暂未分配摄像头
        </div>
      </section>

      <!-- Camera Summary (Hub nodes) -->
      <section v-else-if="node.type === 'hub'" class="panel-section">
        <div class="section-header">
          <span class="section-title">📷 摄像头</span>
        </div>
        <div class="camera-summary">
          <div class="summary-value">{{ node.cameraCount || 0 }}</div>
          <div class="summary-label">个摄像头</div>
        </div>
      </section>
    </div>
  </div>
</template>

<style scoped lang="scss">
.node-detail-panel {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-xl);
  overflow: hidden;
  height: fit-content;
}

// ============================================
// Panel Header
// ============================================
.panel-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  background: var(--bg-secondary);
  border-bottom: 1px solid var(--border-subtle);
}

.panel-header-left {
  display: flex;
  align-items: center;
  gap: 12px;
}

.panel-avatar {
  width: 40px;
  height: 40px;
  border-radius: 10px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 1.2rem;

  &.hub {
    background: rgba(16, 185, 129, 0.15);
  }

  &.worker {
    background: rgba(59, 130, 246, 0.1);
  }
}

.panel-title-group {
  min-width: 0;
}

.panel-title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.panel-subtitle {
  font-size: 0.75rem;
  color: var(--text-muted);
  margin-top: 2px;
}

.close-btn {
  width: 28px;
  height: 28px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-muted);
  cursor: pointer;
  font-size: 0.8rem;
  transition: all var(--transition-fast);
  flex-shrink: 0;

  &:hover {
    background: var(--bg-elevated);
    color: var(--text-primary);
  }
}

// ============================================
// Panel Content
// ============================================
.panel-content {
  padding: 20px;
  max-height: calc(100vh - 200px);
  overflow-y: auto;

  &::-webkit-scrollbar {
    width: 6px;
  }

  &::-webkit-scrollbar-track {
    background: var(--bg-secondary);
    border-radius: 3px;
  }

  &::-webkit-scrollbar-thumb {
    background: var(--border-subtle);
    border-radius: 3px;

    &:hover {
      background: var(--text-muted);
    }
  }
}

.panel-section {
  margin-bottom: 20px;

  &:last-child {
    margin-bottom: 0;
  }
}

.section-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 12px;
}

.section-title {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-secondary);
  display: flex;
  align-items: center;
  gap: 8px;
}

.section-badge {
  font-size: 0.68rem;
  padding: 2px 8px;
  border-radius: 10px;
  background: var(--bg-elevated);
  color: var(--text-muted);
  font-weight: 500;
}

// ============================================
// Quick Status
// ============================================
.quick-status {
  display: flex;
  gap: 12px;
  flex-wrap: wrap;
}

.quick-status-item {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.8rem;
}

.quick-status-item .label {
  color: var(--text-muted);
}

.quick-status-item .value {
  color: var(--text-primary);
  font-weight: 500;
}

.status-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 3px 10px;
  border-radius: 20px;
  font-size: 0.75rem;
  font-weight: 500;

  .dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: currentColor;
  }

  &.online {
    background: rgba(16, 185, 129, 0.15);
    color: #10b981;
  }

  &.offline {
    background: rgba(239, 68, 68, 0.15);
    color: #ef4444;
  }

  &.degraded {
    background: rgba(245, 158, 11, 0.15);
    color: #f59e0b;
  }
}

// ============================================
// Model Grid
// ============================================
.model-grid {
  display: grid;
  grid-template-columns: repeat(2, 1fr);
  gap: 10px;
}

.model-card {
  background: var(--bg-secondary);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  padding: 14px;
  transition: all 0.2s ease;

  &:hover {
    border-color: var(--primary);
  }
}

.model-card-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 8px;
}

.model-icon {
  width: 28px;
  height: 28px;
  border-radius: 6px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 0.9rem;

  &.yolo { background: rgba(239, 68, 68, 0.15); }
  &.clip { background: rgba(59, 130, 246, 0.15); }
  &.vlm { background: rgba(139, 92, 246, 0.15); }
  &.audio { background: rgba(16, 185, 129, 0.15); }
  &.reid { background: rgba(236, 72, 153, 0.15); }
}

.model-indicator {
  width: 8px;
  height: 8px;
  border-radius: 50%;

  &.enabled {
    background: var(--success);
  }

  &.disabled {
    background: var(--text-muted);
  }
}

// 运行时状态指示器（新增）
.runtime-status {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: 0.65rem;
  padding: 2px 6px;
  border-radius: 4px;

  &.active {
    background: rgba(16, 185, 129, 0.15);
    color: #10b981;
  }

  &.standby {
    background: rgba(59, 130, 246, 0.15);
    color: #3b82f6;
  }

  &.loading {
    background: rgba(245, 158, 11, 0.15);
    color: #f59e0b;
  }

  &.unloaded {
    background: var(--bg-elevated);
    color: var(--text-muted);
  }
}

// 模型详情（新增）
.model-detail {
  display: flex;
  flex-direction: column;
  gap: 4px;
  margin-top: 6px;
  font-size: 0.65rem;
  color: var(--text-muted);
}

.model-npu-info {
  display: flex;
  align-items: center;
  gap: 4px;
}

.model-metrics {
  display: flex;
  gap: 8px;
  font-size: 0.6rem;
  font-family: 'SF Mono', Consolas, monospace;
}

.model-name {
  font-size: 0.85rem;
  font-weight: 600;
  margin-bottom: 2px;
}

.model-count {
  font-size: 0.7rem;
  color: var(--text-muted);
  margin-bottom: 6px;
}

.model-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}

.model-tag {
  font-size: 0.62rem;
  padding: 2px 6px;
  background: var(--bg-elevated);
  border-radius: 4px;
  color: var(--text-secondary);
  font-family: 'SF Mono', Consolas, monospace;
}

// ============================================
// Resource
// ============================================
.resource-compact {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.resource-item {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.resource-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
}

.resource-label {
  font-size: 0.75rem;
  color: var(--text-muted);
  display: flex;
  align-items: center;
  gap: 6px;
}

.resource-value {
  font-size: 0.75rem;
  font-weight: 600;
  font-family: 'SF Mono', Consolas, monospace;
  color: var(--text-primary);
}

.resource-detail {
  font-size: 0.65rem;
  color: var(--text-muted);
  margin-top: 2px;
}

.resource-bar {
  height: 6px;
  background: var(--bg-elevated);
  border-radius: 3px;
  overflow: hidden;
}

.resource-fill {
  height: 100%;
  border-radius: 3px;
  transition: width 0.3s ease;

  &.low {
    background: linear-gradient(90deg, #10b981, #34d399);
  }

  &.medium {
    background: linear-gradient(90deg, #f59e0b, #fbbf24);
  }

  &.high {
    background: linear-gradient(90deg, #ef4444, #f87171);
  }

  &.npu {
    background: linear-gradient(90deg, #8b5cf6, #a78bfa) !important;
  }
}

// ============================================
// Camera List
// ============================================
.camera-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.camera-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px 12px;
  background: var(--bg-secondary);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  transition: all 0.2s ease;
  cursor: pointer;

  &:hover {
    border-color: var(--border-hover);
    background: var(--bg-elevated);
  }
}

.camera-thumb {
  width: 48px;
  height: 36px;
  background: var(--bg-input);
  border-radius: 4px;
  overflow: hidden;
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: center;

  img {
    width: 100%;
    height: 100%;
    object-fit: cover;
  }

  .thumb-placeholder {
    font-size: 0.65rem;
    color: var(--text-muted);
  }
}

.camera-info {
  flex: 1;
  min-width: 0;
}

.camera-name {
  font-size: 0.85rem;
  font-weight: 500;
  margin-bottom: 2px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.camera-meta {
  font-size: 0.7rem;
  color: var(--text-muted);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.camera-status {
  display: flex;
  align-items: center;
  gap: 5px;
  font-size: 0.72rem;
  flex-shrink: 0;

  .status-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;

    &.online { background: var(--success); }
    &.offline { background: var(--error); }
    &.warning { background: var(--warning); }
  }

  .status-text {
    color: var(--text-secondary);
  }
}

.camera-more {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 8px;
  font-size: 0.8rem;
  color: var(--text-muted);
  background: var(--bg-secondary);
  border: 1px dashed var(--border);
  border-radius: var(--radius-md);
}

.camera-loading {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  padding: 20px;
  font-size: 0.85rem;
  color: var(--text-muted);
}

.loading-spinner {
  width: 16px;
  height: 16px;
  border: 2px solid var(--border);
  border-top-color: var(--primary);
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

@keyframes spin {
  to { transform: rotate(360deg); }
}

.camera-empty {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  font-size: 0.85rem;
  color: var(--text-muted);
  background: var(--bg-secondary);
  border: 1px dashed var(--border);
  border-radius: var(--radius-md);
}

// ============================================
// Camera Summary
// ============================================
.camera-summary {
  display: flex;
  align-items: baseline;
  gap: 6px;
}

.summary-value {
  font-size: 1.5rem;
  font-weight: 700;
  color: var(--primary-400);
}

.summary-label {
  font-size: 0.85rem;
  color: var(--text-muted);
}
</style>
