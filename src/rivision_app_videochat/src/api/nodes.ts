/**
 * nodes.ts - Worker Nodes API for rivision_app_videochat
 *
 * 复用 Hub 端的 GET /api/v1/nodes 接口 (handlers.go NodeList).
 *
 * Hub Worker 字段 (registry.go:Worker):
 *   id, name, ip, port, status (online/degraded/offline), type (hub/worker),
 *   cpu_percent, memory_percent, npu_percent, ...
 *
 * ★ 2026-10-14 P2: 节点分组
 *   - 后端 Node 结构本身没有 group_id (需通过 /api/v1/nodes/{id}/group 查)
 *   - 摄像头管理页面 (CameraFormDialog) 需按区域推荐 worker,
 *     所以在 onMounted 时先批量拉 node-groups, 再为每个 node 查 group.
 *   - 性能: 一次 node-groups + N 次 /nodes/{id}/group, 用 Promise.all 并行.
 */

import client from './client'

export interface NodeInfo {
  id: string
  name: string
  /** 'hub' | 'worker' */
  type: 'hub' | 'worker'
  /** 'online' | 'degraded' | 'offline' */
  status: 'online' | 'degraded' | 'offline'
  ip: string
  port: number
  cpu_percent?: number
  memory_percent?: number
  npu_percent?: number
  /** CPU 核心数 (来自 hub registry.go Worker.CPUCores) */
  cpu_cores?: number
  /** 内存 MB (来自 hub registry.go Worker.MemoryMB) */
  memory_mb?: number
  /** 该 worker 持有的摄像头数 */
  camera_count?: number
  /** 所属区域 ID (从 /api/v1/nodes/{id}/group 补全) */
  group_id?: string
  /** 所属区域名 */
  group_name?: string
}

export interface NodeListResponse {
  nodes: NodeInfo[]
  total: number
}

/**
 * 节点区域分组 (来自 /api/v1/node-groups)
 *
 * ★ 2026-11-05 契约修正: 后端实际返回的是 `{"items":[...], "total":N}`,
 *   不是 `{"groups":[...]}`. 原先的 NodeGroupListResponse 声明 `groups`
 *   导致解构出的 groups === undefined, 后续 groups.find() 直接抛
 *   "groups.find is not a function" (被 `g?.group_name ||` 短路掩盖).
 *
 *   两种形状都兼容, 但**以后端实际返回的 items 为准** (items 是当前唯一契约).
 */
export interface NodeGroup {
    id: string
  name: string
  description?: string
  icon?: string
  color?: string
  location?: string
}

export interface NodeGroupListResponse {
  /**
   * 后端返回的分组数组 (字段名是 `items`, 不是 `groups`).
   * 为兼容可能存在的 `groups` 形态, 两者都声明为可选.
   */
  items?: NodeGroup[]
  groups?: NodeGroup[]
  total: number
}

export const nodesApi = {
  /**
   * 获取节点列表
   * @param params.type   按类型过滤 (可选: hub/worker)
   * @param params.status 按状态过滤 (可选: online/degraded/offline)
   */
  getNodes: async (params?: {
    type?: 'hub' | 'worker'
    status?: 'online' | 'degraded' | 'offline'
  }): Promise<NodeListResponse> => {
    const { data } = await client.get<NodeListResponse>('/nodes', {
      params: {
        type: params?.type,
        status: params?.status,
      },
    })
    return data
  },

  /** 获取节点所属的 group (单次查询) */
  getNodeGroup: async (nodeId: string): Promise<{ group_id: string; group_name?: string } | null> => {
    try {
      const { data } = await client.get(`/nodes/${encodeURIComponent(nodeId)}/group`)
      return data || null
    } catch (e) {
      return null
    }
  },
}

/** 节点分组 API (独立模块) */
export const nodeGroupsApi = {
  /** 获取所有节点分组列表 */
  getNodeGroups: async (): Promise<NodeGroupListResponse> => {
    const { data } = await client.get<NodeGroupListResponse>('/node-groups')
    return data
  },
}

/**
 * 加载节点 + 关联区域信息
 * 1) getNodes (filter worker) + getNodeGroups
 * 2) 为每个 node 查 /nodes/{id}/group 补全 group_id
 * 3) 返回 nodes (已含 group_id) + groups 字典
 *
 * ★ 2026-11-05 根因修复 (bug #node-groups-shape-mismatch):
 *   后端 GET /api/v1/node-groups 返回 `{"items":[...], "total":N}`,
 *   原代码解构 `{ groups }` 拿到 undefined ⇒ 下面 groups.find() 抛异常
 *   ⇒ CameraManageView.load() 整体 catch ⇒ cameras 也一起拉不到.
 *
 *   修法: 归一化取出分组数组 (items 优先, groups 兜底), 再做 find.
 */
export async function loadNodesWithGroups(
  filterOnline: boolean = true
): Promise<{ nodes: NodeInfo[]; groups: NodeGroup[] }> {
  const [{ nodes: rawNodes }, groupRes] = await Promise.all([
    nodesApi.getNodes({ type: 'worker', ...(filterOnline ? { status: 'online' } : {}) }),
    nodeGroupsApi.getNodeGroups(),
  ])
  // ★ 归一化: 后端字段名是 items; 兼容旧形态 groups.
  const groups: NodeGroup[] = groupRes?.items ?? groupRes?.groups ?? []
  // 批量补全 group_id
  const enriched = await Promise.all(
    rawNodes.map(async (n) => {
      const g = await nodesApi.getNodeGroup(n.id)
      return {
        ...n,
        group_id: g?.group_id,
        group_name: g?.group_name || groups.find((x) => x.id === g?.group_id)?.name,
      }
    })
  )
  return { nodes: enriched, groups }
}
