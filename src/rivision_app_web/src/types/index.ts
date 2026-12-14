/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types/index.ts
 * @Brief     :    Master type catalogue — every shared interface / enum /
 *                 type alias used across the SPA. Split into live.ts /
 *                 scene.ts as those namespaces grow.
 *------------------------------------------------------------------------------
 */
// ============================================
// 通用 API 响应类型
// ============================================

export interface ApiResponse<T = any> {
  code: number
  message?: string
  data: T
}

export interface PageResult<T = any> {
  items: T[]
  total: number
  page: number
  pageSize: number
}

// PaginatedResult 是 PageResult 的别名，保持向后兼容
export type PaginatedResult<T = any> = PageResult<T>

// ============================================
// 认证相关类型
// ============================================

export interface LoginRequest {
  username: string
  password: string
}

export interface LoginResponse {
  token: string
  refreshToken: string
  user: UserInfo
}

export interface UserInfo {
  id: string
  username: string
  nickname?: string
  avatar?: string
  role: 'admin' | 'user' | 'viewer'
  permissions: string[]
}

// ============================================
// 摄像头类型
// ============================================

export interface Camera {
  id: string
  name: string
  location: string
  // ★ 统一分组: 摄像头所属分组 ID（后端 group_id，前端改名为 groupId）
  groupId?: string
  status: 'online' | 'offline' | 'error'
  workerId?: string
  streamUrl?: string
  snapshotUrl?: string
  createdAt: string
  updatedAt: string
  // ★ P0-FIX (2026-07-16): 添加 yolo/vlm 开关状态
  yoloEnabled?: boolean
  vlmEnabled?: boolean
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

export interface CameraGroup {
  id: string
  name: string
  cameras: Camera[]
}

// ============================================
// 节点类型
// ============================================

export type NodeType = 'hub' | 'worker'

export type NodeStatus = 'online' | 'degraded' | 'offline'

export interface Node {
  id: string
  name: string
  type: NodeType
  status: NodeStatus
  ip: string
  port: number
  cpuUsage: number
  memoryUsage: number
  gpuUsage?: number
  npuUsage?: number
  // 扩展字段 - SPEC 规定
  version?: string          // 版本: v1.2.3
  uptime?: number           // 运行时间 (秒)
  // ★ 优化: 兼容旧格式 ModelCapability[] 和新格式 NodeModelCapability[]
  models?: ModelCapability[] | NodeModelCapability[]
  cameraIds?: string[]      // 分配的摄像头 ID 列表
  cameraCount?: number      // 摄像头数量
  vectorCount?: number      // 向量库数量
  lastHeartbeat: string
  createdAt: string
  updatedAt: string
  // 节点所属分组（★ 统一分组：来自 node_groups API）
  group_id?: string
  group_name?: string
  // 后端扩展字段
  zlmHost?: string         // ZLM 流媒体地址
  zlmHttpPort?: number     // ZLM HTTP 端口
  zlmRtspPort?: number     // ZLM RTSP 端口
  owlUrl?: string          // Owl 服务地址
  connections?: number       // 连接数
  // 后端 metrics 对象
  metrics?: {
    cpu_percent: number
    mem_percent: number
    disk_percent: number
    load_1?: number
    active_streams: number
    cached_events: number
    uptime_sec?: number
    models?: any[]
  }
  // PD-1.6: NPU 使用率分解 (与后端 npu_usage_* 字段对应)
  npuBreakdown?: {
    npu_usage_percent: number
    npu_usage_loaded: number
    npu_usage_max_streams: number
    npu_usage_tops_used: number
    npu_usage_tops_budget: number
  }
  // PD-1: Worker 上报的缺省配置
  defaults?: WorkerDefaults | null
  hasDefaults?: boolean
  // ★ 新增: NPU 使用统计（来自 ModelRegistry）
  npu_usage_total?: number    // NPU 总使用 TOPS
  npu_usage_percent?: number   // NPU 使用率 %
}

// PD-1: Worker 上报的缺省配置 (来自 Hub 后端缓存, 真理之源是 worker)
export interface WorkerDefaults {
  default_model_category: string
  default_model_subtask: string
  default_models_subtasks?: string[]  // PD-1.5: 多默认子任务
  default_model_path: string
  default_replicas: number
  default_load_strategy: string
  default_npu_budget_tops: number
  default_max_streams: number
  auto_start_streams?: string[]
  reported_at: number
  source: 'worker'
}

// 模型能力（兼容旧格式）
export interface ModelCapability {
  type: 'yolo' | 'clip' | 'vlm' | 'audio' | 'reid'
  enabled: boolean
  models?: string[]         // 具体模型列表，如 ['yolov8n', 'yolov8s']
}

// ================================================================
// 节点模型能力（优化后的格式，来自 ModelRegistry）
// 与模型管理页面的 model.status 保持一致
// ================================================================
export interface NodeModelCapability {
  model_id: string              // 标准化模型 ID
  display_name: string          // 用户友好的展示名
  category: string            // 分类: detection, face, pose, embedding, vlm, etc.
  task?: string               // 具体任务: person, vehicle, face, etc.
  type?: string               // 模型类型: yolo, vlm, embed
  runtime_status: 'active' | 'standby' | 'loading' | 'unloaded'  // 运行时状态
  npu_usage: number          // NPU TOPS 占用
  fps?: number               // 推理帧率
  latency_ms?: number        // 推理延迟
  cores?: number[]           // 分配的 NPU 核心编号 (如 [8, 9])
  enabled: boolean           // 使能状态 (runtime_status !== 'unloaded')
}

// 节点统计 (后端 /api/v1/nodes/stats 返回格式)
export interface NodeStats {
  // 前端展示字段 (camelCase) - 用于兼容性
  totalNodes?: number
  onlineNodes?: number
  offlineNodes?: number
  totalCameras?: number
  onlineCameras?: number
  // 后端返回字段 (snake_case)
  total_nodes: number
  healthy_nodes: number
  degraded_nodes: number
  total_streams: number
  total_cached_events: number
  avg_cpu_percent: number
  avg_mem_percent: number
  avg_disk_percent: number
}

// ============================================
// 模型类型
// ============================================

// 模型分类 - 与 rivision_hub::ModelController::ModelCategory 一一对应
// 枚举顺序对应 INDEX.yaml 中 tasks[].key 的标准布局
export type ModelCategory =
  | 'detection'      // 通用目标检测
  | 'face'           // 人脸
  | 'pose'           // 关键点
  | 'segmentation'   // 分割（实例/语义）
  | 'scene'          // 场景专用（fire/gesture/...）
  | 'audio'          // 音频处理（Whisper 语音转写 + CLAP 嵌入 + YAMNet 事件检测）
  | 'embedding'      // 图文嵌入（CLIP 等）
  | 'vlm'            // 视觉语言模型
  | 'behavior'       // 行为识别
  | 'classification' // 图像分类
  | 'emotion'        // 情绪识别
  | 'tracking'       // 视觉跟踪

// 旧版分类（保留用于服务端旧字段值兼容，老代码无障碍读取但不再产生）
export type LegacyCategory = 'yolo' | 'clip' | 'vlm' | 'audio' | 'segment' | 'detector' | 'retrieval' | 'tracker'

// 模型状态
export type ModelStatus = 'active' | 'standby' | 'loading' | 'unloaded'

// 模型任务类型（用于 stage 级 modelId 引用，向后兼容旧的 6 类 + 占位）
export type ModelTaskType = ModelCategory | 'segment'

export interface Model {
  id: string
  name: string
  displayName: string
  category: ModelCategory
  taskType: ModelTaskType
  version: string
  framework: string
  inputSize: [number, number]
  scoreThreshold: number
  // 模型状态
  status: ModelStatus
  // 性能指标
  fileSize?: number       // 文件大小 (MB)
  latency?: number         // 推理延迟 (ms)
  fps?: number             // 推理 FPS
  replicas?: number        // 副本数
  assignCount?: number     // 分配节点数
  npuUsage?: number       // NPU 使用率
  memoryUsage?: number     // 内存使用
  // 关联信息
  workerIds?: string[]
  config?: Record<string, any>
  filePath?: string       // 模型文件路径
  createdAt: string
  updatedAt: string
  // 方案 C：来源标记
  //   'admin' — 管理员 CRUD 添加
  //   'worker' — 仅 worker 上报 (admin models 表无此 id)
  //   'both' — admin 视角 + worker 视角都有 (按 admin 字段为主，worker_ids 已合并)
  source?: 'admin' | 'worker' | 'both'
}

// 模型分类配置
export interface ModelCategoryConfig {
  key: ModelCategory
  label: string
  icon: string
  color: string
  description?: string
}

// 模型统计
export interface ModelStats {
  total: number
  active: number
  standby: number
  unloaded: number
  byCategory: Record<ModelCategory, number>
}

// 资源使用统计
export interface ResourceUsage {
  npuTotal: number      // NPU 总算力 (TOPS)
  npuUsed: number       // NPU 已使用
  byCategory: Record<ModelCategory, number>
}

// 预定义的模型分类配置
export const MODEL_CATEGORY_CONFIGS: ModelCategoryConfig[] = [
  {
    key: 'detection',
    label: '目标检测',
    icon: '🎯',
    color: '#22c55e',
    description: '通用目标检测模型'
  },
  {
    key: 'face',
    label: '人脸',
    icon: '👤',
    color: '#f59e0b',
    description: '人脸检测与关键点'
  },
  {
    key: 'pose',
    label: '关键点',
    icon: '🧍',
    color: '#3b82f6',
    description: '人体姿态关键点检测'
  },
  {
    key: 'segmentation',
    label: '分割',
    icon: '✂️',
    color: '#8b5cf6',
    description: '实例/语义分割'
  },
  {
    key: 'scene',
    label: '场景检测',
    icon: '🚨',
    color: '#ef4444',
    description: '场景专用模型：火焰、手势等'
  },
  {
    key: 'audio',
    label: '音频处理',
    icon: '🎙️',
    color: '#14b8a6',
    description: '语音转写/音频嵌入/事件检测'
  },
  {
    key: 'embedding',
    label: '图文嵌入',
    icon: '🔍',
    color: '#06b6d4',
    description: '图文嵌入与跨模态检索'
  },
  {
    key: 'vlm',
    label: '视觉理解',
    icon: '🧠',
    color: '#ec4899',
    description: '视觉语言大模型'
  },
  {
    key: 'behavior',
    label: '行为识别',
    icon: '🏃',
    color: '#14b8a6',
    description: '行为/动作识别（占位）'
  },
  {
    key: 'classification',
    label: '图像分类',
    icon: '🗂️',
    color: '#a855f7',
    description: '通用图像分类（占位）'
  },
  {
    key: 'emotion',
    label: '情绪识别',
    icon: '😊',
    color: '#f97316',
    description: '面部/场景情绪识别（占位）'
  },
  {
    key: 'tracking',
    label: '视觉跟踪',
    icon: '🎯',
    color: '#0ea5e9',
    description: '多目标跟踪（占位）'
  }
]

// 与 backend hub::ModelController 中的 ModelCategory 一一对应；
// 新增分类时必须同步更新前后端两处。

export interface ModelVersion {
  id: string
  modelId: string
  version: string
  fileSize: number
  checksum: string
  releaseNotes?: string
  isDefault: boolean
  createdAt: string
}

// ============================================
// 检测规则类型
// ============================================

export type TriggerType = 'always' | 'conditional' | 'scheduled'

export type ActionType = 'alert' | 'notify' | 'record' | 'webhook'

export type RuleStatus = 'enabled' | 'disabled'

export interface RuleStage {
  id: string
  name: string
  modelId?: string
  modelName?: string
  triggerType: TriggerType
  triggerConfig?: Record<string, any>
  condition?: string
  outputFields: string[]
  x: number
  y: number
}

export interface RuleAction {
  type: ActionType
  config: Record<string, any>
}

export interface DetectionRule {
  id: string
  name: string
  description?: string
  stages: RuleStage[]
  actions: RuleAction[]
  status: RuleStatus
  enabled: boolean           // 规则启用状态
  triggerType: TriggerType
  cameraIds?: string[]
  workerId?: string
  workerIds?: string[]      // 多个工作节点
  workerName?: string
  lastTriggered?: string
  triggerCount: number
  todayTriggerCount?: number
  accuracy?: number
  createdAt: string
  updatedAt: string
}

// ============================================
// 告警类型
// ============================================

export type AlertLevel = 'info' | 'warning' | 'error' | 'critical'

export type AlertStatus = 'pending' | 'processing' | 'acknowledged' | 'resolved'

export interface Alert {
  id: string
  alarmId?: string              // P0-2 FIX: vision-taskd 业务幂等键，用于前端业务去重
  level: AlertLevel
  title: string
  message: string              // VLM 富化描述（Hub storage.Alert.Message）
  vlmDescription?: string      // P2-3 FIX: AI 描述独立字段，与 rule.name 区分
  cameraId?: string
  cameraName?: string
  workerId?: string
  ruleId?: string
  ruleName?: string
  data?: Record<string, any>
  thumbnailUrl?: string
  videoUrl?: string
  status: AlertStatus
  confidence?: number           // 置信度
  acknowledgedBy?: string
  acknowledgedAt?: string
  processingAt?: string         // 开始处理时间
  processingBy?: string         // 处理人
  processingComment?: string    // 处理备注
  resolvedBy?: string
  resolvedAt?: string
  createdAt: string
}

// ============================================
// 搜索类型
// ============================================

export type SearchMode = 'smart' | 'replay' | 'image' | 'behavior'

export interface ParsedIntent {
  original_query?: string
  cleaned_query?: string
  timeRange?: {
    start: number
    end: number
    has_time?: boolean
  }
  location?: string[]
  camera_ids?: string[]
  camera_names?: string[]
  zones?: string[]
  object_types?: string[]
  colors?: string[]
  actions?: string[]
  search_type?: string
  confidence?: number
  person?: {
    gender?: 'male' | 'female'
    clothing?: string[]
    ageRange?: [number, number]
  }
  vehicle?: {
    type?: string
    color?: string
  }
  behavior?: string[]
  objects?: string[]
}

export interface SearchHistory {
  id: string
  query: string
  intent_summary?: string
  intent?: ParsedIntent  // 扩展：存储完整意图对象
  mode?: string          // 扩展：搜索模式
  resultCount?: number   // 扩展：结果数量
  timestamp: number
  results_count?: number
  search_time_ms?: number
}

/**
 * 搜索结果
 * ★ P0-B5: 类型补全 — 覆盖 Hub resultsToJson 全部输出字段
 *   包括 VLM 描述、目标类别名、召回路径、Worker host 等
 *
 * ★ P2-B19: 字段名跨层约定文档化
 * - search_paths: Worker C++ SearchResult 输出字段（snake_case）
 * - recallPaths: 前端 TypeScript 历史别名（camelCase，仅前端用）
 * 当前 Hub resultsToJson 同时输出两种风格的别名，前端优先用 recallPaths，
 * 若不存在则回退 search_paths。Worker 端只输出 search_paths。
 *
 * 类型补全索引：
 * - description: Hub/Worker VLM 输出（也称 class_zh_name 或 VLM caption）
 * - class_name: Worker 返回的类别英文名（如 "person"）
 * - class_zh_name: Worker 返回的类别中文名（如 "人员"）
 * - node_id: 视频所在 worker ID（前端路由用）
 * - thumbnail_url: Hub 拼接 worker host 后的绝对 URL
 */
export interface SearchResult {
  id: string
  cameraId: string
  cameraName: string
  location: string
  timestamp: number
  duration?: number
  thumbnailUrl: string
  videoUrl?: string
  /** 匹配度，0-1 或 0-100 双语义（前端 getMatchPercent 自适应） */
  score: number
  tags: string[]
  detections?: Detection[]
  trajectory?: TrajectoryPoint[]
  /** 后端原始字段 — 视频所在 worker id */
  node_id?: string
  /** UX2-FIX: 六路召回路径标签，前端 camelCase 别名 */
  recallPaths?: string[]
  /** Worker C++ SearchResult.search_paths 原始字段（同 recallPaths） */
  search_paths?: string[]

