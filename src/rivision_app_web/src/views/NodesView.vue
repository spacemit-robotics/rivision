/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    views/NodesView.vue
 * @Brief     :    Node federation overview - list by region/type, drill
 *                 into a single node, enable/disable/restart, assign
 *                 cameras. WebSocket pushes live metric tiles.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
/**
 * 节点管理页面
 *
 * 功能:
 * - 节点列表展示（按区域/按类型）
 * - 节点详情面板
 * - 搜索过滤
 * - 区域折叠/展开
 * - 实时状态更新
 * - 分组管理（创建/编辑/删除/分配节点）
 */

import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useNodeStore } from '@/stores'
import { useNodeGroupStore } from '@/stores/nodeGroup'
import { NodeCard, NodeDetailPanel, NodeGroupModal } from '@/components/node'
import type { Camera } from '@/types'
import type { NodeGroup } from '@/api/modules/nodeGroups'

// ============================================
// Store
// ============================================
const nodeStore = useNodeStore()
const nodeGroupStore = useNodeGroupStore()

// ============================================
// 状态
// ============================================

/** 当前选中的节点 ID */
const selectedNodeId = ref<string | null>(null)

/** 当前选中节点关联的摄像头详情 */
const selectedNodeCameras = ref<Camera[]>([])

/** 摄像头加载状态 */
const camerasLoading = ref(false)

/** 视图模式：area=按区域, type=按类型 */
const viewMode = ref<'area' | 'type'>('area')

/** 搜索关键词 */
const searchQuery = ref('')

// ============================================
// 分组管理状态
// ============================================

const showGroupModal = ref(false)
const groupModalMode = ref<'create' | 'edit' | 'delete' | 'assign'>('create')
const currentGroup = ref<NodeGroup | null>(null)

// ============================================
// 计算属性
// ============================================

/** 当前选中的节点 */
const selectedNode = computed(() => {
  if (!selectedNodeId.value) return null
  return nodeStore.nodes.find(n => n.id === selectedNodeId.value) || null
})

/** 分组列表（排序后） */
const sortedGroups = computed(() => nodeGroupStore.sortedGroups)

/** 按区域分组的节点 - 使用分组 store */
const nodesByArea = computed(() => {
  const groups: Record<string, Node[]> = {}

  // 使用分组 store 中的分组名称
  nodeStore.nodes.forEach(node => {
    const area = nodeGroupStore.getNodeGroupName(node.id)
    if (!groups[area]) groups[area] = []
    groups[area].push(node)
  })

  // 确保所有分组都显示（即使没有节点）
  nodeGroupStore.sortedGroups.forEach(group => {
    if (!groups[group.name]) {
      groups[group.name] = []
    }
  })

  return groups
})

/** 过滤后的按区域分组（带搜索） */
const filteredNodesByArea = computed(() => {
  if (!searchQuery.value) return nodesByArea.value

  const query = searchQuery.value.toLowerCase()
  const result: Record<string, Node[]> = {}

  Object.entries(nodesByArea.value).forEach(([area, nodes]) => {
    const filtered = nodes.filter(n =>
      n.name.toLowerCase().includes(query) ||
      n.ip.toLowerCase().includes(query)
    )
    if (filtered.length > 0 || searchQuery.value === '') {
      result[area] = filtered
    }
  })

  return result
})

/** 统计卡片数据 */
const stats = computed(() => [
  {
    label: '节点总数',
    value: nodeStore.stats?.total_nodes ?? nodeStore.totalNodes,
    icon: '🖥️',
    color: 'blue',
  },
  {
    label: '在线节点',
    value: nodeStore.stats?.healthy_nodes ?? nodeStore.onlineNodeCount,
    icon: '✓',
    color: 'green',
  },
  {
    label: '离线节点',
    value: nodeStore.offlineNodes.length,
    icon: '✕',
    color: 'red',
  },
  {
    label: '区域数量',
    value: Object.keys(nodesByArea.value).length,
    icon: '📍',
    color: 'purple',
  },
])

/** 获取分组图标 */
function getGroupIcon(areaName: string): string {
  const group = nodeGroupStore.groupsByName[areaName]
  return group?.icon || '📍'
}

/** 获取分组颜色 */
function getGroupColor(areaName: string): string {
  const group = nodeGroupStore.groupsByName[areaName]
  return group?.color || 'default'
}

/** 获取分组位置 */
function getGroupLocation(areaName: string): string {
  const group = nodeGroupStore.groupsByName[areaName]
  return group?.location || ''
}

