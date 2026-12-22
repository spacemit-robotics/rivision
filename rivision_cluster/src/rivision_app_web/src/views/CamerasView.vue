/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    views/CamerasView.vue
 * @Brief     :    Camera CRUD cockpit - list, create, edit, delete,
 *                 assign to worker, group by area. The Heavy CRUD page;
 *                 editing routes through CameraManagementModal.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { useCameraStore, useNodeStore, useAlertStore } from '@/stores'
import { camerasApi } from '@/api/modules/cameras'
import { nodeGroupsApi } from '@/api/modules/nodeGroups'
import type { Camera } from '@/types'
import CameraManagementModal from '@/components/camera/CameraManagementModal.vue'

const cameraStore = useCameraStore()
const nodeStore = useNodeStore()
const alertStore = useAlertStore()

// 状态
const loading = ref(false)
const searchQuery = ref('')
const filterStatus = ref('')
const filterArea = ref('')
const selectedIds = ref<Set<string>>(new Set())
const selectAll = ref(false)

// 弹窗状态
const showCameraModal = ref(false)
const showDeleteConfirm = ref(false)
const editingCamera = ref<Camera | null>(null)
const deletingCamera = ref<Camera | null>(null)

// ★ 统一分组: 分组列表（用于摄像头表单的"所属区域"下拉）
const groups = ref<Array<{ id: string; name: string }>>([])

// 测试连接
const testing = ref<string | null>(null)
const testResults = ref<Record<string, { success: boolean; message: string }>>({})

// 自动刷新
let refreshTimer: number | null = null

// 过滤后的摄像头列表
const filteredCameras = computed(() => {
  let result = cameraStore.cameras

  if (searchQuery.value) {
    const query = searchQuery.value.toLowerCase()
    result = result.filter(
      (c) =>
        c.name.toLowerCase().includes(query) ||
        c.location.toLowerCase().includes(query) ||
        c.streamUrl?.toLowerCase().includes(query)
    )
  }

  if (filterStatus.value) {
    result = result.filter((c) => c.status === filterStatus.value)
  }

  if (filterArea.value) {
    result = result.filter((c) => c.groupId === filterArea.value)
  }

  return result
})

// 统计
const stats = computed(() => ({
  total: cameraStore.cameras.length,
  online: cameraStore.onlineCameras.length,
  offline: cameraStore.offlineCameras.length,
  alerts: alertStore.alerts.length, // 从告警 store 获取
}))

// ★ 统一分组: 从 node-groups API 获取分组列表
async function fetchGroups() {
  try {
    const res = await nodeGroupsApi.getGroups()
    groups.value = (res || []).map((g: any) => ({ id: g.id, name: g.name }))
  } catch (e) {
    console.error('获取分组列表失败', e)
  }
}

// 已选中的区域列表（用于过滤摄像头，兼容旧数据）
const areas = computed(() => {
  const areaSet = new Set<string>()
  cameraStore.cameras.forEach((c) => {
    if (c.groupId) areaSet.add(c.groupId)
  })
  nodeStore.nodes.forEach((n) => {
    if ((n as any).area) areaSet.add((n as any).area)
  })
  return Array.from(areaSet).sort()
})

// 获取节点名称
function getNodeName(nodeId?: string): string {
  if (!nodeId) return '未分配'
  const node = nodeStore.nodes.find((n) => n.id === nodeId)
  return node?.name || nodeId
}

function getGroupName(groupId?: string): string {
  if (!groupId) return ''
  const group = groups.value.find((g) => g.id === groupId)
  return group?.name || groupId
}

// 获取状态标签
function getStatusLabel(status: Camera['status']): string {
  const labels: Record<Camera['status'], string> = {
    online: '在线',
    offline: '离线',
    error: '错误',
  }
  return labels[status]
}

// 刷新摄像头
async function fetchCameras() {
  loading.value = true
  try {
    await Promise.all([cameraStore.fetchCameras(), nodeStore.fetchNodes(), fetchGroups()])
  } catch (e) {
    console.error('获取数据失败', e)
  } finally {
    loading.value = false
  }
}

