/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/alerts.ts
 * @Brief     :    Alert API — list / ack / resolve / stats / AI search.
 *                 All responses are normalised through `transformAlert` so
 *                 callers only see the camelCase `Alert` shape.
 *
 * @Field Adapter
 *   Backend Hub serialises alerts in snake_case + sometimes returns either
 *   `data` or `items` as the array key. `transformAlert` collapses both
 *   conventions and survives surprising fields like `type` (used as title
 *   fallback) and `metadata` (mapped to `data`).
 *
 * @Time Range Required
 *   Hub /api/v1/alerts demands time_start AND time_end or it 400s. The
 *   helpers here default to a 24h window when callers omit them.
 *------------------------------------------------------------------------------
 */
import { request } from '../client'
import type { Alert, AlertLevel, AlertStatus, PaginatedResult } from '@/types'
import { ALERT_PATHS } from '../paths'

export interface AlertParams {
  page?: number
  pageSize?: number
  level?: AlertLevel
  status?: AlertStatus
  cameraId?: string
  keyword?: string  // P0-FIX: 高级过滤 — 关键字全文搜索
  startTime?: number
  endTime?: number
}

// 后端 Alert 响应格式 (snake_case)
interface BackendAlert {
  id: string
  alarm_id?: string       // P0-2 FIX: vision-taskd 业务幂等键
  type: string            // 前端映射: title
  level: string
  status: string
  camera_id?: string      // 前端映射: cameraId
  node_id?: string        // 前端映射: workerId
  message: string         // VLM 富化描述
  timestamp: number       // 前端映射: createdAt (Unix ms)
  created_at?: number    // 备用字段
  acked_at?: number      // 前端映射: acknowledgedAt
  acked_by?: string      // 前端映射: acknowledgedBy
  resolved_at?: number   // 前端映射: resolvedAt
  // P3-FIX: 后端 storage.Alert 序列化字段名为 `thumbnail`，不是 `thumbnail_url`
  // 同时保留 `thumbnail_url` 兼容老 worker 报告的字段
  thumbnail?: string      // P3: 实际后端返回字段
  thumbnail_url?: string // 前端映射: thumbnailUrl (兼容字段)
  metadata?: Record<string, any>  // 前端映射: data
  // 扩展字段 (可能存在但 alertToJson 未返回)
  title?: string
  camera_name?: string    // 前端映射: cameraName
  rule_name?: string     // 前端映射: ruleName
  rule_id?: string       // 前端映射: ruleId
  confidence?: number
}

// 将后端 Alert 格式转换为前端格式
export function transformAlert(raw: BackendAlert): Alert {
  // 优先使用 title，否则用 type 作为标题
  const title = raw.title || raw.type || '未知告警'
  // 统一时间戳处理
  // P2-FIX: 后端 storage.Alert.Timestamp 是 Unix 秒，前端 Date() 需要毫秒
  // 检测：如果时间戳小于 10^10（大约 2001 年），认为是秒级时间戳
  const rawTimestamp = raw.timestamp || raw.created_at || Date.now()
  const timestamp = rawTimestamp < 1e10 ? rawTimestamp * 1000 : rawTimestamp
  const createdAt = new Date(timestamp).toISOString()

  // FIX: 从后端读取 video_url，fallback 到 /alerts/{id}/video 路径
  const rawVideoUrl = (raw as any).video_url
  const computedVideoUrl = rawVideoUrl
    ? rawVideoUrl
    : raw.id ? `/api/v1/alerts/${raw.id}/video` : undefined

  // P3-FIX: 后端实际字段是 `thumbnail`，兼容老版本 `thumbnail_url`
  const thumbnailPath = raw.thumbnail || raw.thumbnail_url

  return {
    id: raw.id,
    alarmId: raw.alarm_id,
    level: raw.level as AlertLevel,
    title,
    message: raw.message,
    vlmDescription: raw.message, // P2-3 FIX: message 就是 VLM 富化描述
    cameraId: raw.camera_id,
    cameraName: raw.camera_name,
    workerId: raw.node_id,
    ruleId: raw.rule_id,
    ruleName: raw.rule_name,
    data: raw.metadata,
    // P3-FIX: worker 本地路径如 /var/lib/vision-taskd/.../alarm.jpg 不是 HTTP URL
    // 直接使用会让浏览器无法加载。这里构造 Hub 代理 URL：
    //   /api/v1/alerts/:id/thumbnail  → Hub 从 worker 拉取图片转发给浏览器
    // 当 thumbnail 为空时，前端 v-if 跳过渲染，显示 ⚠️ 图标
    thumbnailUrl: thumbnailPath
      ? `/api/v1/alerts/${raw.id}/thumbnail`
      : undefined,
    videoUrl: computedVideoUrl,
    status: raw.status as AlertStatus,
    confidence: raw.confidence,
    acknowledgedBy: raw.acked_by,
    acknowledgedAt: raw.acked_at ? new Date(raw.acked_at).toISOString() : undefined,
    resolvedAt: raw.resolved_at ? new Date(raw.resolved_at).toISOString() : undefined,
    createdAt,
  }
}

