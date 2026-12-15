/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/cameras.ts
 * @Brief     :    Camera CRUD API — list / create / edit / delete /
 *                 assign to worker, plus grouping & snapshot helpers.
 *                 Mirrors Hub::CameraController.
 *------------------------------------------------------------------------------
 */
import { request } from '../client'
import type { Camera, CameraGroup, PaginatedResult } from '@/types'
import { CAMERA_PATHS } from '../paths'

export interface CameraParams {
  page?: number
  pageSize?: number
  groupId?: string
  status?: 'online' | 'offline' | 'error'
}

export interface CreateCameraParams {
  name: string
  location: string
  groupId?: string
  streamUrl: string
  snapshotUrl?: string
  workerId?: string
  // 新版 AI 配置
  aiConfigs?: Array<{
    type: string
    modelId?: string
    threshold: number
    enabled: boolean
    // ★ P0-FIX (2026-07-20): NPU 核心分配信息
    core_affinity?: string
    core_count?: number
  }>
}

export interface UpdateCameraParams extends Partial<CreateCameraParams> {
  id: string
  // ★ P0-FIX (2026-07-17): 显式声明 aiConfigs，避免 TypeScript 认为它不存在
  // Partial<CreateCameraParams> 已包含 aiConfigs，这里显式标注以便编辑器提示
  aiConfigs?: Array<{
    type: string
    modelId?: string
    threshold: number
    enabled: boolean
    // ★ P0-FIX (2026-07-20): NPU 核心分配信息
    core_affinity?: string
    core_count?: number
  }>
}

// Hub API 兼容的摄像头格式
interface HubCamera {
  id?: string
  name: string
  url: string
  protocol?: string
  node_id?: string
  group_id?: string
  location?: string        // 后端存储位置
  description?: string     // 兼容字段
  enabled?: boolean
  status?: string         // online, offline, error
  config?: Record<string, any>
  created_at?: string
  updated_at?: string
}

