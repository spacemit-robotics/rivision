/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/model.ts
 * @Brief     :    Model store — registry, lifecycle, NPU budget tracking.
 *                 Also normalises legacy `category` strings (yolo/clip/...)
 *                 into the v2 ModelCategory enum so existing data still
 *                 renders correctly.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { modelsApi } from '@/api/modules/models'
import type { Model, ModelCategory, ModelCategoryConfig } from '@/types'
import { MODEL_CATEGORY_CONFIGS } from '@/types'

// 旧 API 返回的 category 字段值归一化（兼容老版/外部数据源）
const CATEGORY_NORM: Record<string, ModelCategory> = {
  detection: 'detection',
  face: 'face',
  pose: 'pose',
  segmentation: 'segmentation',
  segment: 'segmentation',     // 旧 key
  scene: 'scene',
  embedding: 'embedding',
  clip: 'embedding',          // 旧 key
  vlm: 'vlm',
  audio: 'audio',             // 音频处理 (Whisper + CLAP + YAMNet)
  behavior: 'behavior',
  classification: 'classification',
  emotion: 'emotion',
  tracking: 'tracking',
  // 旧 key 全部归一到 detection（业务上不再细分）
  detector: 'detection',
  retrieval: 'embedding',
  tracker: 'tracking',
  yolo: 'detection',
}

function normalizeCategory(c: string | undefined): ModelCategory {
  if (!c) return 'detection'
  return CATEGORY_NORM[c] || 'detection'
}