// 打开添加弹窗
function openAddModal() {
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
  try {
    if (camera.id) {
      await cameraStore.updateCamera(camera)
    } else {
      await cameraStore.createCamera(camera)
    }
    showCameraModal.value = false
    editingCamera.value = null
  } catch (e: any) {
    alert('保存失败: ' + (e.message || '未知错误'))
  }
}

// 删除确认
function openDeleteConfirm(camera: Camera) {
  deletingCamera.value = camera
  showDeleteConfirm.value = true
}

// 确认删除
async function handleDelete() {
  if (!deletingCamera.value) return

  try {
    await cameraStore.deleteCamera(deletingCamera.value.id)
    showDeleteConfirm.value = false
    deletingCamera.value = null
  } catch (e: any) {
    alert('删除失败: ' + (e.message || '未知错误'))
  }
}

// 批量选择
function toggleSelect(id: string) {
  if (selectedIds.value.has(id)) {
    selectedIds.value.delete(id)
  } else {
    selectedIds.value.add(id)
  }
  selectAll.value = selectedIds.value.size === filteredCameras.value.length
}

function toggleSelectAll() {
  if (selectAll.value) {
    selectedIds.value.clear()
  } else {
    filteredCameras.value.forEach((c) => selectedIds.value.add(c.id))
  }
  selectAll.value = !selectAll.value
}

// 批量删除
async function handleBatchDelete() {
  if (selectedIds.value.size === 0) return
  if (!confirm(`确定删除选中的 ${selectedIds.value.size} 个摄像头？`)) return

  try {
    await Promise.all(Array.from(selectedIds.value).map((id) => cameraStore.deleteCamera(id)))
    selectedIds.value.clear()
    selectAll.value = false
  } catch (e: any) {
    alert('批量删除失败')
  }
}

// 测试连接 (使用真实 API)
async function testConnection(camera: Camera) {
  testing.value = camera.id
  testResults.value[camera.id] = { success: false, message: '测试中...' }

  try {
    // 使用真实 API 测试连接
    const result = await camerasApi.testCameraConnection(camera.id)
    testResults.value[camera.id] = {
      success: result.success,
      message: result.success ? `连接正常 (${result.latency}ms)` : (result.message || result.error || '连接失败'),
    }
    // ★ BUG FIX: 测试成功后，同步更新摄像头状态，以便卡片右上角"状态徽章"立即反映在线/离线
    if (result.success) {
      cameraStore.updateCameraStatus(camera.id, 'online')
    } else {
      // 测试失败时，如果当前是 online，则降级为 offline（保持"状态"语义正确）
      if (camera.status === 'online') {
        cameraStore.updateCameraStatus(camera.id, 'offline')
      }
    }
  } catch (e: any) {
    testResults.value[camera.id] = {
      success: false,
      message: e?.message || '测试失败',
    }
    if (camera.status === 'online') {
      cameraStore.updateCameraStatus(camera.id, 'offline')
    }
  } finally {
    testing.value = null
    setTimeout(() => {
      delete testResults.value[camera.id]
    }, 5000)
  }
}

const hasSelection = computed(() => selectedIds.value.size > 0)

onMounted(() => {
  fetchCameras()
  refreshTimer = window.setInterval(fetchCameras, 30000)
})

onUnmounted(() => {
  if (refreshTimer) clearInterval(refreshTimer)
})
</script>

