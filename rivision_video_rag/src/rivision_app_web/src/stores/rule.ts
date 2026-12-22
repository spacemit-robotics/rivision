/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/rule.ts
 * @Brief     :    Detection-rule store — list / create / toggle / dry-run.
 *                 Rules are multi-stage pipelines (YOLO → filter → VLM)
 *                 that the Worker schedules on incoming camera frames.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { rulesApi } from '@/api/modules/rules'
import type { DetectionRule, RuleStatus } from '@/types'

export const useRuleStore = defineStore('rule', () => {
  // State
  const rules = ref<DetectionRule[]>([])
  const loading = ref(false)
  const error = ref<string | null>(null)

  // Getters
  const enabledRules = computed(() => rules.value.filter((r) => r.status === 'enabled'))
  const disabledRules = computed(() => rules.value.filter((r) => r.status === 'disabled'))

  const rulesByTriggerType = computed(() => {
    const grouped = {
      always: [] as DetectionRule[],
      conditional: [] as DetectionRule[],
      scheduled: [] as DetectionRule[],
    }
    rules.value.forEach((rule) => {
      grouped[rule.triggerType].push(rule)
    })
    return grouped
  })

  const totalTriggerToday = computed(() =>
    rules.value.reduce((acc, r) => acc + (r.todayTriggerCount || 0), 0)
  )

  const averageAccuracy = computed(() => {
    const withAccuracy = rules.value.filter((r) => r.accuracy !== undefined)
    if (withAccuracy.length === 0) return 0
    return withAccuracy.reduce((acc, r) => acc + (r.accuracy || 0), 0) / withAccuracy.length
  })

  // Actions
  async function fetchRules() {
    loading.value = true
    error.value = null

    try {
      const response = await rulesApi.getAllRules()
      rules.value = response
    } catch (e) {
      error.value = (e as Error).message
      rules.value = []
      // P0-E: Do not re-throw — Promise.allSettled in the view treats
      // rejection as a failure of the whole batch, while we want each
      // store to surface its own error independently.
    } finally {
      loading.value = false
    }
  }

  async function getRule(id: string) {
    return rules.value.find((r) => r.id === id)
  }

  async function createRule(rule: Partial<DetectionRule>) {
    const newRule = await rulesApi.createRule({
      name: rule.name || '新规则',
      description: rule.description,
      stages: rule.stages || [],
      actions: rule.actions || [],
      cameraIds: rule.cameraIds,
      workerIds: rule.workerId ? [rule.workerId] : [],
    })
    rules.value.push(newRule)
    return newRule
  }

  async function updateRule(id: string, updates: Partial<DetectionRule>) {
    const updatedRule = await rulesApi.updateRule({
      id,
      name: updates.name,
      description: updates.description,
      stages: updates.stages || [],
      actions: updates.actions || [],
      cameraIds: updates.cameraIds,
      workerIds: updates.workerId ? [updates.workerId] : [],
    })
    const index = rules.value.findIndex((r) => r.id === id)
    if (index !== -1) {
      rules.value[index] = updatedRule
    }
    return updatedRule
  }

  async function deleteRule(id: string) {
    await rulesApi.deleteRule(id)
    const index = rules.value.findIndex((r) => r.id === id)
    if (index !== -1) {
      rules.value.splice(index, 1)
    }
  }

  async function toggleRuleStatus(id: string) {
    const rule = rules.value.find((r) => r.id === id)
    if (rule) {
      if (rule.status === 'enabled') {
        await rulesApi.disableRule(id)
        rule.status = 'disabled'
      } else {
        await rulesApi.enableRule(id)
        rule.status = 'enabled'
      }
      rule.updatedAt = new Date().toISOString()
    }
  }

  function getRulesByWorker(workerId: string) {
    return rules.value.filter((r) => r.workerId === workerId)
  }

  return {
    // State
    rules,
    loading,
    error,
    // Getters
    enabledRules,
    disabledRules,
    rulesByTriggerType,
    totalTriggerToday,
    averageAccuracy,
    // Actions
    fetchRules,
    getRule,
    createRule,
    updateRule,
    deleteRule,
    toggleRuleStatus,
    getRulesByWorker,
  }
})
