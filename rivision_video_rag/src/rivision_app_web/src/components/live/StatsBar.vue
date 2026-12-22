/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/live/StatsBar.vue
 * @Brief     :    Bottom-of-LiveView KPI strip - total cameras, online
 *                 count, system health score.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
/**
 * StatsBar - 实时监控底部统计栏组件
 * 
 * 功能：
 * - 显示系统统计概览
 * - 节点状态
 * - 告警统计
 */
import type { LiveStats } from '@/types/live'

// ============ Props ============
interface Props {
  stats: LiveStats
}

defineProps<Props>()
</script>

<template>
  <div class="stats-bar">
    <div class="stat-card">
      <div class="stat-icon total">📹</div>
      <div class="stat-content">
        <div class="stat-value">{{ stats.totalCameras }}</div>
        <div class="stat-label">总摄像头</div>
      </div>
    </div>

    <div class="stat-divider"></div>

    <div class="stat-card">
      <div class="stat-icon online">🟢</div>
      <div class="stat-content">
        <div class="stat-value success">{{ stats.onlineCameras }}</div>
        <div class="stat-label">在线</div>
      </div>
    </div>

    <div class="stat-divider"></div>

    <div class="stat-card">
      <div class="stat-icon health">💚</div>
      <div class="stat-content">
        <div class="stat-value success">{{ stats.systemHealth }}%</div>
        <div class="stat-label">系统健康</div>
      </div>
    </div>
  </div>
</template>

<style scoped lang="scss">
.stats-bar {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 24px;
  padding: 16px 24px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 12px;
}

.stat-card {
  display: flex;
  align-items: center;
  gap: 12px;
}

.stat-icon {
  width: 40px;
  height: 40px;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 10px;
  font-size: 20px;

  &.total {
    background: rgba(99, 102, 241, 0.15);
  }

  &.online {
    background: rgba(16, 185, 129, 0.15);
  }

  &.health {
    background: rgba(16, 185, 129, 0.15);
  }
}

.stat-content {
  display: flex;
  flex-direction: column;
}

.stat-value {
  font-size: 1.4rem;
  font-weight: 700;
  color: var(--text-primary);

  &.success {
    color: var(--success);
  }

  &.warning {
    color: var(--warning);
  }
}

.stat-label {
  font-size: 0.8rem;
  color: var(--text-secondary);
}

.stat-divider {
  width: 1px;
  height: 32px;
  background: var(--border);
}
</style>
