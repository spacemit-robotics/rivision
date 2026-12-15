/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/auth.ts
 * @Brief     :    Authentication API — login / logout / refresh / me.
 *                 Thin wrapper over /api/v1/auth/*; all session persistence
 *                 lives in the authStore so this module is stateless.
 *------------------------------------------------------------------------------
 */
import { request } from '../client'
import type { LoginRequest, LoginResponse, UserInfo } from '@/types'
import { AUTH_PATHS } from '../paths'

export const authApi = {
  // 登录
  login(data: LoginRequest): Promise<LoginResponse> {
    return request.post<LoginResponse>(AUTH_PATHS.login, data)
  },

  // 登出
  logout(): Promise<void> {
    return request.post(AUTH_PATHS.logout)
  },

  // 获取当前用户信息 (后端: /api/v1/auth/me)
  getCurrentUser(): Promise<UserInfo> {
    return request.get<UserInfo>(AUTH_PATHS.me)
  },

  // 刷新 Token
  refreshToken(refreshToken: string): Promise<{ token: string }> {
    return request.post(AUTH_PATHS.refresh, { refreshToken })
  },

  // 修改密码
  changePassword(oldPassword: string, newPassword: string): Promise<void> {
    return request.post(AUTH_PATHS.changePassword, {
      oldPassword,
      newPassword,
    })
  },
}
