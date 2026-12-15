/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/nodeGroup.ts
 * @Brief     :    Node-group store — CRUD + assign/remove nodes. Keeps a
 *                 Map<groupId, group> for O(1) lookups from the NodesView.
 *------------------------------------------------------------------------------
 */
/**
 * 节点分组状态管理
 *
 * 功能:
 * - 分组列表获取与管理
 * - 分组 CRUD 操作
 * - 节点分配到分组
 * - 与节点 store 集成
 */

import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { nodeGroupsApi, type NodeGroup, type NodeGroupForm } from '@/api/modules/nodeGroups'

export const useNodeGroupStore = defineStore('nodeGroup', () => {
  // ============================================
  // 状态
  // ============================================
  const groups = ref<NodeGroup[]>([])
  const loading = ref(false)
  const error = ref<string | null>(null)

  // 节点到分组的映射缓存
  const nodeGroupMap = ref<Record<string, string>>({})  // nodeId -> groupId
  const nodeGroupNameMap = ref<Record<string, string>>({})  // nodeId -> groupName

  // ============================================
  // 计算属性
  // ============================================

  /** 分组总数 */
  const totalGroups = computed(() => groups.value.length)

  /** 按 ID 索引的分组映射 */
  const groupsById = computed(() => {
    const map: Record<string, NodeGroup> = {}
    groups.value.forEach(g => { map[g.id] = g })
    return map
  })

  /** 按名称索引的分组映射 */
  const groupsByName = computed(() => {
    const map: Record<string, NodeGroup> = {}
    groups.value.forEach(g => { map[g.name] = g })
    return map
  })

  /** 默认分组 */
  const defaultGroup = computed(() =>
    groups.value.find(g => g.name === '默认区域')
  )

  /** 排序后的分组列表 */
  const sortedGroups = computed(() =>
    [...groups.value].sort((a, b) => a.order - b.order)
  )

  // ============================================
  // Actions
  // ============================================

  /** 获取所有分组 */
  async function fetchGroups() {
    loading.value = true
    error.value = null

    try {
      const data = await nodeGroupsApi.getGroups()
      groups.value = data
      return data
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  /** 获取单个分组 */
  async function fetchGroup(id: string) {
    loading.value = true
    error.value = null

    try {
      const data = await nodeGroupsApi.getGroup(id)
      // 更新列表中的记录
      const index = groups.value.findIndex(g => g.id === id)
      if (index >= 0) {
        groups.value[index] = data
      } else {
        groups.value.push(data)
      }
      return data
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  /** 创建分组 */
  async function createGroup(data: NodeGroupForm): Promise<NodeGroup> {
    loading.value = true
    error.value = null

    try {
      const group = await nodeGroupsApi.createGroup(data)
      groups.value.push(group)
      return group
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  /** 更新分组 */
  async function updateGroup(id: string, data: Partial<NodeGroupForm>): Promise<NodeGroup> {
    loading.value = true
    error.value = null

    try {
      const group = await nodeGroupsApi.updateGroup(id, data)
      // 更新列表中的记录
      const index = groups.value.findIndex(g => g.id === id)
      if (index >= 0) {
        groups.value[index] = group
      }
      return group
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  /** 删除分组 */
  async function deleteGroup(id: string): Promise<void> {
    loading.value = true
    error.value = null

    try {
      await nodeGroupsApi.deleteGroup(id)
      groups.value = groups.value.filter(g => g.id !== id)

      // 将该分组下的节点映射到默认分组
      const defaultId = defaultGroup.value?.id
      if (defaultId) {
        Object.keys(nodeGroupMap.value).forEach(nodeId => {
          if (nodeGroupMap.value[nodeId] === id) {
            nodeGroupMap.value[nodeId] = defaultId
            // 更新名称映射
            const group = groupsById.value[defaultId]
            if (group) {
              nodeGroupNameMap.value[nodeId] = group.name
            }
          }
        })
      }
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  /** 分配节点到分组 */
  async function assignNodesToGroup(groupId: string, nodeIds: string[]): Promise<number> {
    loading.value = true
    error.value = null

    try {
      const result = await nodeGroupsApi.assignNodes(groupId, nodeIds)

      // 更新本地缓存
      const group = groupsById.value[groupId]
      nodeIds.forEach(nodeId => {
        nodeGroupMap.value[nodeId] = groupId
        if (group) {
          nodeGroupNameMap.value[nodeId] = group.name
        }
      })

      return result.assigned
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  /** 从分组移除节点 */
  async function removeNodeFromGroup(nodeId: string, groupId: string): Promise<void> {
    loading.value = true
    error.value = null

    try {
      await nodeGroupsApi.removeNode(groupId, nodeId)

      // 更新本地缓存 - 移到默认分组
      const defaultId = defaultGroup.value?.id
      if (defaultId) {
        nodeGroupMap.value[nodeId] = defaultId
        const defaultGroup = groupsById.value[defaultId]
        if (defaultGroup) {
          nodeGroupNameMap.value[nodeId] = defaultGroup.name
        }
      }
    } catch (e) {
      error.value = (e as Error).message
      throw e
    } finally {
      loading.value = false
    }
  }

  /** 获取节点所属分组名称 */
  async function fetchNodeGroup(nodeId: string): Promise<string> {
    try {
      const result = await nodeGroupsApi.getNodeGroup(nodeId)
      nodeGroupNameMap.value[nodeId] = result.group_name
      return result.group_name
    } catch (e) {
      console.error('Failed to fetch node group:', e)
      return '默认区域'
    }
  }

  /** 获取节点所属分组名称（从缓存） */
  function getNodeGroupName(nodeId: string): string {
    return nodeGroupNameMap.value[nodeId] || '默认区域'
  }

  /** 获取节点所属分组 ID（从缓存） */
  function getNodeGroupId(nodeId: string): string | undefined {
    return nodeGroupMap.value[nodeId]
  }

  /** 批量获取节点分组名称 */
  async function batchFetchNodeGroups(nodeIds: string[]) {
    await Promise.all(nodeIds.map(id => fetchNodeGroup(id)))
  }

  // ============================================
  // 与节点 Store 集成
  // ============================================

  /** 更新节点的分组信息 */
  function updateNodeGroup(nodeId: string, groupName: string) {
    nodeGroupNameMap.value[nodeId] = groupName
    // 尝试从分组列表找到对应的 groupId
    const group = groupsByName.value[groupName]
    if (group) {
      nodeGroupMap.value[nodeId] = group.id
    }
  }

  /** 清除错误 */
  function clearError() {
    error.value = null
  }

  return {
    // 状态
    groups,
    loading,
    error,
    nodeGroupMap,
    nodeGroupNameMap,

    // 计算属性
    totalGroups,
    groupsById,
    groupsByName,
    defaultGroup,
    sortedGroups,

    // Actions
    fetchGroups,
    fetchGroup,
    createGroup,
    updateGroup,
    deleteGroup,
    assignNodesToGroup,
    removeNodeFromGroup,
    fetchNodeGroup,
    getNodeGroupName,
    getNodeGroupId,
    batchFetchNodeGroups,
    updateNodeGroup,
    clearError,
  }
})
