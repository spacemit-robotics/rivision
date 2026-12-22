/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/search.ts
 * @Brief     :    Search & RAG API — text / image / video / behaviour
 *                 search, AI semantic search, and the agent chat end-
 *                 point. The biggest API module in the SPA.
 *------------------------------------------------------------------------------
 */
import { request } from '../client'
import type {
  ParsedIntent,
  SearchResult,
  SearchHistory,
  SearchStats,
  PaginatedResult,
} from '@/types'
import { SEARCH_PATHS } from '../paths'

// 智能搜索请求参数
export interface SmartSearchParams {
  query: string
  cameraIds?: string[]
  timeStart?: number
  timeEnd?: number
  topK?: number
  /** ★ New-A FIX: 增量分页偏移量，loadMore 时传入已加载数量 */
  offset?: number
  enableVlmRerank?: boolean
  intent?: ParsedIntent
  /** 当后端无法从 token 中解析 user 时提供，作为查询历史/统计的回退标识 */
  userId?: string
  /** ★ New-B FIX: 类型过滤改为数组（与 Hub ParsedIntent.object_types 对齐） */
  objectTypes?: string[]
  /** 区域过滤 */
  area?: string
}

// 智能搜索响应
export interface SmartSearchResponse {
  results: SearchResult[]
  total: number
  intent?: ParsedIntent
  sessionId?: string
  nodesQueried?: number
  nodesSucceeded?: number
  vlmRerank?: boolean
  searchTimeMs?: number
}

// 搜索历史参数
export interface SearchHistoryParams {
  page?: number
  pageSize?: number
  userId?: string
}

// 轨迹参数
export interface TrajectoryParams {
  targetId: string
  startTime?: number
  endTime?: number
}

// 今日统计
export interface TodayStats {
  // P0-FIX: 修正字段名（后端 today_count → 前端 searches）
  searches: number
  avgResponseTime: number
  topQueries: Array<{ query: string; count: number }>
}

// 文件转 base64
const fileToBase64 = (file: File): Promise<string> => {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(reader.result as string)
    reader.onerror = reject
    reader.readAsDataURL(file)
  })
}

// 规范化搜索结果
// P0-B5 FIX: 补全 result, description, class_name 等后端返回字段
const normalizeSearchResult = (r: any): SearchResult => {
  // ★ B2 FIX: 从 class_name 推断 type，让 getResultIcon 显示正确的图标
  const rawType = r.type ?? inferTypeFromClassName(r.class_name)

  // ★ P0 FIX (2026-09-04, bug #search-no-thumbnails):
  //   Worker 返回的 thumbnail_url 是本地绝对路径 (如 /var/lib/vision-taskd/alarms/...),
  //   浏览器无法直接加载。与 alerts.ts 的 transformAlert 保持一致,
  //   将本地路径转换为 Hub 代理 URL: /api/v1/search/thumbnail/:camera_id/:detection_id
  //
  // ★ P0 UPDATE (2026-09-08): Hub 端 worker_client.go 已经统一做了 thumbnail_url 重写,
  //   这里保留作为"前端安全网" — 即便 Hub 重写遗漏也能正常显示.
  const rawThumbnailUrl = r.thumbnail_url ?? r.thumbnail ?? ''
  const detectionId = r.detection_id || r.id || ''
  const thumbnailUrl = rawThumbnailUrl.startsWith('/var/') && r.camera_id && detectionId
    ? `/api/v1/search/thumbnail/${encodeURIComponent(r.camera_id)}/${encodeURIComponent(detectionId)}`
    : rawThumbnailUrl

  // ★ P2 FIX (2026-09-08, bug #empty-description-cards):
  //   对历史 VLM dropped 数据 (description=""), 用 rule_name + class_names 合成 fallback 描述,
  //   避免卡片显示空白. Worker 端 manager.go 已对新增数据写 fallback, 此处兜底历史数据.
  const rawDesc = r.description ?? r.result ?? ''
  const fallbackDesc = rawDesc || buildFallbackDescription(r)

  return {
    id: r.detection_id ?? r.id ?? '',
    cameraId: r.camera_id ?? '',
    cameraName: r.camera_name ?? '',
    location: r.location ?? r.camera_name ?? '',
    timestamp: r.timestamp ?? 0,
    duration: r.duration,
    thumbnailUrl,
    videoUrl: r.video_url ?? r.videoUrl ?? '',
    score: r.score ?? 0,
    tags: r.tags ?? [],
    detections: r.detections,
    trajectory: r.trajectory,
    node_id: r.node_id,
    recallPaths: r.search_paths ?? [],
    // P0-B5 新增字段
    result: fallbackDesc,
    description: fallbackDesc,
    // ★ P1 Hub DisplayTitle 优先
    displayTitle: r.display_title ?? r.displayTitle ?? '',
    class_name: r.class_name ?? '',
    class_zh_name: r.class_zh_name ?? '',
    // ★ P1 FIX (2026-09-08): Worker SQLite JOIN alerts.title → rule_name
    rule_name: r.rule_name ?? '',
    // ★ B2 FIX: type 字段
    type: rawType,
    text_score: r.text_score,
    image_score: r.image_score,
  }
}

