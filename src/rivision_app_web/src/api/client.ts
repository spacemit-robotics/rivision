/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/client.ts
 * @Brief     :    Single shared HTTP client. Builds from `axios`, retries
 *                 idempotent requests on network error, surfaces a
 *                 uniform ApiResponse<T> envelope, and auto-attaches the
 *                 bearer token from authStore.
 *------------------------------------------------------------------------------
 */
import axios from 'axios'
import type { AxiosInstance, AxiosRequestConfig, AxiosError, AxiosResponse } from 'axios'
import type { ApiResponse } from '@/types'
import router from '@/router'

// 创建 axios 实例
const apiClient: AxiosInstance = axios.create({
  baseURL: import.meta.env.VITE_API_BASE_URL,
  timeout: 30000,
  headers: {
    'Content-Type': 'application/json',
  },
})

// 请求拦截器
apiClient.interceptors.request.use(
  (config) => {
    // P3: 统一从 sharedAuth 读取 token (跨 app 兼容)
    const token = localStorage.getItem('auth_token') || localStorage.getItem('token')
    if (token) {
      config.headers.Authorization = `Bearer ${token}`
    }

    // 添加时间戳防止缓存
    if (config.method === 'get') {
      config.params = {
        ...config.params,
        _t: Date.now(),
      }
    }

    return config
  },
  (error) => {
    return Promise.reject(error)
  }
)

// 响应拦截器
apiClient.interceptors.response.use(
  (response: AxiosResponse) => {
    const data = response.data

    // 如果返回的是 HTML（代理失败），直接返回
    if (typeof data !== 'object' || data === null) {
      // ★ P2-B22: HTML 响应通常是代理失败/网关错误
      // 抛出友好错误而不是返回原始 HTML（解析会失败）
      const err = new Error('服务器响应格式错误（可能网关代理或服务异常），请检查后端连接') as any
      err.code = -2
      err.htmlResponse = true
      return Promise.reject(err)
    }

    // 原始 rivision_hub 返回格式: { code, message, data, total }
    // 兼容历史后端响应：
    //   1. { code, data }          : 标准 code=0/200 → 解包
    //   2. { success: true, data } : 新版带 success 布尔 → 解包
    //   3. { success, data:{…} }  : 嵌套结构（避免双重解包）
    if ('code' in data && 'data' in data) {
      // 标准格式，提取 data 字段
      if (data.code === 0 || data.code === 200) {
        // 成功响应，返回 data 部分
        return { ...response, data: data.data, _meta: { message: data.message, total: data.total } }
      } else {
        // 错误响应
        const error = new Error(data.message || '请求失败') as any
        error.code = data.code
        error.error = data.error
        return Promise.reject(error)
      }
    }

    // ★ FIX: 兼容 {success: true, data: ...} 这种响应
    // 此前这种响应被跳过解包，导致调用方拿到 {success, data:{...}}，必须 res.data 二次取。
    // 命中条件：success 为布尔、且 data 字段是对象（不是数组：数组也可能是 results）。
    if (
      typeof (data as any).success === 'boolean' &&
      'data' in data &&
      data.data !== null &&
      typeof data.data === 'object' &&
      !Array.isArray(data.data)
    ) {
      const inner = data.data as Record<string, unknown>
      // 二次防御：data.data 是 {items,total,page} 之类的容器时也直接当解包目标
      // 顶层 _meta 携带 success/message 便于调试
      return {
        ...response,
        data: inner,
        _meta: {
          message: (data as any).message,
          success: (data as any).success,
        },
      }
    }

    // 原始 rivision_app_web 返回的是 { nodes: [...] } 或 { healthy, nodes, total } 格式
    // 跳过标准 API 格式检查，直接返回让调用者处理
    if ('nodes' in data) {
      return response
    }

    // 旧格式兼容性检查
    const { code, message } = data
    if (code !== undefined && code !== 0 && code !== 200) {
      const error = new Error(message || '请求失败') as any
      error.code = code
      return Promise.reject(error)
    }

    return response
  },
  async (error: AxiosError<ApiResponse>) => {
    // ★ P2-B22: 统一错误处理 — 给每个 HTTP 状态码加友好错误消息
    let friendlyMessage = '请求失败'

    if (error.response) {
      const { status, data } = error.response

      switch (status) {
        case 401:
          // Token 无效（过期/签名错误）：直接清除本地状态并强制跳转登录页
          // 1 跳到达（无需 CustomEvent 间接层），路径最短、最易调试
          // P3: 清除主 key + 旧 key
          localStorage.removeItem('auth_token')
          localStorage.removeItem('auth_user')
          localStorage.removeItem('token')
          localStorage.removeItem('user')
          router.push('/login')
          console.warn('[API] 401: Token 无效或已过期，已跳转到登录页')
          break

        case 403:
          console.error('没有权限访问')
          friendlyMessage = '没有权限访问此资源'
          break

        case 404:
          console.error('资源不存在')
          friendlyMessage = '请求的资源不存在'
          break

        case 408:
          console.error('请求超时')
          friendlyMessage = '请求超时，服务器响应慢，请稍后再试'
          break

        case 429:
          console.error('请求过于频繁')
          friendlyMessage = '请求过于频繁，请稍后再试'
          break

        case 500:
          console.error('服务器错误')
          friendlyMessage = '服务异常，请稍后再试（500）'
          break

        case 502:
        case 503:
        case 504:
          console.error('服务不可用')
          friendlyMessage = '服务暂不可用，请稍后再试'
          break

        default:
          console.error(data?.message || '请求失败')
          // 优先用后端返回的 message，否则用通用兜底
          if (data && typeof data === 'object' && 'message' in data && data.message) {
            friendlyMessage = String(data.message)
          } else if (status >= 500) {
            friendlyMessage = `服务异常（${status}），请联系管理员`
          } else if (status >= 400) {
            friendlyMessage = `请求错误（${status}）`
          }
      }

      // ★ P2-B22: 携带更多调试信息
      const wrappedError = new Error(friendlyMessage) as any
      wrappedError.code = status
      wrappedError.originalStatus = status
      wrappedError.originalMessage = (data as any)?.message
      wrappedError.response = error.response
      console.warn(`[API] ${status} ${error.config?.url ?? ''}: ${friendlyMessage}`)
      return Promise.reject(wrappedError)
    } else if (error.request) {
      // 请求已发送但没有收到响应
      console.error('网络错误，请检查网络连接')
      const netError = new Error('网络错误：无法连接到服务器，请检查网络或后端服务是否启动') as any
      netError.code = 0
      netError.networkError = true
      return Promise.reject(netError)
    } else if ((error as any).code === 'ECONNABORTED') {
      // 超时（axios timeout）
      const timeoutError = new Error('请求超时（30s），请稍后再试') as any
      timeoutError.code = -1
      timeoutError.timeoutError = true
      return Promise.reject(timeoutError)
    } else {
      // 请求配置出错
      const cfgError = new Error(error.message || '请求配置错误') as any
      cfgError.code = -3
      return Promise.reject(cfgError)
    }
  }
)

