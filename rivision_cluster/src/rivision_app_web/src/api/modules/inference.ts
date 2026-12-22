/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/inference.ts
 * @Brief     :    On-demand inference (VLM + YOLO) end-points.
 *                 Frontend → Hub (InferenceController) → Worker
 *                 The Hub runs the routing logic; the Worker actually
 *                 touches SpacemiT NPU (YOLO) or llama.cpp (VLM).
 *------------------------------------------------------------------------------
 */
/**
 * 推理 API（VLM/YOLO）
 *
 * 链路：
 *   Frontend → Hub (InferenceController) → Worker (/api/v1/inference/analyze|chat)
 *
 * - Hub 端有推理控制器（VLM/YOLO），通过 InferenceClient 转发到具备对应能力的 Worker
 * - Worker 端通过 SpacemiT NPU 跑 YOLO / llama.cpp 跑 VLM
 */
import { request } from '../client'
import { INFERENCE_PATHS, YOLO_PATHS } from '../paths'

// VLM 图像分析请求
export interface VlmAnalyzeRequest {
  /** 图像 URL（http/https/rtsp）或 base64 */
  image_url?: string
  /** base64 编码的图像（与 image_url 二选一） */
  image_base64?: string
  /** 提示词 */
  prompt: string
  /** 摄像头 ID（用于 Worker 路由） */
  camera_id?: string
  /** 节点 ID（指定 Worker） */
  node_id?: string
  /** 最大 token 数 */
  max_tokens?: number
  /** 温度 */
  temperature?: number
}

export interface VlmAnalyzeResponse {
  /** VLM 生成的文本描述 */
  description: string
  /** 推理耗时 ms */
  latency_ms: number
  /** 实际执行推理的 Worker ID */
  node_id?: string
  /** 模型名称 */
  model?: string
  /** 置信度 */
  confidence?: number
}

// YOLO 检测请求
export interface YoloDetectRequest {
  image_url?: string
  image_base64?: string
  camera_id?: string
  node_id?: string
  /** 置信度阈值 0-1，默认 0.5 */
  confidence?: number
  /** NMS 阈值，默认 0.45 */
  iou_threshold?: number
}

export interface YoloDetection {
  class_id: number
  class_name: string
  confidence: number
  bbox: [number, number, number, number]
}

export interface YoloDetectResponse {
  detections: YoloDetection[]
  latency_ms: number
  node_id?: string
  model?: string
}

/**
 * VLM 图像分析（调 Hub → Worker）
 * 后端: POST /api/v1/inference/analyze
 */
export const inferenceApi = {
  async analyze(req: VlmAnalyzeRequest): Promise<VlmAnalyzeResponse> {
    const res: any = await request.post(INFERENCE_PATHS.analyze, req)
    const data = res?.data ?? res
    return {
      description: data?.description ?? data?.text ?? '',
      latency_ms: data?.latency_ms ?? 0,
      node_id: data?.node_id,
      model: data?.model,
      confidence: data?.confidence,
    }
  },

  /**
   * VLM 流式对话（SSE）
   * 返回 ReadableStream<Uint8Array>，由调用方解析 SSE 事件
   * 后端: POST /api/v1/inference/chat
   */
  chat(req: { prompt: string; session_id?: string; camera_id?: string; max_tokens?: number }): Promise<Response> {
    // SSE 不能走 axios interceptor，需要原始 fetch
    const baseURL = import.meta.env.VITE_API_BASE_URL || ''
    return fetch(`${baseURL}${INFERENCE_PATHS.chat}`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'text/event-stream',
      },
      credentials: 'include',
      body: JSON.stringify(req),
    })
  },

  /** 获取推理统计 */
  getStats(): Promise<any> {
    return request.get(INFERENCE_PATHS.stats)
  },

  /** 获取可用推理节点 */
  getNodes(): Promise<any> {
    return request.get(INFERENCE_PATHS.nodes)
  },
}

export const yoloApi = {
  /** 远程 YOLO 检测 */
  detect(req: YoloDetectRequest): Promise<YoloDetectResponse> {
    return request.post(YOLO_PATHS.detect, req).then((res: any) => {
      const data = res?.data ?? res
      return {
        detections: data?.detections ?? [],
        latency_ms: data?.latency_ms ?? 0,
        node_id: data?.node_id,
        model: data?.model,
      }
    })
  },

  /** YOLO 状态 */
  getStatus(): Promise<any> {
    return request.get(YOLO_PATHS.status)
  },

  /** YOLO 节点 */
  getNodes(): Promise<any> {
    return request.get(YOLO_PATHS.nodes)
  },
}

export default { inferenceApi, yoloApi }