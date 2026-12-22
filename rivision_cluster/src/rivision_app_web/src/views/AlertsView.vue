/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    views/AlertsView.vue
 * @Brief     :    Alert centre - filter, ack, resolve, bulk operations.
 *                 Live arrivals pushed via alertStore's WS subscription.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useAlertStore } from '@/stores'
import type { Alert, AlertLevel, AlertStatus } from '@/types'

const alertStore = useAlertStore()

// Filter state
const filterStatus = ref<'all' | 'pending' | 'processing' | 'acknowledged' | 'resolved'>('all')
const searchQuery = ref('')

// Time range filter
const timeRange = ref<{ start: string | null; end: string | null }>({
  start: null,
  end: null
})

const showTimeFilter = ref(false)

const timeRangeOptions = [
  { label: '全部时间', value: 'all' },
  { label: '今天', value: 'today' },
  { label: '近7天', value: 'week' },
  { label: '近30天', value: 'month' },
  { label: '自定义', value: 'custom' },
]

const selectedTimeRange = ref('all')

const applyTimeRange = (range: string) => {
  selectedTimeRange.value = range
  const now = new Date()

  switch (range) {
    case 'today':
      // 使用时间戳（毫秒），后端期望格式
      timeRange.value.start = String(new Date(now.setHours(0, 0, 0, 0)).getTime())
      timeRange.value.end = String(new Date().getTime())
      break
    case 'week':
      timeRange.value.start = String(new Date(now.getTime() - 7 * 24 * 60 * 60 * 1000).setHours(0, 0, 0, 0))
      timeRange.value.end = String(new Date().getTime())
      break
    case 'month':
      timeRange.value.start = String(new Date(now.getTime() - 30 * 24 * 60 * 60 * 1000).setHours(0, 0, 0, 0))
      timeRange.value.end = String(new Date().getTime())
      break
    default:
      timeRange.value.start = null
      timeRange.value.end = null
  }
  showTimeFilter.value = false
}

// Safe computed stats
const stats = computed(() => {
  const alerts = alertStore.alerts || []
  const alertsByLevel = alertStore.alertsByLevel || { critical: 0, warning: 0, error: 0, info: 0 }
  const todayAlerts = alertStore.todayAlerts || []
  
  return [
    { 
      label: '待处理', 
      value: (alertsByLevel.critical || 0) + (alertsByLevel.warning || 0), 
      icon: '🚨',
      color: 'error' 
    },
    { 
      label: '今日告警', 
      value: todayAlerts.length, 
      icon: '⚠️',
      color: 'warning' 
    },
    { 
      label: '已确认', 
      value: alerts.filter((a) => a.status === 'acknowledged').length, 
      icon: '👁️',
      color: 'info' 
    },
    { 
      label: '本周已解决', 
      value: alerts.filter((a) => a.status === 'resolved').length, 
      icon: '✅',
      color: 'success' 
    },
  ]
})

// Level distribution for sidebar
const levelDistribution = computed(() => {
  const alerts = alertStore.alerts || []
  const total = alerts.length || 1
  
  return [
    { level: 'critical' as AlertLevel, label: '严重', count: alerts.filter(a => a.level === 'critical').length, percentage: 0, color: 'critical' },
    { level: 'error' as AlertLevel, label: '紧急', count: alerts.filter(a => a.level === 'error').length, percentage: 0, color: 'error' },
    { level: 'warning' as AlertLevel, label: '警告', count: alerts.filter(a => a.level === 'warning').length, percentage: 0, color: 'warning' },
    { level: 'info' as AlertLevel, label: '信息', count: alerts.filter(a => a.level === 'info').length, percentage: 0, color: 'info' },
  ].map(item => ({
    ...item,
    percentage: Math.round((item.count / total) * 100)
  }))
})

// Top cameras with most alerts
const topCameras = computed(() => {
  const alerts = alertStore.alerts || []
  const cameraMap = new Map<string, { name: string; count: number; lastAlert: string }>()
  
  alerts.forEach(alert => {
    if (alert.cameraName) {
      const existing = cameraMap.get(alert.cameraName)
      if (existing) {
        existing.count++
        if (new Date(alert.createdAt) > new Date(existing.lastAlert)) {
          existing.lastAlert = alert.createdAt
        }
      } else {
        cameraMap.set(alert.cameraName, { 
          name: alert.cameraName, 
          count: 1, 
          lastAlert: alert.createdAt 
        })
      }
    }
  })
  
  return Array.from(cameraMap.values())
    .sort((a, b) => b.count - a.count)
    .slice(0, 4)
})

// Filtered alerts
const filteredAlerts = computed(() => {
  const alerts = alertStore.alerts || []
  
  let filtered = filterStatus.value === 'all' 
    ? alerts 
    : alerts.filter((a) => a.status === filterStatus.value)
  
  // Apply time range filter
  if (timeRange.value.start && timeRange.value.end) {
    const startDate = new Date(timeRange.value.start)
    startDate.setHours(0, 0, 0, 0)
    const endDate = new Date(timeRange.value.end)
    endDate.setHours(23, 59, 59, 999)
    
    filtered = filtered.filter(a => {
      const alertDate = new Date(a.createdAt)
      return alertDate >= startDate && alertDate <= endDate
    })
  }
  
  // Apply search filter
  if (searchQuery.value.trim()) {
    const query = searchQuery.value.toLowerCase()
    filtered = filtered.filter(a =>
      a.title.toLowerCase().includes(query) ||
      a.message.toLowerCase().includes(query) ||
      a.cameraName?.toLowerCase().includes(query) ||
      a.ruleName?.toLowerCase().includes(query)
    )
  }

  return filtered
})