<template>
  <div class="cameras-page">
    <!-- 页面头部 -->
    <div class="page-header">
      <div class="header-left">
        <h1 class="page-title">摄像头管理</h1>
        <p class="page-desc">管理监控设备，配置视频流和 AI 分析</p>
      </div>
      <div class="header-actions">
        <button class="btn" @click="fetchCameras" :disabled="loading">
          <span>🔄</span> 刷新
        </button>
        <button class="btn btn-primary" @click="openAddModal">
          <span>➕</span> 添加摄像头
        </button>
      </div>
    </div>

    <!-- 统计卡片 -->
    <div class="stats-grid">
      <div class="stat-card">
        <div class="stat-icon total">📹</div>
        <div class="stat-info">
          <div class="stat-value">{{ stats.total }}</div>
          <div class="stat-label">总摄像头</div>
        </div>
      </div>
      <div class="stat-card">
        <div class="stat-icon online">🟢</div>
        <div class="stat-info">
          <div class="stat-value success">{{ stats.online }}</div>
          <div class="stat-label">在线</div>
        </div>
      </div>
      <div class="stat-card">
        <div class="stat-icon offline">🔴</div>
        <div class="stat-info">
          <div class="stat-value error">{{ stats.offline }}</div>
          <div class="stat-label">离线</div>
        </div>
      </div>
      <div class="stat-card">
        <div class="stat-icon alert">⚠️</div>
        <div class="stat-info">
          <div class="stat-value warning">{{ stats.alerts }}</div>
          <div class="stat-label">今日告警</div>
        </div>
      </div>
    </div>

    <!-- 批量操作栏 -->
    <div v-if="hasSelection" class="batch-toolbar">
      <span class="selection-info">已选择 {{ selectedIds.size }} 项</span>
      <select class="batch-select" @change="(e: any) => e.target.value = ''">
        <option value="">分配到节点...</option>
        <option v-for="node in nodeStore.nodes" :key="node.id" :value="node.id">
          {{ node.name || node.id }}
        </option>
      </select>
      <button class="btn btn-danger btn-sm" @click="handleBatchDelete">🗑️ 批量删除</button>
      <button class="btn btn-outline btn-sm" @click="selectedIds.clear(); selectAll = false">
        取消选择
      </button>
    </div>

    <!-- 工具栏 -->
    <div class="toolbar">
      <div class="toolbar-left">
        <div class="search-box">
          <span class="search-icon">🔍</span>
          <input
            v-model="searchQuery"
            type="text"
            placeholder="搜索摄像头..."
            class="search-input"
          />
        </div>
        <select v-model="filterArea" class="filter-select">
          <option value="">全部区域</option>
          <option v-for="area in areas" :key="area" :value="area">{{ area }}</option>
        </select>
        <select v-model="filterStatus" class="filter-select">
          <option value="">全部状态</option>
          <option value="online">在线</option>
          <option value="offline">离线</option>
        </select>
      </div>
      <div class="toolbar-right">
        <button class="btn btn-sm">导出配置</button>
      </div>
    </div>

    <!-- 摄像头列表 -->
    <div class="card">
      <div v-if="loading && cameraStore.cameras.length === 0" class="loading">
        <div class="spinner"></div>
      </div>

      <div v-else-if="filteredCameras.length === 0" class="empty-state">
        <div class="empty-icon">📹</div>
        <div class="empty-text">暂无摄像头</div>
        <button class="btn btn-primary" @click="openAddModal">添加摄像头</button>
      </div>

      <div v-else>
        <!-- 全选行 -->
        <div class="select-all-row">
          <label class="checkbox-label">
            <input type="checkbox" :checked="selectAll" @change="toggleSelectAll" />
            <span>全选</span>
          </label>
          <span class="camera-count">共 {{ filteredCameras.length }} 个摄像头</span>
        </div>

        <!-- 摄像头网格 -->
        <div class="cameras-grid">
          <div
            v-for="camera in filteredCameras"
            :key="camera.id"
            class="camera-card"
            :class="{ selected: selectedIds.has(camera.id) }"
          >
            <!-- 选择框 -->
            <div class="card-checkbox">
              <input
                type="checkbox"
                :checked="selectedIds.has(camera.id)"
                @change="toggleSelect(camera.id)"
              />
            </div>

            <!-- Header：图标 + 状态（参考 NodeCard 设计） -->
            <div class="camera-card__header">
              <div class="camera-card__icon">📹</div>
              <div class="camera-card__status" :class="`status--${camera.status}`">
                <span class="status-dot" />
                {{ getStatusLabel(camera.status) }}
              </div>
            </div>

            <!-- Name + Group -->
            <div class="camera-card__name">{{ camera.name }}</div>
            <div class="camera-card__sub">
              <span v-if="camera.groupId" class="tag tag-area">{{ getGroupName(camera.groupId) }}</span>
              <span class="tag tag-node" :title="getNodeName(camera.workerId)">
                {{ getNodeName(camera.workerId) }}
              </span>
            </div>

            <!-- 预览（紧凑，最大 110px） -->
            <div class="camera-preview">
              <img v-if="camera.snapshotUrl" :src="camera.snapshotUrl" :alt="camera.name" />
              <div v-else class="preview-placeholder">📹</div>
            </div>

            <!-- 底部 footer：流地址 -->
            <div class="camera-card__footer">
              <span class="stream-url">
                {{ camera.streamUrl ? camera.streamUrl.replace(/^rtsp:\/\//, '').slice(0, 32) : '(无流地址)' }}
              </span>
            </div>

            <!-- 测试结果 -->
            <div
              v-if="testResults[camera.id]"
              :class="['test-result', testResults[camera.id].success ? 'success' : 'error']"
            >
              {{ testResults[camera.id].message }}
            </div>

            <!-- 操作按钮 - hover overlay -->
            <div class="camera-actions">
              <button
                class="action-btn"
                title="测试连接"
                @click.stop="testConnection(camera)"
                :disabled="testing === camera.id"
              >
                {{ testing === camera.id ? '⏳' : '🔗' }}
              </button>
              <button class="action-btn" title="编辑" @click.stop="openEditModal(camera)">✏️</button>
              <button class="action-btn danger" title="删除" @click.stop="openDeleteConfirm(camera)">🗑️</button>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- 添加/编辑摄像头弹窗 -->
    <CameraManagementModal
      v-model:visible="showCameraModal"
      :camera="editingCamera"
      :nodes="nodeStore.nodes"
      :groups="groups"
      @save="handleSaveCamera"
      @refresh="fetchCameras"
    />

    <!-- 删除确认弹窗 -->
    <Teleport to="body">
      <div v-show="showDeleteConfirm" class="modal-overlay" @click="showDeleteConfirm = false">
        <div class="modal modal-sm" @click.stop>
          <div class="modal-header">
            <h3>确认删除</h3>
            <button class="close-btn" @click="showDeleteConfirm = false">✕</button>
          </div>
          <div class="modal-body">
            <p>确定要删除摄像头 <strong>{{ deletingCamera?.name }}</strong> 吗？</p>
            <p class="text-muted">此操作不可恢复</p>
          </div>
          <div class="modal-footer">
            <button class="btn btn-outline" @click="showDeleteConfirm = false">取消</button>
            <button class="btn btn-danger" @click="handleDelete">删除</button>
          </div>
        </div>
      </div>
    </Teleport>
  </div>
</template>

<style scoped lang="scss">
.cameras-page {
  max-width: 1400px;
  margin: 0 auto;
}

.page-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  margin-bottom: 24px;
}

.page-title {
  font-size: 1.8rem;
  font-weight: 700;
  margin-bottom: 4px;
  background: linear-gradient(135deg, var(--text-primary) 0%, var(--primary) 100%);
  -webkit-background-clip: text;
  -webkit-text-fill-color: transparent;
}

.page-desc {
  color: var(--text-secondary);
  font-size: 0.95rem;
}

.header-actions {
  display: flex;
  gap: 12px;
}

/* 统计卡片 */
.stats-grid {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  gap: 16px;
  margin-bottom: 24px;
}

.stat-card {
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 12px;
  padding: 20px;
  display: flex;
  align-items: center;
  gap: 16px;
}

.stat-icon {
  width: 48px;
  height: 48px;
  border-radius: 12px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 24px;
}

.stat-icon.total {
  background: rgba(99, 102, 241, 0.15);
}
.stat-icon.online {
  background: rgba(16, 185, 129, 0.15);
}
.stat-icon.offline {
  background: rgba(239, 68, 68, 0.15);
}
.stat-icon.alert {
  background: rgba(245, 158, 11, 0.15);
}

.stat-value {
  font-size: 1.8rem;
  font-weight: 700;
  color: var(--text-primary);
}

.stat-value.success {
  color: var(--success);
}
.stat-value.error {
  color: var(--error);
}
.stat-value.warning {
  color: var(--warning);
}

.stat-label {
  font-size: 0.85rem;
  color: var(--text-secondary);
}

/* 批量操作栏 */
.batch-toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 16px;
  background: rgba(99, 102, 241, 0.1);
  border: 1px solid rgba(99, 102, 241, 0.3);
  border-radius: 8px;
  margin-bottom: 16px;
}

.selection-info {
  font-weight: 500;
  color: var(--primary);
}

/* 工具栏 */
.toolbar {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 12px;
  margin-bottom: 20px;
}

.toolbar-left {
  display: flex;
  gap: 12px;
  align-items: center;
}

.search-box {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px;
  background: var(--bg-secondary);
  border: 1px solid var(--border);
  border-radius: 8px;
  width: 240px;
}

.search-icon {
  color: var(--text-muted);
}

.search-input {
  background: transparent;
  border: none;
  color: var(--text-primary);
  font-size: 0.875rem;
  outline: none;
  width: 100%;

  &::placeholder {
    color: var(--text-muted);
  }
}

.filter-select {
  padding: 8px 12px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--bg-secondary);
  color: var(--text-primary);
  font-size: 0.875rem;
}

