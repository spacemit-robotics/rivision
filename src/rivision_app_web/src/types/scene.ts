/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types/scene.ts
 * @Brief     :    Scene-graph types — carried from the C++ scene-types
 *                 header to the Vue side so the rule editor can lay out
 *                 multi-stage pipelines visually.
 *------------------------------------------------------------------------------
 */
// ============================================
// Scene Module Types - 场景模块前端类型定义
// 对应后端 scene_types.h
// ============================================

// ============================================
// Port & Edge Types
// ============================================

export type PortDataType =
  | 'video'
  | 'audio'
  | 'embedding'
  | 'text'
  | 'struct'
  | 'control'
  | 'detection'
  | 'face'
  | 'analytics'

export interface Port {
  id: string
  name: string
  data_type: PortDataType
  required: boolean
  default_value?: any
  description?: string
}

export interface SceneEdge {
  id: string
  source_node_id: string
  source_port_id: string
  target_node_id: string
  target_port_id: string
  condition?: string  // e.g. "gender=='female' && is_vip==true"
}

// ============================================
// Node Types
// ============================================

export type NodeCategory =
  | 'input'
  | 'algorithm'
  | 'llm'
  | 'router'
  | 'aggregator'
  | 'action'
  | 'knowledge'
  | 'filter'

export type NodeStatus = 'idle' | 'running' | 'completed' | 'failed' | 'skipped'

export interface NodeModuleRef {
  category: string  // 'video' | 'audio' | 'algorithm' | 'llm' | 'iot'
  module_id: string
  version?: string
  config?: Record<string, any>
}

export interface Position {
  x: number
  y: number
}

export interface SceneNode {
  id: string
  name: string           // NL 友好名称 e.g. "VIP识别"
  description?: string    // NL 描述
  category: NodeCategory
  module_ref: NodeModuleRef
  config: Record<string, any>  // NL 可配置参数
  input_ports: Port[]
  output_ports: Port[]
  position: Position
  status: NodeStatus
  last_error?: string
  last_executed_at?: number
}

// ============================================
// Strategy & Condition
// ============================================

export type ConditionOperator = 'eq' | 'ne' | 'gt' | 'lt' | 'gte' | 'lte' | 'in' | 'contains'
export type LogicOperator = 'AND' | 'OR'

export interface Condition {
  field: string             // e.g. "person.is_vip"
  op: ConditionOperator
  value: any
  logic?: LogicOperator     // 默认为 AND
}

export interface Strategy {
  id: string
  name: string              // e.g. "VIP客户策略"
  description?: string
  priority: number
  conditions: Condition[]
  task_ids: string[]        // 关联的 TaskDefinition IDs
}

// ============================================
// Task Definition
// ============================================

export type TaskType =
  | 'tts'              // 文字转语音
  | 'iot_control'      // IoT 设备控制
  | 'notification'     // 通知推送
  | 'webhook'          // Webhook
  | 'record'           // 录像录制
  | 'music_control'    // 音乐控制
  | 'display_push'     // 电子屏推送
  | 'crm_notify'       // CRM 通知

export interface TaskConfig {
  device_id?: string
  action: string      // e.g. "turn_on", "set_brightness"
  params?: Record<string, any>
  async?: boolean
  timeout_ms?: number
  retry_count?: number
}

export interface TaskDefinition {
  id: string
  name: string        // e.g. "推送话术"
  type: TaskType
  description?: string
  config: TaskConfig
  enabled?: boolean
  depends_on?: string[]
}

// ============================================
// Trigger Configuration
// ============================================

export type TriggerType =
  | 'camera_motion'
  | 'person_enter'
  | 'crowd_threshold'
  | 'face_detected'
  | 'vip_recognized'
  | 'schedule'
  | 'api_call'
  | 'manual'

export interface TriggerConfig {
  type: TriggerType
  camera_ids?: string[]
  params?: Record<string, any>
}

// ============================================
// Scene Config
// ============================================

export type SceneStatus = 'draft' | 'testing' | 'active' | 'paused'

export interface KnowledgeBaseBinding {
  id: string
  name: string
  version?: string
  license_key?: string
  is_valid?: boolean
  expires_at?: number
}

export interface SceneConfig {
  id: string
  name: string           // e.g. "服装店VIP服务"
  industry: string      // "retail" | "restaurant" | "hotel" | "custom"
  description?: string
  version?: string

