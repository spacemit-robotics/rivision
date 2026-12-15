/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    constants/index.ts
 * @Brief     :    Process-wide constants — env-derived endpoints, app
 *                 metadata, fixed UI labels. Overrides come from Vite
 *                 env vars (VITE_API_BASE_URL, VITE_WS_URL, ...).
 *------------------------------------------------------------------------------
 */
// API 常量
export const API_BASE_URL = import.meta.env.VITE_API_BASE_URL || 'http://localhost:8080'
// P0-FIX: Hub 后端实际只提供 /ws/events 端点（见 WebSocketController.h:52,65）
// /ws/stream 路径不存在，会导致所有 WS 事件推送失败
export const WS_URL = import.meta.env.VITE_WS_URL || `ws://${window.location.host}/ws/events`

// 应用常量
export const APP_NAME = 'RiVision V2'
export const APP_VERSION = '2.0.0'

// 分页默认值
export const DEFAULT_PAGE_SIZE = 20
export const PAGE_SIZE_OPTIONS = [10, 20, 50, 100]

// 搜索常量
export const MAX_QUERY_LENGTH = 500
export const MAX_HISTORY_SIZE = 20
export const SEARCH_DEBOUNCE_DELAY = 300

// 视频常量
export const VIDEO_QUALITY_OPTIONS = [
  { label: '流畅', value: 'low' },
  { label: '标清', value: 'sd' },
  { label: '高清', value: 'hd' },
  { label: '超清', value: 'fhd' },
]

// 告警级别
export const ALERT_LEVELS = {
  info: { label: '信息', color: '#3b82f6' },
  warning: { label: '警告', color: '#f59e0b' },
  error: { label: '错误', color: '#ef4444' },
  critical: { label: '严重', color: '#dc2626' },
}

// 节点状态
export const NODE_STATUS = {
  online: { label: '在线', color: '#10b981' },
  degraded: { label: '降级', color: '#f59e0b' },
  offline: { label: '离线', color: '#64748b' },
}

// 模型状态
export const MODEL_STATUS = {
  loading: { label: '加载中', color: '#f59e0b' },
  loaded: { label: '已加载', color: '#10b981' },
  unloaded: { label: '未加载', color: '#64748b' },
  error: { label: '错误', color: '#ef4444' },
}

// 摄像头状态
export const CAMERA_STATUS = {
  online: { label: '在线', color: '#10b981' },
  offline: { label: '离线', color: '#64748b' },
  error: { label: '故障', color: '#ef4444' },
}
