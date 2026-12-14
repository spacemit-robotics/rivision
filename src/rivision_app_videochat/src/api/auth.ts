import client from './client'
import type { AxiosResponse } from 'axios'
import type { LoginRequest, LoginResponse } from '@/types'

/**
 * User login (username + password)
 */
export function login(data: LoginRequest): Promise<LoginResponse> {
  return client.post<LoginResponse>('/auth/login', data).then((res: AxiosResponse<LoginResponse>) => res.data)
}

/**
 * User logout
 */
export function logout(): Promise<void> {
  return client.post('/auth/logout').then(() => undefined)
}

// ============== ★ 扫码登录 + 演示模式 ==============

/** 创建扫码登录会话的响应. */
export interface QRNewResponse {
  success: boolean
  /** QR 会话 ID, 二维码内容中携带. */
  id: string
  /** 短期验证 token, 手机端确认时用. */
  token: string
  /** 用于渲染二维码的 URL 内容 (host/mobile/confirm?qr=...&token=...). */
  qr_url: string
  /** 过期时间 unix 时间戳. */
  expires_at: number
  ttl_sec: number
}

/** 轮询 QR 状态的响应. */
export interface QRStatusResponse {
  id: string
  status: 'pending' | 'scanned' | 'confirmed' | 'expired'
  expires_at: number
  /** 状态为 confirmed 时返回. */
  token?: string
  user?: {
    id: string
    username: string
    role: string
  }
}

/** 演示模式登录响应. */
export interface DemoLoginResponse extends LoginResponse {
  expires_in: number
  message: string
}

/** 创建一个新的扫码登录会话. */
export function createQRLogin(): Promise<QRNewResponse> {
  return client.post<QRNewResponse>('/auth/qr/new').then((res) => res.data)
}

/** 轮询扫码登录状态. */
export function pollQRLogin(id: string): Promise<QRStatusResponse> {
  return client.get<QRStatusResponse>(`/auth/qr/${encodeURIComponent(id)}`).then((res) => res.data)
}

/** 标记二维码已被扫描 (mobile→hub, 公开接口). */
export function markQRScanned(id: string): Promise<{ success: boolean }> {
  return client.post(`/auth/qr/${encodeURIComponent(id)}/scanned`).then((res) => res.data)
}

/** 手机端确认扫码登录 (需要 mobile 端 JWT). */
export function confirmQRLogin(id: string, token: string): Promise<{ success: boolean; message: string }> {
  return client
    .post(`/auth/qr/${encodeURIComponent(id)}/confirm`, { token })
    .then((res) => res.data)
}

/** 演示模式登录, 无需账号直接拿 30min token. */
export function demoLogin(): Promise<DemoLoginResponse> {
  return client.post<DemoLoginResponse>('/auth/demo').then((res) => res.data)
}

// API Module exports
export const authApi = {
  login,
  logout,
  createQRLogin,
  pollQRLogin,
  markQRScanned,
  confirmQRLogin,
  demoLogin,
}
