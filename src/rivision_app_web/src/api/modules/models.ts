/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/models.ts
 * @Brief     :    Model lifecycle API — list / load / unload / switch
 *                 version / assign to worker. The Hub owns the registry of
 *                 declared models; the Worker reports the runtime state.
 *------------------------------------------------------------------------------
 */
import { request } from '../client'
import type { Model, ModelVersion, PaginatedResult, ModelCategory } from '@/types'
import { MODEL_PATHS } from '../paths'

export interface ModelParams {
  page?: number
  pageSize?: number
  category?: ModelCategory
  status?: 'active' | 'standby' | 'loading' | 'unloaded'
}

export interface ModelConfig {
  scoreThreshold?: number
  nmsThreshold?: number
  maxDetections?: number
  inputSize?: [number, number]
  customParams?: Record<string, any>
}

export const modelsApi = {
  // ============================================
  // 模型列表
  // ============================================

  /**
   * 获取模型列表
   */
  getModels(params?: ModelParams): Promise<PaginatedResult<Model>> {
    return request.get<PaginatedResult<Model>>(MODEL_PATHS.list, {
      params: {
        page: params?.page ?? 1,
        page_size: params?.pageSize ?? 50,
        category: params?.category,
        status: params?.status,
      },
    })
  },

  /**
   * 获取所有模型 (不分页)
   */
  getAllModels(): Promise<Model[]> {
    return request.get<Model[]>(MODEL_PATHS.all)
  },

  /**
   * 方案 C：获取 union 后所有"被发现的模型"。
   *
   * 由后端一次性合并 admin 视角 (models 表) + worker 视角
   * (每个 worker 注册时上报的 ModelConfigs)。
   *
   * 每个 model 项携带:
   *   - source: "admin" | "worker" | "both"
   *   - worker_ids: 拥有这个模型的 worker 节点 id 列表
   *   - status: 永远是字符串; worker-only 模型恒为 "unloaded"
   *     (Hub 不知道 worker 上每个模型的实时加载状态)
   *
   * 返回结构: { items: DiscoveredModel[], total: number }
   */
  getDiscoveredModels(): Promise<{
    items: Array<{
      id: string
      name: string
      display_name: string
      category: string
      task_type: string
      source: 'admin' | 'worker' | 'both'
      worker_ids: string[]
      status: string
      file_path?: string
      file_size?: number
      version?: string
      npu_usage?: number
      updated_at?: string
    }>
    total: number
  }> {
    return request.get(MODEL_PATHS.discovered)
  },

  /**
   * 获取模型资源使用统计 (NPU 容量与已用)
   * Hub: GET /api/v1/models/resource-usage
   */
  getResourceUsage(): Promise<{
    npuCapacity: number
    npuUsed: number
    byCategory: Record<string, number>
  }> {
    return request.get<any>(MODEL_PATHS.resourceUsage).then((res: any) => ({
      npuCapacity: res?.npuCapacity ?? 16,
      npuUsed: res?.npuUsed ?? 0,
      byCategory: res?.byCategory ?? {},
    }))
  },

  /**
   * 获取模型统计 (总数/分类计数)
   * Hub: GET /api/v1/models/stats
   */
  getStats(): Promise<{
    total: number
    active: number
    standby: number
    unloaded: number
    byCategory: Record<string, number>
  }> {
    return request.get<any>(MODEL_PATHS.stats).then((res: any) => ({
      total: res?.total ?? 0,
      active: res?.active ?? 0,
      standby: res?.standby ?? 0,
      unloaded: res?.unloaded ?? 0,
      byCategory: res?.byCategory ?? {},
    }))
  },

  /**
   * 获取模型详情
   */
  getModel(id: string): Promise<Model> {
    return request.get<Model>(MODEL_PATHS.byId(id))
  },

  // ============================================
  // 模型版本
  // ============================================

  /**
   * 获取模型版本列表
   */
  getModelVersions(modelId: string): Promise<ModelVersion[]> {
    return request.get<ModelVersion[]>(MODEL_PATHS.versions(modelId))
  },

  /**
   * 切换模型版本
   */
  switchVersion(modelId: string, version: string): Promise<void> {
    return request.post(MODEL_PATHS.switch(modelId), { version })
  },

  // ============================================
  // 模型配置
  // ============================================

  /**
   * 获取模型配置
   */
  getModelConfig(id: string): Promise<ModelConfig> {
    return request.get<ModelConfig>(MODEL_PATHS.config(id))
  },

  /**
   * 更新模型配置
   */
  updateModelConfig(id: string, config: ModelConfig): Promise<void> {
    return request.put(MODEL_PATHS.config(id), config)
  },

  // ============================================
  // 模型分配
  // ============================================

  /**
   * 分配模型到节点
   */
  assignModel(modelId: string, workerIds: string[]): Promise<void> {
    return request.post(MODEL_PATHS.assign(modelId), {
      worker_ids: workerIds,
    })
  },

  /**
   * 从节点移除模型
   */
  unassignModel(modelId: string, workerId: string): Promise<void> {
    return request.delete(MODEL_PATHS.unassign(modelId, workerId))
  },

  /**
   * 获取模型分配的节点
   */
  getModelWorkers(modelId: string): Promise<string[]> {
    return request.get<string[]>(MODEL_PATHS.workers(modelId))
  },

  // ============================================
  // 模型操作
  // ============================================

  /**
   * 加载模型
   */
  loadModel(id: string): Promise<void> {
    return request.post(MODEL_PATHS.load(id))
  },

  /**
   * 卸载模型
   */
  unloadModel(id: string): Promise<void> {
    return request.post(MODEL_PATHS.unload(id))
  },

  /**
   * 重新加载模型
   */
  reloadModel(id: string): Promise<void> {
    return request.post(MODEL_PATHS.reload(id))
  },

  /**
   * 上传模型
   */
  uploadModel(data: {
    model_id: string
    category?: string
    task?: string
    name?: string
    version?: string
    file_data?: string  // base64 encoded file
  }): Promise<{
    id: string
    name: string
    category: string
    version: string
    filePath: string
    fileSize: number
    status: string
    createdAt: string
  }> {
    return request.post(MODEL_PATHS.upload, data)
  },
}
