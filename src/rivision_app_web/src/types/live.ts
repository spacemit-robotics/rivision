/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types/live.ts
 * @Brief     :    LiveView-specific types — grid mode, live detection,
 *                 camera live status, playback params. Imported by the
 *                 live/* components and LiveView.
 *------------------------------------------------------------------------------
 */
// LiveView 相关类型定义

import type { Camera, Detection } from '@/types'

// 分屏模式
export type GridMode = 1 | 4 | 9 | 16

// 实时检测结果
export interface LiveDetection {
  id: string
  type: 'person' | 'vehicle' | 'object' | 'abandoned'
  label: string
  confidence: number
  bbox: {
    x: number
    y: number
    width: number
    height: number
  }
  trackId?: string
  attributes?: Record<string, any>
}

// AI 模型状态
export interface ModelStatus {
  yolo: boolean
  vlm: boolean
}

// 摄像头实时状态
export interface CameraLiveStatus {
  cameraId: string
  // 'streaming' = 已配置 workerId/streamUrl 且 backend 反馈 online;
  //             'online'    = backend 直接上报 online（无额外摄像头配置层）
  //             'offline'   = 后端不上报或 offline
  //             'starting'  = 后端上报 preparing
  status: 'online' | 'offline' | 'starting' | 'streaming'
  fps: number
  bitrate: number
  resolution: string
  detections: LiveDetection[]
  modelStatus: ModelStatus
  lastUpdate: number
}

// 选中的摄像头操作
export interface CameraAction {
  type: 'search' | 'trajectory' | 'playback' | 'rule' | 'fullscreen'
  cameraId: string
  data?: any
}

// 统计概览
export interface LiveStats {
  totalCameras: number
  onlineCameras: number
  alertsToday: number
  systemHealth: number
}

// 录像回放参数
export interface PlaybackParams {
  cameraId: string
  startTime: number
  endTime: number
}

// 人员搜索参数
export interface PersonSearchParams {
  trackId?: string
  cameraId?: string
  timeRange?: [number, number]
}

// 轨迹查看参数
export interface TrajectoryParams {
  trackId: string
  cameraIds?: string[]
  timeRange?: [number, number]
}