/* 卡片 */
.card {
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 12px;
  padding: 20px;
}

/* 全选行 */
.select-all-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 0;
  border-bottom: 1px solid var(--border);
  margin-bottom: 16px;
}

.checkbox-label {
  display: flex;
  align-items: center;
  gap: 8px;
  cursor: pointer;
  font-size: 0.9rem;
  color: var(--text-secondary);

  input {
    width: 18px;
    height: 18px;
    cursor: pointer;
  }
}

.camera-count {
  font-size: 0.9rem;
  color: var(--text-secondary);
}

/* 摄像头网格 - 对齐 NodesView 卡片尺寸 */
.cameras-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
  gap: 16px;
  align-content: start;
}

.camera-card {
  position: relative;
  background: var(--bg-card);
  border: 1px solid rgba(255, 255, 255, 0.12);
  border-radius: var(--radius-lg);
  padding: 14px;
  transition: border-color 0.2s, box-shadow 0.2s;
  cursor: pointer;

  &:hover {
    // ★ BUG FIX: 完整白色边框 + 悬浮阴影，不改变位置
    border-color: rgba(255, 255, 255, 0.35);
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.25);
  }

  &.selected {
    // ★ BUG FIX: 选中状态保持完整白色边框，不改变位置
    border-color: rgba(255, 255, 255, 0.5);
    box-shadow: 0 0 0 1px rgba(255, 255, 255, 0.15), 0 4px 16px rgba(0, 0, 0, 0.25);
  }

  &__header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 10px;
  }

  &__icon {
    width: 36px;
    height: 36px;
    border-radius: var(--radius-md);
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 1.1rem;
    background: rgba(99, 102, 241, 0.15);
  }

  &__status {
    display: flex;
    align-items: center;
    gap: 5px;
    padding: 3px 9px;
    border-radius: var(--radius-sm);
    font-size: 0.75rem;
    font-weight: 500;

    &.status--online {
      background: rgba(16, 185, 129, 0.15);
      color: var(--success);
    }
    &.status--offline {
      background: rgba(239, 68, 68, 0.15);
      color: var(--error);
    }
    &.status--error {
      background: rgba(245, 158, 11, 0.15);
      color: var(--warning);
    }
  }

  &__name {
    font-size: 0.95rem;
    font-weight: 600;
    color: var(--text-primary);
    margin-bottom: 6px;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  &__sub {
    display: flex;
    flex-wrap: wrap;
    gap: 5px;
    margin-bottom: 10px;
  }

  &__footer {
    padding-top: 8px;
    border-top: 1px solid var(--border-subtle);
    margin-top: 10px;
  }
}