// Alert counts by status
const alertCountsByStatus = computed(() => {
  const alerts = alertStore.alerts || []
  return {
    all: alerts.length,
    pending: alerts.filter(a => a.status === 'pending').length,
    processing: alerts.filter(a => a.status === 'processing').length,
    acknowledged: alerts.filter(a => a.status === 'acknowledged').length,
    resolved: alerts.filter(a => a.status === 'resolved').length,
  }
})

// Get level icon
const getLevelIcon = (level: AlertLevel) => {
  const icons: Record<AlertLevel, string> = {
    critical: '🚨',
    error: '🚨',
    warning: '⚠️',
    info: 'ℹ️',
  }
  return icons[level] || 'ℹ️'
}

// Get status class
const getStatusClass = (status: AlertStatus) => {
  const classes: Record<AlertStatus, string> = {
    pending: 'pending',
    processing: 'processing',
    acknowledged: 'acknowledged',
    resolved: 'resolved',
  }
  return classes[status] || ''
}

// Format alert time - 显示完整日期+时间（本地时区）
// P3-FIX: 用户要求显示绝对日期+时间，便于直接定位告警时刻
const formatRelativeTime = (dateStr: string) => {
  if (!dateStr) return '未知'
  return formatAbsoluteTime(dateStr)
}

// Format absolute time (本地时区的可读时间: YYYY-MM-DD HH:MM:SS)
const formatAbsoluteTime = (dateStr: string) => {
  if (!dateStr) return '未知'
  const date = new Date(dateStr)
  // 检查日期有效性
  if (isNaN(date.getTime())) return '未知'

  const year = date.getFullYear()
  const month = String(date.getMonth() + 1).padStart(2, '0')
  const day = String(date.getDate()).padStart(2, '0')
  const hours = String(date.getHours()).padStart(2, '0')
  const minutes = String(date.getMinutes()).padStart(2, '0')
  const seconds = String(date.getSeconds()).padStart(2, '0')

  return `${year}-${month}-${day} ${hours}:${minutes}:${seconds}`
}

// Actions
const handleAcknowledge = async (id: string) => {
  await alertStore.acknowledgeAlert(id)
}

const handleStartProcessing = async (id: string) => {
  await alertStore.startProcessingAlert(id)
}

const handleResolve = async (id: string) => {
  showResolveModal.value = true
  resolveTargetId.value = id
}


// P4-FIX: 缩略图点击放大 lightbox
const lightboxImage = ref<{ url: string; title: string } | null>(null)
const showEscHint = ref(false) // 右下角提示淡入淡出
let escHintTimer: number | null = null

function openLightbox(alert: Alert) {
  if (!alert.thumbnailUrl) return
  lightboxImage.value = { url: alert.thumbnailUrl, title: alert.title }
  // 打开时显示提示, 3s 后淡出
  showEscHint.value = true
  if (escHintTimer) window.clearTimeout(escHintTimer)
  escHintTimer = window.setTimeout(() => { showEscHint.value = false }, 3000)
}
function closeLightbox() {
  lightboxImage.value = null
  showEscHint.value = false
  if (escHintTimer) {
    window.clearTimeout(escHintTimer)
    escHintTimer = null
  }
}

// P4-FIX: 全局 ESC 关闭 lightbox
function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape' && lightboxImage.value) {
    closeLightbox()
  }
}
onMounted(() => window.addEventListener('keydown', onKeydown))
onUnmounted(() => {
  window.removeEventListener('keydown', onKeydown)
  if (escHintTimer) window.clearTimeout(escHintTimer)
})

const confirmResolve = async () => {
  if (resolveTargetId.value) {
    await alertStore.resolveAlert(resolveTargetId.value, resolveComment.value)
    showResolveModal.value = false
    resolveTargetId.value = null
    resolveComment.value = ''
  }
}

const handleBatchAcknowledge = async () => {
  const pendingIds = filteredAlerts.value
    .filter(a => a.status === 'pending')
    .slice(0, 10)
    .map(a => a.id)
  
  if (pendingIds.length > 0) {
    await alertStore.batchAcknowledge(pendingIds)
  }
}

// Resolve Modal
const showResolveModal = ref(false)
const resolveTargetId = ref<string | null>(null)
const resolveComment = ref('')

// Pagination
const currentPage = ref(1)
const pageSize = ref(20)

const paginatedAlerts = computed(() => {
  const start = (currentPage.value - 1) * pageSize.value
  const end = start + pageSize.value
  return filteredAlerts.value.slice(start, end)
})

const totalPages = computed(() => {
  return Math.ceil(filteredAlerts.value.length / pageSize.value)
})

