/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/nodes.ts
 * @Brief     :    Node API — discover / list / enable / disable / restart.
 *                 A "node" is either a Hub instance or a Worker instance
 *                 in the federation; the same end-points serve both.
 *------------------------------------------------------------------------------
 */
/**
 * 节点 API 模块
 * 封装所有与节点相关的 HTTP API 调用
 * 
 * API 路径说明:
 * - /api/v1/nodes - 节点列表
 * - /api/v1/nodes/:id - 节点详情
 * - /api/v1/nodes/:id/status - 节点实时状态
 * - /api/v1/nodes/:id/enable - 启用节点
 * - /api/v1/nodes/:id/disable - 禁用节点
 * - /api/v1/nodes/:id/restart - 重启节点
 * - /api/v1/cameras?node_id=xxx - 获取节点关联的摄像头
 */

import { request } from '../client'
import type { Node, Camera, NodeStats, PaginatedResult } from '@/types'
import { NODE_PATHS, CAMERA_PATHS } from '../paths'

// ============================================
// 请求/响应类型定义
// ============================================

/** 节点列表查询参数 */
export interface NodeParams {
  page?: number
  pageSize?: number
  type?: 'hub' | 'worker'
  status?: 'online' | 'offline' | 'degraded'
}

/** 节点实时状态响应 (GET /api/v1/nodes/:id/status) */
export interface NodeStatusResponse {
  id: string
  status: string
  enabled: boolean
  last_heartbeat: number
  registered_at: number
  metrics: {
    cpu_percent: number
    mem_percent: number
    disk_percent: number
    active_streams: number
    cached_events: number
  }
  health: {
    heartbeat_age_ms: number
    is_healthy: boolean
    cpu_healthy: boolean
    mem_healthy: boolean
    disk_healthy: boolean
  }
}

/** 节点统计响应 (GET /api/v1/nodes/stats) */
export interface NodeStatsResponse {
  total_nodes: number
  healthy_nodes: number
  degraded_nodes: number
  total_streams: number
  total_cached_events: number
  avg_cpu_percent: number
  avg_mem_percent: number
  avg_disk_percent: number
}

/** 摄像头列表响应 */
export interface CameraListResponse {
  cameras: Camera[]
  total: number
}

// ============================================
// API 方法
// ============================================

export const nodesApi = {
  // ============================================
  // 节点列表
  // ============================================

  /**
   * 获取节点列表（分页）
   * @param params - 查询参数
   * @returns 分页后的节点列表（包含总数和健康节点数）
   */
  getNodes(params?: NodeParams): Promise<{ nodes: Node[]; total: number; healthy: number }> {
    return request.get<{ nodes: Node[]; total: number; healthy: number }>(NODE_PATHS.list, {
      params: {
        page: params?.page ?? 1,
        page_size: params?.pageSize ?? 50,
        type: params?.type,
        status: params?.status,
      },
    })
  },

  /**
   * 获取所有节点（不分页，用于下拉选择等场景）
   * @returns 包含节点数组和统计信息的响应
   */
  getAllNodes(): Promise<{ nodes: Node[]; total: number; healthy: number }> {
    return request.get<{ nodes: Node[]; total: number; healthy: number }>(NODE_PATHS.list)
  },

  /**
   * 获取节点详情
   * @param id - 节点 ID
   * @returns 节点详情
   */
  getNode(id: string): Promise<Node> {
    return request.get<Node>(NODE_PATHS.byId(id))
  },

  // ============================================
  // 节点状态
  // ============================================

  /**
   * 获取节点统计信息
   * @note 注意：此路径可能被 oatpp 的 /{id} 通配路由截获导致 404
   * @returns 节点统计
   */
  getNodeStats(): Promise<NodeStatsResponse> {
    return request.get<NodeStatsResponse>(NODE_PATHS.stats)
  },

  /**
   * 获取节点实时指标
   * @param id - 节点 ID
   * @returns 节点实时状态
   */
  getNodeStatus(id: string): Promise<NodeStatusResponse> {
    return request.get<NodeStatusResponse>(NODE_PATHS.status(id))
  },

  /**
   * 获取 worker 实际持有的模型清单（方案 C：worker 视角）。
   * Hub: GET /api/v1/nodes/:id/models
   *
   * 与 modelsApi.getAllModels (管理员视角) 是两套独立数据源；
   * modelStore.fetchModels 会把两者 union 去重展示。
   */
  getNodeModels(id: string): Promise<{
    node_id: string
    node_name: string
    models: Array<{
      id: string
      category: string
      enabled: boolean
      threshold?: number
      interval_seconds?: number
      top_k?: number
      source: 'worker' | 'admin'
    }>
    total: number
  }> {
    return request.get(NODE_PATHS.byId(id) + '/models')
  },

  // ============================================
  // 节点操作
  // ============================================

  /**
   * 启用节点
   * @param id - 节点 ID
   */
  enableNode(id: string): Promise<void> {
    return request.post(NODE_PATHS.enable(id))
  },

  /**
   * 禁用节点
   * @param id - 节点 ID
   */
  disableNode(id: string): Promise<void> {
    return request.post(NODE_PATHS.disable(id))
  },

  /**
   * 重启节点
   * @param id - 节点 ID
   */
  restartNode(id: string): Promise<void> {
    return request.post(NODE_PATHS.restart(id))
  },

  /**
   * 注销节点（从 Hub registry 删除）
   * @note Worker 如果还在运行，会在下一次心跳时重新注册
   * @param id - 节点 ID
   */
  unregisterNode(id: string): Promise<void> {
    return request.delete(NODE_PATHS.remove(id))
  },

  // ============================================
  // 摄像头分配
  // ============================================

  /**
   * 获取节点关联的摄像头列表
   * @param nodeId - 节点 ID
   * @returns 摄像头列表和总数
   */
  getNodeCameras(nodeId: string): Promise<CameraListResponse> {
    return request.get<CameraListResponse>(CAMERA_PATHS.list, {
      params: { node_id: nodeId },
    })
  },

  /**
   * 分配摄像头到节点
   * @param cameraId - 摄像头 ID
   * @param nodeId - 节点 ID
   */
  assignCameraToNode(cameraId: string, nodeId: string): Promise<void> {
    return request.post(CAMERA_PATHS.assign(cameraId), { node_id: nodeId })
  },

  /**
   * 从节点移除摄像头（将 node_id 置为空）
   * @param cameraId - 摄像头 ID
   */
  unassignCameraFromNode(cameraId: string): Promise<void> {
    return request.put(CAMERA_PATHS.unassign(cameraId), { node_id: '' })
  },
}

// 导出类型供其他模块使用
export type { NodeParams as NodesApiParams }
