/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/system.ts
 * @Brief     :    System health & version probes — used by the app boot
 *                 banner and the HomeView dashboard tiles.
 *------------------------------------------------------------------------------
 */
import { request } from '../client'
import { SYSTEM_PATHS } from '../paths'

// 系统健康度响应 (P1)
export interface SystemHealth {
  status: 'healthy' | 'degraded' | 'warning' | 'critical'
  service: string
  version: string
  timestamp: number
  uptime_s: number
  health_score: number
  details: {
    nodes: {
      total: number
      online: number
      offline: number
    }
    uptime_s: number
    memory: {
      percent: number
      available: boolean
    }
    health_score: number
    status: string
    warnings: string[]
  }
}

// 系统版本信息
export interface SystemVersion {
  version: string
  language: string
  build_date: string
  git_commit: string
}

export const systemApi = {
  /**
   * 获取系统健康度 (P1: 首页统计卡片)
   */
  getHealth(): Promise<SystemHealth> {
    return request.get<any>(SYSTEM_PATHS.health).then((res: any) => ({
      status: res.status ?? 'healthy',
      service: res.service ?? 'rivision-hub',
      version: res.version ?? '2.0.0',
      timestamp: res.timestamp ?? Date.now(),
      uptime_s: res.uptime_s ?? 0,
      health_score: res.health_score ?? 100,
      details: {
        nodes: {
          total: res.details?.nodes?.total ?? 0,
          online: res.details?.nodes?.online ?? 0,
          offline: res.details?.nodes?.offline ?? 0,
        },
        uptime_s: res.details?.uptime_s ?? 0,
        memory: {
          percent: res.details?.memory?.percent ?? 0,
          available: res.details?.memory?.available ?? true,
        },
        health_score: res.details?.health_score ?? 100,
        status: res.details?.status ?? 'healthy',
        warnings: res.details?.warnings ?? [],
      },
    }))
  },

  /**
   * 获取系统版本信息
   */
  getVersion(): Promise<SystemVersion> {
    return request.get<SystemVersion>(SYSTEM_PATHS.version)
  },
}