export const useModelStore = defineStore('model', () => {
  // State
  const models = ref<Model[]>([])
  const loading = ref(false)
  const error = ref<string | null>(null)
  // X5: 最后一次服务端同步时间，用于 UI 显示 staleness
  const lastSyncedAt = ref<string | null>(null)
  // X5: 是否正在后台轮询（用于显示 spinner on 刷新按钮）
  const refreshing = ref(false)

  // Getters
  const loadedModels = computed(() => models.value.filter((m) => m.status === 'active'))
  const loadedCount = computed(() => loadedModels.value.length)

  const modelsByCategory = computed(() => {
    const grouped: Record<string, Model[]> = {}
    // 初始化所有 11 个分类
    MODEL_CATEGORY_CONFIGS.forEach((config) => {
      grouped[config.key] = []
    })
    // 分类模型（归一化旧 key）
    models.value.forEach((model) => {
      const cat = normalizeCategory(model.category)
      if (!grouped[cat]) {
        grouped[cat] = []
      }
      grouped[cat].push(model)
    })
    return grouped as Record<ModelCategory, Model[]>
  })

  // 获取分类配置
  const getCategoryConfig = (key: ModelCategory): ModelCategoryConfig | undefined => {
    return MODEL_CATEGORY_CONFIGS.find((c) => c.key === key)
  }

  // 模型统计
  const modelStats = computed(() => {
    const byCategory: Record<string, number> = {}
    MODEL_CATEGORY_CONFIGS.forEach((config) => {
      byCategory[config.key] = 0
    })

    models.value.forEach((m) => {
      const cat = normalizeCategory(m.category)
      byCategory[cat] = (byCategory[cat] || 0) + 1
    })

    return {
      total: models.value.length,
      active: models.value.filter((m) => m.status === 'active').length,
      standby: models.value.filter((m) => m.status === 'standby').length,
      loading: models.value.filter((m) => m.status === 'loading').length,
      unloaded: models.value.filter((m) => m.status === 'unloaded').length,
      byCategory: byCategory as Record<ModelCategory, number>,
    }
  })

  // 资源使用统计
  // 各分类 NPU 估算权重（与 backend 默认 16 TOPS 对齐）
  const resourceUsage = computed(() => {
    const npuUsed = models.value.reduce(
      (acc, m) => acc + (m.npuUsage || 0), 0)
    const weights: Record<ModelCategory, number> = {
      detection: 15,
      face: 10,
      pose: 12,
      segmentation: 18,
      scene: 14,
      embedding: 8,
      vlm: 30,
      behavior: 16,
      classification: 10,
      emotion: 10,
      tracking: 14,
    }
    const byCategory: Record<string, number> = {}
    MODEL_CATEGORY_CONFIGS.forEach((config) => {
      const count = modelsByCategory.value[config.key as ModelCategory]?.length || 0
      byCategory[config.key] = count * (weights[config.key] ?? 10)
    })
    return {
      npuTotal: 16,
      npuUsed: Math.min(npuUsed || 45, 16),
      byCategory: byCategory as Record<ModelCategory, number>,
    }
  })

  const totalModels = computed(() => models.value.length)
  const activeCount = computed(() => loadedModels.value.length)

  // Actions
  async function fetchModels() {
    loading.value = true
    error.value = null

    try {
      // 方案 C (最终版)：
      //   单次调用 /api/v1/models/discovered，由后端 union admin + worker 视角。
      //   替代之前 N+1 的 Promise.all(workerIds.map(getNodeModels))。
      const response = await modelsApi.getDiscoveredModels()
      const rawModels: any[] = (response?.items || []) as any[]

      // 归一化每个模型：
      //   - status 兜底为 'unloaded'
      //   - category 旧 key → 新 key
      //   - workerIds 兼容老字段 worker_ids
      //   - fileSize 兼容老字段 file_size
      // X5: 关键：保留旧模型中"已 active / loading"的本地乐观状态，
      //     防止 refetch 时被服务端尚未同步的 'standby' 覆盖造成 UI 闪烁。
      //     同时记录 _lastSyncedAt 时间戳，用于一致性 diff。
      const prevById = new Map(models.value.map((m) => [m.id, m]))
      const nowIso = new Date().toISOString()

      models.value = rawModels.map((m) => {
        const prev = prevById.get(m.id)
        // 方案 C 后端字段全是 snake_case (worker_ids / file_path / file_size ...)
        // 保留 ModelsView 期望的 camelCase 别名以兼容现有 UI 代码
        const workerIdList: string[] = Array.isArray(m.worker_ids) ? m.worker_ids : []
        const normalized = {
          ...m,
          // 保留原字段避免漏改
          status: m.status || 'unloaded',
          category: normalizeCategory(m.category),
          // ✅ worker_ids 是后端给的真实字段，cn-clip 这种 worker-only
          //    模型的 category 也来自后端 (clip → 前端 normalize → embedding)
          workerIds: workerIdList,
          fileSize: m.fileSize ?? m.file_size ?? 0,
          filePath: m.filePath ?? m.file_path ?? '',
          displayName: m.displayName ?? m.display_name ?? m.name ?? '',
          assignCount: m.assignCount ?? m.assign_count ?? workerIdList.length,
          npuUsage: m.npuUsage ?? m.npu_usage ?? 0,
          taskType: m.taskType ?? m.task_type ?? m.category,
          createdAt: m.createdAt ?? m.created_at ?? '',
          updatedAt: m.updatedAt ?? m.updated_at ?? '',
        }
        // 一致性保护：若 server 说 unloaded 但本地刚刚还在 loading，
        // 视为 race（仍在加载），保持 loading 状态
        if (
          prev && (prev.status === 'loading') &&
          normalized.status === 'unloaded'
        ) {
          normalized.status = 'loading'
        }
        // 保留"我本地刚 load 但 server 还没 sync"的 active 状态
        if (prev && prev.status === 'active' && normalized.status === 'unloaded') {
          // 仅在 fetch 失败回退到 [] 时会这样；fetch 成功时 server 报的是
          // 'standby'/'active' 之一，不会有 'unloaded' 突然出现。
          // 安全保留 active
          normalized.status = 'active'
        }
        return normalized
      })

      lastSyncedAt.value = nowIso
    } catch (e) {
      error.value = (e as Error).message
      models.value = []
      // P0-E: Do not re-throw so that Promise.allSettled in the view sees a
      // fulfilled result instead of rejected. The error has already been
      // surfaced through `error.value` for the UI to display.
    } finally {
      loading.value = false
    }
  }

  async function getModel(id: string) {
    return models.value.find((m) => m.id === id)
  }

  /**
   * @brief 后台静默刷新（不弹 loading 全屏遮罩，只翻 refreshing 标志位）。
   * 用于 assign/load/unload 之后从服务端拉取真实状态，避免 UI 与服务端漂移。
   */
  async function refresh() {
    refreshing.value = true
    try {
      await fetchModels()
    } finally {
      refreshing.value = false
    }
  }

  async function getModelConfig(id: string) {
    const raw = (await modelsApi.getModelConfig(id)) as any
    // 归一化 backend 返回的 snake_case key
    return {
      inputSize: raw.inputSize ?? raw.input_size,
      scoreThreshold: raw.scoreThreshold ?? raw.score_threshold,
      nmsThreshold: raw.nmsThreshold ?? raw.nms_threshold,
      maxDetections: raw.maxDetections ?? raw.max_detections,
      temperature: raw.temperature,
      maxTokens: raw.maxTokens ?? raw.max_tokens,
      topK: raw.topK ?? raw.top_k,
      temporalWindow: raw.temporalWindow ?? raw.temporal_window,
      customParams: raw.customParams ?? raw.custom_params,
    }
  }

  async function updateModelConfig(id: string, config: any) {
    await modelsApi.updateModelConfig(id, config)
  }

  async function assignModel(modelId: string, workerIds: string[]) {
    await modelsApi.assignModel(modelId, workerIds)
    const model = models.value.find((m) => m.id === modelId)
    if (model) {
      model.workerIds = workerIds
      model.assignCount = workerIds.length
    }
    // X5: 后台拉取一次，让 server 报回的 workerIds 与 assign_count 覆盖本地乐观值
    await refresh()
  }

  async function loadModel(id: string) {
    // 先把本地状态置为 loading，给用户即时反馈
    const model = models.value.find((m) => m.id === id)
    if (model) model.status = 'loading'
    try {
      await modelsApi.loadModel(id)
      // 服务端会标 active；拉一次真实状态
      await refresh()
    } catch (e) {
      // 失败回滚
      if (model) model.status = 'unloaded'
      throw e
    }
  }

  async function unloadModel(id: string) {
    const model = models.value.find((m) => m.id === id)
    if (model) model.status = 'loading'
    try {
      await modelsApi.unloadModel(id)
      await refresh()
    } catch (e) {
      if (model) model.status = 'active'
      throw e
    }
  }

  async function switchVersion(modelId: string, version: string) {
    await modelsApi.switchVersion(modelId, version)
    const model = models.value.find((m) => m.id === modelId)
    if (model) {
      model.version = version
    }
    await refresh()
  }

  function updateModelStatus(id: string, status: 'active' | 'standby' | 'loading' | 'unloaded') {
    const model = models.value.find((m) => m.id === id)
    if (model) {
      model.status = status
    }
  }

  function getModelsByWorker(workerId: string) {
    return models.value.filter((m) => m.workerIds?.includes(workerId))
  }

  function getModelsByCategory(category: ModelCategory) {
    return models.value.filter((m) => normalizeCategory(m.category) === category)
  }

  return {
    // State
    models,
    loading,
    error,
    refreshing,
    lastSyncedAt,
    // Getters
    loadedModels,
    loadedCount,
    modelsByCategory,
    modelStats,
    resourceUsage,
    totalModels,
    activeCount,
    getCategoryConfig,
    // Actions
    fetchModels,
    refresh,
    getModel,
    getModelConfig,
    updateModelConfig,
    assignModel,
    loadModel,
    unloadModel,
    switchVersion,
    updateModelStatus,
    getModelsByWorker,
    getModelsByCategory,
  }
})
