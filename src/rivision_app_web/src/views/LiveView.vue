<script setup lang="ts">
/**
 * LiveView - 监控中心页面（合并版）
 *
 * 功能：
 * - Tab 1: 实时预览 - 多路视频预览、AI检测、快捷操作
 * - Tab 2: 摄像头管理 - 摄像头列表、增删改查、AI配置
 */

// 组件名称 (用于 keep-alive)
defineOptions({
  name: 'LiveView'
})

import { ref, computed, onMounted, onUnmounted, onActivated, watch } from 'vue'
import { useCameraStore, useNodeStore, useWsStore, useAlertStore } from '@/stores'
import { camerasApi } from '@/api/modules/cameras'
import type { Camera } from '@/types'
import type { GridMode, CameraLiveStatus, LiveDetection } from '@/types/live'
import VideoCard from '@/components/live/VideoCard.vue'
import VideoPlayer from '@/components/live/VideoPlayer.vue'
import StatsBar from '@/components/live/StatsBar.vue'
import CameraManagementModal from '@/components/camera/CameraManagementModal.vue'
import CameraPickerModal from '@/components/live/CameraPickerModal.vue'

// ============ Tab 配置 ============
type TabKey = 'preview' | 'management'
const tabs = [
  { key: 'preview' as TabKey, label: '实时预览', icon: '📹' },
  { key: 'management' as TabKey, label: '摄像头管理', icon: '📷' },
]
const activeTab = ref<TabKey>('preview')

// ============ Store ============
const cameraStore = useCameraStore()
const nodeStore = useNodeStore()
const wsStore = useWsStore()
const alertStore = useAlertStore()

// ★ 统一分组: 分组列表（用于摄像头表单的"所属区域"下拉）
const groups = ref<Array<{ id: string; name: string }>>([])

// ★ 统一分组: 从 camera-groups API 获取分组列表
async function fetchGroups() {
  try {
    const res = await camerasApi.getCameraGroups()
    groups.value = (res || []).map((g: any) => ({ id: g.id, name: g.name }))
  } catch (e) {
    console.error('获取分组列表失败', e)
  }
}

// ============ 预览模式状态 ============
const gridMode = ref<GridMode>(4)
const selectedCameraId = ref<string | null>(null)
const cameras = computed(() => cameraStore.cameras || [])
const cameraStatuses = ref<Map<string, CameraLiveStatus>>(new Map())
const isFullscreen = ref(false)
const loading = ref(false)

// ★ 全屏播放器：存储全屏状态的摄像头信息
const fullscreenCamera = ref<{
  id: string
  streamUrl: string
  // 与 VideoCard 的 streamType 一致; 'auto' 表示 <video> 原生 (HTTP-fMP4)
  streamType: 'auto' | 'hls' | 'flv' | 'mp4' | 'mse-ws'
  wsUrl: string
} | null>(null)

// ★ 加载全屏摄像头的视频流
async function loadFullscreenStream(camera: Camera) {
  if (!camera.id || !camera.workerId) {
    fullscreenCamera.value = null
    return
  }

  try {
    const result = await camerasApi.getStreamUrl(camera.id)
    let url = ''
    let type: 'auto' | 'hls' | 'flv' | 'mse-ws' = 'auto'
    let wsUrl = ''

    if (typeof result === 'string') {
      url = result
    } else if (result && typeof result === 'object') {
      const r = result as any

      // ★★★ P0-FIX (2026-08-12): 协议优先级 (用户要求 ws-mse-fmp4 最高)
      // 见 VideoCard.vue 同位置注释, 简述:
      //   1. ws-mse-fmp4 (ws_url / streams.ws) - go2rtc /api/ws + MSE 直吐 fMP4
      //   2. http-fmp4 (streams.mp4 / http_fmp4_url) - 浏览器原生
      //   3. http-flv (streams.flv / http_url) - flv.js 解析
      //   4. hls (streams.m3u8 / hls_url) - 最终兜底
      if (!url && (r.ws_url || r.streams?.ws)) {
        wsUrl = r.ws_url || r.streams.ws
        url = wsUrl
        type = 'mse-ws'
        console.log(`[LiveView] using ws-mse-fmp4 (1st): ${url}`)
      }

      if (!url && r.streams?.mp4) {
        url = r.streams.mp4
        type = 'auto'
      }

      if (!url && r.http_fmp4_url) {
        url = r.http_fmp4_url
        type = 'auto'
      }

      if (!url && r.http_url) {
        url = r.http_url
        type = 'flv'
      }

      if (!url && r.streams?.flv) {
        url = r.streams.flv
        type = 'flv'
      }

      if (!url && r.hls_url) {
        url = r.hls_url
        type = 'hls'
      }

      if (!url && r.streams?.m3u8) {
        url = r.streams.m3u8
        type = 'hls'
      }
    }

    // 4. ★ P0-FIX (2026-08-12): 最终兜底 - nodeStore 拼 FLV 链接
    if (!url) {
      const fallback = buildFallbackStreamUrl(camera)
      if (fallback) {
        url = fallback.url
        type = fallback.type
        console.warn(`[LiveView] Hub /stream returned no usable URL, falling back to nodeStore-derived URL: ${url}`)
      }
    }

    if (url) {
      fullscreenCamera.value = { id: camera.id, streamUrl: url, streamType: type, wsUrl }
    }
  } catch (e) {
    console.error('[LiveView] 全屏加载视频流失败:', e)
    fullscreenCamera.value = null
  }
}

