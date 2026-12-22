/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/modules/rules.ts
 * @Brief     :    Detection-rule API — multi-stage pipeline definition
 *                 (model + trigger + condition) plus enable/disable/test.
 *                 Backed by rivision_hub::RulesController.
 *------------------------------------------------------------------------------
 */
/**
 * 规则 API 模块
 * 后端: rivision_hub/src/api/controllers/rules/RulesController.h
 */

import { request } from '../client'
import type { DetectionRule, PaginatedResult } from '@/types'
import { RULE_PATHS } from '../paths'

export interface RuleParams {
  page?: number
  pageSize?: number
  enabled?: boolean
  cameraId?: string
}

export interface CreateRuleParams {
  name: string
  description?: string
  stages: Array<{
    name: string
    modelId?: string
    triggerType: 'always' | 'conditional' | 'scheduled'
    triggerConfig?: Record<string, any>
    condition?: string
    outputFields: string[]
    x?: number
    y?: number
  }>
  actions: Array<{
    type: 'alert' | 'notify' | 'record' | 'webhook'
    config: Record<string, any>
  }>
  cameraIds?: string[]
  workerIds?: string[]
}

export interface UpdateRuleParams extends Partial<CreateRuleParams> {
  id: string
}

export const rulesApi = {
  // ============================================
  // 规则列表
  // ============================================

  /**
   * 获取规则列表
   */
  getRules(params?: RuleParams): Promise<PaginatedResult<DetectionRule>> {
    return request.get<PaginatedResult<DetectionRule>>(RULE_PATHS.list, {
      params: {
        page: params?.page ?? 1,
        page_size: params?.pageSize ?? 50,
        enabled: params?.enabled,
        camera_id: params?.cameraId,
      },
    })
  },

  /**
   * 获取所有规则 (不分页)
   */
  getAllRules(): Promise<DetectionRule[]> {
    return request.get<DetectionRule[]>(RULE_PATHS.all)
  },

  /**
   * 获取规则详情
   */
  getRule(id: string): Promise<DetectionRule> {
    return request.get<DetectionRule>(RULE_PATHS.byId(id))
  },

  // ============================================
  // 规则 CRUD
  // ============================================

  /**
   * 创建规则
   */
  createRule(data: CreateRuleParams): Promise<DetectionRule> {
    return request.post<DetectionRule>(RULE_PATHS.create, {
      name: data.name,
      description: data.description,
      stages: data.stages,
      actions: data.actions,
      camera_ids: data.cameraIds,
      worker_ids: data.workerIds,
    })
  },

  /**
   * 更新规则
   */
  updateRule(data: UpdateRuleParams): Promise<DetectionRule> {
    return request.put<DetectionRule>(RULE_PATHS.update(data.id), {
      name: data.name,
      description: data.description,
      stages: data.stages,
      actions: data.actions,
      camera_ids: data.cameraIds,
      worker_ids: data.workerIds,
    })
  },

  /**
   * 删除规则
   */
  deleteRule(id: string): Promise<void> {
    return request.delete(RULE_PATHS.remove(id))
  },

  // ============================================
  // 规则操作
  // ============================================

  /**
   * 启用规则
   */
  enableRule(id: string): Promise<void> {
    return request.post(RULE_PATHS.enable(id))
  },

  /**
   * 禁用规则
   */
  disableRule(id: string): Promise<void> {
    return request.post(RULE_PATHS.disable(id))
  },

  /**
   * 切换规则状态
   */
  toggleRule(id: string, enabled: boolean): Promise<void> {
    return request.post(RULE_PATHS.toggle(id, enabled))
  },

  // ============================================
  // 规则测试
  // ============================================

  /**
   * 测试规则
   */
  testRule(id: string): Promise<{
    success: boolean
    results: Array<{
      stage: string
      detections: number
      matched: boolean
    }>
  }> {
    return request.post(RULE_PATHS.test(id))
  },

  /**
   * 模拟运行规则
   */
  dryRunRule(data: CreateRuleParams): Promise<{
    success: boolean
    message: string
  }> {
    return request.post(RULE_PATHS.dryRun, data)
  },

  // ============================================
  // 规则统计
  // ============================================

  /**
   * 获取规则触发统计
   */
  getRuleStats(id: string): Promise<{
    totalTriggers: number
    triggersToday: number
    triggersThisWeek: number
    lastTriggered: string
  }> {
    return request.get<any>(RULE_PATHS.stats(id)).then((res: any) => ({
      totalTriggers: res?.totalTriggers ?? res?.total_triggers ?? 0,
      triggersToday: res?.triggersToday ?? res?.triggers_today ?? 0,
      triggersThisWeek: res?.triggersThisWeek ?? res?.triggers_this_week ?? 0,
      lastTriggered: res?.lastTriggered ?? res?.last_triggered ?? '',
    }))
  },
}