const goToPage = (page: number) => {
  if (page >= 1 && page <= totalPages.value) {
    currentPage.value = page
  }
}

// Reset pagination when filters change (proper way: watch, not mutate inside computed)
watch([filterStatus, searchQuery, () => timeRange.value.start, () => timeRange.value.end], () => {
  currentPage.value = 1
})

// Format status text
const getStatusText = (status: AlertStatus) => {
  const texts: Record<AlertStatus, string> = {
    pending: '待处理',
    processing: '处理中',
    acknowledged: '已确认',
    resolved: '已解决',
  }
  return texts[status] || status
}

// Lifecycle
onMounted(async () => {
  await alertStore.fetchAlerts({
    startTime: timeRange.value.start ? Number(timeRange.value.start) : undefined,
    endTime: timeRange.value.end ? Number(timeRange.value.end) : undefined,
  })
  alertStore.subscribeToAlerts()
})

onUnmounted(() => {
  alertStore.unsubscribeFromAlerts()
})
</script>

<template>
  <div class="alerts-view">
    <!-- Page Header -->
    <header class="page-header">
      <div class="header-left">
        <h1 class="page-title">
          <span class="title-icon">🔔</span>
          智能视频内容搜索 - 告警中心
        </h1>
        <p class="page-desc">实时监控 · 智能分析 · 快速响应</p>
      </div>
      
      <div class="header-actions">
        <div class="search-box">
          <span class="search-icon">🔍</span>
          <input 
            v-model="searchQuery"
            type="text" 
            placeholder="搜索告警内容、摄像头、规则..." 
          />
        </div>
        
        <!-- Time Range Filter -->
        <div class="time-filter">
          <button class="btn btn-secondary time-btn" @click="showTimeFilter = !showTimeFilter">
            <span>📅</span>
            <span v-if="selectedTimeRange === 'all'">全部时间</span>
            <span v-else-if="selectedTimeRange === 'today'">今天</span>
            <span v-else-if="selectedTimeRange === 'week'">近7天</span>
            <span v-else-if="selectedTimeRange === 'month'">近30天</span>
            <span v-else>自定义</span>
          </button>
          <div v-if="showTimeFilter" class="time-dropdown">
            <button
              v-for="option in timeRangeOptions"
              :key="option.value"
              class="time-option"
              :class="{ active: selectedTimeRange === option.value }"
              @click="applyTimeRange(option.value)"
            >
              {{ option.label }}
            </button>
          </div>
        </div>
        
        <button class="btn btn-secondary" @click="handleBatchAcknowledge">
          <span>📊</span> 批量确认
        </button>
      </div>
    </header>

    <!-- Stats Grid -->
    <div class="stats-grid">
      <div 
        v-for="stat in stats" 
        :key="stat.label" 
        class="stat-card"
        :class="stat.color"
      >
        <div class="stat-icon">{{ stat.icon }}</div>
        <div class="stat-content">
          <div class="stat-value">{{ stat.value }}</div>
          <div class="stat-label">{{ stat.label }}</div>
        </div>
      </div>
    </div>

    <!-- Main Content -->
    <div class="main-content">
      <!-- Alerts Section -->
      <div class="alerts-section">
        <div class="section-header">
          <h2 class="section-title">
            <span>📋</span> 告警列表
            <span class="live-indicator">
              <span class="live-dot"></span>
              实时
            </span>
          </h2>
          <button class="btn btn-secondary btn-sm">
            批量操作 ▾
          </button>
        </div>

        <!-- Filter Tabs -->
        <div class="filter-tabs">
          <button
            class="filter-tab"
            :class="{ active: filterStatus === 'all' }"
            @click="filterStatus = 'all'"
          >
            全部 <span class="tab-count">{{ alertCountsByStatus.all }}</span>
          </button>
          <button
            class="filter-tab"
            :class="{ active: filterStatus === 'pending' }"
            @click="filterStatus = 'pending'"
          >
            待处理 <span class="tab-count error">{{ alertCountsByStatus.pending }}</span>
          </button>
          <button
            class="filter-tab"
            :class="{ active: filterStatus === 'processing' }"
            @click="filterStatus = 'processing'"
          >
            处理中 <span class="tab-count warning">{{ alertCountsByStatus.processing }}</span>
          </button>
          <button
            class="filter-tab"
            :class="{ active: filterStatus === 'acknowledged' }"
            @click="filterStatus = 'acknowledged'"
          >
            已确认 <span class="tab-count">{{ alertCountsByStatus.acknowledged }}</span>
          </button>
          <button
            class="filter-tab"
            :class="{ active: filterStatus === 'resolved' }"
            @click="filterStatus = 'resolved'"
          >
            已解决 <span class="tab-count success">{{ alertCountsByStatus.resolved }}</span>
          </button>
        </div>

        <!-- Alerts List -->
        <div class="alerts-list">
          <TransitionGroup name="alert">
            <div
              v-for="alert in paginatedAlerts"
              :key="alert.id"
              class="alert-item"
              :class="[alert.level, getStatusClass(alert.status)]"
            >
              <!-- P2-FIX: 添加告警截图缩略图 -->
              <div v-if="alert.thumbnailUrl" class="alert-thumbnail" @click="openLightbox(alert)" :title="`点击放大: ${alert.title}`">
                <img
                  :src="alert.thumbnailUrl"
                  :alt="alert.title"
                  @error="(e) => (e.target as HTMLImageElement).style.display = 'none'"
                />
              </div>
              <div v-else class="alert-icon">
                {{ getLevelIcon(alert.level) }}
              </div>

              <div class="alert-content">
                <div class="alert-header">
                  <span class="alert-title">{{ alert.title }}</span>
                  <div class="alert-meta-info">
                    <span v-if="alert.status === 'processing'" class="status-badge processing">
                      处理中
                    </span>
                    <span class="alert-time">{{ formatRelativeTime(alert.createdAt) }}</span>
                  </div>
                </div>
                <!-- P2-FIX: 显示完整的 VLM 描述 -->
                <div v-if="alert.message" class="alert-message">{{ alert.message }}</div>
                <div class="alert-meta">
                  <span v-if="alert.cameraName" class="meta-tag">
                    📹 {{ alert.cameraName }}
                  </span>
                  <span v-if="alert.ruleName" class="meta-tag">
                    📋 {{ alert.ruleName }}
                  </span>
                  <span v-if="alert.confidence" class="meta-tag">
                    🎯 置信度 {{ (alert.confidence * 100).toFixed(1) }}%
                  </span>
                  <span v-if="alert.processingComment" class="meta-tag comment">
                    💬 {{ alert.processingComment }}
                  </span>
                </div>
              </div>

              <div class="alert-actions">
                <button
                  v-if="alert.status === 'pending'"
                  class="action-btn secondary"
                  @click="handleAcknowledge(alert.id)"
                  title="标记为已查看"
                >
                  ✓ 已查看
                </button>
                <!-- 已处理按钮 -->
                <button
                  v-if="alert.status !== 'resolved'"
                  class="action-btn primary"
                  @click="handleResolve(alert.id)"
                  title="标记此告警已处理"
                >
                  ✓ 已处理
                </button>
                <button
                  v-if="alert.status === 'resolved'"
                  class="action-btn secondary"
                >
                  详情
                </button>
              </div>
            </div>
          </TransitionGroup>

          <!-- Empty State -->
          <div v-if="filteredAlerts.length === 0" class="empty-state">
            <div class="empty-icon">✅</div>
            <div class="empty-title">暂无告警</div>
            <div class="empty-desc">所有告警已处理完毕</div>
          </div>
          
          <!-- Pagination -->
          <div v-if="totalPages > 1" class="pagination">
            <button 
              class="page-btn" 
              :disabled="currentPage === 1"
              @click="goToPage(1)"
            >
              首页
            </button>
            <button 
              class="page-btn" 
              :disabled="currentPage === 1"
              @click="goToPage(currentPage - 1)"
            >
              上一页
            </button>
            <div class="page-info">
              第 {{ currentPage }} / {{ totalPages }} 页
              <span class="page-count">(共 {{ filteredAlerts.length }} 条)</span>
            </div>
            <button 
              class="page-btn" 
              :disabled="currentPage === totalPages"
              @click="goToPage(currentPage + 1)"
            >
              下一页
            </button>
            <button 
              class="page-btn" 
              :disabled="currentPage === totalPages"
              @click="goToPage(totalPages)"
            >
              末页
            </button>
          </div>
        </div>
      </div>

      <!-- Sidebar -->
      <aside class="sidebar">
        <!-- Level Distribution -->
        <div class="sidebar-card">
          <h3 class="sidebar-title">
            <span>📊</span> 告警级别分布
          </h3>
          <div class="level-bars">
            <div
              v-for="item in levelDistribution"
              :key="item.level"
              class="level-bar"
              :class="item.color"
            >
              <div class="level-bar-header">
                <span class="level-label">{{ item.label }}</span>
                <span class="level-value">{{ item.count }}</span>
              </div>
              <div class="level-bar-track">
                <div 
                  class="level-bar-fill" 
                  :style="{ width: `${item.percentage}%` }"
                ></div>
              </div>
            </div>
          </div>
        </div>

        <!-- Top Cameras -->
        <div class="sidebar-card">
          <h3 class="sidebar-title">
            <span>📹</span> 告警高发摄像头
          </h3>
          <div class="camera-list">
            <div
              v-for="camera in topCameras"
              :key="camera.name"
              class="camera-item"
            >
              <div class="camera-thumb">
                🚨
              </div>
              <div class="camera-info">
                <div class="camera-name">{{ camera.name }}</div>
                <div class="camera-meta">
                  {{ formatRelativeTime(camera.lastAlert) }}
                </div>
              </div>
              <span class="camera-alerts">{{ camera.count }}</span>
            </div>
            <div v-if="topCameras.length === 0" class="camera-empty">
              暂无数据
            </div>
          </div>
        </div>
      </aside>

      <!-- Resolve Modal -->
      <Teleport to="body">
        <div v-if="showResolveModal" class="modal-overlay" @click.self="showResolveModal = false">
          <div class="modal-content resolve-modal">
            <div class="modal-header">
              <h3>✓ 已处理告警</h3>
              <button class="modal-close" @click="showResolveModal = false">&times;</button>
            </div>
            <div class="modal-body">
              <label class="form-label">处理备注</label>
              <textarea
                v-model="resolveComment"
                class="form-textarea"
                placeholder="请简述如何处理的（例如:已派保安现场处理, 现场确认无异常）..."
                rows="4"
              ></textarea>
              <div style="font-size:0.8rem;color:var(--text-tertiary);margin-top:6px;">
                备注会记录在告警处理历史中，便于后续追溯
              </div>
            </div>
            <div class="modal-footer">
              <button class="btn btn-secondary" @click="showResolveModal = false">取消</button>
              <button class="btn btn-primary" @click="confirmResolve">✓ 确认已处理</button>
            </div>
          </div>
        </div>
      </Teleport>

      <!-- P4-FIX: 缩略图点击放大 lightbox
     极简设计: 没有 header/footer, 只有图片本身.
     - 点击图片: 关闭 (用户已看完了)
     - 顶部右上角悬浮 × : 任何时候可见 (高对比度, 不依赖 hover)
     - 右下角 ESC 提示: 3s 后自动淡出, 不干扰看图
     - ESC / 点 overlay 空白: 关闭