/**
 * ★ P0-FIX (2026-08-14): 兜底流地址构造 (与 VideoCard 内同名函数一致)
 * 详见 VideoCard.vue 同名函数注释
 *
 * go2rtc stream key: 直接使用 camera.id，不加 "stream-" 前缀。
 * worker_app HandleReceive 中 StreamID = cameraID，与 go2rtc 注册的 key 一致。
 */
function buildFallbackStreamUrl(camera: Camera): { url: string; type: 'auto' | 'hls' | 'flv' | 'mse-ws' } | null {
  if (!camera.workerId || !camera.id) return null
  const node = nodeStore.nodes.find(n => n.id === camera.workerId)
  if (!node || !node.ip) return null
  // go2rtc stream key: 直接使用 camera.id
  const streamID = camera.id
  const encoded = encodeURIComponent(streamID)
  const httpPort = 1984
  // ★ 用户要求 ws-mse-fmp4 最高 → fallback 也优先 ws
  return {
    url: `ws://${node.ip}:${httpPort}/api/ws?src=${encoded}`,
    type: 'mse-ws',
  }
}

// ★ 新增：Slot → Camera 映射（手工布局）
// 索引 0~gridMode-1 对应 grid 的 0~N-1 个格子，值为 cameraId 或 null（空 slot）
const STORAGE_KEY = 'rivision_grid_layout'
const gridSlots = ref<(string | null)[]>([])

// 持久化到 localStorage
function saveGridSlots() {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({
      gridMode: gridMode.value,
      slots: gridSlots.value,
    }))
  } catch (e) {
    console.error('保存 grid 布局失败', e)
  }
}

// 从 localStorage 加载
function loadGridSlots() {
  try {
    const saved = localStorage.getItem(STORAGE_KEY)
    if (saved) {
      const data = JSON.parse(saved)
      if (data.gridMode === gridMode.value && Array.isArray(data.slots)) {
        gridSlots.value = data.slots
        return
      }
    }
  } catch (e) {
    console.error('加载 grid 布局失败', e)
  }
  // 默认：gridMode=4 时，4 个空 slot
  gridSlots.value = Array.from({ length: gridMode.value }, () => null)
}

// Slot 映射计算属性：每个 slot 的 camera 对象
const slotCameras = computed(() => {
  return gridSlots.value.map(cameraId => {
    if (!cameraId) return null
    return cameras.value.find(c => c.id === cameraId) || null
  })
})

// picker 状态
const showCameraPicker = ref(false)
const pickerTargetSlot = ref<number | null>(null) // 要填入哪个 slot

// ============ 管理模式状态 ============
const searchQuery = ref('')
const filterStatus = ref('')
const filterArea = ref('')
const selectedIds = ref<Set<string>>(new Set())
const editingCamera = ref<Camera | null>(null)
const deletingCamera = ref<Camera | null>(null)
const showDeleteConfirm = ref(false)

// ============ 弹窗状态 ============
const showCameraModal = ref(false)

// ============ 计算属性 ============
const onlineCameras = computed(() => (cameras.value || []).filter(c => c.status === 'online'))
const offlineCameras = computed(() => (cameras.value || []).filter(c => c.status === 'offline'))

// groupId → groupName 映射（从 node-groups API 拿到的列表构建）
const groupNameMap = computed(() => {
  const m = new Map<string, string>()
  groups.value.forEach((g) => m.set(g.id, g.name))
  return m
})

// 解析区域名：优先用映射表，映射不到则降级显示原始 groupId 前 8 位（避免显示整段 UUID）
function resolveGroupName(groupId?: string | null): string {
  if (!groupId) return '-'
  return groupNameMap.value.get(groupId) || groupId.slice(0, 8) + '…'
}

const visibleCameras = computed(() => (onlineCameras.value || []).slice(0, gridMode.value))

const selectedCamera = computed(() => (cameras.value || []).find(c => c.id === selectedCameraId.value) || null)

// 统计数据（从 Store 获取真实数据）
const stats = computed(() => ({
  totalCameras: (cameras.value || []).length,
  onlineCameras: onlineCameras.value.length,
  alertsToday: alertStore.todayAlerts.length,
  systemHealth: nodeStore.totalNodes > 0 ? Math.round((nodeStore.onlineNodeCount / nodeStore.totalNodes) * 100) : 0,
}))

