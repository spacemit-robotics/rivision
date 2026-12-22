/**
 * cameras.ts - Cameras API for rivision_app_videochat
 *
 * 复用 Hub 端的接口:
 *   - GET /api/v1/cameras     (handler cameras.go:List)
 *   - GET /api/v1/camera-groups (handler cameras.go:ListGroups)
 *
 * Hub CameraInfo 字段 (cameras.go:96-114):
 *   id, name, url, protocol, node_id, group_id, location, status, enabled, ...
 *
 * Hub CameraGroup 字段 (camera.go:40-46):
 *   id, name, description, created_at, updated_at
 *
 * ★ P0-FIX (2026-10-13): 用户视角分组: location > group_name > 未分组.
 *   GroupName 不在 Hub cameras 接口里直接返回, 需要从 /camera-groups 补全.
 *
 * ★ 2026-10-14 P2: AI 配置 (AIConfig) + users API 补全
 */

import client from './client'

/** Hub CameraInfo */
export interface CameraInfo {
  id: string
  name: string
  url: string
  protocol?: string
  /** worker 节点 ID; 空字符串 = 未分配 */
  node_id?: string
  /** 区域分组 ID (需补 group_name) */
  group_id?: string
  location?: string
  description?: string
  enabled: boolean
  status: string
  /** 摄像头在哪个 worker 上的状态 (online/degraded/offline/unknown) */
  worker_status?: string
  /** 该摄像头对应的 worker 名称 (由 CameraPanelSidebar 组件补全) */
  worker_name?: string
  /** 该摄像头所属的 group_name (由 CameraPanelSidebar 组件补全) */
  group_name?: string
  /** 2026-10-14 P2: AI 配置 (绑定的模型 + 阈值) */
  config?: {
    ai_configs?: AIConfig[]
  }
  created_at?: string
  updated_at?: string
}

export interface CameraListResponse {
  cameras: CameraInfo[]
  total: number
}

/** Hub CameraGroup */
export interface CameraGroup {
  id: string
  name: string
  description?: string
  created_at?: string
  updated_at?: string
}

export interface CameraGroupListResponse {
  /**
   * ★ 2026-11-05: 后端在无分组时返回 `groups: null` (Go 的 nil slice 序列化结果),
   *   而不是 `[]`. 类型上声明为可选 + null, 强制调用方做归一化,
   *   避免 "类型说一定有, 运行时是 null" 的契约裂缝.
   */
  groups?: CameraGroup[] | null
  total: number
}

/**
 * AI 配置 (绑定的模型, 阈值, 启停)
 * 依据: hub cameras.go AIConfig struct (line 114-121)
 *   type, model_id, threshold, enabled, core_affinity, core_count
 */
export interface AIConfig {
  type: string
  model_id?: string
  threshold: number
  enabled: boolean
  core_affinity?: string
  core_count?: number
}

