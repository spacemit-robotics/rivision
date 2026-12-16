/**
 * users.ts - Users API for rivision_app_videochat
 *
 * 后端: /api/v1/users (admin-only)
 * 依据: hub server.go line 612-620
 *   - GET    /api/v1/users                  ListUsers (分页, filter role/enabled)
 *   - POST   /api/v1/users                  CreateUser (admin)
 *   - GET    /api/v1/users/:id             GetUser
 *   - PUT    /api/v1/users/:id             UpdateUser (email, role, enabled)
 *   - DELETE /api/v1/users/:id             DeleteUser
 *   - POST   /api/v1/users/:id/reset-password  ResetPassword
 *
 * ★ 2026-10-14 P2: 视频知识智能助手 admin 用户管理
 */

import client from './client'

export interface User {
  id: string
  username: string
  email?: string
  /** admin / operator / viewer / api */
  role: string
  enabled: boolean
  last_login_at?: number
  created_at?: number
  updated_at?: number
}

export interface UserListResponse {
  users: User[]
  total: number
  limit: number
  offset: number
}

export const usersApi = {
  /**
   * 列出用户 (admin-only)
   * @param params.role    按角色过滤 (admin/operator/viewer/api)
   * @param params.enabled 按启用状态过滤
   * @param params.limit   分页大小
   * @param params.offset  分页偏移
   */
  getUsers: async (params?: {
    role?: string
    enabled?: boolean
    limit?: number
    offset?: number
  }): Promise<UserListResponse> => {
    const { data } = await client.get<UserListResponse>('/users', {
      params: {
        role: params?.role,
        enabled: params?.enabled,
        limit: params?.limit ?? 100,
        offset: params?.offset ?? 0,
      },
    })
    return data
  },

  /** 获取单个用户 */
  getUser: async (id: string): Promise<User> => {
    const { data } = await client.get<{ user: User } | User>(`/users/${encodeURIComponent(id)}`)
    // 后端直接返回 user 对象, 不包一层
    if ((data as any).user) return (data as any).user
    return data as User
  },

  /** 创建用户 (admin-only) */
  createUser: async (payload: {
    username: string
    password: string
    role: string
    email?: string
  }): Promise<User> => {
    const { data } = await client.post<User>('/users', payload)
    return data
  },

  /** 更新用户 (admin-only) */
  updateUser: async (
    id: string,
    payload: { email?: string; role?: string; enabled?: boolean }
  ): Promise<User> => {
    const { data } = await client.put<User>(`/users/${encodeURIComponent(id)}`, payload)
    return data
  },

  /** 删除用户 (admin-only) */
  deleteUser: async (id: string): Promise<{ success: boolean; id: string }> => {
    const { data } = await client.delete<{ success: boolean; id: string }>(
      `/users/${encodeURIComponent(id)}`
    )
    return data
  },

  /** 重置密码 (admin-only) */
  resetPassword: async (id: string, newPassword: string): Promise<{ success: boolean }> => {
    const { data } = await client.post<{ success: boolean }>(
      `/users/${encodeURIComponent(id)}/reset-password`,
      { new_password: newPassword }
    )
    return data
  },
}