// 管理模式过滤
const filteredCameras = computed(() => {
  let result = cameras.value || []
  if (searchQuery.value) {
    const q = searchQuery.value.toLowerCase()
    result = result.filter(c => c.name.toLowerCase().includes(q) || c.location.toLowerCase().includes(q))
  }
  if (filterStatus.value) {
    result = result.filter(c => c.status === filterStatus.value)
  }
  if (filterArea.value) {
    result = result.filter(c => c.groupId === filterArea.value)
  }
  return result
})

const gridButtons = computed(() => [
  { mode: 1 as GridMode, label: '1' },
  { mode: 4 as GridMode, label: '4' },
  { mode: 9 as GridMode, label: '9' },
  { mode: 16 as GridMode, label: '16' },
])

// ============ 方法 ============

// 加载摄像头
async function loadCameras() {
  loading.value = true
  try {
    await cameraStore.fetchCameras()
    // 设置摄像头状态（基于配置完整性判断）
    cameraStore.cameras.forEach(cam => {
      // 判断摄像头是否已配置
      const isConfigured = cam.workerId && cam.streamUrl
      // 只有已配置且状态为 online 才显示在线
      const isOnline = isConfigured && cam.status === 'online'
      
      cameraStatuses.value.set(cam.id, {
        cameraId: cam.id,
        status: isOnline ? 'streaming' : 'offline',
        fps: isOnline ? 25 : 0,
        bitrate: 0,
        resolution: '1920x1080',
        detections: [],  // 检测数据由 WebSocket 实时推送
        modelStatus: { yolo: false, vlm: false },
        lastUpdate: Date.now(),
      })
    })
  } catch (e) {
    console.error('加载摄像头失败:', e)
  } finally {
    loading.value = false
  }
}

// 打开添加摄像头弹窗
function openAddCameraModal() {
  editingCamera.value = null
  showCameraModal.value = true
}

// 打开编辑弹窗
function openEditModal(camera: Camera) {
  editingCamera.value = camera
  showCameraModal.value = true
}

// 保存摄像头
async function handleSaveCamera(camera: any) {
  console.log('保存摄像头:', camera)
  
  try {
    if (camera.id) {
      // 编辑模式 - 只更新配置字段
      await cameraStore.updateCamera({
        id: camera.id,
        name: camera.name,
        location: camera.location || '',
        groupId: camera.groupId,
        workerId: camera.workerId,
        streamUrl: camera.streamUrl,
        aiConfigs: camera.aiConfigs,
      })
    } else {
      // 新增模式
      await cameraStore.createCamera({
        name: camera.name || '新摄像头',
        location: camera.location || '',
        groupId: camera.groupId,
        workerId: camera.workerId,
        streamUrl: camera.streamUrl,
      })
    }
    // 刷新摄像头列表
    await loadCameras()
  } catch (e) {
    console.error('保存摄像头失败:', e)
  } finally {
    showCameraModal.value = false
  }
}

// 删除确认
function openDeleteConfirm(camera: Camera) {
  deletingCamera.value = camera
  showDeleteConfirm.value = true
}

async function handleDelete() {
  if (!deletingCamera.value) return
  await cameraStore.deleteCamera(deletingCamera.value.id)
  showDeleteConfirm.value = false
  deletingCamera.value = null
}

// 选择摄像头
function selectCamera(cameraId: string) {
  selectedCameraId.value = cameraId
}

// 切换分屏（统一入口，避免 v-model + @set-grid 重复调用）
function handleSetGridMode(mode: GridMode) {
  setGridMode(mode)
}

// 切换分屏
function setGridMode(mode: GridMode) {
  gridMode.value = mode
  // 重新初始化 slots：保留已填的，多的截断，少的补 null
  const newSlots: (string | null)[] = []
  for (let i = 0; i < mode; i++) {
    newSlots.push(gridSlots.value[i] ?? null)
  }
  gridSlots.value = newSlots
  saveGridSlots()
}

// 打开摄像头选择器（填入指定 slot）
function openCameraPicker(slotIndex: number) {
  pickerTargetSlot.value = slotIndex
  showCameraPicker.value = true
}

// 从 slot 移除摄像头
function removeFromSlot(slotIndex: number) {
  gridSlots.value[slotIndex] = null
  saveGridSlots()
}

// ★ P0-FIX (2026-07-17): 计算已占用摄像头 ID 列表，用于 CameraPickerModal 去重
// 排除当前 target slot 自身（允许替换）
const occupiedCameraIds = computed(() =>
  gridSlots.value.filter((id): id is string => id !== null && id !== gridSlots.value[pickerTargetSlot ?? -1])
)
function handleCameraPicked(cameraId: string) {
  if (pickerTargetSlot.value !== null) {
    gridSlots.value[pickerTargetSlot.value] = cameraId
    saveGridSlots()
  }
  pickerTargetSlot.value = null
}

// ★ P0-FIX (2026-07-17): modal 关闭时重置 pickerTargetSlot，避免残留状态导致 occupiedCameraIds 计算错误
watch(showCameraPicker, (visible) => {
  if (!visible) {
    pickerTargetSlot.value = null
  }
})

// 全屏切换
function toggleFullscreen() {
  if (isFullscreen.value) {
    // 退出全屏
    document.exitFullscreen?.()
    isFullscreen.value = false
    fullscreenCamera.value = null
  }
}

