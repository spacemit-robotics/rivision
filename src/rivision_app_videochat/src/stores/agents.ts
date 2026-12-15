import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { Agent } from '@/types'
import { agentsApi } from '@/api/agents'

export const useAgentsStore = defineStore('agents', () => {
  // State
  const agents = ref<Agent[]>([])
  const currentAgent = ref<Agent | null>(null)
  const isLoading = ref(false)
  const error = ref<string | null>(null)

  // Getters
  const agentCount = computed(() => agents.value.length)
  const activeAgents = computed(() => agents.value.filter((a) => a.enabled))

  // Actions
  async function loadAgents(): Promise<void> {
    isLoading.value = true
    error.value = null

    try {
      const data = await agentsApi.getAgents()
      // 后端实际返回: { agents: [...] } 包了一层, 兼容纯数组
      let list: any[] = []
      if (Array.isArray(data)) {
        list = data
      } else if (data && typeof data === 'object') {
        const anyData = data as any
        list = anyData.agents ?? anyData.data ?? anyData.items ?? []
      }
      agents.value = (Array.isArray(list) ? list : []).map((a: any) => ({
        id: a.id ?? a.name,
        name: a.name,
        description: a.description ?? '',
        enabled: !!a.enabled,
        tags: Array.isArray(a.tags) ? a.tags : [],
        parameters: a.parameters,
      })) as Agent[]
    } catch (e) {
      error.value = (e as Error).message
      agents.value = []
    } finally {
      isLoading.value = false
    }
  }

  async function loadAgent(id: string): Promise<void> {
    isLoading.value = true
    error.value = null

    try {
      currentAgent.value = await agentsApi.getAgent(id)
    } catch (e) {
      error.value = (e as Error).message
    } finally {
      isLoading.value = false
    }
  }

  function selectAgent(agent: Agent | null): void {
    currentAgent.value = agent
  }

  /**
   * 启用 agent (per-user), 同步调用后端 API 持久化到 user_preferences.
   * 成功后更新本地状态; 失败回滚.
   */
  async function enableAgent(name: string): Promise<boolean> {
    const target = agents.value.find((a) => a.name === name)
    const prevEnabled = target?.enabled
    if (target) target.enabled = true

    try {
      await agentsApi.enableAgent(name)
      return true
    } catch (e) {
      if (target && prevEnabled !== undefined) target.enabled = prevEnabled
      error.value = (e as Error).message
      return false
    }
  }

  /**
   * 禁用 agent (per-user), 同步调用后端 API 持久化.
   */
  async function disableAgent(name: string): Promise<boolean> {
    const target = agents.value.find((a) => a.name === name)
    const prevEnabled = target?.enabled
    if (target) target.enabled = false

    try {
      await agentsApi.disableAgent(name)
      return true
    } catch (e) {
      if (target && prevEnabled !== undefined) target.enabled = prevEnabled
      error.value = (e as Error).message
      return false
    }
  }

  /**
   * 切换 agent 启用状态 (per-user).
   * 失败时返回 false, 调用方可提示用户.
   */
  async function toggleAgent(name: string): Promise<boolean> {
    const target = agents.value.find((a) => a.name === name)
    if (!target) return false
    if (target.enabled) {
      return await disableAgent(name)
    }
    return await enableAgent(name)
  }

  return {
    // State
    agents,
    currentAgent,
    isLoading,
    error,
    // Getters
    agentCount,
    activeAgents,
    // Actions
    loadAgents,
    loadAgent,
    selectAgent,
    enableAgent,
    disableAgent,
    toggleAgent,
  }
})