export const camerasApi = {
  /**
   * 获取摄像头列表
   * @param params.node_id  按 worker 过滤
   * @param params.group_id 按区域分组过滤
   * @param params.status   按状态过滤 (online/offline/error)
   */
  getCameras: async (params?: {
    node_id?: string
    group_id?: string
    status?: string
  }): Promise<CameraListResponse> => {
    const { data } = await client.get<CameraListResponse>('/cameras', {
      params: {
        node_id: params?.node_id,
        group_id: params?.group_id,
        status: params?.status,
      },
    })
    return data
  },

  /**
   * 获取摄像头区域分组列表
   * 用于补全 CameraInfo.group_name
   *
   * ★ 2026-11-05: 归一化 null → [] (后端无分组时返回 groups: null).
   */
  getCameraGroups: async (): Promise<CameraGroupListResponse> => {
    const { data } = await client.get<CameraGroupListResponse>('/camera-groups')
    return { groups: data?.groups ?? [], total: data?.total ?? 0 }
  },

  // 2026-10-14 P1: 补全 CRUD (用于摄像头管理页面)
  // 依据: hub cameras.go 已经实现了 Create/Update/Delete/TestConnection
  // 之前 videochat 端没有管理页面, 所以缺这些 API. 现在补全.

  /** 创建摄像头 */
  createCamera: async (payload: {
    name: string
    url: string
    protocol?: string
    location?: string
    group_id?: string
    node_id?: string
    enabled?: boolean
    description?: string
    /** 2026-10-14 P2: AI 模型配置 (创建时一起绑定) */
    ai_configs?: AIConfig[]
  }): Promise<{ success: boolean; camera: CameraInfo }> => {
    const { data } = await client.post<CameraInfo | { success: boolean; camera: CameraInfo }>(
      '/cameras',
      payload
    )
    // ★ 2026-11-05 契约修正: 后端 Create 返回的是**裸 CameraInfo**
    //   (c.JSON(http.StatusCreated, toCameraInfo(cam))), 不是 {success, camera}.
    //   原代码直接 `return data` ⇒ 调用方拿到的 `data.camera` 是 undefined.
    //   ⇒ 归一化: 有 camera 字段就用它, 否则把整个响应当作 camera.
    if (data && typeof data === 'object' && 'camera' in data && data.camera) {
      return { success: true, camera: data.camera }
    }
    return { success: true, camera: data as CameraInfo }
  },

  /** 更新摄像头 */
  updateCamera: async (
    id: string,
    payload: Partial<{
      name: string
      url: string
      protocol: string
      location: string
      group_id: string
      node_id: string
      enabled: boolean
      description: string
      /** 2026-10-14 P2: AI 模型配置 (更新会触发 worker 重建 vision-taskd) */
      ai_configs?: AIConfig[]
    }>
  ): Promise<{ success: boolean; camera: CameraInfo }> => {
    const { data } = await client.put<
      CameraInfo | { success: boolean; camera: CameraInfo }
    >(`/cameras/${encodeURIComponent(id)}`, payload)
    // ★ 2026-11-05 契约修正: 后端 Update 有三种返回形态:
    //   1) 裸 CameraInfo              (c.JSON(200, toCameraInfo(cam)))
    //   2) {camera, config_rebuilt}   (URL 变更后重建流)
    //   3) {camera, location_propagated}
    //   统一归一化成 {success, camera}.
    if (data && typeof data === 'object' && 'camera' in data && data.camera) {
      return { success: true, camera: data.camera }
    }
    return { success: true, camera: data as CameraInfo }
  },

  /** 删除摄像头 */
  deleteCamera: async (id: string): Promise<{ success: boolean; id: string }> => {
    const { data } = await client.delete<{ success: boolean; id: string }>(
      `/cameras/${encodeURIComponent(id)}`
    )
    return data
  },

  /** 测试摄像头连接 (单条, 后端 mock, 永远返回 reachable)
   * @deprecated 推荐用 testConn(url, workerId) 真实测试
   */
  testConnection: async (
    id: string
  ): Promise<{ success: boolean; message: string; status?: string }> => {
    const { data } = await client.post<{ success: boolean; message: string; status?: string }>(
      `/cameras/${encodeURIComponent(id)}/test`
    )
    return data
  },

  /**
   * ★ 2026-10-14 P3: 获取摄像头流 URL
   * 后端: GET /api/v1/cameras/:id/stream
   * 返回 StreamInfo, 含浏览器可访问的 http_fmp4_url / hls_url / ws_url
   * (通过 nginx go2rtc 代理 worker 上的 go2rtc 实例)
   */
  getStreamUrl: async (id: string): Promise<{
    rtsp_url?: string
    source_url?: string
    status?: string
    http_fmp4_url?: string
    http_url?: string
    hls_url?: string
    ws_url?: string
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
  }> => {
    const { data } = await client.get(`/cameras/${encodeURIComponent(id)}/stream`)
    return data
  },

  /**
   * ★ 2026-10-14 P2: 真实测试 URL 连通性
   * 后端: POST /api/v1/cameras/test-connection
   * 流程: Hub → Worker HTTP POST /api/v1/streams/probe/connect → TCP connect 测试
   * 优点: 真实测 (不会改 online 状态, 仅返回 success/latency)
   * @param url      视频流 URL (RTSP/HTTP)
   * @param timeoutMs 超时毫秒 (默认 3000)
   * @param workerId 可选: 指定 worker, 不指定则后端选负载最低
   */
  testConn: async (
    url: string,
    timeoutMs: number = 3000,
    workerId?: string
  ): Promise<{
    success: boolean
    message: string
    latency?: number
    error?: string
  }> => {
    const { data } = await client.post('/cameras/test-connection', {
      url,
      timeout_ms: timeoutMs,
      worker_id: workerId || undefined,
    })
    return data
  },
}