// 全屏指定摄像头
async function handleFullscreen(camera: Camera) {
  selectedCameraId.value = camera.id
  // 加载视频流
  await loadFullscreenStream(camera)
  // 进入全屏模式
  isFullscreen.value = true
  // 使用原生全屏 API
  document.documentElement.requestFullscreen?.()
}

// ★ 已移除: handleModelChanged (检测/理解切换按钮已下线)

// WebSocket 处理
function handleDetection(data: { cameraId: string; detections: LiveDetection[] }) {
  const existing = cameraStatuses.value.get(data.cameraId)
  cameraStatuses.value.set(data.cameraId, {
    cameraId: data.cameraId,
    status: 'online',
    fps: existing?.fps || 25,
    bitrate: existing?.bitrate || 0,
    resolution: existing?.resolution || '1920x1080',
    detections: data.detections,
    modelStatus: existing?.modelStatus || { yolo: true, vlm: false },
    lastUpdate: Date.now(),
  })
}

function handleCameraStatus(data: { cameraId: string; status: 'online' | 'offline' }) {
  const camera = cameraStore.cameras.find(c => c.id === data.cameraId)
  if (camera) camera.status = data.status
}

function handleWsMessage(event: string, data: any) {
  switch (event) {
    case 'detection': handleDetection(data); break
    case 'camera_online':
    case 'camera_offline': handleCameraStatus(data); break
  }
}

// 获取状态标签
function getStatusLabel(status: Camera['status']): string {
  return { online: '在线', offline: '离线', error: '错误' }[status]
}

// 获取状态颜色
function getStatusColor(status: Camera['status']): string {
  return { online: '#10b981', offline: '#ef4444', error: '#f59e0b' }[status]
}

// ============ 生命周期 ============
onMounted(async () => {
  // ★ 新增：加载 grid slots 布局
  loadGridSlots()
  await Promise.all([
    nodeStore.fetchNodes(),
    loadCameras(),
    fetchGroups(),
    // P0-FIX: 加载未处理告警数据，支撑 StatsBar 的"今日告警"统计
    alertStore.fetchUnresolved().catch(() => {
      console.warn('[LiveView] Failed to fetch unresolved alerts')
    }),
  ])
  if (wsStore.connected) {
    wsStore.subscribe('detection', handleWsMessage)
    wsStore.subscribe('camera_online', handleWsMessage)
    wsStore.subscribe('camera_offline', handleWsMessage)
  }
  document.addEventListener('keydown', handleKeydown)
  document.addEventListener('fullscreenchange', handleFullscreenChange)
  // 默认选中第一个在线摄像头
  if (onlineCameras.value.length > 0) {
    selectedCameraId.value = onlineCameras.value[0].id
  }
})

onUnmounted(() => {
  wsStore.unsubscribe('detection', handleWsMessage)
  wsStore.unsubscribe('camera_online', handleWsMessage)
  wsStore.unsubscribe('camera_offline', handleWsMessage)
  document.removeEventListener('keydown', handleKeydown)
  document.removeEventListener('fullscreenchange', handleFullscreenChange)
})

watch(() => wsStore.connected, (connected) => {
  if (connected) {
    wsStore.subscribe('detection', handleWsMessage)
    wsStore.subscribe('camera_online', handleWsMessage)
    wsStore.unsubscribe('camera_offline', handleWsMessage)
  }
})

// ============ ESC 键监听（合并到 onMounted） ============
function handleKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape' && isFullscreen.value) {
    toggleFullscreen()
  }
}

function handleFullscreenChange() {
  if (!document.fullscreenElement && isFullscreen.value) {
    isFullscreen.value = false
    fullscreenCamera.value = null
  }
}

// ★ 新增：摄像头列表变化时，清除已删除摄像头的 slot
watch(() => cameras.value, (newCameras) => {
  const cameraIds = new Set(newCameras.map(c => c.id))
  let changed = false
  gridSlots.value = gridSlots.value.map(cameraId => {
    if (cameraId && !cameraIds.has(cameraId)) {
      changed = true
      return null
    }
    return cameraId
  })
  if (changed) saveGridSlots()
}, { deep: true })
</script>

