/**
 * User Preferences API (2026-10-14)
 *
 * 跨设备用户偏好持久化, 替代 localStorage.
 *   - GET    /api/v1/preferences           → 列出所有
 *   - GET    /api/v1/preferences/:key      → 单个 (404 表示未设置)
 *   - PUT    /api/v1/preferences/:key      → 写 (body: {value:string} | {json:any})
 *   - DELETE /api/v1/preferences/:key      → 删
 *
 * 设计原则:
 *   - 写入用 {json: any} 自动 JSON 序列化, 读出时是字符串 (调用方自己 JSON.parse)
 *   - 404 视为未设置 (不算错误), 调用方可走默认值
 *   - 5xx 视为后端故障, 调用方应降级到 localStorage
 */
import client from './client'

export interface PreferenceGetResponse {
  key: string
  value: string
}

export interface PreferenceListResponse {
  preferences: Record<string, string>
}

export interface PreferenceSetResponse {
  key: string
  value: string
  ok: boolean
}

export const preferencesApi = {
  async list(): Promise<PreferenceListResponse> {
    const r = await client.get<PreferenceListResponse>('/preferences')
    return r.data
  },

  /**
   * 取单个偏好. 不存在时返回 null.
   */
  async get(key: string): Promise<PreferenceGetResponse | null> {
    try {
      const r = await client.get<PreferenceGetResponse>(`/preferences/${encodeURIComponent(key)}`)
      return r.data
    } catch (e: any) {
      if (e?.response?.status === 404) return null
      throw e
    }
  },

  /**
   * 写一个偏好, 用原始字符串.
   */
  async set(key: string, value: string): Promise<PreferenceSetResponse> {
    const r = await client.put<PreferenceSetResponse>(
      `/preferences/${encodeURIComponent(key)}`,
      { value }
    )
    return r.data
  },

  /**
   * 写一个偏好, 用 JSON (后端自动 marshal).
   */
  async setJSON(key: string, json: unknown): Promise<PreferenceSetResponse> {
    const r = await client.put<PreferenceSetResponse>(
      `/preferences/${encodeURIComponent(key)}`,
      { json }
    )
    return r.data
  },

  async delete(key: string): Promise<void> {
    await client.delete(`/preferences/${encodeURIComponent(key)}`)
  },
}
