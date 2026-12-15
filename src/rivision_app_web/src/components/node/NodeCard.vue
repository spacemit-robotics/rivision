/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/node/NodeCard.vue
 * @Brief     :    Compact card for a single node (Hub/Worker) - status,
 *                 CPU/memory/NPU gauges, model list, action buttons.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'
import type { Node, ModelCapability } from '@/types'

interface Props {
  node: Node
  compact?: boolean
  selected?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
  selected: false,
})

const emit = defineEmits<{
  (e: 'click'): void
  (e: 'enable'): void
  (e: 'disable'): void
  (e: 'restart'): void
}>()

const statusClass = computed(() => `node-card--${props.node.status}`)

const statusLabel = computed(() => {
  switch (props.node.status) {
    case 'online':
      return '在线'
    case 'degraded':
      return '降级'
    default:
      return '离线'
  }
})

// 获取模型能力标签
const modelCapabilities = computed(() => {
  if (!props.node.models || props.node.models.length === 0) return []
  return props.node.models
})

// 格式化运行时间
const formatUptime = (seconds?: number) => {
  if (!seconds) return '-'
  const days = Math.floor(seconds / 86400)
  const hours = Math.floor((seconds % 86400) / 3600)
  if (days > 0) return `${days}天 ${hours}小时`
  const mins = Math.floor((seconds % 3600) / 60)
  return `${hours}小时 ${mins}分钟`
}

// 格式化向量库数量
const formatVectorCount = (count?: number) => {
  if (!count) return '-'
  if (count >= 10000) return `${(count / 10000).toFixed(0)}万`
  return count.toString()
}

/**
 * 格式化使用率百分比：取整后显示，避免后端返回 17.162115694468759 这种爆长小数
 * 同时把进度条宽度夹在 0~100，避免 NaN 或越界导致布局错乱
 */
const formatPercent = (value?: number) => {
  const v = Math.round(value ?? 0)
  return Math.max(0, Math.min(100, v))
}

const formatPercentText = (value?: number) => `${formatPercent(value)}%`

const formatMetricWidth = (value?: number) => `${formatPercent(value)}%`

// 获取心跳时间描述
const heartbeatText = computed(() => {
  if (!props.node.lastHeartbeat) return '未知'
  const diff = Date.now() - new Date(props.node.lastHeartbeat).getTime()
  const seconds = Math.floor(diff / 1000)
  if (seconds < 60) return '刚刚'
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return `${minutes}分钟前`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `${hours}小时前`
  return '1天前'
})
</script>

<template>
  <div class="node-card" :class="[statusClass, { compact, selected }]" @click="emit('click')">
    <div class="node-card__header">
      <div class="node-card__icon" :class="node.type">
        {{ node.type === 'hub' ? '🔷' : '⚙️' }}
      </div>
      <div class="node-card__status" :class="`status--${node.status}`">
        <span class="status-dot" />
        {{ statusLabel }}
      </div>
    </div>

    <div class="node-card__name">{{ node.name }}</div>
    <div class="node-card__type">{{ node.type === 'hub' ? 'Hub 节点' : 'Worker 节点' }}</div>
    <div class="node-card__ip">{{ node.ip }}:{{ node.port }}</div>

    <!-- 资源使用 -->
    <div class="node-card__metrics">
      <div class="metric-row">
        <span class="metric-label">CPU</span>
        <div class="metric-bar">
          <div class="metric-fill" :style="{ width: formatMetricWidth(node.cpuUsage) }" />
        </div>
        <span class="metric-value">{{ formatPercentText(node.cpuUsage) }}</span>
      </div>

      <div class="metric-row">
        <span class="metric-label">内存</span>
        <div class="metric-bar">
          <div class="metric-fill memory" :style="{ width: formatMetricWidth(node.memoryUsage) }" />
        </div>
        <span class="metric-value">{{ formatPercentText(node.memoryUsage) }}</span>
      </div>

      <div v-if="node.npuUsage !== undefined" class="metric-row">
        <span class="metric-label">AI</span>
        <div class="metric-bar">
          <div class="metric-fill ai" :style="{ width: formatMetricWidth(node.npuUsage) }" />
        </div>
        <span class="metric-value">{{ formatPercentText(node.npuUsage) }}</span>
      </div>
    </div>

    <!-- SPEC 规定扩展信息 - 非紧凑模式显示 -->
    <div v-if="!compact" class="node-card__extended">
      <!-- 摄像头数量 -->
      <div v-if="node.type === 'worker'" class="extended-row">
        <span class="extended-label">📷 摄像头</span>
        <span class="extended-value">{{ node.cameraCount || 0 }}</span>
      </div>

      <!-- 模型能力 -->
      <div v-if="modelCapabilities.length > 0" class="model-badges">
        <span 
          v-for="cap in modelCapabilities" 
          :key="cap.type"
          class="model-badge"
          :class="[`badge--${cap.type}`, { disabled: !cap.enabled }]"
        >
          {{ cap.type.toUpperCase() }} {{ cap.enabled ? '✓' : '✗' }}
        </span>
      </div>

      <!-- 向量库数量 -->
      <div v-if="node.vectorCount" class="extended-row">
        <span class="extended-label">📚 向量库</span>
        <span class="extended-value">{{ formatVectorCount(node.vectorCount) }}</span>
      </div>
    </div>

    <div class="node-card__footer">
      <span class="last-heartbeat">
        最后心跳: {{ heartbeatText }}
      </span>
    </div>
  </div>