  nodes: SceneNode[]
  edges: SceneEdge[]
  triggers: TriggerConfig[]
  knowledge_bases?: KnowledgeBaseBinding[]
  strategies: Strategy[]
  tasks: TaskDefinition[]

  status: SceneStatus
  created_by?: string
  updated_by?: string
  created_at?: string
  updated_at?: string
}

// ============================================
// Execution Context (运行时)
// ============================================

export interface NodeOutput {
  node_id: string
  port_id: string
  data_type: PortDataType
  data: any
  timestamp: number
  valid: boolean
}

export interface ExecutionLog {
  node_id: string
  message: string
  timestamp: number
}

export interface ExecutionResult {
  scene_id: string
  execution_id: string
  status: 'running' | 'completed' | 'failed'
  start_time: number
  end_time?: number
  duration_ms?: number
  outputs: NodeOutput[]
  logs: ExecutionLog[]
  strategy_matched?: Strategy[]
  tasks_executed?: { task_id: string; success: boolean; error?: string }[]
  error?: string
}

// ============================================
// API Response Types
// ============================================

export interface SceneListResponse {
  items: SceneConfig[]
  total: number
  page: number
  pageSize: number
}

export interface SceneExecutionResponse {
  execution_id: string
  status: 'queued' | 'running'
  scene_id: string
}

// ============================================
// NL Configuration Types (自然语言配置)
// ============================================

export interface NLParseRequest {
  user_input: string
  scene_id?: string
  available_nodes?: SceneNode[]
}

export interface NLParseResponse {
  parsed_intent: string
  suggested_nodes?: Partial<SceneNode>[]
  suggested_edges?: Partial<SceneEdge>[]
  confidence: number
  alternatives?: NLParseResponse[]
}

// ============================================
// Template Types
// ============================================

export interface SceneTemplate {
  id: string
  name: string
  description: string
  industry: string
  thumbnail?: string
  scene: SceneConfig
  author?: string
  version: string
  downloads?: number
  rating?: number
  tags?: string[]
  price?: number   // 0 = 免费
  is_official?: boolean
}

// ============================================
// Module Registry (节点模块注册表)
// 对应后端 ModelRegistry
// ============================================

export interface ModuleDefinition {
  id: string
  name: string
  name_zh: string              // 中文名
  category: NodeCategory
  description: string
  description_zh: string
  icon?: string

  input_ports: Port[]
  output_ports: Port[]

  // NL 配置参数
  nl_params: {
    name: string
    label: string
    label_zh: string
    type: 'string' | 'number' | 'boolean' | 'select' | 'array'
    default?: any
    options?: { label: string; value: any }[]
    required?: boolean
    description?: string
  }[]

  // 能力要求
  capabilities: {
    gpu?: boolean
    npu?: boolean
    audio?: boolean
    min_memory_mb?: number
  }
}