<template>
  <div class="live-view" :class="{ fullscreen: isFullscreen }">
    <!-- Tab 切换 -->
    <div class="tab-header">
      <div class="tabs">
        <button
          v-for="tab in tabs"
          :key="tab.key"
          class="tab-btn"
          :class="{ active: activeTab === tab.key }"
          @click="activeTab = tab.key"
        >
          <span class="tab-icon">{{ tab.icon }}</span>
          {{ tab.label }}
        </button>
      </div>
      <div class="header-actions">
        <!-- 分屏切换 -->
        <span class="toolbar-label">分屏</span>
        <div class="grid-buttons">
          <button
            v-for="btn in gridButtons"
            :key="btn.mode"
            class="grid-btn"
            :class="{ active: gridMode === btn.mode }"
            @click="handleSetGridMode(btn.mode)"
            :title="`${btn.label} 分屏`"
          >
            {{ btn.label }}
          </button>
        </div>
        <div class="toolbar-divider"></div>
        <button class="btn btn-sm" @click="loadCameras">
          🔄 刷新
        </button>
        <button class="btn btn-primary btn-sm" @click="openAddCameraModal">
          ➕ 添加摄像头
        </button>
      </div>
    </div>

    <!-- Tab 1: 实时预览 -->
    <div v-show="activeTab === 'preview'" class="tab-content">
      <!-- 主内容区 - 视频填满，面板改为浮动 -->
      <div class="main-content">
        <!-- 视频网格 -->
        <div class="video-grid" :class="`grid-${gridMode}`">
          <template v-for="slotIdx in gridMode" :key="`slot-${slotIdx}`">
            <!-- 有摄像头的 slot -->
            <VideoCard
              v-if="slotCameras[slotIdx - 1]"
              :key="`video-card-${slotIdx}`"
              :camera="slotCameras[slotIdx - 1]"
              :status="cameraStatuses.get(slotCameras[slotIdx - 1].id)"
              :selected="selectedCameraId === slotCameras[slotIdx - 1].id"
              :hasVideoStream="cameraStatuses.get(slotCameras[slotIdx - 1].id)?.status === 'streaming'"
              @click="selectCamera(slotCameras[slotIdx - 1].id)"
              @fullscreen="handleFullscreen"
              @edit="openEditModal(slotCameras[slotIdx - 1])"
              @remove="removeFromSlot(slotIdx - 1)"
            />
            <!-- ★ 已移除 @model-changed (检测/理解切换按钮已下线) -->
            <!-- 空 slot：显示添加按钮 -->
            <div
              v-else
              class="empty-slot"
              @click="openCameraPicker(slotIdx - 1)"
            >
              <div class="empty-icon">➕</div>
              <div class="empty-text">添加摄像头</div>
              <div class="empty-hint">点击选择摄像头</div>
            </div>
          </template>
        </div>
      </div>

    </div>

    <!-- Tab 2: 摄像头管理 -->
    <div v-show="activeTab === 'management'" class="tab-content management-tab">
      <!-- 统计卡片 -->
      <div class="stats-cards">
        <div class="stat-card">
          <div class="stat-icon total">📹</div>
          <div class="stat-info">
            <div class="stat-value">{{ cameras.length }}</div>
            <div class="stat-label">总摄像头</div>
          </div>
        </div>
        <div class="stat-card">
          <div class="stat-icon online">🟢</div>
          <div class="stat-info">
            <div class="stat-value success">{{ onlineCameras.length }}</div>
            <div class="stat-label">在线</div>
          </div>
        </div>
        <div class="stat-card">
          <div class="stat-icon offline">🔴</div>
          <div class="stat-info">
            <div class="stat-value error">{{ offlineCameras.length }}</div>
            <div class="stat-label">离线</div>
          </div>
        </div>
      </div>

      <!-- 搜索和筛选 -->
      <div class="filters">
        <div class="search-box">
          <span class="search-icon">🔍</span>
          <input
            v-model="searchQuery"
            type="text"
            placeholder="搜索摄像头名称或位置..."
            class="search-input"
          />
        </div>
        <select v-model="filterStatus" class="filter-select">
          <option value="">全部状态</option>
          <option value="online">在线</option>
          <option value="offline">离线</option>
        </select>
        <select v-model="filterArea" class="filter-select">
          <option value="">全部区域</option>
          <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
        </select>
      </div>

      <!-- 摄像头卡片网格 -->
      <div class="camera-grid">
        <div
          v-for="camera in filteredCameras"
          :key="camera.id"
          class="camera-card"
          :class="{ selected: selectedCameraId === camera.id }"
          @click="selectCamera(camera.id)"
        >
          <div class="card-header">
            <div class="card-title">
              <span class="camera-name">{{ camera.name }}</span>
              <span class="camera-location" v-if="camera.location">{{ camera.location }}</span>
            </div>
            <span
              class="status-dot"
              :style="{ background: getStatusColor(camera.status) }"
            ></span>
          </div>

          <div class="card-info">
            <div class="info-item">
              <span class="info-label">区域</span>
              <span class="info-value">{{ resolveGroupName(camera.groupId) }}</span>
            </div>
            <div class="info-item">
              <span class="info-label">节点</span>
              <span class="info-value">{{ camera.workerId || '未分配' }}</span>
            </div>
          </div>

          <div class="card-footer">
            <button class="card-btn" @click.stop="openEditModal(camera)">✏️ 编辑</button>
            <button class="card-btn danger" @click.stop="openDeleteConfirm(camera)">🗑️ 删除</button>
          </div>
        </div>
      </div>
    </div>

    <!-- 底部统计（预览模式下显示） -->
    <StatsBar v-if="activeTab === 'preview'" :stats="stats" />

    <!-- 添加/编辑摄像头弹窗 -->
    <CameraManagementModal
      v-model:visible="showCameraModal"
      :camera="editingCamera"
      :nodes="nodeStore.nodes"
      :groups="groups"
      @save="handleSaveCamera"
      @refresh="loadCameras"
    />

    <!-- ★ P0-FIX (2026-07-17): 排除已在其他 slot 的摄像头，避免同一摄像头出现在多个格子 -->
    <CameraPickerModal
      v-model:visible="showCameraPicker"
      :cameras="cameras"
      :groups="groups"
      :excludeCameraIds="occupiedCameraIds"
      @select="handleCameraPicked"
    />

    <!-- 删除确认弹窗 -->
    <div v-if="showDeleteConfirm" class="modal-overlay" @click.self="showDeleteConfirm = false">
      <div class="confirm-dialog">
        <div class="confirm-content">
          <div class="confirm-icon">⚠️</div>
          <h3>确认删除</h3>
          <p>确定要删除摄像头 "{{ deletingCamera?.name }}" 吗？此操作不可恢复。</p>
        </div>
        <div class="confirm-actions">
          <button class="btn" @click="showDeleteConfirm = false">取消</button>
          <button class="btn btn-danger" @click="handleDelete">删除</button>
        </div>
      </div>
    </div>

    <!-- 加载状态 -->
    <div v-if="loading" class="loading-overlay">
      <div class="spinner"></div>
    </div>

    <!-- ★ 全屏播放器：仅视频区域全屏 -->
    <Teleport to="body">
      <Transition name="fullscreen">
        <div v-if="isFullscreen && fullscreenCamera" class="fullscreen-player-overlay">
          <div class="fullscreen-player-container">
            <!-- 关闭按钮 -->
            <button class="fullscreen-close-btn" @click="toggleFullscreen">
              ✕
            </button>
            <!-- ESC 提示 -->
            <div class="fullscreen-hint">按 ESC 退出</div>
            <!-- 视频播放器 (使用 live/VideoPlayer 组件) -->
            <VideoPlayer
              :url="fullscreenCamera.streamUrl"
              :type="fullscreenCamera.streamType === 'flv' ? 'flv' : (fullscreenCamera.streamType === 'hls' ? 'hls' : (fullscreenCamera.streamType === 'mse-ws' ? 'mse-ws' : 'auto'))"
              :autoplay="true"
              :muted="false"
              :visible="true"
              class="fullscreen-video"
            />
          </div>
        </div>
      </Transition>
    </Teleport>
  </div>
