import client from './client'
import type { AxiosResponse } from 'axios'
import type { Agent } from '@/types'

/**
 * Get agents list
 */
export function getAgents(): Promise<Agent[]> {
  return client.get<Agent[]>('/agents').then((res: AxiosResponse<Agent[]>) => res.data)
}

/**
 * Get agent details
 */
export function getAgent(id: string): Promise<Agent> {
  return client.get<Agent>(`/agents/${id}`).then((res: AxiosResponse<Agent>) => res.data)
}

/**
 * Get agents with pagination
 */
export function getAgentsPaginated(params?: {
  page?: number
  pageSize?: number
}): Promise<{ items: Agent[]; total: number }> {
  return client.get('/agents', { params }).then((res: AxiosResponse<{ items: Agent[]; total: number }>) => res.data)
}

/**
 * Enable an agent for current user (per-user preference, persisted).
 *
 * 2026-10-14: 走后端 POST /api/v1/agents/:name/enable, 后端会写 user_preferences.
 */
export function enableAgent(name: string): Promise<{ success: boolean; agent: string; enabled: boolean }> {
  return client
    .post(`/agents/${encodeURIComponent(name)}/enable`)
    .then((res: AxiosResponse<{ success: boolean; agent: string; enabled: boolean }>) => res.data)
}

/**
 * Disable an agent for current user (per-user preference, persisted).
 */
export function disableAgent(name: string): Promise<{ success: boolean; agent: string; enabled: boolean }> {
  return client
    .post(`/agents/${encodeURIComponent(name)}/disable`)
    .then((res: AxiosResponse<{ success: boolean; agent: string; enabled: boolean }>) => res.data)
}

// API Module exports
export const agentsApi = {
  getAgents,
  getAgent,
  getAgentsPaginated,
  enableAgent,
  disableAgent,
}