.status-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
}

.tag {
  padding: 2px 7px;
  border-radius: 5px;
  font-size: 0.7rem;
  font-weight: 500;
  white-space: nowrap;

  &.tag-area {
    background: rgba(99, 102, 241, 0.15);
    color: var(--primary);
  }

  &.tag-node {
    background: rgba(6, 182, 212, 0.12);
    color: var(--accent-400);
    font-family: var(--font-mono);
  }
}

.stream-url {
  font-size: 0.72rem;
  color: var(--text-muted);
  font-family: var(--font-mono);
  display: block;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.card-checkbox {
  position: absolute;
  top: 12px;
  left: 12px;
  z-index: 2;

  input {
    width: 16px;
    height: 16px;
    cursor: pointer;
    opacity: 0.6;

    &:hover { opacity: 1; }
  }
}

/* 预览 - 紧凑主体 */
.camera-preview {
  position: relative;
  width: 100%;
  height: 100px;
  background: linear-gradient(135deg, var(--bg-primary) 0%, var(--bg-secondary) 100%);
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
  border-radius: var(--radius-md);

  img {
    width: 100%;
    height: 100%;
    object-fit: cover;
  }
}

.preview-placeholder {
  font-size: 32px;
  opacity: 0.3;
}

/* 测试结果 */
.test-result {
  margin-top: 8px;
  padding: 5px 8px;
  border-radius: 5px;
  font-size: 0.75rem;
  text-align: center;

  &.success {
    background: rgba(16, 185, 129, 0.15);
    color: var(--success);
  }
  &.error {
    background: rgba(239, 68, 68, 0.15);
    color: var(--error);
  }
}

/* 操作按钮 - hover 浮出在 preview 上 */
.camera-actions {
  position: absolute;
  bottom: 8px;
  right: 8px;
  display: flex;
  gap: 4px;
  opacity: 0;
  transform: translateY(4px);
  transition: all 0.2s ease;
  z-index: 3;
}

.camera-card:hover .camera-actions {
  opacity: 1;
  transform: translateY(0);
}

.action-btn {
  padding: 4px 8px;
  background: rgba(15, 23, 42, 0.85);
  border: 1px solid rgba(255, 255, 255, 0.2);
  border-radius: 6px;
  cursor: pointer;
  transition: all 0.2s;
  font-size: 0.85rem;
  color: white;
  backdrop-filter: blur(4px);

  &:hover:not(:disabled) {
    border-color: var(--primary);
    background: rgba(99, 102, 241, 0.9);
  }

  &.danger:hover {
    border-color: var(--error);
    background: rgba(239, 68, 68, 0.9);
  }

  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
}

/* 空状态 */
.empty-state {
  text-align: center;
  padding: 60px 20px;
}

.empty-icon {
  font-size: 64px;
  margin-bottom: 16px;
  opacity: 0.3;
}

.empty-text {
  color: var(--text-muted);
  margin-bottom: 20px;
}

/* 加载 */
.loading {
  display: flex;
  justify-content: center;
  padding: 60px;
}

.spinner {
  width: 40px;
  height: 40px;
  border: 3px solid var(--border);
  border-top-color: var(--primary);
  border-radius: 50%;
  animation: spin 1s linear infinite;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}

/* 按钮 */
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
  display: flex;
  align-items: center;
  gap: 6px;

  &:hover:not(:disabled) {
    border-color: var(--primary);
    background: rgba(99, 102, 241, 0.1);
  }

  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
}