/** 根据名称获取分组对象 */
function getGroupByName(areaName: string): NodeGroup {
  return nodeGroupStore.groupsByName[areaName] || nodeGroupStore.defaultGroup!
}

// ============================================
// 区域折叠状态
// ============================================
const collapsedAreas = ref<Set<string>>(new Set())

/** 切换区域折叠状态 */
function toggleArea(area: string) {
  if (collapsedAreas.value.has(area)) {
    collapsedAreas.value.delete(area)
  } else {
    collapsedAreas.value.add(area)
  }
}

/** 判断区域是否折叠 */
function isAreaCollapsed(area: string) {
  return collapsedAreas.value.has(area)
}

/** 获取区域统计 */
function getAreaStats(nodes: Node[]) {
  return {
    online: nodes.filter(n => n.status === 'online').length,
    offline: nodes.filter(n => n.status === 'offline').length,
  }
}

// ============================================
// 事件处理
// ============================================

/** 加载节点关联的摄像头详情 */
async function loadNodeCameras(nodeId: string) {
  camerasLoading.value = true
  try {
    selectedNodeCameras.value = await nodeStore.fetchNodeCamerasWithDetails(nodeId)
  } catch (e) {
    console.error('Failed to load node cameras:', e)
    selectedNodeCameras.value = []
  } finally {
    camerasLoading.value = false
  }
}

/** 点击节点卡片 */
async function handleNodeClick(nodeId: string) {
  if (selectedNodeId.value === nodeId) {
    // 点击已选中的节点，关闭详情
    selectedNodeId.value = null
    selectedNodeCameras.value = []
  } else {
    selectedNodeId.value = nodeId
    await loadNodeCameras(nodeId)
  }
}

/** 关闭详情面板 */
function closeDetail() {
  selectedNodeId.value = null
  selectedNodeCameras.value = []
}

/** 切换视图模式 */
function setViewMode(mode: 'area' | 'type') {
  viewMode.value = mode
}

// ============================================
// 分组管理方法
// ============================================

/** 打开创建分组弹窗 */
function openCreateGroup() {
  groupModalMode.value = 'create'
  currentGroup.value = null
  showGroupModal.value = true
}

/** 打开编辑分组弹窗 */
function openEditGroup(group: NodeGroup) {
  groupModalMode.value = 'edit'
  currentGroup.value = group
  showGroupModal.value = true
}

/** 打开删除分组弹窗 */
function openDeleteGroup(group: NodeGroup) {
  groupModalMode.value = 'delete'
  currentGroup.value = group
  showGroupModal.value = true
}

/** 打开分配节点弹窗 */
function openAssignNodes(group: NodeGroup) {
  groupModalMode.value = 'assign'
  currentGroup.value = group
  showGroupModal.value = true
}

/** 分组操作成功回调 */
async function onGroupSuccess() {
  // 刷新分组列表
  await nodeGroupStore.fetchGroups()
  // 批量获取节点分组名称
  await nodeGroupStore.batchFetchNodeGroups(nodeStore.nodes.map(n => n.id))
}

// ============================================
// 生命周期
// ============================================
onMounted(async () => {
  // 并行加载节点和分组数据
  await Promise.all([
    nodeStore.fetchNodes(),
    nodeGroupStore.fetchGroups(),
  ])

  // 批量获取节点分组名称
  await nodeGroupStore.batchFetchNodeGroups(nodeStore.nodes.map(n => n.id))

  nodeStore.subscribeToNodeUpdates()

  // 默认展开第一个区域
  const firstArea = Object.keys(nodesByArea.value)[0]
  if (firstArea) {
    collapsedAreas.value.add(firstArea)
  }
})

onUnmounted(() => {
  nodeStore.unsubscribeFromNodeUpdates()
})
</script>