export const camerasApi = {
  // ============================================
  // 摄像头列表
  // ============================================

  /**
   * 获取摄像头列表
   */
  getCameras(params?: CameraParams): Promise<PaginatedResult<Camera>> {
    return request.get<PaginatedResult<Camera>>(CAMERA_PATHS.list, {
      params: {
        page: params?.page ?? 1,
        page_size: params?.pageSize ?? 100,
        group_id: params?.groupId,
        status: params?.status,
      },
    })
  },

  /**
   * 获取所有摄像头 (不分页)
   */
  getAllCameras(): Promise<Camera[]> {
    return request.get<{ cameras: HubCamera[]; total: number }>(CAMERA_PATHS.list).then((res) => {
      const list = (res as any).cameras || (res as any).data?.cameras || res
      if (!Array.isArray(list)) {
        console.warn('[camerasApi] getAllCameras: unexpected response shape', res)
        return []
      }
      return list.map(hubCamToFrontend)
    })
  },

  /**
   * 获取摄像头分组
   */
  getCameraGroups(): Promise<CameraGroup[]> {
    return request.get<{ groups: CameraGroup[]; total: number }>(CAMERA_PATHS.groups).then((res) => {
      const groups = (res as any).groups || (res as any).data?.groups || []
      return Array.isArray(groups) ? groups : []
    })
  },

  /**
   * 获取单个摄像头详情
   */
  getCamera(id: string): Promise<Camera> {
    return request.get<HubCamera>(CAMERA_PATHS.byId(id)).then(hubCamToFrontend)
  },

  // ============================================
  // 摄像头 CRUD
  // ============================================

  /**
   * 添加摄像头
   */
  createCamera(data: CreateCameraParams): Promise<Camera> {
    const aiConfigs = (data.aiConfigs || []).map(cfg => ({
      type: cfg.type,
      model_id: cfg.modelId || '',
      threshold: cfg.threshold,
      enabled: cfg.enabled,
      core_affinity: cfg.core_affinity || '',
      core_count: cfg.core_count || 0,
    }))

    const requestBody: Record<string, any> = {
      name: data.name,
      url: data.streamUrl,
      protocol: 'rtsp',
      node_id: data.workerId || '',
      group_id: data.groupId || '',
      description: data.location,
      enabled: true,
      // 图1规划: ai_configs 在根级别，Hub Create handler 直接用它做流分发
      ai_configs: aiConfigs,
    }
    return request.post<HubCamera>(CAMERA_PATHS.create, requestBody).then((cam) => hubCamToFrontend(cam))
  },

  /**
   * 更新摄像头
   * 注意: ai_configs 必须在根级别，与 Create 保持一致。
   * Hub Update handler 读 req.AIConfigs (根级)，不读 config.ai_configs。
   */
  updateCamera(data: UpdateCameraParams): Promise<Camera> {
    const aiConfigs = (data.aiConfigs || []).map(cfg => ({
      type: cfg.type,
      model_id: cfg.modelId || '',
      threshold: cfg.threshold,
      enabled: cfg.enabled,
      core_affinity: cfg.core_affinity || '',
      core_count: cfg.core_count || 0,
    }))

    const requestBody: Record<string, any> = {
      name: data.name,
      url: data.streamUrl,
      protocol: 'rtsp',
      node_id: data.workerId || '',
      group_id: data.groupId || '',
      description: data.location,
      enabled: true,
      // ai_configs 在根级别（与 createCamera 保持一致）
      ai_configs: aiConfigs,
    }
    return request.put<HubCamera>(CAMERA_PATHS.update(data.id), requestBody).then((cam) => hubCamToFrontend(cam))
  },

  /**
   * 删除摄像头
   */
  deleteCamera(id: string): Promise<void> {
    return request.delete(CAMERA_PATHS.remove(id))
  },

  // ============================================
  // 摄像头配置
  // ============================================

  /**
   * 更新摄像头配置 (YOLO/VLM 等)
   * 后端: PATCH /api/v1/cameras/{id}/config
   */
  updateCameraConfig(cameraId: string, config: Record<string, any>): Promise<Camera> {
    return request.patch<HubCamera>(CAMERA_PATHS.config(cameraId), config).then((cam) => hubCamToFrontend(cam))
  },

  /**
   * 获取摄像头视频流地址
   * 后端: GET /api/v1/cameras/{id}/stream
   * 返回字段命名严格对齐 VideoCard.vue / LiveView.vue 的解析顺序:
   *   - 顶级: rtsp_url / http_fmp4_url / hls_url / ws_url / http_url
   *   - 字典: streams.{mp4, flv, m3u8, mjpeg, ws}
   *   - 元:   worker_host / go2rtc_port / source_url / status
   */
  getStreamUrl(cameraId: string): Promise<{
    rtsp_url?: string
    http_fmp4_url?: string
    hls_url?: string
    ws_url?: string
    http_url?: string
    webrtc_url?: string
    streams?: {
      mp4?: string
      flv?: string
      m3u8?: string
      mjpeg?: string
      ws?: string
    }
    worker_host?: string
    go2rtc_port?: number
    source_url?: string
    status?: string
  }> {
    return request.get(CAMERA_PATHS.stream(cameraId))
  },

  // ============================================
  // 测试连接
  // ============================================

  /**
   * 测试指定 URL 的连接 (真实 API)
   * 后端: POST /api/v1/cameras/test-connection
   * @param workerId 可选：指定 worker ID，不指定则后端选择负载最低的 worker
   */
  testConnection(url: string, timeoutMs: number = 3000, workerId?: string): Promise<{
    success: boolean
    message: string
    latency?: number
    error?: string
  }> {
    return request.post(CAMERA_PATHS.testConn, {
      url,
      timeout_ms: timeoutMs,
      worker_id: workerId,
    })
  },

  /**
   * 测试已存在摄像头的连接 (真实 API)
   * 后端: POST /api/v1/cameras/{id}/test
   */
  testCameraConnection(cameraId: string): Promise<{
    success: boolean
    message: string
    latency?: number
    error?: string
  }> {
    return request.post(CAMERA_PATHS.test(cameraId))
  },

  // ============================================
  // 快照
  // ============================================

  /**
   * 获取摄像头快照
   */
  getSnapshot(cameraId: string): Promise<string> {
    return request.get<string>(CAMERA_PATHS.snapshot(cameraId))
  },

  /**
   * 批量获取快照
   * 由于后端无批量接口，通过 Promise.all 并行调用单个快照
   */
  getSnapshots(cameraIds: string[]): Promise<Record<string, string>> {
    if (!cameraIds || cameraIds.length === 0) {
      return Promise.resolve({})
    }
    // 并行获取所有快照
    const promises = cameraIds.map(async (id) => {
      try {
        const snapshot = await this.getSnapshot(id)
        return { id, snapshot }
      } catch {
        return { id, snapshot: '' }
      }
    })
    return Promise.all(promises).then((results) => {
      const map: Record<string, string> = {}
      results.forEach(({ id, snapshot }) => {
        map[id] = snapshot
      })
      return map
    })
  },
}

