import client from './client'
import type { AxiosResponse } from 'axios'
import type { Session } from '@/types'

/**
 * P0: 不再传 user_id (后端从 JWT 注入).
 * 服务端 session handler 应基于 user_id 过滤, 不需要前端传.
 */
export function getSessions(_userId?: string): Promise<Session[]> {
  return client
    .get<Session[]>('/sessions')
    .then((res: AxiosResponse<Session[]>) => res.data)
}

/**
 * Get session details
 */
export function getSession(id: string): Promise<Session> {
  return client.get<Session>(`/sessions/${id}`).then((res: AxiosResponse<Session>) => res.data)
}

/**
 * Delete session
 */
export function deleteSession(id: string): Promise<void> {
  return client.delete(`/sessions/${id}`).then(() => undefined)
}

/**
 * Update session (支持重命名)
 * 后端 UpdateSessionRequest 字段是 title (写入 metadata["title"])
 */
export function updateSession(id: string, data: { title?: string }): Promise<Session> {
  return client.patch<Session>(`/sessions/${id}`, data).then((res: AxiosResponse<Session>) => res.data)
}

/**
 * Create new session
 */
export function createSession(data?: { name?: string }): Promise<Session> {
  return client.post<Session>('/sessions', data).then((res: AxiosResponse<Session>) => res.data)
}

export const sessionsApi = {
  getSessions,
  getSession,
  deleteSession,
  createSession,
}