<template>
  <div class="nodes-view">
    <!-- Page Header -->
    <header class="page-header">
      <h1 class="page-title">节点管理</h1>
      <p class="page-desc">Hub 和 Worker 节点状态监控</p>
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
    <div class="main-layout" :class="{ 'has-detail': selectedNode }">
      <!-- Left: Node List -->
      <section class="nodes-section" :class="{ 'with-detail': selectedNode }">
        <!-- View Controls -->
        <div class="view-controls">
          <div class="view-toggle">
            <button
              class="toggle-btn"
              :class="{ active: viewMode === 'type' }"
              @click="setViewMode('type')"
            >
              按类型
            </button>
            <button
              class="toggle-btn"
              :class="{ active: viewMode === 'area' }"
              @click="setViewMode('area')"
            >
              按区域
            </button>
          </div>

          <!-- Search -->
          <div class="search-box">
            <span class="search-icon">🔍</span>
            <input
              v-model="searchQuery"
              type="text"
              placeholder="搜索节点名称或 IP..."
            />
          </div>

          <!-- Group Management -->
          <button class="btn btn-group" @click="openCreateGroup">
            <span>➕</span> 分组管理
          </button>
        </div>

        <!-- Area View -->
        <div v-if="viewMode === 'area'" class="node-groups">
          <div
            v-for="(nodes, area) in filteredNodesByArea"
            :key="area"
            class="area-group"
            :class="{ collapsed: isAreaCollapsed(area) }"
          >
            <!-- Area Header -->
            <div class="area-header" @click="toggleArea(area)">
              <div class="area-title">
                <div class="area-icon" :class="getGroupColor(area)">
                  {{ getGroupIcon(area) }}
                </div>
                <div class="area-info">
                  <h3>{{ area }}</h3>
                  <span>{{ getGroupLocation(area) }} · {{ nodes.length }} 个节点</span>
                </div>
              </div>

              <div class="area-stats">
                <div class="area-stat">
                  <span class="dot online"></span>
                  <span>{{ getAreaStats(nodes).online }} 在线</span>
                </div>
                <div class="area-stat">
                  <span class="dot offline"></span>
                  <span>{{ getAreaStats(nodes).offline }} 离线</span>
                </div>
              </div>

              <div class="expand-icon">▼</div>
            </div>

            <!-- Area Actions (shown on hover) -->
            <div class="area-actions" @click.stop>
              <button
                class="area-action-btn"
                title="分配节点"
                @click="openAssignNodes(getGroupByName(area))"
              >
                👥
              </button>
              <button
                class="area-action-btn"
                title="编辑分组"
                @click="openEditGroup(getGroupByName(area))"
              >
                ✏️
              </button>
              <button
                v-if="area !== '默认区域'"
                class="area-action-btn danger"
                title="删除分组"
                @click="openDeleteGroup(getGroupByName(area))"
              >
                🗑️
              </button>
            </div>

            <!-- Area Content -->
            <div class="area-content">
              <div class="nodes-grid">
                <NodeCard
                  v-for="node in nodes"
                  :key="node.id"
                  :node="node"
                  :selected="selectedNodeId === node.id"
                  @click="handleNodeClick(node.id)"
                />
              </div>
            </div>
          </div>

          <!-- Empty State: No results -->
          <div v-if="Object.keys(filteredNodesByArea).length === 0" class="empty-state">
            <div class="empty-icon">🔍</div>
            <p class="empty-text">未找到匹配的节点</p>
          </div>
        </div>

        <!-- Type View -->
        <div v-else class="type-view">
          <!-- Hub Nodes -->
          <div v-if="nodeStore.hubNode" class="node-type-group">
            <h4 class="type-label">Hub 节点</h4>
            <div class="nodes-grid">
              <NodeCard
                :node="nodeStore.hubNode"
                :selected="selectedNodeId === nodeStore.hubNode.id"
                @click="handleNodeClick(nodeStore.hubNode.id)"
              />
            </div>
          </div>

          <!-- Worker Nodes -->
          <div v-if="nodeStore.workerNodes.length > 0" class="node-type-group">
            <h4 class="type-label">Worker 节点</h4>
            <div class="nodes-grid">
              <NodeCard
                v-for="node in nodeStore.workerNodes"
                :key="node.id"
                :node="node"
                :selected="selectedNodeId === node.id"
                @click="handleNodeClick(node.id)"
              />
            </div>
          </div>

          <!-- Empty State: No nodes -->
          <div v-if="nodeStore.nodes.length === 0 && !nodeStore.loading" class="empty-state">
            <div class="empty-icon">🖥️</div>
            <p class="empty-text">暂无节点数据</p>
          </div>
        </div>
      </section>

      <!-- Right: Detail Panel -->
      <transition name="slide">
        <aside v-if="selectedNode" class="detail-section">
          <NodeDetailPanel 
            :node="selectedNode"
            :cameras="selectedNodeCameras"
            :loading="camerasLoading"
            @close="closeDetail" 
          />
        </aside>
      </transition>
    </div>

    <!-- Node Group Modal -->
    <NodeGroupModal
      v-model:visible="showGroupModal"
      :mode="groupModalMode"
      :group="currentGroup"
      @success="onGroupSuccess"
    />
  </div>