</template>

<style scoped lang="scss">
.live-view {
  display: flex;
  flex-direction: column;
  height: 100%;
  padding: 20px;
  gap: 16px;

  &.fullscreen {
    padding: 0;
    background: #0a0f1a;
  }
}

// Tab 头部
.tab-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  flex-shrink: 0;
}

.tabs {
  display: flex;
  gap: 4px;
  background: var(--bg-card);
  padding: 4px;
  border-radius: 10px;
  border: 1px solid var(--border);
}

.tab-btn {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 20px;
  border: none;
  border-radius: 8px;
  background: transparent;
  color: var(--text-secondary);
  font-size: 0.9rem;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.2s;

  .tab-icon {
    font-size: 1rem;
  }

  &:hover {
    color: var(--text-primary);
    background: rgba(99, 102, 241, 0.1);
  }

  &.active {
    background: var(--primary);
    color: white;
  }
}

.header-actions {
  display: flex;
  align-items: center;
  gap: 12px;
}

// 分屏标签
.toolbar-label {
  font-size: 0.8rem;
  color: var(--text-secondary);
  font-weight: 500;
  white-space: nowrap;
}

// 分隔线
.toolbar-divider {
  width: 1px;
  height: 24px;
  background: var(--border);
  margin: 0 4px;
}

// 分屏按钮组
.grid-buttons {
  display: flex;
  gap: 2px;
  background: var(--bg-secondary);
  padding: 3px;
  border-radius: 8px;
  border: 1px solid var(--border);
}

.grid-btn {
  padding: 6px 12px;
  border: none;
  border-radius: 6px;
  background: transparent;
  color: var(--text-secondary);
  font-size: 0.8rem;
  font-weight: 600;
  cursor: pointer;
  transition: all 0.2s;

  &:hover {
    color: var(--text-primary);
    background: rgba(255, 255, 255, 0.1);
  }

  &.active {
    background: var(--primary);
    color: white;
    box-shadow: 0 2px 4px rgba(99, 102, 241, 0.3);
  }
}

.tab-content {
  flex: 1;
  display: flex;
  flex-direction: column;
  min-height: 0;
}

// 主内容区 - 视频填满整行
.main-content {
  display: flex;
  flex: 1;
  min-height: 0;
}

