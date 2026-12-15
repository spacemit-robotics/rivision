/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/node.ts
 * @Brief     :    Node store — list/status/operations + camera assignment.
 *                 Live state arrives via WS; aggregate stats are derived
 *                 client-side because `/api/v1/nodes/stats` is currently
 *                 disabled (oatpp routing issue).
 *------------------------------------------------------------------------------
 */
/**
 * 节点状态管理
 * 
 * 功能:
 * - 节点列表获取与管理
 * - 节点状态实时更新（WebSocket）
 * - 节点操作（启用/禁用/重启/删除）
 * - 摄像头分配管理
 * 
 * 特殊处理:
 * - /api/v1/nodes/stats 因 oatpp 路由问题不可用，使用客户端派生统计
 */

import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { Node, Camera, NodeStats, ModelCapability } from '@/types'
import { nodesApi } from '@/api'
import { wsClient } from '@/api/ws'

export const useNodeStore = defineStore('node', () => {
  // ============================================
  // 状态
  // ============================================
  const nodes = ref<Node[]>([])
  const selectedNodeId = ref<string | null>(null)
  const loading = ref(false)
  const error = ref<string | null>(null)
  
  // 节点摄像头缓存
  const nodeCameras = ref<Record<string, Camera[]>>({})
  const camerasLoading = ref<Record<string, boolean>>({})

  // 节点区域缓存（从摄像头聚合）
  const nodeAreas = ref<Record<string, string>>({})

  // ============================================
  // 计算属性
  // ============================================
  
  /** 在线节点 */
  const onlineNodes = computed(() => nodes.value.filter(n => n.status === 'online'))
  
  /** 离线节点 */
  const offlineNodes = computed(() => nodes.value.filter(n => n.status === 'offline'))
  
  /** 降级节点 */
  const degradedNodes = computed(() => nodes.value.filter(n => n.status === 'degraded'))
  
  /** Worker 节点 */
  const workerNodes = computed(() => nodes.value.filter(n => n.type === 'worker'))
  
  /** Hub 节点 */
  const hubNode = computed(() => nodes.value.find(n => n.type === 'hub'))
  
  /** 选中的节点 */
  const selectedNode = computed(() => 
    nodes.value.find(n => n.id === selectedNodeId.value)
  )
  
  /** 节点总数 */
  const totalNodes = computed(() => nodes.value.length)

  /** 在线节点数量 */
  const onlineNodeCount = computed(() => onlineNodes.value.length)

  /** 获取节点区域（从摄像头聚合或缓存） */
  function getNodeArea(nodeId: string): string {
    return nodeAreas.value[nodeId] || '默认区域'
  }

  /**
   * 节点统计（客户端派生）
   * @note 从节点数组和 metrics 对象派生出统计信息
   */
  const stats = computed<NodeStats>(() => {
    const all = nodes.value
    let totalStreams = 0
    let totalEvents = 0
    let cpuSum = 0
    let memSum = 0
    let diskSum = 0

    for (const n of all) {
      // 从 latest_metrics (或旧 metrics) 提取
      const m = n.metrics ?? {}
      if (m) {
        totalStreams += m.active_streams ?? 0
        totalEvents += m.cached_events ?? 0
        diskSum += m.disk_percent ?? 0
      } else {
        // fallback 到顶层字段
        totalStreams += n.cameraCount ?? 0
      }

      // 资源使用
      cpuSum += n.cpuUsage ?? 0
      memSum += n.memoryUsage ?? 0
    }

    const count = all.length || 1
    return {
      total_nodes: all.length,
      healthy_nodes: onlineNodes.value.length,
      degraded_nodes: degradedNodes.value.length,
      total_streams: totalStreams,
      total_cached_events: totalEvents,
      avg_cpu_percent: Math.round(cpuSum / count),
      avg_mem_percent: Math.round(memSum / count),
      avg_disk_percent: all.length > 0 ? Math.round(diskSum / all.length) : 0,
    }
  })

  /** 系统健康度 */
  const systemHealthPercent = computed(() => {
    if (stats.value.total_nodes === 0) return '0%'
    const percent = (stats.value.healthy_nodes / stats.value.total_nodes) * 100
    return percent.toFixed(1) + '%'
  })

  // ============================================
  // 数据规范化
  // ============================================

  /**
   * 将后端状态映射到前端状态
   */
  function normalizeStatus(status: string): Node['status'] {
    const statusMap: Record<string, Node['status']> = {
      'healthy': 'online',
      'online': 'online',
      'running': 'online',
      'degraded': 'degraded',
      'unhealthy': 'offline',
      'offline': 'offline',
      'error': 'offline',
      'unknown': 'offline'
    }
    return statusMap[status] ?? 'offline'
  }

  /**
   * 统一获取模型列表（兼容多种后端字段格式）
   */
  function getModelList(raw: any, field: string): string[] {
    if (Array.isArray(raw[field])) return raw[field]
    if (Array.isArray(raw.capabilities?.[field])) return raw.capabilities[field]
    if (raw[field.replace('_models', '_model')]) return [raw[field.replace('_models', '_model')]]
    if (raw.capabilities?.[field.replace('_models', '_model')]) {
      return [raw.capabilities[field.replace('_models', '_model')]]
    }
    return []
  }

  /**
   * 转换后端节点数据到前端格式
   * @param raw - 后端返回的原始数据
   */
  function normalizeNode(raw: any): Node {
    const models: ModelCapability[] = []

    // YOLO 模型
    if (raw.yolo_enabled || raw.has_yolo || getModelList(raw, 'yolo_models').length > 0) {
      models.push({
        type: 'yolo',
        enabled: raw.yolo_healthy !== false,
        models: getModelList(raw, 'yolo_models'),
      })
    }

    // VLM 模型
    if (raw.vlm_enabled || raw.has_vlm || getModelList(raw, 'vlm_models').length > 0) {
      models.push({
        type: 'vlm',
        enabled: raw.vlm_healthy !== false,
        models: getModelList(raw, 'vlm_models'),
      })
    }

    // Embed 模型（映射到 CLIP 类型）
    if (raw.embed_enabled || raw.has_embed || getModelList(raw, 'embed_models').length > 0) {
      models.push({
        type: 'clip',
        enabled: raw.embed_healthy !== false,
        models: getModelList(raw, 'embed_models'),
      })
    }

    // Audio 模型
    if (raw.audio_enabled || getModelList(raw, 'audio_models').length > 0) {
      models.push({
        type: 'audio',
        enabled: raw.audio_healthy !== false,
        models: getModelList(raw, 'audio_models'),
      })
    }

    // ReID 模型
    if (raw.reid_enabled || getModelList(raw, 'reid_models').length > 0) {
      models.push({
        type: 'reid',
        enabled: raw.reid_healthy !== false,
        models: getModelList(raw, 'reid_models'),
      })
    }

    // 备用：从 capabilities 对象兼容旧后端
    if (models.length === 0 && raw.capabilities && typeof raw.capabilities === 'object') {
      const caps = raw.capabilities
      if (caps.yolo_model || caps.yolo || caps.yolo_models?.length) {
        models.push({ type: 'yolo', enabled: true, models: getModelList(raw, 'yolo_models') })
      }
      if (caps.vlm_model || caps.vlm || caps.vlm_models?.length) {
        models.push({ type: 'vlm', enabled: true, models: getModelList(raw, 'vlm_models') })
      }
      if (caps.embed_model || caps.embed || caps.embed_models?.length) {
        models.push({ type: 'clip', enabled: true, models: getModelList(raw, 'embed_models') })
      }
    }

    // 摄像头数量
    const cameraCount = raw.camera_count 
      ?? raw.active_stream_count 
      ?? raw.metrics?.active_streams 
      ?? 0

    return {
      id: raw.id || raw.node_id || '',
      name: raw.name || raw.id || raw.node_id || 'Unknown',
      type: raw.type === 'hub' ? 'hub' : 'worker',
      status: normalizeStatus(raw.status),
      ip: raw.host || raw.ip || '127.0.0.1',
      port: raw.agent_port || raw.port || 0,
      cpuUsage: Math.round(raw.cpu_percent ?? raw.latest_metrics?.cpu_percent ?? raw.metrics?.cpu_percent ?? 0),
      memoryUsage: Math.round(raw.memory_percent ?? raw.latest_metrics?.memory_percent ?? raw.metrics?.mem_percent ?? 0),
      gpuUsage: raw.gpu_percent ?? raw.gpu_usage ?? raw.metrics?.gpu_percent,
      // PD-1.6: NPU 使用率分解 (后端返回 npu_usage_* 字段)
      // ★ 取整：与 cpuUsage/memoryUsage 保持一致，避免 17.162115694468759 这种爆长小数
      npuUsage: Math.round(raw.npu_usage_percent ?? raw.npu_percent ?? raw.latest_metrics?.npu_percent ?? raw.metrics?.npu_percent ?? 0),
      npuBreakdown: (raw.npu_usage_loaded > 0 || raw.npu_usage_percent > 0) ? {
        npu_usage_percent: Math.round(raw.npu_usage_percent ?? 0),
        npu_usage_loaded: raw.npu_usage_loaded ?? 0,
        npu_usage_max_streams: raw.npu_usage_max_streams ?? 0,
        npu_usage_tops_used: raw.npu_usage_tops_used ?? 0,
        npu_usage_tops_budget: raw.npu_usage_tops_budget ?? 0,
      } : undefined,
      defaults: raw.has_defaults ? raw.defaults : null,
      hasDefaults: !!raw.has_defaults,
      // ★ 新增: NPU 使用统计（来自 ModelRegistry）
      npu_usage_total: raw.npu_usage_total,
      npu_usage_percent: raw.npu_usage_percent !== undefined ? Math.round(raw.npu_usage_percent) : raw.npu_usage_percent,
      version: raw.version,
      uptime: raw.uptime_seconds || raw.uptime,
      models: models.length > 0 ? models : undefined,
      cameraIds: [],
      cameraCount: cameraCount,
      vectorCount: raw.vector_count,
      lastHeartbeat: raw.last_heartbeat 
        ? new Date(raw.last_heartbeat).toISOString() 
        : raw.last_seen 
          ? new Date(raw.last_seen).toISOString()
          : new Date().toISOString(),
      createdAt: raw.registered_at 
        ? new Date(raw.registered_at).toISOString() 
        : new Date().toISOString(),
      updatedAt: new Date().toISOString(),
      // ★ 统一分组: 节点归属的分组 (后端 NodeController::nodeToJson 补充)
      group_id: raw.group_id || '',
      group_name: raw.group_name || '',
      zlmHost: raw.zlm_host,
      zlmHttpPort: raw.zlm_http_port,
      zlmRtspPort: raw.zlm_rtsp_port,
      owlUrl: raw.owl_url,
      connections: raw.connections,
      // 后端 latest_metrics 对象（H1-23: worker 心跳携带的实时指标）
      metrics: raw.latest_metrics ?? raw.metrics,
    }
  }

  // ============================================
  // API 方法
  // ============================================

  /** 获取节点列表 */
  async function fetchNodes() {
    loading.value = true
    error.value = null

    try {
      const res = await nodesApi.getNodes()
      nodes.value = (res.nodes || []).map(normalizeNode)
    } catch (e) {
      error.value = (e as Error).message
      console.error('Failed to fetch nodes:', e)
    } finally {
      loading.value = false
    }
  }

  /** 获取单个节点详情 */
  async function getNode(id: string) {
    return nodesApi.getNode(id)
  }

  /** 获取节点实时状态 */
  async function getNodeStatus(id: string) {
    return nodesApi.getNodeStatus(id)
  }

  /** 启用节点 - 等待 WebSocket 推送更新状态 */
  async function enableNode(id: string) {
    await nodesApi.enableNode(id)
    // 不本地修改状态，等待 WebSocket node_status 事件更新
    // 后端会设置 status = HEALTHY，WebSocket 会推送最新状态
  }

  /** 禁用节点 - 等待 WebSocket 推送更新状态 */
  async function disableNode(id: string) {
    await nodesApi.disableNode(id)
    // 不本地修改状态，等待 WebSocket node_status 事件更新
    // 后端会设置 status = DEGRADED，WebSocket 会推送最新状态
  }

  /** 重启节点 */
  async function restartNode(id: string) {
    await nodesApi.restartNode(id)
  }

  /** 删除节点 */
  async function deleteNode(id: string) {
    // 预检：检查是否有摄像头
    const cams = await nodesApi.getNodeCameras(id).catch(() => ({ cameras: [], total: 0 }))
    if (cams.total > 0) {
      throw new Error(`节点上还有 ${cams.total} 个摄像头，请先解绑后再删除`)
    }
    await nodesApi.unregisterNode(id)
    nodes.value = nodes.value.filter(n => n.id !== id)
    if (selectedNodeId.value === id) selectedNodeId.value = null
  }

  // ============================================
  // 摄像头管理
  // ============================================

  /**
   * 获取节点关联的摄像头列表（仅 ID）
   * @deprecated 使用 fetchNodeCamerasWithDetails 获取完整信息
   */
  async function fetchNodeCameras(nodeId: string): Promise<string[]> {
    try {
      const result = await nodesApi.getNodeCameras(nodeId)
      const cameraIds = result.cameras.map(c => c.id)
      nodeCameras.value[nodeId] = result.cameras
      // 更新摄像头信息时传入摄像头列表，用于推断区域
      updateNodeCameraInfo(nodeId, cameraIds, result.cameras)
      return cameraIds
    } catch (e) {
      console.error('Failed to fetch node cameras:', e)
      return []
    }
  }

  /**
   * 获取节点关联的摄像头详情
   */
  async function fetchNodeCamerasWithDetails(nodeId: string): Promise<Camera[]> {
    camerasLoading.value[nodeId] = true
    try {
      const result = await nodesApi.getNodeCameras(nodeId)
      const cameras = result.cameras
      nodeCameras.value[nodeId] = cameras
      // 更新摄像头信息时传入摄像头列表，用于推断区域
      updateNodeCameraInfo(nodeId, cameras.map(c => c.id), cameras)
      return cameras
    } catch (e) {
      console.error('Failed to fetch node camera details:', e)
      return []
    } finally {
      camerasLoading.value[nodeId] = false
    }
  }

  /**
   * 根据摄像头列表推断节点区域
   * @param cameras - 摄像头列表
   * @returns 最常见的区域名称
   */
  function inferAreaFromCameras(cameras: Camera[]): string {
    if (!cameras || cameras.length === 0) return '默认区域'

    // 统计各区域出现次数
    const areaCount: Record<string, number> = {}
    for (const cam of cameras) {
      const area = cam.area || cam.groupId || '默认区域'
      areaCount[area] = (areaCount[area] || 0) + 1
    }

    // 返回出现最多的区域
    const sorted = Object.entries(areaCount).sort((a, b) => b[1] - a[1])
    return sorted[0]?.[0] || '默认区域'
  }

  /** 更新节点的摄像头信息 */
  function updateNodeCameraInfo(nodeId: string, cameraIds: string[], cameras?: Camera[]) {
    const node = nodes.value.find(n => n.id === nodeId)
    if (node) {
      node.cameraIds = cameraIds
      node.cameraCount = cameraIds.length

      // 从摄像头列表推断并缓存节点区域
      if (cameras && cameras.length > 0) {
        nodeAreas.value[nodeId] = inferAreaFromCameras(cameras)
      }
    }
  }

  /** 分配摄像头到节点 */
  async function assignCameras(nodeId: string, cameraIds: string[]) {
    await Promise.all(
      cameraIds.map(cameraId => nodesApi.assignCameraToNode(cameraId, nodeId))
    )
    const current = nodeCameras.value[nodeId] || []
    const newCameraIds = cameraIds.filter(id => !current.some(c => c.id === id))
    // 模拟新分配的摄像头（简化处理）
    const newCameras = newCameraIds.map(id => ({ id, name: id } as Camera))
    nodeCameras.value[nodeId] = [...current, ...newCameras]
    updateNodeCameraInfo(nodeId, nodeCameras.value[nodeId].map(c => c.id), nodeCameras.value[nodeId])
  }

  /** 从节点移除摄像头 */
  async function unassignCameras(nodeId: string, cameraIds: string[]) {
    await Promise.all(
      cameraIds.map(cameraId => nodesApi.unassignCameraFromNode(cameraId))
    )
    const current = nodeCameras.value[nodeId] || []
    nodeCameras.value[nodeId] = current.filter(c => !cameraIds.includes(c.id))
    updateNodeCameraInfo(nodeId, nodeCameras.value[nodeId].map(c => c.id))
  }

  /** 选中节点并加载摄像头 */
  async function selectNode(id: string | null) {
    selectedNodeId.value = id
    if (id) {
      await fetchNodeCamerasWithDetails(id)
    }
  }

  // ============================================
  // WebSocket 实时更新
  // ============================================

  let wsUnsubscribeStatus: (() => void) | null = null
  let wsUnsubscribeModel: (() => void) | null = null
  let wsUnsubscribeHeartbeat: (() => void) | null = null

  /** 订阅节点实时更新 */
  function subscribeToNodeUpdates() {
    if (wsUnsubscribeStatus) return

    // 节点状态更新
    wsUnsubscribeStatus = wsClient.on('node_status', (data) => {
      if (!data?.node_id) return
      const node = nodes.value.find(n => n.id === data.node_id)
      if (!node) return

      if (data.status) {
        node.status = normalizeStatus(data.status)
      }
      if (data.cpu_percent !== undefined) {
        node.cpuUsage = Math.round(data.cpu_percent)
      }
      if (data.memory_percent !== undefined) {
        node.memoryUsage = Math.round(data.memory_percent)
      }
      if (data.gpu_percent !== undefined) {
        node.gpuUsage = data.gpu_percent
      }
      if (data.npu_usage_percent !== undefined) {
        node.npuUsage = Math.round(data.npu_usage_percent)
        node.npu_usage_percent = Math.round(data.npu_usage_percent)
      }
      if (data.last_heartbeat) {
        node.lastHeartbeat = new Date(data.last_heartbeat).toISOString()
      }
      if (data.capacity !== undefined) {
        node.cameraCount = data.capacity
      }
    })

    // 模型状态更新
    wsUnsubscribeModel = wsClient.on('model_status', (data) => {
      if (!data?.node_id || !Array.isArray(data.models)) return
      const node = nodes.value.find(n => n.id === data.node_id)
      if (!node) return

      node.models = data.models.map((m: any) => ({
        type: m.category || m.type || 'yolo',
        enabled: m.status !== 'error',
        models: [m.model_path || m.path].filter(Boolean),
      }))
    })

    // 心跳更新
    wsUnsubscribeHeartbeat = wsClient.on('heartbeat', (data) => {
      if (!data?.node_id) return
      const node = nodes.value.find(n => n.id === data.node_id)
      if (node) {
        node.lastHeartbeat = data.timestamp 
          ? new Date(data.timestamp).toISOString() 
          : new Date().toISOString()
      }
    })
  }

  /** 取消订阅 */
  function unsubscribeFromNodeUpdates() {
    wsUnsubscribeStatus?.()
    wsUnsubscribeModel?.()
    wsUnsubscribeHeartbeat?.()
    wsUnsubscribeStatus = null
    wsUnsubscribeModel = null
    wsUnsubscribeHeartbeat = null
    wsClient.off('heartbeat', () => {})
  }

  /** 更新节点状态 */
  function updateNodeStatus(id: string, status: Node['status']) {
    const node = nodes.value.find(n => n.id === id)
    if (node) node.status = status
  }

  /** 更新节点指标 */
  function updateNodeMetrics(
    id: string,
    metrics: { cpuUsage: number; memoryUsage: number; gpuUsage?: number; npuUsage?: number }
  ) {
    const node = nodes.value.find(n => n.id === id)
    if (node) {
      node.cpuUsage = metrics.cpuUsage !== undefined ? Math.round(metrics.cpuUsage) : node.cpuUsage
      node.memoryUsage = metrics.memoryUsage !== undefined ? Math.round(metrics.memoryUsage) : node.memoryUsage
      if (metrics.gpuUsage !== undefined) node.gpuUsage = metrics.gpuUsage
      if (metrics.npuUsage !== undefined) node.npuUsage = Math.round(metrics.npuUsage)
    }
  }

  // ============================================
  // 导出
  // ============================================
  return {
    // 状态
    nodes,
    selectedNodeId,
    loading,
    error,
    nodeCameras,
    camerasLoading,
    
    // 计算属性
    stats,
    onlineNodes,
    offlineNodes,
    degradedNodes,
    workerNodes,
    hubNode,
    selectedNode,
    totalNodes,
    onlineNodeCount,
    systemHealthPercent,
    
    // API 方法
    fetchNodes,
    getNode,
    getNodeStatus,
    enableNode,
    disableNode,
    restartNode,
    deleteNode,
    selectNode,
    updateNodeStatus,
    updateNodeMetrics,
    
    // 摄像头管理
    fetchNodeCameras,
    fetchNodeCamerasWithDetails,
    assignCameras,
    unassignCameras,
    getNodeArea,
    
    // WebSocket
    subscribeToNodeUpdates,
    unsubscribeFromNodeUpdates,
  }
})