  // ===== P0-B5 新增字段（与 Hub resultsToJson 对齐） =====
  /** Hub 兼容：Worker 返回的 VLM 描述（class_zh_name 或 VLM caption） */
  result?: string
  /** Hub 兼容：详细描述（VLM 模型输出） */
  description?: string
  /** ★ P1 Hub-side 智能展示标题（"东门A - 戴帽行人"），fallback 链最高优先级 */
  displayTitle?: string
  display_title?: string
  /** Worker 返回的类别英文名（如 "person"） */
  class_name?: string
  /** Worker 返回的类别中文名（如 "人员"） */
  class_zh_name?: string
  /** ★ P1 FIX (2026-09-08): Worker SQLite JOIN alerts.title 获取告警规则名称 */
  rule_name?: string
  /** ★ B2 FIX: 从 class_name 推断目标类型，用于 getResultIcon 正确显示图标 */
  type?: 'person' | 'vehicle' | 'object' | 'animal' | 'event'
  /** 跨模态搜索中使用的文本相关度（0-1） */
  text_score?: number
  /** 跨模态搜索中使用的图像相关度（0-1） */
  image_score?: number
  /** Hub 兼容：task_id = id（部分后端用 task_id） */
  task_id?: string
  /** Worker 流名称（go2rtc channel / RTSP URL） */
  stream_name?: string
  /** 缩略图 Worker 绝对 URL（用于直接展示） */
  thumbnail_url?: string
  /** 视频片段 Worker 绝对 URL（Hub 联邦后生成） */
  video_url?: string
  /** ★ P0-B10 新增：视频预览响应字段（handleResultClick 时填充） */
  preview_url?: string
  clip_start?: number
  clip_end?: number
  duration_sec?: number
}

export interface Detection {
  id: string
  type: 'person' | 'vehicle' | 'object' | 'behavior'
  label: string
  confidence: number
  bbox: [number, number, number, number]
  attributes?: Record<string, any>
}

export interface TrajectoryPoint {
  cameraId: string
  cameraName: string
  timestamp: number
  location: [number, number]
  thumbnailUrl?: string
}

// ============================================
// WebSocket 消息类型
// ============================================

export type WsEventType =
  | 'detection'
  | 'alert'
  | 'camera_online'
  | 'camera_offline'
  | 'camera_status'   // 后端实际广播的摄像头上线/下线事件（ws.ts 已在监听）
  | 'model_status'
  | 'model_loaded'
  | 'model_unloaded'
  | 'node_status'
  | 'heartbeat'

export interface WsMessage<T = any> {
  type: WsEventType
  data: T
  timestamp: number
}

export interface DetectionEvent {
  cameraId: string
  timestamp: number
  detections: Detection[]
}

export interface AlertEvent {
  alert: Alert
}

export interface NodeStatusEvent {
  nodeId: string
  status: NodeStatus
  cpuUsage: number
  memoryUsage: number
  gpuUsage?: number
  npuUsage?: number
}

// ============================================
// 统计类型
// ============================================

export interface SearchStats {
  totalSearches: number
  todaySearches: number
  avgResponseTime: number
  topQueries: Array<{ query: string; count: number }>
}

export interface SystemStats {
  onlineNodes: number
  totalNodes: number
  onlineCameras: number
  totalCameras: number
  activeModels: number
  totalModels: number
  systemHealth: number
  alertsToday: number
  alertsUnresolved: number
}

// ============================================
// RAG 问答类型
// ============================================

export interface RagQuery {
  query: string
  cameraIds?: string[]
  timeRange?: [number, number]
}

export interface RagAnswer {
  answer: string
  sources: Array<{
    type: 'video' | 'alert' | 'document'
    content: string
    relevance: number
    reference?: string
  }>
  relatedQuestions?: string[]
}

// ============================================
// LiveView 类型
// ============================================

export * from './live'

// ============================================
// 分页参数
// ============================================

export interface PaginationParams {
  page?: number
  pageSize?: number
}

export interface SortParams {
  sortBy?: string
  sortOrder?: 'asc' | 'desc'
}