-->
      <Teleport to="body">
        <div
          v-if="lightboxImage"
          class="lightbox-overlay"
          @click.self="closeLightbox"
          @keydown.esc="closeLightbox"
          tabindex="-1"
          ref="lightboxEl"
        >
          <!-- 悬浮关闭按钮 (始终可见, 放在视口右上角) -->
          <button
            class="lightbox-close"
            @click="closeLightbox"
            aria-label="关闭"
            title="关闭 (ESC)"
          >&times;</button>

          <!-- 主体: 只有图片, 点击图片本身也关闭 -->
          <img
            :src="lightboxImage.url"
            :alt="lightboxImage.title"
            class="lightbox-image"
            @click="closeLightbox"
         20| />

          <!-- 右下角 ESC 提示 (3s 后自动淡出) -->
          <transition name="fade">
            <div v-if="showEscHint" class="lightbox-hint">
              ESC 或点击图片关闭
            </div>
          </transition>
        </div>
      </Teleport>
    </div>
  </div>
</template>

<style scoped lang="scss">
.alerts-view {
  max-width: 1440px;
  margin: 0 auto;
  padding: 24px;
}

// Header
.page-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  margin-bottom: 32px;
  padding-bottom: 24px;
  border-bottom: 1px solid var(--border-subtle);
}

