/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/nodeGroups.ts
 * @Brief     :    Node-group API — let operators cluster Hub/Worker
 *                 instances by region / role / hardware tier. Useful when
 *                 federating across data centres.
 *------------------------------------------------------------------------------
 */
/**
 * 节点分组 API 模块
 * 封装所有与节点分组相关的 HTTP API 调用
 *
 * API 路径:
 * - GET    /api/v1/node-groups           - 获取分组列表
 * - POST   /api/v1/node-groups           - 创建分组
 * - GET    /api/v1/node-groups/:id       - 获取分组详情
 * - PUT    /api/v1/node-groups/:id       - 更新分组
 * - DELETE /api/v1/node-groups/:id       - 删除分组
 * - POST   /api/v1/node-groups/:id/nodes - 分配节点到分组
 * - DELETE /api/v1/node-groups/:id/nodes/:nodeId - 从分组移除节点
 * - GET    /api/v1/nodes/:nodeId/group   - 获取节点所属分组
 */

import { request } from '../client'
import { NODE_GROUP_PATHS } from '../paths'

// ============================================
// 类型定义
// ============================================

/** 节点分组 */
export interface NodeGroup {
  id: string
  name: string
  description: string
  icon: string
  color: string
  location: string
  order: number
  node_ids?: string[]  // 后端返回的节点 ID 列表
  created_at: string | number  // 后端返回 ISO 字符串或 Unix 时间戳
  updated_at: string | number
}

/** 创建/更新分组请求 */
export interface NodeGroupForm {
  name: string
  description?: string
  icon?: string
  color?: string
  location?: string
  order?: number
}

/** 分配节点请求 */
export interface AssignNodesRequest {
  node_ids: string[]
}

// ============================================
// API 方法
// ============================================

export const nodeGroupsApi = {
  // ============================================
  // 分组 CRUD
  // ============================================

  /**
   * 获取所有节点分组
   * @note 后端返回 {items: NodeGroup[], total: number} 格式
   */
  getGroups(): Promise<NodeGroup[]> {
    return request.get<{ items: NodeGroup[]; total: number }>(NODE_GROUP_PATHS.list)
      .then(res => res.items || [])
  },

  /**
   * 获取单个分组详情
   */
  getGroup(id: string): Promise<NodeGroup> {
    return request.get<NodeGroup>(NODE_GROUP_PATHS.byId(id))
  },

  /**
   * 创建分组
   */
  createGroup(data: NodeGroupForm): Promise<NodeGroup> {
    return request.post<NodeGroup>(NODE_GROUP_PATHS.create, data)
  },

  /**
   * 更新分组
   */
  updateGroup(id: string, data: Partial<NodeGroupForm>): Promise<NodeGroup> {
    return request.put<NodeGroup>(NODE_GROUP_PATHS.update(id), data)
  },

  /**
   * 删除分组
   */
  deleteGroup(id: string): Promise<void> {
    return request.delete(NODE_GROUP_PATHS.remove(id))
  },

  // ============================================
  // 节点分配
  // ============================================

  /**
   * 分配节点到分组
   */
  assignNodes(groupId: string, nodeIds: string[]): Promise<{ assigned: number }> {
    return request.post<{ assigned: number }>(NODE_GROUP_PATHS.assignNodes(groupId), {
      node_ids: nodeIds,
    })
  },

  /**
   * 从分组移除节点
   */
  removeNode(groupId: string, nodeId: string): Promise<void> {
    return request.delete(NODE_GROUP_PATHS.removeNode(groupId, nodeId))
  },

  /**
   * 获取节点所属分组名称
   */
  getNodeGroup(nodeId: string): Promise<{ node_id: string; group_name: string }> {
    return request.get(NODE_GROUP_PATHS.nodeGroup(nodeId))
  },
}

// 预设图标选项
export const GROUP_ICONS = [
  '📍', '🏢', '🏭', '🏠', '🏪', '🏥', '🏫', '🏬',
  '🏨', '🏩', '🏪', '🏢', '🏬', '🏭', '🏯', '🏰',
  '🗼', '🗽', '🗿', '🏝️', '🏔️', '⛰️', '🗻', '🌋',
  '🌉', '🌁', '🎡', '🎢', '🎠', '⛲', '⛱️', '🏖️',
]

// 预设颜色选项
export const GROUP_COLORS = [
  { label: '默认', value: 'default', color: '#6b7280' },
  { label: '蓝色', value: 'blue', color: '#3b82f6' },
  { label: '绿色', value: 'green', color: '#22c55e' },
  { label: '红色', value: 'red', color: '#ef4444' },
  { label: '黄色', value: 'yellow', color: '#eab308' },
  { label: '紫色', value: 'purple', color: '#a855f7' },
  { label: '粉色', value: 'pink', color: '#ec4899' },
  { label: '青色', value: 'cyan', color: '#06b6d4' },
  { label: '橙色', value: 'orange', color: '#f97316' },
  { label: '靛蓝', value: 'indigo', color: '#6366f1' },
]
