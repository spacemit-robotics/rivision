/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/owl.ts
 * @Brief     :    OWL media service API — GB28181 / ONVIF device
 *                 discovery, channel import, PTZ control and snapshot.
 *                 Mirrors OwlController.h on the Go side.
 *------------------------------------------------------------------------------
 */
/**
 * @file owl.ts
 * @brief OWL 媒体服务 API - GB28181/ONVIF 设备管理
 *
 * 对应后端: OwlController.h
 * API 基础路径: /api/v1/owl
 */

import { request } from '../client'
import { OWL_PATHS } from '../paths'

// ============================================================================
// 类型定义
// ============================================================================

/** OWL 服务器信息 */
export interface OwlServerInfo {
  version: string
  uptime: number
  hostname: string
}

/** OWL 能力信息 */
export interface OwlCapabilities {
  supports_gb28181: boolean
  supports_onvif: boolean
  supports_rtsp: boolean
  supports_webrtc: boolean
}

/** OWL 设备 */
export interface OwlDevice {
  id: string
  name: string
  type: 'GB28181' | 'ONVIF' | 'RTSP'
  device_id: string
  ip: string
  port: number
  manufacturer?: string
  model?: string
  status: 'online' | 'offline' | 'error'
  channels_count: number
}

/** OWL 通道 (GB28181) */
export interface OwlChannel {
  id: string
  channel_id: string
  device_id: string
  name: string
  manufacturer?: string
  model?: string
  status: 'online' | 'offline' | 'error'
  has_ptz: boolean
  stream?: string
  snapshot_url?: string
  created_at?: string
}

/** ONVIF 发现设备 */
export interface OnvifDevice {
  ip: string
  port: number
  name: string
  manufacturer: string
  model?: string
  firmware?: string
  serial?: string
  profiles: OnvifProfile[]
}

export interface OnvifProfile {
  token: string
  name: string
  video_source?: string
  video_encoder?: string
  ptz_configuration?: string
}

/** 导入结果 */
export interface ImportResult {
  success: boolean
  camera_id: string
  channel_id: string
}

/** 批量导入结果 */
export interface BatchImportResult {
  imported: number
  total: number
  results: Array<{
    channel_id: string
    camera_id?: string
    success: boolean
    error?: string
  }>
}

/** 播放结果 */
export interface PlayResult {
  rtsp_url: string
  http_fmp4_url?: string
  webrtc_url?: string
  status: string
}

// ============================================================================
// API 函数
// ============================================================================

