/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/paths.ts
 * @Brief     :    Single source of truth for every backend HTTP path.
 *                 Static paths are string constants; parameterised paths
 *                 are builder functions. Any change to a backend route
 *                 MUST be reflected here before merging.
 *------------------------------------------------------------------------------
 */
/**
 * 后端 API 路径常量（单一事实源）
 *
 * 设计原则：
 *   1. 所有路径在此处集中维护，前端调用方不得硬编码 /api/v1/... 字符串
 *   2. 静态路径用字符串常量；带参数的路径用 builder 函数
 *   3. 修改路径只需改这里，IDE 自动全局检索引用
 *   4. 服务端路径变更后必须同步修改此处（PR review 必查项）
 *
 * 未来可演进为 OpenAPI 自动生成（openapi-typescript）。
 *
 * ★ 附录 A：端到端 API 路径表（与 Hub + Worker 实现一一对应）
 * --------------------------------------------------------------------
 * 路径                                       角色          实现位置
 * --------------------------------------------------------------------
 *
 * 搜索 Search（联邦）
 *   POST /api/v1/search/smart                  Hub          SearchController.h
 *   POST /api/v1/search/text                  Hub → Worker federated_search.h → /api/v1/search
 *   POST /api/v1/search/image                 Hub → Worker handleSearchImage（multipart/base64 JSON）
 *   POST /api/v1/search/hybrid                Hub → Worker /api/v1/search/hybrid
 *   POST /api/v1/search/retrospective        Hub
 *   POST /api/v1/search/parse                 Hub
 *   POST /api/v1/search/rag                   Hub（LLM）   session_id 持久化到 LRU（P2-B16）
 *   POST /api/v1/search/feedback             Hub
 *   GET  /api/v1/search/find-related/{id}     Hub
 *   GET  /api/v1/search/stats                 Hub
 *   GET  /api/v1/search/today-stats           Hub
 *   GET  /api/v1/search/history              Hub
 *   GET  /api/v1/search/session/{id}         Hub
 *   POST /api/v1/search/tracklet/batch       Hub
 *   GET  /api/v1/search/tracklet/{id}        Hub
 *   GET  /api/v1/search/video-preview/{id}    Hub → Worker /api/v1/search/video-preview/{id}
 *   POST /api/v1/search/cross-camera         Hub → Worker /api/v1/search/cross-camera
 *   POST /api/v1/search/similar               Hub → Worker /api/v1/search/hybrid
 *   POST /api/v1/search/behavior             Hub → Worker handleSearchText
 *   POST /api/v1/search/absence              Hub → Worker handleSearchAbsent
 *   POST /api/v1/search/event                Hub
 *   GET  /api/v1/search/timeline            Hub
 *
 * 推理 Inference
 *   POST /api/v1/inference/analyze            Hub → Worker handleVlmAnalyze
 *                                              image_base64|image|image_url 三种格式兼容（P2-B15）
 *   POST /api/v1/inference/chat (SSE)         Hub → Worker handleVlmChat
 *                                              prompt|messages|system_prompt 兼容（P0-B11）
 *   GET  /api/v1/inference/stats             Hub
 *   GET  /api/v1/inference/nodes            Hub
 *
 * YOLO
 *   POST /api/v1/yolo/detect                 Hub → Worker handleYoloDetect
 *   GET  /api/v1/yolo/status                 Hub
 *   GET  /api/v1/yolo/nodes                 Hub
 *
 * 摄像头 Cameras
 *   GET  /api/v1/cameras                     Hub          支持 limit/offset 分页（25 km）
 *   GET  /api/v1/cameras/{id}              Hub
 *   POST /api/v1/cameras                    Hub
 *   PATCH/PUT /api/v1/cameras/{id}        Hub
 *   DELETE /api/v1/cameras/{id}          Hub
 *   GET  /api/v1/cameras/{id}/stream      Hub
 *   POST /api/v1/cameras/{id}/test       Hub
 *   GET  /api/v1/cameras/{id}/snapshot   Hub
 *   GET  /api/v1/camera-groups            Hub
 *
 * 告警 Alerts
 *   GET    /api/v1/alerts                     Hub          支持 keyword/camera_id/level/status/limit/offset
 *   GET    /api/v1/alerts/{id}              Hub
 *   GET    /api/v1/alerts/{id}/video        Hub          ★ P2-B4: 新增的视频片段跳转路径
 *   PUT    /api/v1/alerts/{id}/ack          Hub
 *   PUT    /api/v1/alerts/{id}/resolve       Hub
 *   DELETE /api/v1/alerts/{id}            Hub
 *   POST   /api/v1/alerts/batch/ack          Hub
 *   POST   /api/v1/alerts/batch/resolve      Hub
 *   POST   /api/v1/alerts/batch/delete      Hub
 *   GET    /api/v1/alerts/stats            Hub          ★ Bug#1 修复：与前端一致
 *   GET    /api/v1/alerts/trend            Hub
 *
 * 节点 Nodes
 *   GET  /api/v1/nodes                     Hub
 *   GET  /api/v1/nodes/{id}              Hub
 *   GET  /api/v1/models/all              Hub          ★: Hub 补全
 *   ...（等等，详见 paths.ts 各自段）
 *
 * ★ 通用：此文档与所有 controller / router 实现一一对应
 *   当发现路径不一致时，修改本文件 + 同步修改对应的 controller 实现
 */