export const alertsApi = {
  // ============================================
  // 告警列表
  // ============================================

  /**
   * 获取告警列表
   */
  getAlerts(params?: AlertParams): Promise<PaginatedResult<Alert>> {
    const pageSize = params?.pageSize ?? 50
    const page = params?.page ?? 1
    const offset = (page - 1) * pageSize

    // P0-FIX: 后端 time_start/time_end 是必填, 不传返回 400
    return request.get<any>(ALERT_PATHS.list, {
      params: {
        limit: pageSize,
        offset: offset,
        level: params?.level,
        status: params?.status,
        camera_id: params?.cameraId,
        keyword: params?.keyword,  // P0-FIX: 高级过滤
        time_start: params?.startTime ?? 0,
        time_end: params?.endTime ?? Date.now(),
      },
    }).then((res: any) => {
      // 后端返回 { data: [...], total: N } 或 { items: [...], total: N }
      const items: BackendAlert[] = res?.data || res?.items || []
      return {
        items: items.map(transformAlert),
        total: res?.total || items.length || 0,
        page: page,
        pageSize: pageSize,
      }
    })
  },

  /**
   * 获取未处理的告警 (后端: 使用 /api/v1/alerts?status=pending)
   * P0-FIX: 后端 time_start/time_end 必填, 不传会 400
   */
  getUnresolvedAlerts(): Promise<Alert[]> {
    const now = Date.now()
    return request.get<{ data: Alert[] } | { items: Alert[] } | PaginatedResult<Alert>>(
      ALERT_PATHS.list,
      {
        params: {
          status: 'pending',
          limit: 100,
          time_start: 0,
          time_end: now,
        },
      }
    ).then((res: any) => {
      const items: BackendAlert[] =
        res?.data || res?.items || []
      return items.map(transformAlert)
    })
  },

  /**
   * 获取告警详情
   */
  getAlert(id: string): Promise<Alert> {
    return request.get<{ data: Alert } | Alert>(ALERT_PATHS.byId(id)).then((res: any) =>
      transformAlert((res?.data || res) as BackendAlert)
    )
  },

  // ============================================
  // 告警操作
  // ============================================

  /**
   * 确认告警 (后端: PUT /api/v1/alerts/:id/ack)
   */
  acknowledgeAlert(id: string): Promise<void> {
    return request.put(ALERT_PATHS.ack(id))
  },

  /**
   * 批量确认告警 (后端: POST /api/v1/alerts/batch/ack)
   */
  acknowledgeAlerts(ids: string[]): Promise<{ total: number; acknowledged: number }> {
    return request.post(ALERT_PATHS.ackBatch, { ids })
  },

  /**
   * 处理告警 (后端: PUT /api/v1/alerts/:id/resolve)
   */
  resolveAlert(id: string, comment?: string): Promise<void> {
    return request.put(ALERT_PATHS.resolve(id), { resolution: comment })
  },

  /**
   * 批量处理告警 (通过循环调用单个接口实现)
   */
  resolveAlerts(ids: string[], comment?: string): Promise<void> {
    return Promise.all(ids.map((id) => this.resolveAlert(id, comment))).then(() => undefined)
  },

  /**
   * 更新告警状态
   * 后端无独立端点，前端使用 acknowledge/resolve 代替
   */
  updateAlertStatus(id: string, status: AlertStatus): Promise<void> {
    if (status === 'acknowledged') {
      return this.acknowledgeAlert(id)
    } else if (status === 'resolved') {
      return this.resolveAlert(id)
    } else if (status === 'processing') {
      // processing 状态暂不支持，标记为 acknowledged 作为替代
      console.warn('processing 状态暂不支持，使用 acknowledged 代替')
      return this.acknowledgeAlert(id)
    }
    return Promise.resolve()
  },

  // ============================================
  // 告警统计
  // ============================================

  /**
   * 获取告警统计
   */
  getAlertStats(): Promise<{
    total: number
    unresolved: number
    today: number
    byLevel: Record<AlertLevel, number>
    byStatus: Record<AlertStatus, number>
  }> {
    return request.get(ALERT_PATHS.stats)
  },

  /**
   * 获取告警趋势
   */
  getAlertTrend(days: number = 7): Promise<Array<{
    date: string
    count: number
  }>> {
    return request.get(ALERT_PATHS.trend, {
      params: { days },
    })
  },

  // ============================================
  // 告警订阅 (WebSocket)
  // ============================================

  /**
   * 订阅告警推送
   */
  subscribeAlerts(): void {
    // 通过 WebSocket 订阅，由 wsStore 管理
  },
}