.btn-primary {
  background: var(--primary);
  border-color: var(--primary);

  &:hover:not(:disabled) {
    background: var(--primary-hover);
  }
}

.btn-danger {
  background: var(--error);
  border-color: var(--error);
  color: white;
}

.btn-outline {
  background: transparent;
}

.btn-sm {
  padding: 6px 12px;
  font-size: 0.8rem;
}

/* 弹窗 */
.modal-overlay {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.7);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 1000;
  backdrop-filter: blur(4px);
}

.modal {
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 16px;
  width: 90%;
  max-width: 480px;
  box-shadow: 0 20px 40px rgba(0, 0, 0, 0.3);
}

.modal-sm {
  max-width: 400px;
}

.modal-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  border-bottom: 1px solid var(--border);

  h3 {
    margin: 0;
    font-size: 1.1rem;
    font-weight: 600;
  }
}

.close-btn {
  background: none;
  border: none;
  font-size: 1.5rem;
  color: var(--text-muted);
  cursor: pointer;
  padding: 4px;

  &:hover {
    color: var(--text-primary);
  }
}

.modal-body {
  padding: 20px;

  p {
    margin: 0 0 8px;
    color: var(--text-primary);
  }

  .text-muted {
    color: var(--text-muted);
    font-size: 0.9rem;
  }
}

.modal-footer {
  display: flex;
  justify-content: flex-end;
  gap: 12px;
  padding: 16px 20px;
  border-top: 1px solid var(--border);
}

.batch-select {
  padding: 6px 12px;
  border: 1px solid var(--border);
  border-radius: 6px;
  background: var(--bg-card);
  color: var(--text-primary);
  font-size: 0.875rem;
}
</style>