const V1 = '/api/v1'

// ============================================================================
// 搜索 / Search
// ============================================================================
export const SEARCH_PATHS = {
  smart:         `${V1}/search/smart`,
  text:          `${V1}/search/text`,
  image:         `${V1}/search/image`,
  hybrid:        `${V1}/search/hybrid`,
  retrospective: `${V1}/search/retrospective`,
  parse:         `${V1}/search/parse`,

  rag:           `${V1}/search/rag`,
  feedback:      `${V1}/search/feedback`,
  findRelated:   `${V1}/search/find-related`,

  // 统计
  stats:         `${V1}/search/stats`,
  todayStats:    `${V1}/search/today-stats`, // 后端约定：连字符

  // 历史
  history:       `${V1}/search/history`,

  // 会话
  session:       `${V1}/search/session`,
  sessionById:   (sessionId: string) =>
    `${V1}/search/session/${encodeURIComponent(sessionId)}`,

  // tracklet
  tracklet:      (id: string) =>
    `${V1}/search/tracklet/${encodeURIComponent(id)}`,
  trackletBatch: `${V1}/search/tracklet/batch`,

  // 视频预览（联邦）
  videoPreview: (id: string) =>
    `${V1}/search/video-preview/${encodeURIComponent(id)}`,

  // 人脸向量
  faceVector:    (id: string) =>
    `${V1}/search/faces/vector/${encodeURIComponent(id)}`,

  // 跨摄像头追踪
  crossCamera:   `${V1}/search/cross-camera`,
  // 相似目标搜索
  similar:       `${V1}/search/similar`,
  // 行为分析搜索
  behavior:      `${V1}/search/behavior`,
  // 缺席检测
  absence:       `${V1}/search/absence`,
  // 事件搜索
  event:         `${V1}/search/event`,
  // 时间线搜索
  timeline:      `${V1}/search/timeline`,
} as const

// ============================================================================
// 推理（VLM/YOLO）
// ============================================================================
export const INFERENCE_PATHS = {
  analyze:   `${V1}/inference/analyze`,         // VLM 图像分析
  chat:      `${V1}/inference/chat`,            // VLM 流式对话 (SSE)
  stats:     `${V1}/inference/stats`,
  nodes:     `${V1}/inference/nodes`,
  scene:     `${V1}/inference/scene`,           // 场景图节点推理
} as const

export const YOLO_PATHS = {
  detect:    `${V1}/yolo/detect`,
  status:    `${V1}/yolo/status`,
  health:    `${V1}/yolo/health`,
  nodes:     `${V1}/yolo/nodes`,
} as const

// ============================================================================
// 节点 / Nodes
// ============================================================================
export const NODE_PATHS = {
  list:    `${V1}/nodes`,
  byId:    (id: string) => `${V1}/nodes/${encodeURIComponent(id)}`,
  status:  (id: string) => `${V1}/nodes/${encodeURIComponent(id)}/status`,
  enable:  (id: string) => `${V1}/nodes/${encodeURIComponent(id)}/enable`,
  disable: (id: string) => `${V1}/nodes/${encodeURIComponent(id)}/disable`,
  restart: (id: string) => `${V1}/nodes/${encodeURIComponent(id)}/restart`,
  remove:  (id: string) => `${V1}/nodes/${encodeURIComponent(id)}`,
  stats:   `${V1}/nodes/stats`,
} as const