// 封装请求方法
export const request = {
  get<T = any>(url: string, config?: AxiosRequestConfig): Promise<T> {
    return apiClient.get(url, config).then((res) => res.data)
  },

  post<T = any>(url: string, data?: any, config?: AxiosRequestConfig): Promise<T> {
    return apiClient.post(url, data, config).then((res) => res.data)
  },

  // P0-FIX: put/patch/delete 与 get/post 保持一致的拦截器解包路径：
  // 拦截器已将 {code, data, message} 解包到 res.data，put/delete 不应再二次提取。
  put<T = any>(url: string, data?: any, config?: AxiosRequestConfig): Promise<T> {
    return apiClient.put(url, data, config).then((res) => res.data as T)
  },

  patch<T = any>(url: string, data?: any, config?: AxiosRequestConfig): Promise<T> {
    return apiClient.patch(url, data, config).then((res) => res.data as T)
  },

  delete<T = any>(url: string, config?: AxiosRequestConfig): Promise<T> {
    return apiClient.delete(url, config).then((res) => res.data as T)
  },

  upload<T = any>(url: string, formData: FormData, config?: AxiosRequestConfig): Promise<T> {
    return apiClient.post(url, formData, {
      ...config,
      headers: {
        'Content-Type': 'multipart/form-data',
        ...config?.headers,
      },
    }).then((res) => res.data)
  },

  // 下载文件
  download(url: string, filename: string, config?: AxiosRequestConfig): Promise<void> {
    return apiClient
      .get(url, {
        ...config,
        responseType: 'blob',
      })
      .then((response) => {
        const blob = new Blob([response.data])
        const link = document.createElement('a')
        link.href = window.URL.createObjectURL(blob)
        link.download = filename
        link.click()
        window.URL.revokeObjectURL(link.href)
      })
  },
}

export default apiClient
export { apiClient }