</template>

<style scoped lang="scss">
.nodes-view {
  max-width: 1600px;
  margin: 0 auto;
  padding: 24px;
}

// ============================================
// Page Header
// ============================================
.page-header {
  margin-bottom: 24px;
}

.page-title {
  font-size: 1.8rem;
  font-weight: 700;
  margin-bottom: 8px;
  background: linear-gradient(135deg, var(--text-primary) 0%, var(--primary-400) 100%);
  -webkit-background-clip: text;
  -webkit-text-fill-color: transparent;
}

.page-desc {
  font-size: 0.95rem;
  color: var(--text-secondary);
}

// ============================================
// Stats Grid
// ============================================
.stats-grid {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  gap: 16px;
  margin-bottom: 28px;
}

.stat-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  padding: 20px;
  display: flex;
  align-items: center;
  gap: 14px;
  transition: all 0.2s ease;

  &:hover {
    transform: translateY(-1px);
  }

  &.blue .stat-icon { 
    background: rgba(59, 130, 246, 0.15); 
    color: #3b82f6; 
  }
  &.green .stat-icon { 
    background: rgba(16, 185, 129, 0.15); 
    color: #10b981; 
  }
  &.red .stat-icon { 
    background: rgba(239, 68, 68, 0.15); 
    color: #ef4444; 
  }
  &.purple .stat-icon { 
    background: rgba(139, 92, 246, 0.15); 
    color: #8b5cf6; 
  }
}

.stat-icon {
  font-size: 1.5rem;
  width: 44px;
  height: 44px;
  border-radius: 10px;
  display: flex;
  align-items: center;
  justify-content: center;
}

.stat-content {
  flex: 1;
}

.stat-value {
  font-size: 1.6rem;
  font-weight: 700;
  line-height: 1.2;
}

.stat-label {
  font-size: 0.85rem;
  color: var(--text-secondary);
  margin-top: 2px;
}

// ============================================
// Main Layout
// ============================================
.main-layout {
  display: flex;
  gap: 20px;

  &.has-detail {
    align-items: flex-start;
  }
}

.nodes-section {
  flex: 1;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-xl);
  padding: 24px;
  transition: all 0.3s ease;

  &.with-detail {
    flex: 0 0 calc(100% - 420px);
    max-width: calc(100% - 420px);
  }
}

.detail-section {
  width: 400px;
  flex-shrink: 0;
  position: sticky;
  top: 20px;
}

// ============================================
// View Controls
// ============================================
.view-controls {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 20px;
  padding: 14px 18px;
  background: var(--bg-secondary);
  border: 1px solid var(--border);
  border-radius: 10px;
}

.view-toggle {
  display: flex;
  gap: 8px;
}

.toggle-btn {
  padding: 7px 16px;
  border-radius: 8px;
  font-size: 0.85rem;
  font-weight: 500;
  cursor: pointer;
  border: 1px solid var(--border);
  background: transparent;
  color: var(--text-secondary);
  transition: all 0.2s ease;

  &:hover {
    border-color: var(--border-hover);
    color: var(--text-primary);
  }

  &.active {
    background: var(--primary);
    border-color: var(--primary);
    color: white;
  }
}

// Group Management Button
.btn-group {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 8px 16px;
  border-radius: var(--radius-md);
  font-size: 0.85rem;
  font-weight: 500;
  cursor: pointer;
  border: 1px solid var(--primary-500);
  background: rgba(99, 102, 241, 0.1);
  color: var(--primary-400);
  transition: all 0.2s ease;

  &:hover {
    background: rgba(99, 102, 241, 0.2);
    border-color: var(--primary-400);
    transform: translateY(-1px);
  }
}

// Area Group Header & Actions
.area-group {
  position: relative;

  &:hover {
    .area-actions {
      opacity: 1;
    }
  }
}

.area-actions {
  position: absolute;
  top: 12px;
  right: 60px;
  display: flex;
  gap: 4px;
  opacity: 0;
  transition: opacity 0.2s ease;
  z-index: 10;
}