// ============================================================================
// 节点分组 / Node Groups
// ============================================================================
export const NODE_GROUP_PATHS = {
  list:        `${V1}/node-groups`,
  byId:        (id: string) => `${V1}/node-groups/${encodeURIComponent(id)}`,
  create:      `${V1}/node-groups`,
  update:      (id: string) => `${V1}/node-groups/${encodeURIComponent(id)}`,
  remove:      (id: string) => `${V1}/node-groups/${encodeURIComponent(id)}`,
  assignNodes: (groupId: string) =>
    `${V1}/node-groups/${encodeURIComponent(groupId)}/nodes`,
  removeNode:  (groupId: string, nodeId: string) =>
    `${V1}/node-groups/${encodeURIComponent(groupId)}/nodes/${encodeURIComponent(nodeId)}`,
  nodeGroup:   (nodeId: string) =>
    `${V1}/nodes/${encodeURIComponent(nodeId)}/group`,
} as const

// ============================================================================
// 摄像头 / Cameras
// ============================================================================
export const CAMERA_PATHS = {
  list:     `${V1}/cameras`,
  byId:     (id: string) => `${V1}/cameras/${encodeURIComponent(id)}`,
  create:   `${V1}/cameras`,
  update:   (id: string) => `${V1}/cameras/${encodeURIComponent(id)}`,
  remove:   (id: string) => `${V1}/cameras/${encodeURIComponent(id)}`,
  config:   (id: string) => `${V1}/cameras/${encodeURIComponent(id)}/config`,
  stream:   (id: string) => `${V1}/cameras/${encodeURIComponent(id)}/stream`,
  snapshot: (id: string) => `${V1}/cameras/${encodeURIComponent(id)}/snapshot`,
  testConn: `${V1}/cameras/test-connection`,
  test:     (id: string) => `${V1}/cameras/${encodeURIComponent(id)}/test`,
  assign:   (cameraId: string) =>
    `${V1}/cameras/${encodeURIComponent(cameraId)}/assign`,
  unassign: (cameraId: string) =>
    `${V1}/cameras/${encodeURIComponent(cameraId)}`,
  groups:   `${V1}/camera-groups`,
} as const

// ============================================================================
// 模型 / Models
// ============================================================================
export const MODEL_PATHS = {
  list:          `${V1}/models`,
  all:           `${V1}/models/all`,
  // 方案 C：后端 union admin + worker 视角，1 次 HTTP 完成
  discovered:    `${V1}/models/discovered`,
  resourceUsage: `${V1}/models/resource-usage`,
  stats:         `${V1}/models/stats`,
  byId:          (id: string) => `${V1}/models/${encodeURIComponent(id)}`,
  versions:      (modelId: string) =>
    `${V1}/models/${encodeURIComponent(modelId)}/versions`,
  switch:        (modelId: string) =>
    `${V1}/models/${encodeURIComponent(modelId)}/switch`,
  config:        (id: string) =>
    `${V1}/models/${encodeURIComponent(id)}/config`,
  assign:        (modelId: string) =>
    `${V1}/models/${encodeURIComponent(modelId)}/assign`,
  unassign:      (modelId: string, workerId: string) =>
    `${V1}/models/${encodeURIComponent(modelId)}/assign/${encodeURIComponent(workerId)}`,
  workers:       (modelId: string) =>
    `${V1}/models/${encodeURIComponent(modelId)}/workers`,
  load:          (id: string) =>
    `${V1}/models/${encodeURIComponent(id)}/load`,
  unload:        (id: string) =>
    `${V1}/models/${encodeURIComponent(id)}/unload`,
  reload:        (id: string) =>
    `${V1}/models/${encodeURIComponent(id)}/reload`,
  upload:        `${V1}/models/upload`,
} as const

