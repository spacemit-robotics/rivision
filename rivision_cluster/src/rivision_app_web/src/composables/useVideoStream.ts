/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/useVideoStream.ts
 * @Brief     :    Low-level live stream subscription — opens a protocol
 *                 session against Worker endpoints and emits renderable
 *                 frames + detection events.
 *------------------------------------------------------------------------------
 */
import { ref, onUnmounted } from 'vue'
import type { Detection } from '@/types'

export interface VideoStreamOptions {
  cameraId: string
  workerHost: string
  workerPort: number
  protocol?: 'hls' | 'flv' | 'webrtc' | 'ws'
  enableDetection?: boolean
}

export interface VideoStreamState {
  connected: boolean
  loading: boolean
  error: string | null
  currentTime: number
  duration: number
  buffered: number
}

export function useVideoStream() {
  const state = ref<VideoStreamState>({
    connected: false,
    loading: false,
    error: null,
    currentTime: 0,
    duration: 0,
    buffered: 0,
  })

  const detections = ref<Record<string, Detection[]>>({})

  const currentStream = ref<{
    cameraId: string
    url: string
    protocol: string
  } | null>(null)

  // 生成流地址
  const getStreamUrl = (options: VideoStreamOptions): string => {
    const { workerHost, workerPort, cameraId, protocol = 'hls' } = options

    const baseUrl = `http://${workerHost}:${workerPort}`

    switch (protocol) {
      case 'hls':
        return `${baseUrl}/api/stream.mp4?src=${cameraId}`
      case 'flv':
        return `${baseUrl}/api/live.flv?src=${cameraId}`
      case 'webrtc':
        return `${baseUrl}/api/webrtc?src=${cameraId}`
      case 'ws':
        return `${baseUrl}/api/ws?src=${cameraId}`
      default:
        return `${baseUrl}/api/stream.mp4?src=${cameraId}`
    }
  }

  // 连接视频流
  const connect = (options: VideoStreamOptions) => {
    const { cameraId } = options

    state.value.loading = true
    state.value.error = null

    try {
      const url = getStreamUrl(options)
      const protocol = options.protocol || 'hls'

      currentStream.value = {
        cameraId,
        url,
        protocol,
      }

      state.value.connected = true
      state.value.loading = false
    } catch (error) {
      state.value.error = (error as Error).message
      state.value.loading = false
    }
  }

  // 断开连接
  const disconnect = () => {
    if (currentStream.value) {
      currentStream.value = null
      state.value.connected = false
    }
  }

  // 更新检测结果
  const updateDetections = (cameraId: string, newDetections: Detection[]) => {
    detections.value[cameraId] = newDetections
  }

  // 清除检测结果
  const clearDetections = (cameraId?: string) => {
    if (cameraId) {
      delete detections.value[cameraId]
    } else {
      detections.value = {}
    }
  }

  // 获取摄像头检测结果
  const getDetections = (cameraId: string): Detection[] => {
    return detections.value[cameraId] || []
  }

  // 清理
  onUnmounted(() => {
    disconnect()
    detections.value = {}
  })

  return {
    state,
    detections,
    currentStream,
    connect,
    disconnect,
    updateDetections,
    clearDetections,
    getDetections,
    getStreamUrl,
  }
}