</template>

<style scoped lang="scss">
.node-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  padding: 16px;
  cursor: pointer;
  transition: all var(--transition-normal);

  &:hover,
  &.selected {
    border-color: var(--primary-500);
    transform: translateY(-2px);
    box-shadow: 0 8px 20px rgba(0, 0, 0, 0.2);
  }

  &--degraded {
    border-left: 3px solid var(--warning);
  }

  &--offline {
    opacity: 0.7;
  }

  &.compact {
    padding: 12px;
  }

  &__header {
    display: flex;
    justify-content: space-between;
    align-items: flex-start;
    margin-bottom: 12px;
  }

  &__icon {
    width: 40px;
    height: 40px;
    border-radius: var(--radius-md);
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 1.2rem;

    &.hub {
      background: rgba(99, 102, 241, 0.15);
    }

    &.worker {
      background: rgba(6, 182, 212, 0.15);
    }
  }

  &__status {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px;
    border-radius: var(--radius-sm);
    font-size: 0.8rem;
    font-weight: 500;

    &.status--online {
      background: rgba(16, 185, 129, 0.15);
      color: var(--success);
    }

    &.status--degraded {
      background: rgba(245, 158, 11, 0.15);
      color: var(--warning);
    }

    &.status--offline {
      background: rgba(239, 68, 68, 0.15);
      color: var(--error);
    }
  }

  &__name {
    font-size: 1rem;
    font-weight: 600;
    color: var(--text-primary);
    margin-bottom: 4px;
  }

  &__type {
    font-size: 0.8rem;
    color: var(--text-muted);
    margin-bottom: 4px;
  }

  &__ip {
    font-size: 0.8rem;
    font-family: var(--font-mono);
    color: var(--accent-400);
    margin-bottom: 12px;
  }

  &__metrics {
    display: flex;
    flex-direction: column;
    gap: 8px;
    margin-bottom: 12px;
  }

  &__extended {
    background: var(--bg-secondary);
    border-radius: var(--radius-md);
    padding: 10px;
    margin-bottom: 12px;
  }

  &__footer {
    padding-top: 12px;
    border-top: 1px solid var(--border-subtle);
  }
}

.status-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
  animation: pulse 2s ease-in-out infinite;
}

.metric-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.metric-label {
  width: 32px;
  font-size: 0.75rem;
  color: var(--text-muted);
}

.metric-bar {
  flex: 1;
  height: 6px;
  background: var(--bg-elevated);
  border-radius: 3px;
  overflow: hidden;
}

.metric-fill {
  height: 100%;
  background: linear-gradient(90deg, var(--primary-500), var(--accent-500));
  border-radius: 3px;
  transition: width 0.3s;

  &.memory {
    background: linear-gradient(90deg, #10b981, #34d399);
  }

  &.ai {
    background: linear-gradient(90deg, #f59e0b, #fbbf24);
  }
}

.metric-value {
  width: 36px;
  font-size: 0.75rem;
  font-family: var(--font-mono);
  color: var(--text-secondary);
  text-align: right;
}

.extended-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 4px 0;
}

.extended-label {
  font-size: 0.75rem;
  color: var(--text-muted);
}

.extended-value {
  font-size: 0.8rem;
  font-weight: 500;
  color: var(--text-primary);
}

.model-badges {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin: 8px 0;
}

.model-badge {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 8px;
  border-radius: var(--radius-sm);
  font-size: 0.7rem;
  font-weight: 600;

  &--yolo {
    background: rgba(239, 68, 68, 0.2);
    color: #ef4444;
  }

  &--clip {
    background: rgba(59, 130, 246, 0.2);
    color: #3b82f6;
  }

  &--vlm {
    background: rgba(139, 92, 246, 0.2);
    color: #8b5cf6;
  }

  &--audio {
    background: rgba(16, 185, 129, 0.2);
    color: #10b981;
  }

  &.disabled {
    opacity: 0.5;
    background: var(--bg-elevated);
    color: var(--text-muted);
  }
}

.last-heartbeat {
  font-size: 0.75rem;
  color: var(--text-muted);
}

@keyframes pulse {
  0%, 100% {
    opacity: 1;
  }
  50% {
    opacity: 0.5;
  }
}
</style>