// ============================================================================
// 规则 / Rules
// ============================================================================
export const RULE_PATHS = {
  list:    `${V1}/rules`,
  all:     `${V1}/rules/all`,
  byId:    (id: string) => `${V1}/rules/${encodeURIComponent(id)}`,
  create:  `${V1}/rules`,
  update:  (id: string) => `${V1}/rules/${encodeURIComponent(id)}`,
  remove:  (id: string) => `${V1}/rules/${encodeURIComponent(id)}`,
  enable:  (id: string) => `${V1}/rules/${encodeURIComponent(id)}/enable`,
  disable: (id: string) => `${V1}/rules/${encodeURIComponent(id)}/disable`,
  toggle:  (id: string, enabled: boolean) =>
    `${V1}/rules/${encodeURIComponent(id)}/${enabled ? 'enable' : 'disable'}`,
  test:    (id: string) => `${V1}/rules/${encodeURIComponent(id)}/test`,
  dryRun:  `${V1}/rules/dry-run`,
  stats:   (id: string) => `${V1}/rules/${encodeURIComponent(id)}/stats`,
} as const

// ============================================================================
// 告警 / Alerts
// ============================================================================
export const ALERT_PATHS = {
  list:    `${V1}/alerts`,
  byId:    (id: string) => `${V1}/alerts/${encodeURIComponent(id)}`,
  // ★ P2-B4: 新增告警视频片段跳转路径
  video:   (id: string) => `${V1}/alerts/${encodeURIComponent(id)}/video`,
  ack:     (id: string) => `${V1}/alerts/${encodeURIComponent(id)}/ack`,
  ackBatch:`${V1}/alerts/batch/ack`,
  resolve: (id: string) => `${V1}/alerts/${encodeURIComponent(id)}/resolve`,
  resolveBatch: `${V1}/alerts/batch/resolve`,
  deleteBatch:  `${V1}/alerts/batch/delete`,
  stats:   `${V1}/alerts/stats`,
  trend:   `${V1}/alerts/trend`,
} as const

// ============================================================================
// 分析 / Analytics
// ============================================================================
export const ANALYTICS_PATHS = {
  system:         `${V1}/analytics/system`,
  traffic:        `${V1}/analytics/traffic`,
  heatmap:        `${V1}/analytics/heatmap`,
  dwell:          `${V1}/analytics/dwell`,
  dwellRecords:   `${V1}/analytics/dwell/records`,
  zoneOccupancy:  `${V1}/analytics/zone/occupancy`,
  zoneCapacity:   `${V1}/analytics/zone/capacity`,
  export:         `${V1}/analytics/export`,
} as const

// ============================================================================
// OWL（GBS 网关）
// ============================================================================
export const OWL_PATHS = {
  serverInfo:    `${V1}/owl/server-info`,
  capabilities:  `${V1}/owl/capabilities`,
  health:        `${V1}/owl/health`,
  devices:       `${V1}/owl/devices`,
  deviceById:    (id: string) =>
    `${V1}/owl/devices/${encodeURIComponent(id)}`,
  deviceCatalog: (id: string) =>
    `${V1}/owl/devices/${encodeURIComponent(id)}/catalog`,
  channels:      `${V1}/owl/channels`,
  channelById:   (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}`,
  channelImport: (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/import`,
  importBatch:   `${V1}/owl/import-batch`,
  discover:      `${V1}/owl/discover`,
  play:          (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/play`,
  playRemote:    (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/play-remote`,
  stop:          (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/stop`,
  snapshot:      (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/snapshot`,
  snapshotUrl:   (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/snapshot-url`,
  ptz:           (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/ptz`,
  ptzStop:       (id: string) =>
    `${V1}/owl/channels/${encodeURIComponent(id)}/ptz/stop`,
} as const

// ============================================================================
// 系统 / System
// ============================================================================
export const SYSTEM_PATHS = {
  health:  `${V1}/system/health`,
  version: `${V1}/system/version`,
} as const

// ============================================================================
// 认证 / Auth
// ============================================================================
export const AUTH_PATHS = {
  login:         `${V1}/auth/login`,
  logout:        `${V1}/auth/logout`,
  me:            `${V1}/auth/me`,
  refresh:       `${V1}/auth/refresh`,
  changePassword:`${V1}/auth/change-password`,
} as const


// ============================================================================
// Agent (P3: SSE 流式聊天)
// ============================================================================
export const AGENT_PATHS = {
  chat:      `${V1}/agent/chat`,     // A1: 非流式对话
  stream:    `${V1}/agent/stream`,   // A2: SSE 流式对话 (P3: V2 主路径)
  mcpTools:  `${V1}/mcp/tools`,      // MCP 工具列表
} as const