.header-left {
  .page-title {
    font-size: 1.8rem;
    font-weight: 700;
    margin-bottom: 8px;
    display: flex;
    align-items: center;
    gap: 12px;
    
    .title-icon {
      font-size: 1.5rem;
    }
  }
  
  .page-desc {
    font-size: 0.95rem;
    color: var(--text-secondary);
  }
}

.header-actions {
  display: flex;
  gap: 12px;
  align-items: center;
}

.search-box {
  position: relative;
  width: 300px;
  
  .search-icon {
    position: absolute;
    left: 14px;
    top: 50%;
    transform: translateY(-50%);
    font-size: 1rem;
  }
  
  input {
    width: 100%;
    padding: 10px 16px 10px 44px;
    background: var(--bg-card);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-md);
    color: var(--text-primary);
    font-size: 0.9rem;
    transition: all 0.2s;
    
    &::placeholder {
      color: var(--text-muted);
    }
    
    &:focus {
      outline: none;
      border-color: var(--primary-500);
      box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.15);
    }
  }
}

// Time Filter
.time-filter {
  position: relative;
}

.time-btn {
  display: flex;
  align-items: center;
  gap: 6px;
}

.time-dropdown {
  position: absolute;
  top: 100%;
  right: 0;
  margin-top: 8px;
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-md);
  padding: 8px;
  min-width: 150px;
  z-index: 100;
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.3);
}

.time-option {
  display: block;
  width: 100%;
  padding: 10px 16px;
  background: transparent;
  border: none;
  border-radius: var(--radius-sm);
  color: var(--text-secondary);
  font-size: 0.9rem;
  text-align: left;
  cursor: pointer;
  transition: all 0.2s;
  
  &:hover {
    background: var(--bg-card-hover);
    color: var(--text-primary);
  }
  
  &.active {
    background: linear-gradient(135deg, var(--primary-500), var(--primary-600));
    color: white;
  }
}

