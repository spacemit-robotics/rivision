/**
 * Upload Service - 封装文件上传到后端 /api/v1/chat/upload
 */

import client from './client'

export interface UploadResult {
  url: string         // /api/v1/chat/uploads/xxx.png
  type: 'image' | 'video'
  size: number
  name: string
  media_id: string
}

export interface UploadError {
  code: string
  message: string
}

export async function uploadFile(file: File): Promise<UploadResult> {
  const formData = new FormData()
  formData.append('file', file)

  const res = await client.post<UploadResult>('/chat/upload', formData, {
    headers: {
      'Content-Type': 'multipart/form-data',
    },
    // 上传大文件,延长 timeout
    timeout: 120000,
  })
  return res.data
}

/** 检查文件是否可上传 */
export function isUploadable(file: File): boolean {
  if (file.size > 100 * 1024 * 1024) return false  // 100MB
  return file.type.startsWith('image/') || file.type.startsWith('video/')
}

/** 转 thumbnail dataURL (用于本地预览) */
export function readAsDataURL(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(reader.result as string)
    reader.onerror = () => reject(new Error('Failed to read file'))
    reader.readAsDataURL(file)
  })
}