// 预定义模块注册表
export const MODULE_REGISTRY: ModuleDefinition[] = [
  // ========== INPUT 模块 ==========
  {
    id: 'camera_input',
    name: 'Camera Input',
    name_zh: '摄像头输入',
    category: 'input',
    description: 'Input video stream from camera',
    description_zh: '从摄像头获取视频流',
    icon: 'camera',
    input_ports: [],
    output_ports: [
      { id: 'video_out', name: 'video', data_type: 'video', required: false }
    ],
    nl_params: [
      { name: 'camera_id', label: '摄像头', label_zh: '选择摄像头', type: 'select', required: true }
    ],
    capabilities: {}
  },
  {
    id: 'microphone_input',
    name: 'Microphone Input',
    name_zh: '麦克风输入',
    category: 'input',
    description: 'Input audio stream from microphone',
    description_zh: '从麦克风获取音频流',
    icon: 'mic',
    input_ports: [],
    output_ports: [
      { id: 'audio_out', name: 'audio', data_type: 'audio', required: false }
    ],
    nl_params: [
      { name: 'device_id', label: '设备', label_zh: '选择麦克风', type: 'select', required: true }
    ],
    capabilities: { audio: true }
  },
  {
    id: 'crm_input',
    name: 'CRM Input',
    name_zh: 'CRM 数据',
    category: 'input',
    description: 'Input customer data from CRM',
    description_zh: '从 CRM 系统获取客户数据',
    icon: 'users',
    input_ports: [],
    output_ports: [
      { id: 'customer_out', name: 'customer', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'customer_id', label: '客户ID', label_zh: '客户ID', type: 'string' }
    ],
    capabilities: {}
  },
  // ========== ALGORITHM 模块 ==========
  {
    id: 'person_detection',
    name: 'Person Detection',
    name_zh: '人员检测',
    category: 'algorithm',
    description: 'Detect persons in video using YOLO',
    description_zh: '使用 YOLO 检测画面中的人员',
    icon: 'scan',
    input_ports: [
      { id: 'video_in', name: 'video', data_type: 'video', required: true }
    ],
    output_ports: [
      { id: 'detections_out', name: 'detections', data_type: 'detection', required: false },
      { id: 'count_out', name: 'count', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'confidence', label: '置信度', label_zh: '置信度阈值', type: 'number', default: 0.5 },
      { name: 'model', label: '模型', label_zh: '选择模型', type: 'select', options: [
        { label: 'YOLOv8n (快速)', value: 'yolov8n' },
        { label: 'YOLOv8s (均衡)', value: 'yolov8s' },
        { label: 'YOLOv8m (高精度)', value: 'yolov8m' },
      ], default: 'yolov8s' }
    ],
    capabilities: { npu: true }
  },
  {
    id: 'face_recognition',
    name: 'Face Recognition',
    name_zh: '人脸识别',
    category: 'algorithm',
    description: 'Detect and recognize faces',
    description_zh: '检测并识别人脸',
    icon: 'user-check',
    input_ports: [
      { id: 'video_in', name: 'video', data_type: 'video', required: true }
    ],
    output_ports: [
      { id: 'faces_out', name: 'faces', data_type: 'face', required: false },
      { id: 'is_vip_out', name: 'is_vip', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'compare_library', label: '比对库', label_zh: '选择比对库', type: 'select', options: [
        { label: 'VIP 客户库', value: 'vip_customers' },
        { label: '员工库', value: 'employees' },
        { label: '黑名单', value: 'blacklist' },
      ]}
    ],
    capabilities: { npu: true }
  },
  {
    id: 'crowd_analysis',
    name: 'Crowd Analysis',
    name_zh: '人群分析',
    category: 'algorithm',
    description: 'Analyze crowd characteristics',
    description_zh: '分析人群特征（人数、密度、流动方向）',
    icon: 'users',
    input_ports: [
      { id: 'video_in', name: 'video', data_type: 'video', required: true }
    ],
    output_ports: [
      { id: 'analytics_out', name: 'analytics', data_type: 'analytics', required: false },
      { id: 'density_out', name: 'density', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'analysis_type', label: '分析类型', label_zh: '分析类型', type: 'select', options: [
        { label: '人数统计', value: 'count' },
        { label: '密度分析', value: 'density' },
        { label: '热力图', value: 'heatmap' },
      ], default: 'count' }
    ],
    capabilities: { npu: true }
  },
  {
    id: 'vlm_analysis',
    name: 'VLM Scene Understanding',
    name_zh: 'VLM 场景理解',
    category: 'llm',
    description: 'Understand scene with Vision Language Model',
    description_zh: '使用 VLM 理解场景语义',
    icon: 'brain',
    input_ports: [
      { id: 'video_in', name: 'video', data_type: 'video', required: true }
    ],
    output_ports: [
      { id: 'description_out', name: 'description', data_type: 'text', required: false },
      { id: 'tags_out', name: 'tags', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'prompt', label: '提示词', label_zh: '分析提示词', type: 'string', default: '描述这个场景中的人在做什么' },
      { name: 'model', label: '模型', label_zh: '选择模型', type: 'select', options: [
        { label: 'FastVLM (快速)', value: 'fastvlm-0.5b' },
        { label: 'Qwen-VL (均衡)', value: 'qwen-vl' },
      ], default: 'fastvlm-0.5b' }
    ],
    capabilities: { gpu: true }
  },
  // ========== ACTION 模块 ==========
  {
    id: 'tts_push',
    name: 'TTS Push',
    name_zh: '话术推送',
    category: 'action',
    description: 'Push text to staff earpiece via TTS',
    description_zh: '通过 TTS 将话术推送到员工耳机',
    icon: 'headphones',
    input_ports: [
      { id: 'text_in', name: 'text', data_type: 'text', required: true }
    ],
    output_ports: [],
    nl_params: [
      { name: 'device_id', label: '设备', label_zh: '选择耳机设备', type: 'select', required: true },
      { name: 'voice', label: '音色', label_zh: '选择音色', type: 'select', options: [
        { label: '女声（年轻）', value: 'female_young' },
        { label: '女声（成熟）', value: 'female_mature' },
        { label: '男声', value: 'male' },
      ], default: 'female_young' }
    ],
    capabilities: {}
  },
  {
    id: 'iot_control',
    name: 'IoT Control',
    name_zh: 'IoT 控制',
    category: 'action',
    description: 'Control IoT devices (lights, music, etc.)',
    description_zh: '控制 IoT 设备（灯光、音乐等）',
    icon: 'settings',
    input_ports: [
      { id: 'trigger_in', name: 'trigger', data_type: 'control', required: false }
    ],
    output_ports: [],
    nl_params: [
      { name: 'device_id', label: '设备', label_zh: '选择设备', type: 'select', required: true },
      { name: 'action', label: '动作', label_zh: '执行动作', type: 'select', options: [
        { label: '打开', value: 'turn_on' },
        { label: '关闭', value: 'turn_off' },
        { label: '调亮', value: 'brightness_up' },
        { label: '调暗', value: 'brightness_down' },
        { label: '播放', value: 'play' },
        { label: '暂停', value: 'pause' },
      ], required: true }
    ],
    capabilities: {}
  },
  {
    id: 'crm_notification',
    name: 'CRM Notification',
    name_zh: 'CRM 通知',
    category: 'action',
    description: 'Notify CRM system about customer event',
    description_zh: '向 CRM 系统发送客户事件通知',
    icon: 'bell',
    input_ports: [
      { id: 'customer_in', name: 'customer', data_type: 'struct', required: true }
    ],
    output_ports: [],
    nl_params: [
      { name: 'event_type', label: '事件类型', label_zh: '事件类型', type: 'select', options: [
        { label: 'VIP 到店', value: 'vip_arrived' },
        { label: '高价值客户', value: 'high_value' },
        { label: '流失预警', value: 'churn_risk' },
      ], required: true }
    ],
    capabilities: {}
  },
  // ========== KNOWLEDGE 模块 ==========
  {
    id: 'knowledge_query',
    name: 'Knowledge Query',
    name_zh: '知识库查询',
    category: 'knowledge',
    description: 'Query industry knowledge base with RAG',
    description_zh: '通过 RAG 查询行业知识库',
    icon: 'book-open',
    input_ports: [
      { id: 'query_in', name: 'query', data_type: 'text', required: true }
    ],
    output_ports: [
      { id: 'answer_out', name: 'answer', data_type: 'text', required: false },
      { id: 'references_out', name: 'references', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'knowledge_base_id', label: '知识库', label_zh: '选择知识库', type: 'select', required: true },
      { name: 'top_k', label: '返回数量', label_zh: '返回数量', type: 'number', default: 3 }
    ],
    capabilities: {}
  },
  // ========== ROUTER 模块 ==========
  {
    id: 'condition_router',
    name: 'Condition Router',
    name_zh: '条件路由',
    category: 'router',
    description: 'Route based on conditions',
    description_zh: '根据条件将数据路由到不同分支',
    icon: 'git-branch',
    input_ports: [
      { id: 'data_in', name: 'data', data_type: 'struct', required: true }
    ],
    output_ports: [
      { id: 'output_a', name: 'output_a', data_type: 'struct', required: false },
      { id: 'output_b', name: 'output_b', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'condition_a', label: '条件A', label_zh: '条件A表达式', type: 'string',
        description: 'e.g. is_vip == true && gender == "female"',
        default: '' }
    ],
    capabilities: {}
  },
  // ========== AGGREGATOR 模块 ==========
  {
    id: 'data_aggregator',
    name: 'Data Aggregator',
    name_zh: '数据聚合',
    category: 'aggregator',
    description: 'Merge multiple data streams',
    description_zh: '合并多个数据流',
    icon: 'merge',
    input_ports: [
      { id: 'input_a', name: 'input_a', data_type: 'struct', required: false },
      { id: 'input_b', name: 'input_b', data_type: 'struct', required: false },
      { id: 'input_c', name: 'input_c', data_type: 'struct', required: false }
    ],
    output_ports: [
      { id: 'merged_out', name: 'merged', data_type: 'struct', required: false }
    ],
    nl_params: [
      { name: 'strategy', label: '策略', label_zh: '合并策略', type: 'select', options: [
        { label: '优先非空', value: 'first_not_null' },
        { label: '合并所有', value: 'merge_all' },
        { label: '最新优先', value: 'latest_first' },
      ], default: 'merge_all' }
    ],
    capabilities: {}
  },
]