// Buttons
.btn {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 10px 18px;
  border-radius: var(--radius-md);
  font-size: 0.9rem;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.2s;
  border: none;

  &.btn-primary {
    background: linear-gradient(135deg, var(--success-500, #10b981), var(--success-600, #059669));
    color: #ffffff;
    font-weight: 600;
    box-shadow: 0 1px 2px rgba(16, 185, 129, 0.25), 0 0 0 1px rgba(16, 185, 129, 0.4);

    &:hover:not(:disabled) {
      transform: translateY(-1px);
      box-shadow: 0 4px 12px rgba(16, 185, 129, 0.35), 0 0 0 1px rgba(16, 185, 129, 0.5);
      filter: brightness(1.08);
    }

    &:active:not(:disabled) {
      transform: translateY(0);
      filter: brightness(0.95);
    }

    &:disabled {
      background: var(--bg-elevated);
      color: var(--text-tertiary);
      box-shadow: none;
      cursor: not-allowed;
      opacity: 0.6;
    }
  }

  &.btn-secondary {
    background: var(--bg-card);
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    
    &:hover {
      border-color: var(--primary-500);
      color: var(--primary-400);
    }
  }
  
  &.btn-sm {
    padding: 8px 14px;
    font-size: 0.85rem;
  }
}

// Stats Grid
.stats-grid {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  gap: 20px;
  margin-bottom: 32px;
}

.stat-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  padding: 24px;
  display: flex;
  align-items: center;
  gap: 16px;
  position: relative;
  overflow: hidden;
  transition: all 0.3s;
  
  &::before {
    content: "";
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    height: 3px;
  }
  
  &:hover {
    transform: translateY(-4px);
    box-shadow: 0 8px 24px rgba(0, 0, 0, 0.2);
  }
  
  &.error::before { background: linear-gradient(90deg, var(--error), #f87171); }
  &.warning::before { background: linear-gradient(90deg, var(--warning), #fbbf24); }
  &.info::before { background: linear-gradient(90deg, var(--info), #22d3ee); }
  &.success::before { background: linear-gradient(90deg, var(--success), #34d399); }
  
  .stat-icon {
    font-size: 2.2rem;
    flex-shrink: 0;
  }
  
  .stat-content {
    flex: 1;
  }
  
  .stat-value {
    font-size: 2rem;
    font-weight: 700;
    line-height: 1.2;
  }
  
  &.error .stat-value { color: var(--error); }
  &.warning .stat-value { color: var(--warning); }
  &.info .stat-value { color: var(--info); }
  &.success .stat-value { color: var(--success); }
  
  .stat-label {
    font-size: 0.85rem;
    color: var(--text-secondary);
    margin-top: 4px;
  }
}

// Main Content
.main-content {
  display: grid;
  grid-template-columns: 1fr 340px;
  gap: 24px;
}

// Alerts Section
.alerts-section {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.section-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 20px 24px;
  border-bottom: 1px solid var(--border-subtle);
}

.section-title {
  font-size: 1.1rem;
  font-weight: 600;
  display: flex;
  align-items: center;
  gap: 10px;
}

.live-indicator {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 0.8rem;
  font-weight: normal;
  color: var(--success);
  margin-left: 8px;
  
  .live-dot {
    width: 8px;
    height: 8px;
    background: var(--success);
    border-radius: 50%;
    animation: pulse 2s infinite;
  }
}

@keyframes pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.4; }
}

// Filter Tabs
.filter-tabs {
  display: flex;
  gap: 8px;
  padding: 16px 24px 0;
}

.filter-tab {
  padding: 8px 16px;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-secondary);
  font-size: 0.85rem;
  cursor: pointer;
  transition: all 0.2s;
  display: flex;
  align-items: center;
  
  &:hover {
    border-color: var(--primary-500);
    color: var(--primary-400);
  }
  
  &.active {
    background: linear-gradient(135deg, var(--primary-500), var(--primary-600));
    border-color: transparent;
    color: white;
  }
  
  .tab-count {
    background: rgba(255, 255, 255, 0.2);
    padding: 2px 8px;
    border-radius: 10px;
    font-size: 0.75rem;
    margin-left: 6px;
    
    &.error { background: var(--error-bg); color: var(--error); }
    &.success { background: var(--success-bg); color: var(--success); }
  }
}

// Alerts List
.alerts-list {
  padding: 16px 24px 24px;
}

.alert-item {
  display: flex;
  gap: 16px;
  padding: 20px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  margin-bottom: 12px;
  transition: all 0.2s;
  position: relative;
  
  &::before {
    content: "";
    position: absolute;
    left: 0;
    top: 0;
    bottom: 0;
    width: 4px;
    border-radius: 4px 0 0 4px;
  }
  
  &:hover {
    background: var(--bg-card-hover);
    border-color: var(--border-default);
  }
  
  &.critical::before,
  &.error::before { background: var(--error); }
  &.warning::before { background: var(--warning); }
  &.info::before { background: var(--info); }
  
  &.processing {
    border-color: var(--warning);
    background: rgba(245, 158, 11, 0.05);
    
    &::before { background: var(--warning); }
  }
  
  &.resolved {
    opacity: 0.6;
    
    &::before { background: var(--success); }
  }
}

.alert-icon {
  font-size: 1.6rem;
  flex-shrink: 0;
  width: 48px;
  height: 48px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-card);
  border-radius: var(--radius-md);
}

// P2-FIX: 告警截图缩略图样式
.alert-thumbnail {
  flex-shrink: 0;
  width: 80px;
  height: 60px;
  border-radius: var(--radius-md);
  overflow: hidden;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  cursor: zoom-in; /* P4-FIX: 提示用户可点击放大 */

  img {
    width: 100%;
    height: 100%;
    object-fit: cover;
    transition: transform 0.2s;
  }

  &:hover img {
    transform: scale(1.05);
  }
}

// P4-FIX: 缩略图点击放大 lightbox — 极简版 (纯图片)
// 设计要点:
//   1. overlay 直接定位 + flex 居中, 不再嵌套 .modal-content/header/footer
//   2. 关闭按钮绝对定位在 viewport 右上角, 半透明圆形, hover 变红
//   3. 图片点哪都能关 (用户看完就关, 比强制必须点空白更自然)
//   4. 右下角提示 3s 后自动淡出, 不干扰看图
//   5. z-index 2000 高于所有 modal (默认 1000)
.lightbox-overlay {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.92);   /* 深黑背景让图片更突出 */
  z-index: 2000;
  display: flex;
  align-items: center;
  justify-content: center;
  animation: fadeIn 0.2s ease;
  outline: none;                     /* tabindex=-1 时去除聚焦边框 */
}

.lightbox-image {
  max-width: 95vw;
  max-height: 92vh;
  width: auto;
  height: auto;
  object-fit: contain;
  display: block;
  cursor: zoom-out;                  /* 提示点击关闭 */
  box-shadow: 0 8px 32px rgba(0, 0, 0, 0.6);
  user-select: none;
  -webkit-user-drag: none;
}

.lightbox-close {
  position: absolute;
  top: 20px;
  right: 20px;
  width: 44px;
  height: 44px;
  border-radius: 50%;
  background: rgba(0, 0, 0, 0.6);
  color: #fff;
  border: 1px solid rgba(255, 255, 255, 0.3);
  font-size: 28px;
  line-height: 1;
  cursor: pointer;
  display: flex;
  align-items: center;
  justify-content: center;
  transition: background 0.2s, transform 0.2s;
  z-index: 2001;                    /* 比 overlay 高 1, 保证不被图片遮挡 */

  &:hover {
    background: rgba(255, 60, 60, 0.85);
    transform: scale(1.1);
  }
}

.lightbox-hint {
  position: absolute;
  right: 20px;
  bottom: 20px;
  padding: 8px 14px;
  background: rgba(0, 0, 0, 0.7);
  color: rgba(255, 255, 255, 0.85);
  font-size: 12px;
  border-radius: 6px;
  pointer-events: none;
  user-select: none;
}

.fade-enter-active,
.fade-leave-active {
  transition: opacity 0.4s ease;
}
.fade-enter-from,
.fade-leave-to {
  opacity: 0;
}

.alert-content {
  flex: 1;
  min-width: 0;
}

.alert-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  margin-bottom: 8px;
}

.alert-meta-info {
  display: flex;
  align-items: center;
  gap: 8px;
}

.status-badge {
  padding: 2px 8px;
  border-radius: 10px;
  font-size: 0.75rem;
  font-weight: 500;
  
  &.processing {
    background: var(--warning-bg);
    color: var(--warning);
    animation: pulse 2s infinite;
  }
}

.alert-title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
}

.alert-time {
  font-size: 0.8rem;
  color: var(--text-muted);
  white-space: nowrap;
}

.alert-message {
  font-size: 0.9rem;
  color: var(--text-secondary);
  margin-bottom: 12px;
  line-height: 1.5;
}

.alert-meta {
  display: flex;
  gap: 12px;
  flex-wrap: wrap;
}

.meta-tag {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 12px;
  background: var(--bg-card);
  border-radius: 20px;
  font-size: 0.8rem;
  color: var(--text-secondary);
}

.alert-actions {
  display: flex;
  gap: 8px;
  flex-shrink: 0;
  align-items: flex-start;
}

.action-btn {
  padding: 8px 16px;
  border-radius: var(--radius-sm);
  font-size: 0.85rem;
  cursor: pointer;
  transition: all 0.2s;
  border: none;
  
  &.secondary {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    
    &:hover {
      border-color: var(--primary-400);
      color: var(--primary-400);
    }
  }
  
  &.primary {
    background: linear-gradient(135deg, var(--primary-500), var(--primary-600));
    color: white;
    
    &:hover {
      transform: translateY(-1px);
      box-shadow: 0 4px 12px rgba(99, 102, 241, 0.35);
    }
  }
  
  &.warning {
    background: linear-gradient(135deg, var(--warning), #fbbf24);
    color: #1a1f2e;

    &:hover {
      transform: translateY(-1px);
      box-shadow: 0 4px 12px rgba(245, 158, 11, 0.35);
    }
  }
}

// Empty State
.empty-state {
  text-align: center;
  padding: 60px 20px;
  
  .empty-icon {
    font-size: 3.5rem;
    margin-bottom: 16px;
  }
  
  .empty-title {
    font-size: 1.1rem;
    font-weight: 600;
    margin-bottom: 8px;
  }
  
  .empty-desc {
    font-size: 0.9rem;
    color: var(--text-muted);
  }
}

// Sidebar
.sidebar {
  display: flex;
  flex-direction: column;
  gap: 20px;
}

.sidebar-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  padding: 20px;
}

.sidebar-title {
  font-size: 1rem;
  font-weight: 600;
  margin-bottom: 16px;
  display: flex;
  align-items: center;
  gap: 10px;
}

// Level Distribution
.level-bars {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.level-bar {
  .level-bar-header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 8px;
  }
  
  .level-label {
    font-size: 0.85rem;
    color: var(--text-secondary);
  }
  
  .level-value {
    font-size: 0.9rem;
    font-weight: 600;
  }
  
  .level-bar-track {
    height: 8px;
    background: var(--bg-secondary);
    border-radius: 4px;
    overflow: hidden;
  }
  
  .level-bar-fill {
    height: 100%;
    border-radius: 4px;
    transition: width 0.5s ease;
  }
  
  &.critical .level-bar-fill { background: linear-gradient(90deg, var(--error), #f87171); }
  &.error .level-bar-fill { background: linear-gradient(90deg, #dc2626, #ef4444); }
  &.warning .level-bar-fill { background: linear-gradient(90deg, var(--warning), #fbbf24); }
  &.info .level-bar-fill { background: linear-gradient(90deg, var(--info), #22d3ee); }
}

// Camera List
.camera-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.camera-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  transition: all 0.2s;
  cursor: pointer;
  
  &:hover {
    background: var(--bg-card-hover);
  }
}

.camera-thumb {
  width: 40px;
  height: 40px;
  background: var(--bg-card);
  border-radius: var(--radius-sm);
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 1.2rem;
}

.camera-info {
  flex: 1;
  min-width: 0;
  
  .camera-name {
    font-size: 0.9rem;
    font-weight: 500;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  
  .camera-meta {
    font-size: 0.8rem;
    color: var(--text-muted);
    margin-top: 2px;
  }
}

.camera-alerts {
  font-size: 0.75rem;
  padding: 4px 10px;
  border-radius: 20px;
  background: var(--error-bg);
  color: var(--error);
  font-weight: 600;
}

.camera-empty {
  text-align: center;
  padding: 20px;
  color: var(--text-muted);
  font-size: 0.9rem;
}

// Transitions
.alert-enter-active,
.alert-leave-active {
  transition: all 0.3s ease;
}

.alert-enter-from {
  opacity: 0;
  transform: translateX(-20px);
}

.alert-leave-to {
  opacity: 0;
  transform: translateX(20px);
}

.alert-move {
  transition: transform 0.3s ease;
}

// Responsive
@media (max-width: 1200px) {
  .main-content {
    grid-template-columns: 1fr;
  }
  
  .sidebar {
    display: grid;
    grid-template-columns: repeat(2, 1fr);
  }
}

@media (max-width: 768px) {
  .stats-grid {
    grid-template-columns: repeat(2, 1fr);
  }
  
  .page-header {
    flex-direction: column;
    gap: 16px;
    
    .header-actions {
      width: 100%;
      
      .search-box {
        flex: 1;
      }
    }
  }
  
  .sidebar {
    grid-template-columns: 1fr;
  }
  
  .filter-tabs {
    overflow-x: auto;
    padding-bottom: 8px;
  }
}

// Modal Styles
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
  animation: fadeIn 0.2s ease;
}

@keyframes fadeIn {
  from { opacity: 0; }
  to { opacity: 1; }
}

.modal-content {
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-lg);
  width: 90%;
  max-width: 500px;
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
  
  h3 {
    font-size: 1.1rem;
    font-weight: 600;
    margin: 0;
  }
}

.modal-close {
  background: none;
  border: none;
  color: var(--text-muted);
  font-size: 1.5rem;
  cursor: pointer;
  padding: 0;
  line-height: 1;
  
  &:hover {
    color: var(--text-primary);
  }
}

.modal-body {
  padding: 24px;
}

.modal-footer {
  display: flex;
  justify-content: flex-end;
  gap: 12px;
  padding: 16px 24px;
  border-top: 1px solid var(--border-subtle);
}

.form-label {
  display: block;
  font-size: 0.9rem;
  font-weight: 500;
  color: var(--text-secondary);
  margin-bottom: 8px;
}

.form-textarea {
  width: 100%;
  padding: 12px 16px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  color: var(--text-primary);
  font-size: 0.9rem;
  font-family: inherit;
  resize: vertical;
  transition: all 0.2s;
  
  &:focus {
    outline: none;
    border-color: var(--primary-500);
    box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.15);
  }
  
  &::placeholder {
    color: var(--text-muted);
  }
}

// Meta tag for comment
.meta-tag.comment {
  background: rgba(139, 92, 246, 0.15);
  color: #a78bfa;
}

// Pagination
.pagination {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 12px;
  padding: 24px 0;
  border-top: 1px solid var(--border-subtle);
  margin-top: 16px;
}

.page-btn {
  padding: 8px 16px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-secondary);
  font-size: 0.85rem;
  cursor: pointer;
  transition: all 0.2s;
  
  &:hover:not(:disabled) {
    border-color: var(--primary-500);
    color: var(--primary-400);
  }
  
  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
}

.page-info {
  font-size: 0.9rem;
  color: var(--text-secondary);
  
  .page-count {
    color: var(--text-muted);
    margin-left: 8px;
  }
}
</style>