// 视频网格 - 每个 video-card 用 aspect-ratio 16:9 决定自身高度，
// grid auto-rows 自然撑开，避免固定 1fr 拉宽导致黑边
.video-grid {
  display: grid;
  gap: 12px;
  flex: 1;
  min-width: 0;
  min-height: 0;
  align-content: start;
  overflow-y: auto;

  // grid-1: 单个视频占满整个区域
  &.grid-1 { grid-template-columns: 1fr; }
  // grid-4: 2x2 网格
  &.grid-4 { grid-template-columns: repeat(2, 1fr); }
  // grid-9: 3x3 网格
  &.grid-9 { grid-template-columns: repeat(3, 1fr); }
  // grid-16: 4x4 网格
  &.grid-16 { grid-template-columns: repeat(4, 1fr); }
}

// 空槽位 - 与 video-card 保持同样的 16:9 比例
.empty-slot {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  background: rgba(30, 41, 59, 0.5);
  border: 2px dashed rgba(79, 127, 255, 0.4);
  border-radius: 12px;
  gap: 8px;
  cursor: pointer;
  transition: all 0.25s ease;
  min-height: 0;
  position: relative;
  overflow: hidden;
  aspect-ratio: 16 / 9;
  max-height: 100%;

  // 右上角小标签
  &::after {
    content: '可添加';
    position: absolute;
    top: 8px;
    right: 8px;
    font-size: 0.65rem;
    padding: 2px 6px;
    background: rgba(79, 127, 255, 0.2);
    border: 1px solid rgba(79, 127, 255, 0.3);
    border-radius: 4px;
    color: rgba(79, 127, 255, 0.9);
  }

  &:hover {
    background: rgba(79, 127, 255, 0.12);
    border-color: rgba(79, 127, 255, 0.7);
    box-shadow: 0 0 20px rgba(79, 127, 255, 0.15), inset 0 0 20px rgba(79, 127, 255, 0.05);
    transform: scale(1.01);

    .empty-icon {
      opacity: 1;
      transform: scale(1.15);
    }

    .empty-text {
      color: #7fb3ff;
    }

    // hover 时移除标签
    &::after {
      content: '点击添加';
      background: rgba(79, 127, 255, 0.3);
      border-color: rgba(79, 127, 255, 0.5);
    }
  }

  &:active {
    transform: scale(0.99);
  }

  .empty-icon {
    font-size: 40px;
    opacity: 0.6;
    transition: all 0.25s ease;
    filter: drop-shadow(0 0 8px rgba(79, 127, 255, 0.3));
  }

  .empty-text {
    color: rgba(100, 150, 255, 0.8);
    font-size: 0.95rem;
    font-weight: 600;
    transition: color 0.25s ease;
  }

  .empty-hint {
    color: rgba(100, 116, 139, 0.7);
    font-size: 0.75rem;
  }
}

// ============ 管理 Tab 样式 ============
.management-tab {
  gap: 16px;
}

// 统计卡片
.stats-cards {
  display: flex;
  gap: 16px;
  flex-shrink: 0;
}

.stat-card {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 16px 20px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 12px;
  flex: 1;
}

.stat-icon {
  width: 44px;
  height: 44px;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 10px;
  font-size: 20px;

  &.total { background: rgba(99, 102, 241, 0.15); }
  &.online { background: rgba(16, 185, 129, 0.15); }
  &.offline { background: rgba(239, 68, 68, 0.15); }
  &.alert { background: rgba(245, 158, 11, 0.15); }
}

.stat-info {
  display: flex;
  flex-direction: column;
}

.stat-value {
  font-size: 1.6rem;
  font-weight: 700;

  &.success { color: #10b981; }
  &.error { color: #ef4444; }
  &.warning { color: #f59e0b; }
}

.stat-label {
  font-size: 0.85rem;
  color: var(--text-secondary);
}

// 搜索和筛选
.filters {
  display: flex;
  gap: 12px;
  flex-shrink: 0;
}

.search-box {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 0 12px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 8px;
  flex: 1;

  .search-icon { color: var(--text-muted); }
  .search-input {
    flex: 1;
    padding: 10px 0;
    border: none;
    background: transparent;
    color: var(--text-primary);
    font-size: 0.9rem;
    outline: none;

    &::placeholder { color: var(--text-muted); }
  }
}

.filter-select {
  padding: 10px 14px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 8px;
  color: var(--text-primary);
  font-size: 0.9rem;
  cursor: pointer;
  min-width: 120px;

  &:focus { outline: none; border-color: var(--primary); }
}

// 摄像头卡片网格 - 对齐 NodeCard 紧凑设计
.camera-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
  gap: 16px;
  flex: 1;
  overflow-y: auto;
  padding-bottom: 16px;
  align-content: start;
}

.camera-card {
  position: relative;
  background: var(--bg-card);
  border: 1px solid rgba(255, 255, 255, 0.12);
  border-radius: var(--radius-lg);
  padding: 14px;
  cursor: pointer;
  align-self: start;
  transition: border-color 0.2s, box-shadow 0.2s;

  &:hover {
    // 完整白色边框（35%白度）+ 悬浮阴影，卡片不移动
    border-color: rgba(255, 255, 255, 0.35);
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.25);
  }

  &.selected {
    // 选中状态：完整白色边框（50%白度）+ 外发光
    border-color: rgba(255, 255, 255, 0.5);
    box-shadow: 0 0 0 1px rgba(255, 255, 255, 0.15), 0 4px 16px rgba(0, 0, 0, 0.25);
  }
}

.card-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 8px;
}