// ============================================
// Industry Templates (行业模板)
// ============================================

export const RETAIL_SCENE_TEMPLATE: SceneConfig = {
  id: 'tpl_retail_vip',
  name: '服装店VIP服务',
  industry: 'retail',
  description: '服装店VIP客户服务场景：检测VIP客户，自动推送话术和灯光调节',
  version: '1.0',
  status: 'draft',
  nodes: [
    {
      id: 'video_input',
      name: '视频输入',
      description: '摄像头采集视频',
      category: 'input',
      module_ref: { category: 'video', module_id: 'camera_input' },
      config: { camera_id: '' },
      input_ports: [],
      output_ports: [
        { id: 'video_out', name: 'video', data_type: 'video', required: false }
      ],
      position: { x: 100, y: 100 },
      status: 'idle'
    },
    {
      id: 'person_det',
      name: '人员检测',
      description: '检测画面中的人员',
      category: 'algorithm',
      module_ref: { category: 'algorithm', module_id: 'person_detection' },
      config: { confidence: 0.5, model: 'yolov8s' },
      input_ports: [
        { id: 'video_in', name: 'video', data_type: 'video', required: true }
      ],
      output_ports: [
        { id: 'detections_out', name: 'detections', data_type: 'detection', required: false },
        { id: 'count_out', name: 'count', data_type: 'struct', required: false }
      ],
      position: { x: 300, y: 100 },
      status: 'idle'
    },
    {
      id: 'face_recog',
      name: '人脸识别',
      description: '识别是否为VIP',
      category: 'algorithm',
      module_ref: { category: 'algorithm', module_id: 'face_recognition' },
      config: { compare_library: 'vip_customers' },
      input_ports: [
        { id: 'video_in', name: 'video', data_type: 'video', required: true }
      ],
      output_ports: [
        { id: 'faces_out', name: 'faces', data_type: 'face', required: false },
        { id: 'is_vip_out', name: 'is_vip', data_type: 'struct', required: false }
      ],
      position: { x: 300, y: 300 },
      status: 'idle'
    },
    {
      id: 'vip_router',
      name: 'VIP路由',
      description: '根据VIP识别结果路由',
      category: 'router',
      module_ref: { category: 'router', module_id: 'condition_router' },
      config: { condition_a: 'is_vip == true' },
      input_ports: [
        { id: 'data_in', name: 'data', data_type: 'struct', required: true }
      ],
      output_ports: [
        { id: 'output_a', name: 'vip_path', data_type: 'struct', required: false },
        { id: 'output_b', name: 'normal_path', data_type: 'struct', required: false }
      ],
      position: { x: 500, y: 200 },
      status: 'idle'
    },
    {
      id: 'vip_script',
      name: 'VIP话术',
      description: 'VIP客户专属话术',
      category: 'action',
      module_ref: { category: 'action', module_id: 'tts_push' },
      config: { device_id: '', voice: 'female_mature', script: '尊敬VIP会员，欢迎光临，我们为您准备了专属服务' },
      input_ports: [
        { id: 'text_in', name: 'text', data_type: 'text', required: true }
      ],
      output_ports: [],
      position: { x: 700, y: 150 },
      status: 'idle'
    },
    {
      id: 'light_control',
      name: '灯光调节',
      description: 'VIP通道灯光亮起',
      category: 'action',
      module_ref: { category: 'action', module_id: 'iot_control' },
      config: { device_id: 'light_vip_zone', action: 'brightness_up', level: 100 },
      input_ports: [],
      output_ports: [],
      position: { x: 700, y: 300 },
      status: 'idle'
    },
    {
      id: 'crm_notify',
      name: 'CRM通知',
      description: '通知员工VIP到店',
      category: 'action',
      module_ref: { category: 'action', module_id: 'crm_notification' },
      config: { event_type: 'vip_arrived' },
      input_ports: [
        { id: 'customer_in', name: 'customer', data_type: 'struct', required: true }
      ],
      output_ports: [],
      position: { x: 700, y: 450 },
      status: 'idle'
    }
  ],
  edges: [
    { id: 'e1', source_node_id: 'video_input', source_port_id: 'video_out', target_node_id: 'person_det', target_port_id: 'video_in' },
    { id: 'e2', source_node_id: 'video_input', source_port_id: 'video_out', target_node_id: 'face_recog', target_port_id: 'video_in' },
    { id: 'e3', source_node_id: 'face_recog', source_port_id: 'is_vip_out', target_node_id: 'vip_router', target_port_id: 'data_in' },
    { id: 'e4', source_node_id: 'vip_router', source_port_id: 'output_a', target_node_id: 'vip_script', target_port_id: 'text_in' },
    { id: 'e5', source_node_id: 'vip_router', source_port_id: 'output_a', target_node_id: 'light_control', target_port_id: 'trigger_in' },
    { id: 'e6', source_node_id: 'face_recog', source_port_id: 'faces_out', target_node_id: 'crm_notify', target_port_id: 'customer_in' }
  ],
  triggers: [
    { type: 'person_enter', camera_ids: [] }
  ],
  strategies: [
    {
      id: 'strat_vip',
      name: 'VIP客户策略',
      priority: 100,
      conditions: [
        { field: 'is_vip', op: 'eq', value: true }
      ],
      task_ids: ['vip_script', 'light_control', 'crm_notify']
    }
  ],
  tasks: [
    {
      id: 'vip_script',
      name: '推送VIP话术',
      type: 'tts',
      description: '向员工耳机推送VIP专属话术',
      config: { device_id: '', voice: 'female_mature', timeout_ms: 5000 }
    },
    {
      id: 'light_control',
      name: '调节VIP区灯光',
      type: 'iot_control',
      description: '调亮VIP通道灯光',
      config: { device_id: 'light_vip_zone', action: 'brightness_up', params: { level: 100 } }
    },
    {
      id: 'crm_notify',
      name: 'CRM通知',
      type: 'crm_notify',
      description: '向CRM发送VIP到店通知',
      config: { event_type: 'vip_arrived' }
    }
  ]
}

