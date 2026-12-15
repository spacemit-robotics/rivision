/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/analytics.ts
 * @Brief     :    Analytics & BI API — system stats, traffic, heatmap,
 *                 dwell time, zone occupancy, and Excel report export.
 *------------------------------------------------------------------------------
 */
import { request } from '../client'
import { ANALYTICS_PATHS } from '../paths'

// 后端 Analytics 响应格式
export interface AnalyticsSystemResponse {
  nodes: {
    total: number
    healthy: number
    degraded: number
    total_streams: number
    total_events: number
    avg_cpu_percent: number
    avg_mem_percent: number
    avg_disk_percent: number
  }
  analytics: {
    total_events?: number
    total_searches?: number
    active_cameras?: number
    [key: string]: any
  }
  uptime_seconds: number
  version: string
}

export interface TrafficDataPoint {
  timestamp: number
  in_count: number
  out_count: number
  total_count: number
}

export interface HeatmapData {
  width: number
  height: number
  data: Array<{
    x: number
    y: number
    intensity: number
  }>
}

export interface DwellStats {
  avg_dwell_time: number
  max_dwell_time: number
  min_dwell_time: number
  total_visits: number
  zone_id: string
  camera_id: string
}

export interface ZoneOccupancy {
  current: number
  capacity: number
  percentage: number
  trend: 'up' | 'down' | 'stable'
}

export const analyticsApi = {
  // ============================================
  // 系统统计
  // ============================================

  /**
   * 获取系统统计 (后端 /api/v1/analytics/system)
   */
  getSystemStats(): Promise<AnalyticsSystemResponse> {
    return request.get<AnalyticsSystemResponse>(ANALYTICS_PATHS.system)
  },

  // ============================================
  // 流量统计
  // ============================================

  /**
   * 获取人员流量统计 (后端 /api/v1/analytics/traffic)
   */
  getTrafficStats(params: {
    cameraId?: string
    hours?: number
  }): Promise<TrafficDataPoint[]> {
    return request.get(ANALYTICS_PATHS.traffic, {
      params: {
        camera_id: params.cameraId,
        hours: params.hours ?? 24,
      },
    })
  },

  // ============================================
  // 热力图
  // ============================================

  /**
   * 获取热力图数据 (后端 /api/v1/analytics/heatmap)
   */
  getHeatmap(cameraId: string): Promise<HeatmapData> {
    return request.get(ANALYTICS_PATHS.heatmap, {
      params: { camera_id: cameraId },
    })
  },

  // ============================================
  // 停留分析
  // ============================================

  /**
   * 获取停留统计数据 (后端 /api/v1/analytics/dwell)
   */
  getDwellStats(params: {
    cameraId?: string
    zoneId?: string
    startTime?: number
    endTime?: number
  }): Promise<DwellStats> {
    return request.get(ANALYTICS_PATHS.dwell, {
      params: {
        camera_id: params.cameraId,
        zone_id: params.zoneId,
        start_time: params.startTime,
        end_time: params.endTime,
      },
    })
  },

  /**
   * 获取停留记录 (后端 /api/v1/analytics/dwell/records)
   */
  getDwellRecords(params: {
    cameraId?: string
    limit?: number
  }): Promise<{
    records: Array<{
      id: string
      camera_id: string
      zone_id: string
      dwell_time: number
      enter_time: number
      leave_time: number
    }>
    total: number
  }> {
    return request.get(ANALYTICS_PATHS.dwellRecords, {
      params: {
        camera_id: params.cameraId,
        limit: params.limit ?? 100,
      },
    })
  },

  // ============================================
  // 区域占用
  // ============================================

  /**
   * 获取区域占用率 (后端 /api/v1/analytics/zone/occupancy)
   */
  getZoneOccupancy(cameraId: string, zoneId: string): Promise<ZoneOccupancy> {
    return request.get(ANALYTICS_PATHS.zoneOccupancy, {
      params: { camera_id: cameraId, zone_id: zoneId },
    })
  },

  /**
   * 设置区域容量 (后端 PUT /api/v1/analytics/zone/capacity)
   */
  setZoneCapacity(cameraId: string, zoneId: string, capacity: number): Promise<void> {
    return request.put(ANALYTICS_PATHS.zoneCapacity, {
      camera_id: cameraId,
      zone_id: zoneId,
      capacity,
    })
  },

  // ============================================
  // 导出
  // ============================================

  /**
   * 导出统计数据 (后端 /api/v1/analytics/export)
   */
  /**
   * 导出搜索结果报告
   * ★ P1-B8: 扩展参数 — 包含 query/objectType/area/resultIds 完整搜索上下文
   */
  exportReport(params: {
    cameraId?: string
    /** 搜索关键词（包含在报告中） */
    query?: string
    /** 目标类型过滤 */
    objectType?: string
    /** 区域过滤 */
    area?: string
    /** 时间范围 */
    startTime: number
    endTime: number
    /** 结果 ID 列表（用于精确导出） */
    resultIds?: string[]
  }): Promise<void> {
    return request.download(
      ANALYTICS_PATHS.export,
      `analytics_report_${Date.now()}.xlsx`,
      {
        params: {
          camera_id: params.cameraId,
          query: params.query,
          object_type: params.objectType,
          area: params.area,
          result_ids: params.resultIds?.join(','),
          start_time: params.startTime,
          end_time: params.endTime,
        },
      }
    )
  },
}