.card-title {
  display: flex;
  flex-direction: column;
  gap: 1px;
  flex: 1;
  min-width: 0;
}

.camera-name {
  font-size: 0.95rem;
  font-weight: 600;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.camera-location {
  font-size: 0.75rem;
  color: var(--text-muted);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.status-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
}

.card-info {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 6px;
  margin-bottom: 10px;
}

.info-item {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
}

.info-label {
  font-size: 0.68rem;
  color: var(--text-muted);
}

.info-value {
  font-size: 0.78rem;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.card-footer {
  display: flex;
  gap: 6px;
  padding-top: 8px;
  border-top: 1px solid var(--border-subtle);
}

.card-btn {
  flex: 1;
  padding: 5px 8px;
  border: 1px solid var(--border);
  border-radius: 5px;
  background: var(--bg-secondary);
  color: var(--text-secondary);
  font-size: 0.72rem;
  cursor: pointer;
  transition: all 0.2s;

  &:hover {
    border-color: var(--primary);
    color: var(--text-primary);
  }

  &.danger:hover {
    border-color: #ef4444;
    color: #ef4444;
  }
}

// 确认弹窗
.modal-overlay {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.7);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 1000;
}

.confirm-dialog {
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 16px;
  padding: 24px;
  width: 400px;
  max-width: 90vw;
}

.confirm-content {
  text-align: center;
  margin-bottom: 20px;

  .confirm-icon {
    font-size: 48px;
    margin-bottom: 12px;
  }

  h3 {
    font-size: 1.2rem;
    margin-bottom: 8px;
  }

  p {
    color: var(--text-secondary);
    font-size: 0.9rem;
  }
}

.confirm-actions {
  display: flex;
  gap: 12px;

  .btn {
    flex: 1;
  }
}

// 加载状态
.loading-overlay {
  position: fixed;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.5);
  z-index: 100;
}

.spinner {
  width: 48px;
  height: 48px;
  border: 4px solid var(--border);
  border-top-color: var(--primary);
  border-radius: 50%;
  animation: spin 1s linear infinite;
}

@keyframes spin {
  to { transform: rotate(360deg); }
}

// 按钮
.btn {
  padding: 10px 16px;
  border-radius: 8px;
  border: 1px solid var(--border);
  background: var(--bg-card);
  color: var(--text-primary);
  font-size: 0.875rem;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.2s;
  display: inline-flex;
  align-items: center;
  gap: 6px;

  &:hover:not(:disabled) {
    border-color: var(--primary);
    background: rgba(99, 102, 241, 0.1);
  }

  &:disabled { opacity: 0.5; cursor: not-allowed; }

  &.primary {
    background: var(--primary);
    border-color: var(--primary);
    color: white;

    &:hover { background: #818cf8; }
  }

  &.danger {
    background: #ef4444;
    border-color: #ef4444;
    color: white;

    &:hover { background: #dc2626; }
  }
}

.btn-sm {
  padding: 6px 12px;
  font-size: 0.8rem;
}

// ============ 全屏播放器样式 ============
.fullscreen-player-overlay {
  position: fixed;
  inset: 0;
  background: #000;
  z-index: 9999;
  display: flex;
  align-items: center;
  justify-content: center;
}

.fullscreen-player-container {
  position: relative;
  width: 100%;
  height: 100%;
  display: flex;
  align-items: center;
  justify-content: center;
  background: #000;
}

.fullscreen-close-btn {
  position: absolute;
  top: 20px;
  right: 20px;
  width: 48px;
  height: 48px;
  border: none;
  border-radius: 50%;
  background: rgba(255, 255, 255, 0.15);
  color: white;
  font-size: 1.5rem;
  cursor: pointer;
  z-index: 10000;
  display: flex;
  align-items: center;
  justify-content: center;
  transition: background-color 0.2s;

  &:hover {
    background: rgba(255, 255, 255, 0.25);
  }
}

.fullscreen-video {
  width: 100%;
  height: 100%;
}

.fullscreen-hint {
  position: absolute;
  bottom: 20px;
  left: 50%;
  transform: translateX(-50%);
  padding: 8px 16px;
  background: rgba(0, 0, 0, 0.6);
  color: rgba(255, 255, 255, 0.7);
  font-size: 13px;
  border-radius: 20px;
  z-index: 10000;
  pointer-events: none;
  animation: fadeInHint 0.3s ease;
}

@keyframes fadeInHint {
  from {
    opacity: 0;
    transform: translateX(-50%) translateY(10px);
  }
  to {
    opacity: 1;
    transform: translateX(-50%) translateY(0);
  }
}

// 全屏过渡动画
.fullscreen-enter-active,
.fullscreen-leave-active {
  transition: opacity 0.3s ease;
}

.fullscreen-enter-from,
.fullscreen-leave-to {
  opacity: 0;
}

</style>