// ★ P2 FIX (2026-09-08): 历史数据 description 为空时的 fallback 合成
// 优先级: rule_name > class_names[0] > class_zh_name > "检测告警"
function buildFallbackDescription(r: any): string {
  const ruleName = (r.rule_name ?? r.ruleName ?? '').toString().trim()
  const classZh = (r.class_zh_name ?? '').toString().trim()
  const classNames: string[] = Array.isArray(r.class_names) ? r.class_names : []
  const classHint = classZh || classNames.join('/')
  if (ruleName && classHint) return `[${ruleName}] ${classHint}`
  if (ruleName) return `[${ruleName}]`
  if (classHint) return classHint
  return '检测告警'
}

// ★ B2 FIX: 从 class_name 推断目标类型
function inferTypeFromClassName(className?: string): SearchResult['type'] | undefined {
  if (!className) return undefined
  const lower = className.toLowerCase()
  if (/person|pedestrian|cyclist|runner|walker/.test(lower)) return 'person'
  if (/car|truck|bus|bicycle|motorcycle|vehicle/.test(lower)) return 'vehicle'
  if (/dog|cat|bird|animal/.test(lower)) return 'animal'
  return 'object'
}

export const search = {
  // ============================================
  // 智能搜索
  // ============================================

  /**
   * 智能搜索 - 解析意图后分发到各节点
   * 后端: POST /api/v1/search/smart
   * 后端返回: { results, intent, session_id, nodes_queried, nodes_succeeded, vlm_rerank }
   */
  smartSearch(params: SmartSearchParams): Promise<SmartSearchResponse> {
    const userId = (params.userId)
      ?? (typeof window !== 'undefined' ? localStorage.getItem('user_id') : null)
      ?? 'anonymous'
    return request.post<any>(SEARCH_PATHS.smart, {
      query: params.query,
      camera_ids: params.cameraIds,
      time_start: params.timeStart,
      time_end: params.timeEnd,
      limit: params.topK ?? 50,
      // ★ New-A FIX: offset 增量分页
      offset: params.offset ?? 0,
      enable_vlm_rerank: params.enableVlmRerank ?? true,
      // ★ New-B FIX: objectTypes 改为数组（与 Hub ParsedIntent.object_types 对齐）
      object_types: params.objectTypes,
      area: params.area,
      user_id: userId,
    }).then((res: any) => {
      const data = res?.data ?? res
      return {
        results: (data?.results ?? []).map(normalizeSearchResult),
        total: data?.total ?? 0,
        intent: data?.intent ?? {},
        sessionId: data?.session_id,
        nodesQueried: data?.nodes_queried,
        nodesSucceeded: data?.nodes_succeeded,
        vlmRerank: data?.vlm_rerank,
        searchTimeMs: data?.search_time_ms,
      } as SmartSearchResponse
    })
  },

  /**
   * 文本搜索 - 旧版兼容
   * 后端: POST /api/v1/search/text
   */
  textSearch(params: SmartSearchParams): Promise<SmartSearchResponse> {
    return request.post<any>(SEARCH_PATHS.text, {
      query: params.query,
      camera_ids: params.cameraIds,
      time_start: params.timeStart,
      time_end: params.timeEnd,
      limit: params.topK ?? 50,
    }).then((res: any) => {
      const data = res?.data ?? res
      return {
        results: (data?.results ?? []).map(normalizeSearchResult),
        total: data?.total ?? 0,
        intent: data?.intent ?? {},
        searchTimeMs: data?.search_time_ms ?? 0,
      } as SmartSearchResponse
    })
  },

  /**
   * 回溯搜索 - 指定时间范围搜索历史视频
   * 后端: POST /api/v1/search/retrospective
   */
  retrospectiveSearch(params: SmartSearchParams): Promise<SmartSearchResponse> {
    return request.post<any>(SEARCH_PATHS.retrospective, {
      query: params.query,
      camera_ids: params.cameraIds,
      time_start: params.timeStart,
      time_end: params.timeEnd,
      limit: params.topK ?? 50,
    }).then((res: any) => {
      const data = res?.data ?? res
      const result: SmartSearchResponse = {
        results: (data?.results ?? []).map(normalizeSearchResult),
        total: data?.total ?? 0,
        intent: data?.intent ?? {},
        searchTimeMs: data?.search_time_ms ?? 0,
      }
      return result
    })
  },

  // ============================================
  // 意图解析
  // ============================================

  /**
   * 解析自然语言查询意图
   * 后端: POST /api/v1/search/parse
   * 后端返回: { intent, cleaned_query, confidence, original_query }
   */
  parseIntent(query: string): Promise<ParsedIntent> {
    return request.post<any>(SEARCH_PATHS.parse, { query })
      .then((res: any) => {
        const data = res?.data ?? res
        return data?.intent ?? data ?? {}
      })
  },

  // ============================================
  // 图像 / 混合搜索
  // ============================================

  /**
   * 以图搜图
   * P1-5-FIX: 优先使用 multipart/form-data 上传（减少 33% 体积）
   * 后端需支持 multipart/form-data（目前支持 base64 JSON，升级后自动切换）
   */
  async imageSearch(formData: FormData): Promise<SmartSearchResponse> {
    const file = formData.get('image') as File | null
    const additionalQuery = formData.get('query') as string | null
    // ★ B1 FIX: 从 FormData 提取过滤参数（cameraIds, timeStart, timeEnd）
    const cameraIdsParam = formData.get('camera_ids') as string | null
    const timeStartParam = formData.get('time_start') as string | null
    const timeEndParam = formData.get('time_end') as string | null

    try {
      const fd = new FormData()
      if (file) fd.append('image', file)
      if (additionalQuery) fd.append('query', additionalQuery)
      fd.append('top_k', '50')
      if (cameraIdsParam) fd.append('camera_ids', cameraIdsParam)
      if (timeStartParam) fd.append('time_start', timeStartParam)
      if (timeEndParam) fd.append('time_end', timeEndParam)

      const res: any = await request.upload(SEARCH_PATHS.image, fd)
      const data = res?.data ?? res
      const result: SmartSearchResponse = {
        results: (data?.results ?? []).map(normalizeSearchResult),
        total: data?.total ?? 0,
        intent: data?.intent ?? {},
        searchTimeMs: data?.search_time_ms ?? 0,
      }
      return result
    } catch {
      let imageBase64 = ''
      if (file) imageBase64 = await fileToBase64(file)
      const res = await request.post<any>(SEARCH_PATHS.image, {
        image_base64: imageBase64,
        image_id: file?.name ?? '',
        query: additionalQuery ?? '',
        top_k: 50,
        // ★ B1 FIX: fallback 也携带过滤参数
        camera_ids: cameraIdsParam ? [cameraIdsParam] : undefined,
        time_start: timeStartParam ? parseInt(timeStartParam) : undefined,
        time_end: timeEndParam ? parseInt(timeEndParam) : undefined,
      })
      const respData = res?.data ?? res
      const fallbackResult: SmartSearchResponse = {
        results: (respData?.results ?? []).map(normalizeSearchResult),
        total: respData?.total ?? 0,
        intent: respData?.intent ?? {},
        searchTimeMs: respData?.search_time_ms ?? 0,
      }
      return fallbackResult
    }
  },

  /**
   * 混合搜索 (文本 + 图像)
   * P1-5-FIX: 同样优先使用 multipart
   */
  async hybridSearch(formData: FormData): Promise<SmartSearchResponse> {
    const file = formData.get('image') as File | null
    const q = formData.get('query') as string | null

    try {
      const fd = new FormData()
      if (file) fd.append('image', file)
      if (q) fd.append('query', q)
      fd.append('top_k', '50')

      const res: any = await request.upload(SEARCH_PATHS.hybrid, fd)
      const respData = res?.data ?? res
      const okResult: SmartSearchResponse = {
        results: (respData?.results ?? []).map(normalizeSearchResult),
        total: respData?.total ?? 0,
        intent: respData?.intent ?? {},
        searchTimeMs: respData?.search_time_ms ?? 0,
      }
      return okResult
    } catch {
      let imageBase64 = ''
      if (file) imageBase64 = await fileToBase64(file)
      const res = await request.post<any>(SEARCH_PATHS.hybrid, {
        image_base64: imageBase64,
        query: q ?? '',
        top_k: 50,
      })
      const fbData = res?.data ?? res
      const fbResult: SmartSearchResponse = {
        results: (fbData?.results ?? []).map(normalizeSearchResult),
        total: fbData?.total ?? 0,
        intent: fbData?.intent ?? {},
        searchTimeMs: fbData?.search_time_ms ?? 0,
      }
      return fbResult
    }
  },

  // ============================================
  // 轨迹追踪
  // ============================================

  /**
   * 获取目标轨迹
   * 后端: GET /api/v1/search/tracklet/{id}
   */
  getTrajectory(params: TrajectoryParams): Promise<{
    trackletId: string
    points: SearchResult[]
    total: number
    searchTimeMs: number
  }> {
    return request.get<any>(SEARCH_PATHS.tracklet(params.targetId), {
      params: {
        start_time: params.startTime,
        end_time: params.endTime,
      },
    }).then((res: any) => {
      const data = res?.data ?? res
      const points = (data?.points ?? data?.tracklet ?? data?.results ?? []).map(normalizeSearchResult)
      return {
        trackletId: data?.tracklet_id ?? data?.trackletId ?? params.targetId,
        points,
        total: data?.total ?? points.length,
        searchTimeMs: data?.search_time_ms ?? 0,
      }
    })
  },

  /**
   * 批量轨迹查询
   * 后端: POST /api/v1/search/tracklet/batch
   */
  batchTracklet(targetIds: string[]): Promise<any> {
    return request.post<any>(SEARCH_PATHS.trackletBatch, {
      tracklet_ids: targetIds,
    })
  },

  // ============================================
  // 搜索历史
  // ============================================

  /**
   * 获取搜索历史
   * 后端: GET /api/v1/search/history
   *
   * ★ FIX: 后端实际返回 {success:true, data:{items, total, page}}。
   * 客户端拦截器已对 success+data 形态自动解包，但仍保留扁平 / 嵌套 / 兜底三种兼容。
   */
  getHistory(params?: SearchHistoryParams): Promise<PaginatedResult<SearchHistory>> {
    return request.get<any>(SEARCH_PATHS.history, {
      params: {
        page: params?.page ?? 1,
        page_size: params?.pageSize ?? 20,
        user_id: params?.userId,
      },
    }).then((res: any) => {
      // 形态 1：拦截器已解包 → res 直接是 {items, total, page}
      // 形态 2：未解包 → res = { success, data: {items, total, page} }
      // 形态 3：响应异常 → res 是 {items: [], total: 0}
      let payload: any = res
      if (
        payload &&
        payload.data &&
        !Array.isArray(payload.data) &&
        typeof payload.data === 'object' &&
        ('items' in payload.data || 'total' in payload.data)
      ) {
        payload = payload.data
      }
      const items = Array.isArray(payload?.items) ? payload.items : []
      const total = typeof payload?.total === 'number' ? payload.total : items.length
      const page = typeof payload?.page === 'number' ? payload.page : (params?.page ?? 1)
      const pageSize = typeof payload?.page_size === 'number'
        ? payload.page_size
        : (params?.pageSize ?? 20)
      return {
        items: items as SearchHistory[],
        total,
        page,
        pageSize,
      }
    })
  },

  /**
   * 清除搜索历史
   * 后端: DELETE /api/v1/search/history
   */
  clearHistory(historyId?: string, userId?: string): Promise<any> {
    const body: any = {}
    if (historyId) body.history_id = historyId
    if (userId) body.user_id = userId
    // P0-FIX: 后端 DELETE + body 不被支持，改用 POST /api/v1/search/history/clear
    return request.post<any>(SEARCH_PATHS.history + '/clear', body)
  },

  // ============================================
  // 反馈
  // ============================================

  /**
   * 提交搜索结果反馈
   * 后端: POST /api/v1/search/feedback
   */
  feedback(params: {
    resultId: string
    helpful: boolean
    comment?: string
  }): Promise<any> {
    return request.post<any>(SEARCH_PATHS.feedback, {
      result_id: params.resultId,
      helpful: params.helpful,
      comment: params.comment,
    })
  },

  // ============================================
  // 统计
  // ============================================

  /**
   * 获取搜索统计
   * 后端: GET /api/v1/search/stats
   */
  getStats(): Promise<SearchStats> {
    return request.get<SearchStats>(SEARCH_PATHS.stats)
  },

  /**
   * 获取今日统计
   * 后端: GET /api/v1/search/today-stats
   */
  getTodayStats(): Promise<TodayStats> {
    return request.get<any>(SEARCH_PATHS.todayStats).then((res: any) => {
      // 后端返回 snake_case，前端用 camelCase
      const data = res?.data ?? res
      return {
        searches: data?.today_count ?? 0,
        avgResponseTime: data?.avg_search_time_ms ?? 0,
        topQueries: (data?.top_queries ?? []).map((q: any) => ({
          query: q.query,
          count: q.count,
        })),
      }
    })
  },

  // ============================================
  // RAG 问答
  // ============================================

  /**
   * RAG 智能问答
   * 后端: POST /api/v1/search/rag
   * @param query 问句
   * @param cameraIds 可选摄像头范围
   * @param sessionId 可选会话 ID（用于多轮对话上下文）
   */
  ragQuery(query: string, cameraIds?: string[], sessionId?: string): Promise<{
    answer: string
    sources: Array<{ type: string; content: string; relevance?: number }>
    intent: ParsedIntent
    metadata: any
    // ★ W1 FIX: Hub 返回的 session_id（用于多轮对话）
    session_id?: string
    // 2026-08-12: LLM 摘要数据
    summary?: {
      timeline: string
      stats: Record<string, number>
      highlights: string[]
      advice: string
    }
    // ★ P0 FIX (2026-09-04): 透传 results 数组供 HomeView 渲染 events
    // /search/rag 现在与 /search/smart 契约一致, 都返回 results 数组 + total 数量
    results?: SearchResult[]
    total?: number
    latency_ms?: number
  }> {
    const body: Record<string, any> = { query }
    if (cameraIds) body.camera_ids = cameraIds
    // P0-FIX: 传递 session_id 支持多轮对话
    if (sessionId) body.session_id = sessionId
    return request.post<any>(SEARCH_PATHS.rag, body).then((res: any) => {
      const data = res?.data ?? res
      return {
        answer: data?.answer ?? '',
        sources: data?.sources ?? [],
        intent: data?.intent ?? {},
        metadata: data?.metadata ?? {},
        // ★ W1 FIX: Hub 返回的 session_id
        session_id: data?.session_id,
        // 2026-08-12: LLM 摘要数据
        summary: data?.summary,
        // ★ P0 FIX (2026-09-04): results 数组 - 复用 normalizeSearchResult
        // /search/rag 现在复用 FederatedSearchResponse 序列化, 与 /search/smart 一致
        // 直接用 normalizeSearchResult 把后端 UnifiedResult 转为前端 SearchResult
        results: (data?.results ?? []).map(normalizeSearchResult),
        total: data?.total ?? 0,
        latency_ms: data?.latency_ms ?? 0,
      }
    })
  },

  // ============================================
  // 迭代式搜索
  // ============================================

  /**
   * 创建搜索会话（用于迭代优化）
   * 后端: POST /api/v1/search/session
   */
  createSession(query: string, intent?: ParsedIntent): Promise<{ sessionId: string }> {
    return request.post<any>(SEARCH_PATHS.session, {
      query,
      intent,
    }).then((res: any) => {
      const data = res?.data ?? res
      return {
        sessionId: data?.session_id ?? data?.sessionId ?? '',
      }
    })
  },

  /**
   * 获取搜索会话状态
   * 后端: GET /api/v1/search/session/{sessionId}
   */
  getSession(sessionId: string): Promise<any> {
    return request.get<any>(SEARCH_PATHS.sessionById(sessionId))
  },

  /**
   * 查找相关目标
   * 后端: POST /api/v1/search/find-related
   */
  findRelated(targetId: string, timeWindow?: number): Promise<any> {
    return request.post<any>(SEARCH_PATHS.findRelated, {
      target_id: targetId,
      time_window: timeWindow,
    })
  },

  // P0-FIX: 联邦视频预览（±5s 片段）
  // ★ P0-B10: Worker 现在返回扁平字段（preview_url/thumbnail_url/clip_*/duration_sec）
  // 兼容旧的嵌套字段（playback.stream_url 等）作为 fallback
  getVideoPreview(detectionId: string): Promise<{
    preview_url: string
    clip_start: number
    clip_end: number
    thumbnail_url: string
    duration_sec: number
    error?: string
    fallback?: boolean
  }> {
    return request.get<any>(SEARCH_PATHS.videoPreview(detectionId)).then((res: any) => {
      const data = res?.data ?? res
      // 优先扁平字段，回退嵌套结构
      const previewUrl = data?.preview_url
        ?? data?.playback?.stream_url
        ?? ''
      const clipStart = data?.clip_start
        ?? data?.playback?.start_ts
        ?? 0
      const clipEnd = data?.clip_end
        ?? data?.playback?.end_ts
        ?? 0
      const thumbnailUrl = data?.thumbnail_url ?? ''
      const durationSec = data?.duration_sec
        ?? (data?.playback?.duration_ms ? data.playback.duration_ms / 1000 : 10)
      return {
        preview_url: previewUrl,
        clip_start: clipStart,
        clip_end: clipEnd,
        thumbnail_url: thumbnailUrl,
        duration_sec: durationSec,
        error: data?.error,
        fallback: data?.fallback ?? false,
      }
    })
  },

  /**
   * 跨摄像头轨迹追踪
   * 后端: POST /api/v1/search/cross-camera
   * FIX: Hub 读 detection_id，前端也发送 detection_id 兼容
   */
  crossCameraTrack(params: {
    target_id: string
    start_time?: number
    end_time?: number
    camera_ids?: string[]
  }): Promise<{
    tracklets: Array<{
      camera_id: string
      camera_name: string
      timestamp: number
      thumbnail_url: string
      score: number
    }>
    total: number
    search_time_ms: number
  }> {
    // 发送 detection_id（Hub 期望的字段名）
    return request.post(SEARCH_PATHS.crossCamera, {
      detection_id: params.target_id,
      start_time: params.start_time,
      end_time: params.end_time,
      camera_ids: params.camera_ids,
    }).then((res: any) => {
      const data = res?.data ?? res
      return {
        tracklets: data?.tracklets ?? [],
        total: data?.total ?? 0,
        search_time_ms: data?.search_time_ms ?? 0,
      }
    })
  },

  /**
   * 相似目标搜索
   * 后端: POST /api/v1/search/similar
   * FIX: Hub 读 image_id，前端发送 image_id
   */
  similarSearch(params: {
    target_id: string
    top_k?: number
    threshold?: number
  }): Promise<SmartSearchResponse> {
    return request.post(SEARCH_PATHS.similar, {
      image_id: params.target_id,
      top_k: params.top_k,
      threshold: params.threshold,
    }).then((res: any) => {
      const data = res?.data ?? res
      return {
        results: (data?.results ?? []).map(normalizeSearchResult),
        total: data?.total ?? 0,
        searchTimeMs: data?.search_time_ms ?? 0,
      }
    })
  },

  /**
   * 行为分析搜索
   * 后端: POST /api/v1/search/behavior
   * FIX: Hub 读 behavior，前端发送 behavior（兼容 behavior_type 别名）
   */
  behaviorSearch(params: {
    behavior_type: string
    camera_ids?: string[]
    start_time?: number
    end_time?: number
    top_k?: number
  }): Promise<SmartSearchResponse> {
    return request.post(SEARCH_PATHS.behavior, {
      behavior: params.behavior_type,       // Hub 期望的字段名
      behavior_type: params.behavior_type,  // Hub 兼容旧字段（双重保险）
      camera_ids: params.camera_ids,
      start_time: params.start_time,
      end_time: params.end_time,
      top_k: params.top_k,
    }).then((res: any) => {
      const data = res?.data ?? res
      return {
        results: (data?.results ?? []).map(normalizeSearchResult),
        total: data?.total ?? 0,
        searchTimeMs: data?.search_time_ms ?? 0,
      }
    })
  },

  /**
   * 缺席检测（员工/VIP）
   * 后端: POST /api/v1/search/absence
   * FIX: Hub 读 entity_type，前端发送 entity_type（兼容 library 别名）
   */
  absenceSearch(params: {
    library: string
    start_time: number
    end_time: number
    camera_ids?: string[]
    /** 必填：要从 feature-library 拿到的 entity_ids（Hub 新行为必需） */
    entity_ids?: string[]
  }): Promise<{
    absent_entities: Array<{
      entity_id: string
      name: string
      library: string
      was_seen?: boolean
      seen_cameras?: string[]
      missing_cameras?: string[]
      /** ★ P1-B16 v2: Hub 在 entity_ids 缺失时返回的错误结构 */
      error?: 'entity_ids_required' | string
      message?: string
    }>
    total: number
  }> {
    return request.post(SEARCH_PATHS.absence, {
      entity_type: params.library,    // Hub 期望的字段名
      library: params.library,         // Hub 兼容旧字段（双重保险）
      start_time: params.start_time,
      end_time: params.end_time,
      camera_ids: params.camera_ids,
      entity_ids: params.entity_ids,   // ★ P1-B16 v2: 新行为必需字段
    }).then((res: any) => {
      const data = res?.data ?? res
      return {
        absent_entities: data?.absent_entities ?? data?.results ?? [],
        total: data?.total ?? 0,
      }
    })
  },
}

export const searchApi = search
export default search