.area-action-btn {
  width: 28px;
  height: 28px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-sm);
  font-size: 0.85rem;
  cursor: pointer;
  transition: all 0.2s ease;

  &:hover {
    background: var(--bg-card-hover);
    border-color: var(--primary-500);
  }

  &.danger:hover {
    background: rgba(239, 68, 68, 0.1);
    border-color: var(--error);
  }
}

.search-box {
  display: flex;
  align-items: center;
  gap: 10px;
  background: var(--bg-input);
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 8px 14px;
  width: 260px;

  &:focus-within {
    border-color: var(--primary);
  }

  input {
    flex: 1;
    background: transparent;
    border: none;
    outline: none;
    color: var(--text-primary);
    font-size: 0.85rem;

    &::placeholder {
      color: var(--text-muted);
    }
  }

  .search-icon {
    color: var(--text-muted);
  }
}

// ============================================
// Area Groups
// ============================================
.node-groups {
  display: flex;
  flex-direction: column;
  gap: 20px;
}

.area-group {
  background: var(--bg-secondary);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  overflow: hidden;
  animation: fadeIn 0.3s ease forwards;

  &:nth-child(2) { animation-delay: 0.05s; }
  &:nth-child(3) { animation-delay: 0.1s; }
  &:nth-child(4) { animation-delay: 0.15s; }
}

.area-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 16px 20px;
  cursor: pointer;
  transition: background 0.2s ease;

  &:hover {
    background: var(--bg-elevated);
  }
}

.area-title {
  display: flex;
  align-items: center;
  gap: 12px;
}

.area-icon {
  width: 36px;
  height: 36px;
  border-radius: 8px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 1.1rem;

  &.park-a { background: rgba(139, 92, 246, 0.15); }
  &.park-b { background: rgba(16, 185, 129, 0.15); }
  &.hq { background: rgba(245, 158, 11, 0.15); }
  &.default { background: var(--bg-elevated); }
}

.area-info {
  h3 {
    font-size: 1rem;
    font-weight: 600;
    margin-bottom: 2px;
  }

  span {
    font-size: 0.78rem;
    color: var(--text-secondary);
  }
}

.area-stats {
  display: flex;
  align-items: center;
  gap: 16px;
}

.area-stat {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.82rem;
  color: var(--text-secondary);

  .dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
  }

  .dot.online { background: var(--success); }
  .dot.offline { background: var(--error); }
}

.expand-icon {
  width: 28px;
  height: 28px;
  border-radius: 6px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-input);
  color: var(--text-secondary);
  transition: all 0.2s ease;
  font-size: 0.7rem;
}

.area-group.collapsed .expand-icon {
  transform: rotate(-90deg);
}

.area-content {
  padding: 0 20px 20px;
}

.area-group.collapsed .area-content {
  display: none;
}

.nodes-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
  gap: 14px;
}

// ============================================
// Type View
// ============================================
.type-view {
  .node-type-group {
    margin-bottom: 24px;

    &:last-child {
      margin-bottom: 0;
    }
  }

  .type-label {
    font-size: 0.85rem;
    font-weight: 500;
    color: var(--text-muted);
    margin: 0 0 12px 0;
    padding-left: 4px;
  }
}

// ============================================
// Empty State
// ============================================
.empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 60px 20px;
  text-align: center;
}

.empty-icon {
  font-size: 3rem;
  margin-bottom: 16px;
  opacity: 0.5;
}

.empty-text {
  font-size: 1rem;
  color: var(--text-muted);
  margin: 0;
}

// ============================================
// Animations
// ============================================
@keyframes fadeIn {
  from {
    opacity: 0;
    transform: translateY(8px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}

.slide-enter-active,
.slide-leave-active {
  transition: all 0.3s ease;
}

.slide-enter-from,
.slide-leave-to {
  opacity: 0;
  transform: translateX(20px);
}

// ============================================
// Responsive
// ============================================
@media (max-width: 1200px) {
  .main-layout {
    flex-direction: column;
  }

  .nodes-section.with-detail {
    flex: 1;
    max-width: 100%;
  }

  .detail-section {
    width: 100%;
    position: static;
  }
}

@media (max-width: 900px) {
  .stats-grid {
    grid-template-columns: repeat(2, 1fr);
  }

  .view-controls {
    flex-direction: column;
    gap: 12px;
  }

  .search-box {
    width: 100%;
  }
}

@media (max-width: 768px) {
  .nodes-grid {
    grid-template-columns: 1fr;
  }
}

@media (max-width: 600px) {
  .stats-grid {
    grid-template-columns: 1fr;
  }
}
</style>