// 服装店场景的行业知识库
export const RETAIL_KNOWLEDGE_BASE: KnowledgeBaseBinding = {
  id: 'kb_retail_sales',
  name: '服装店销售知识库',
  version: '1.0',
  is_valid: true,
  expires_at: 0
}

// 餐饮场景模板
export const RESTAURANT_SCENE_TEMPLATE: SceneConfig = {
  id: 'tpl_restaurant_service',
  name: '餐饮服务场景',
  industry: 'restaurant',
  description: '餐饮场景服务：客流量分析、会员识别、智能叫号',
  version: '1.0',
  status: 'draft',
  nodes: [
    {
      id: 'video_input',
      name: '视频输入',
      category: 'input',
      module_ref: { category: 'video', module_id: 'camera_input' },
      config: {},
      input_ports: [],
      output_ports: [
        { id: 'video_out', name: 'video', data_type: 'video', required: false }
      ],
      position: { x: 100, y: 150 },
      status: 'idle'
    },
    {
      id: 'crowd_analysis',
      name: '客流分析',
      category: 'algorithm',
      module_ref: { category: 'algorithm', module_id: 'crowd_analysis' },
      config: { analysis_type: 'density' },
      input_ports: [
        { id: 'video_in', name: 'video', data_type: 'video', required: true }
      ],
      output_ports: [
        { id: 'analytics_out', name: 'analytics', data_type: 'analytics', required: false }
      ],
      position: { x: 300, y: 150 },
      status: 'idle'
    },
    {
      id: 'music_control',
      name: '音乐控制',
      category: 'action',
      module_ref: { category: 'action', module_id: 'iot_control' },
      config: { device_id: 'bgm_speaker', action: 'set_playlist' },
      input_ports: [],
      output_ports: [],
      position: { x: 500, y: 100 },
      status: 'idle'
    }
  ],
  edges: [
    { id: 'e1', source_node_id: 'video_input', source_port_id: 'video_out', target_node_id: 'crowd_analysis', target_port_id: 'video_in' },
    { id: 'e2', source_node_id: 'crowd_analysis', source_port_id: 'analytics_out', target_node_id: 'music_control', target_port_id: 'trigger_in' }
  ],
  triggers: [
    { type: 'crowd_threshold', camera_ids: [], params: { threshold: 20 } }
  ],
  strategies: [],
  tasks: []
}