export const owlApi = {
  // ============================================
  // 服务器信息
  // ============================================

  /**
   * 获取 OWL 服务器信息
   * GET /api/v1/owl/server-info
   */
  getServerInfo(): Promise<OwlServerInfo> {
    return request.get<OwlServerInfo>(OWL_PATHS.serverInfo)
  },

  /**
   * 获取 OWL 能力信息
   * GET /api/v1/owl/capabilities
   */
  getCapabilities(): Promise<OwlCapabilities> {
    return request.get<OwlCapabilities>(OWL_PATHS.capabilities)
  },

  /**
   * 健康检查
   * GET /api/v1/owl/health
   */
  checkHealth(): Promise<{ healthy: boolean; url: string }> {
    return request.get(OWL_PATHS.health)
  },

  // ============================================
  // 设备管理 (GB28181)
  // ============================================

  /**
   * 获取设备列表
   * GET /api/v1/owl/devices
   */
  listDevices(): Promise<{ items: OwlDevice[]; total: number }> {
    return request.get(OWL_PATHS.devices)
  },

  /**
   * 添加设备
   * POST /api/v1/owl/devices
   */
  addDevice(params: {
    type: 'GB28181' | 'ONVIF' | 'RTSP'
    name: string
    device_id?: string
    ip: string
    port?: number
    transport?: string
    username?: string
    password?: string
  }): Promise<{ success: boolean; device_id: string }> {
    return request.post(OWL_PATHS.devices, params)
  },

  /**
   * 删除设备
   * DELETE /api/v1/owl/devices/{id}
   */
  deleteDevice(id: string): Promise<{ success: boolean }> {
    return request.delete(OWL_PATHS.deviceById(id))
  },

  /**
   * 刷新设备目录
   * POST /api/v1/owl/devices/{id}/catalog
   */
  refreshCatalog(id: string): Promise<{ success: boolean }> {
    return request.post(OWL_PATHS.deviceCatalog(id))
  },

  // ============================================
  // 通道管理 (GB28181)
  // ============================================

  /**
   * 获取通道列表
   * GET /api/v1/owl/channels
   * @param deviceId 可选，按设备 ID 过滤
   */
  listChannels(deviceId?: string): Promise<{ items: OwlChannel[]; total: number }> {
    return request.get(OWL_PATHS.channels, {
      params: deviceId ? { device_id: deviceId } : undefined,
    })
  },

  /**
   * 获取通道详情
   * GET /api/v1/owl/channels/{id}
   */
  getChannel(id: string): Promise<OwlChannel> {
    return request.get<OwlChannel>(OWL_PATHS.channelById(id))
  },

  /**
   * 导入通道为摄像头
   * POST /api/v1/owl/channels/{id}/import
   */
  importChannel(
    id: string,
    params?: {
      name?: string
      stream_mode?: string
      group_id?: string
      node_id?: string
    }
  ): Promise<ImportResult> {
    return request.post(OWL_PATHS.channelImport(id), params || {})
  },

  /**
   * 批量导入通道
   * POST /api/v1/owl/import-batch
   */
  importBatch(params: {
    channel_ids: string[]
    stream_mode?: string
    group_id?: string
    node_id?: string
  }): Promise<BatchImportResult> {
    return request.post(OWL_PATHS.importBatch, params)
  },

  // ============================================
  // ONVIF 发现
  // ============================================

  /**
   * 发现 ONVIF 设备
   * GET /api/v1/owl/discover
   * @param timeout 发现超时时间（秒），默认 5 秒
   */
  discoverOnvif(timeout: number = 5): Promise<{ items: OnvifDevice[]; total: number }> {
    return request.get(OWL_PATHS.discover, {
      params: { timeout },
    })
  },

  // ============================================
  // 播放控制
  // ============================================

  /**
   * 播放通道
   * POST /api/v1/owl/channels/{id}/play
   */
  playChannel(id: string): Promise<PlayResult> {
    return request.post(OWL_PATHS.play(id))
  },

  /**
   * 远程播放
   * POST /api/v1/owl/channels/{id}/play-remote
   */
  playRemote(
    id: string,
    params: { target_ip: string; target_port: number }
  ): Promise<PlayResult> {
    return request.post(OWL_PATHS.playRemote(id), params)
  },

  /**
   * 停止播放
   * POST /api/v1/owl/channels/{id}/stop
   */
  stopChannel(id: string): Promise<{ success: boolean }> {
    return request.post(OWL_PATHS.stop(id))
  },

  // ============================================
  // 快照
  // ============================================

  /**
   * 获取快照 (返回图片数据)
   * POST /api/v1/owl/channels/{id}/snapshot
   */
  getSnapshot(id: string): Promise<Blob> {
    return request.post<Blob>(OWL_PATHS.snapshot(id), undefined, {
      responseType: 'blob',
    })
  },

  /**
   * 获取快照 URL
   * GET /api/v1/owl/channels/{id}/snapshot-url
   */
  getSnapshotUrl(id: string): Promise<{ url: string }> {
    return request.get(OWL_PATHS.snapshotUrl(id))
  },

  // ============================================
  // PTZ 控制
  // ============================================

  /**
   * PTZ 控制
   * POST /api/v1/owl/channels/{id}/ptz
   */
  ptzControl(
    id: string,
    params: { command: string; speed?: number }
  ): Promise<{ success: boolean; command: string }> {
    return request.post(OWL_PATHS.ptz(id), params)
  },

  /**
   * PTZ 停止
   * POST /api/v1/owl/channels/{id}/ptz/stop
   */
  ptzStop(id: string): Promise<{ success: boolean }> {
    return request.post(OWL_PATHS.ptzStop(id))
  },
}