// Hub 格式转前端格式
function hubCamToFrontend(cam: HubCamera): Camera {
  // 判断摄像头是否已配置
  const hasNode = !!cam.node_id && cam.node_id.length > 0
  const hasStream = !!cam.url && cam.url.length > 0
  const isConfigured = hasNode && hasStream

  // ★ P0-FIX: 以前端 isConfigured 覆盖后端返回的 status 是错误的——
  // 后端已经根据真实可达性维护了权威状态，前端强制降级为 offline 会导致：
  // 1) 测试连接成功后刷新页面状态又变回红色
  // 2) 后端明确标记 online 但缺少 node_id 的摄像头无法正确显示
  // 直接使用后端返回的 status，只在无明确状态时兜底为 offline
  let displayStatus: Camera['status'] = 'offline'
  if (cam.status === 'online') {
    displayStatus = 'online'
  } else if (cam.status === 'error') {
    displayStatus = 'error'
  }

  const aiConfigs = (cam as any).config?.ai_configs || []
    .map((cfg: any) => ({
      type: cfg.type || '',
      modelId: cfg.model_id || cfg.modelId || '',
      threshold: cfg.threshold ?? 0.5,
      enabled: cfg.enabled ?? true,
      // ★ P0-FIX (2026-07-20): 映射 NPU 核心分配信息
      core_affinity: cfg.core_affinity || '',
      core_count: cfg.core_count || 0,
    }))

  // ★ P2-B3: 读后端 created_at 作为 createdAt，不硬编码当前时间
  // Hub 返回的 created_at 是 ISO 8601 字符串（来自 SQLite schema）
  const fallbackTs = (Date.now() / 1000).toString()
  const createdAt = cam.created_at
    ?? (cam as any).createdAt
    ?? new Date(parseInt((cam as any).created_at_ms ?? fallbackTs) * 1000).toISOString()
  const updatedAt = cam.updated_at
    ?? (cam as any).updatedAt
    ?? createdAt

  return {
    id: cam.id || '',
    name: cam.name || '未命名摄像头',
    location: cam.location || cam.description || '',
    groupId: cam.group_id,
    status: displayStatus,
    workerId: cam.node_id,
    streamUrl: cam.url,
    snapshotUrl: undefined,
    createdAt,
    updatedAt,
    // ★ P0-FIX (2026-07-16): 添加 yolo/vlm 开关状态
    yoloEnabled: cam.config?.yolo_enabled ?? true,
    vlmEnabled: cam.config?.vlm_enabled ?? true,
    aiConfigs: aiConfigs as any,
  }
}
