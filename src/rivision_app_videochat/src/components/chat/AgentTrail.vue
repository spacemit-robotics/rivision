<script setup lang="ts">
/**
 * AgentTrail - Agent 执行轨迹展示
 *
 * 借鉴 videodb-chat 的 ChatMessageSteps 组件:
 *   <ChatMessageSteps
 *     :steps="message.actions"
 *     :status="finalStatus"
 *     :expanded="isLastConv && message.status !== 'success'"
 *   />
 *   (videodb-chat/src/components/chat/ChatMessage.vue:36-40)
 *
 * 功能:
 *  1. 横向时间线: 每个 Agent 一次"小圆点 + 名称 + 状态图标"
 *  2. 自动展开: 正在执行 / 最后一条消息 / 有错误时
 *  3. 状态颜色: running(蓝,动画) / success(绿) / error(红)
 *  4. 持续时间: 显示执行耗时 (endTime - startTime)
 *  5. 错误信息: hover 弹层显示
 *
 * 与 Director 的差异:
 *  - Director 的 actions 是字符串数组 ('Running search on scene index.')
 *  - 我们有完整 step 对象 (含 startTime, endTime, status, args, errorMessage)
 *  - 信息更丰富, UI 更紧凑
 */
import { computed, ref } from 'vue'
import type { AgentStep } from '@/types'

interface Props {
  /** Agent 执行步骤数组 (有序) */
  steps: AgentStep[]
  /** 是否自动展开 (默认: running 时或最后一条) */
  expanded?: boolean
  /** 整体状态: success / error / progress (影响折叠行为) */
  status?: 'success' | 'error' | 'progress' | string
  /** 紧凑模式 (侧栏/小窗) */
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  expanded: false,
  status: 'success',
  compact: false,
})

const emit = defineEmits<{
  (e: 'click', step: AgentStep): void
}>()

// ★ 用户手动展开/收起 (null = 跟随自动判定)
const userExpanded = ref<boolean | null>(null)

// 聚合状态 (先算, isExpanded 依赖它)
const overallStatus = computed(() => {
  if (props.steps?.some(s => s.status === 'error')) return 'error'
  if (props.steps?.some(s => s.status === 'running')) return 'running'
  if (props.steps?.length && props.steps.every(s => s.status === 'success')) return 'success'
  return 'pending'
})

/**
 * ★ FIX (2026-10-21, bug #agent-trail-error-invisible):
 *
 * 原来的判定是:
 *   if (props.status === 'progress' || props.status === 'error') return true
 *   return props.steps?.some(s => s.status === 'running')
 *
 * 问题: ChatMessage 传的 props.status 是
 *   message.isStreaming ? 'progress' : 'success'
 * 于是一条"已结束但其中某一步失败"的消息, props.status === 'success',
 * 且没有 running step → isExpanded = false → 走折叠态 → 错误详情
 * (step.errorMessage) 永远不渲染, 用户根本看不到失败原因。
 *
 * 正确做法: 以 steps 自身聚合出的 overallStatus 为准,
 * 只要有 error 就必须展开 (错误信息不能被折叠隐藏)。
 *
 * 优先级: 用户手动切换 > 自动判定
 */
const autoExpanded = computed(() => {
  if (props.expanded) return true
  if (props.status === 'progress' || props.status === 'error') return true
  // ★ 核心修复: 有失败步骤时必须展开
  if (overallStatus.value === 'error') return true
  // 至少有一个 running step 时展开
  return props.steps?.some(s => s.status === 'running')
})

// 最终展开态: 用户手动操作优先
const isExpanded = computed(() => userExpanded.value ?? autoExpanded.value)

// 折叠态摘要文案: 有失败时不能再说"完成"
const summaryText = computed(() => {
  if (overallStatus.value === 'error') {
    const failed = props.steps.filter(s => s.status === 'error').length
    return `${props.steps.length} 个 Agent 协作 · ${failed} 步失败`
  }
  return `${props.steps.length} 个 Agent 协作`
})

// 折叠态 title: 同样反映真实结果
const summaryTitle = computed(() => {
  if (overallStatus.value === 'error') {
    const failed = props.steps.filter(s => s.status === 'error')
    const detail = failed.map(s => `${s.agentName}: ${s.errorMessage || '执行失败'}`).join('\n')
    return detail || '部分步骤执行失败'
  }
  return `${props.steps.length} 个 Agent 协作完成`
})

// 切换展开/收起
function toggleExpanded() {
  userExpanded.value = !isExpanded.value
}

// 是否有内容
const hasSteps = computed(() => props.steps && props.steps.length > 0)

// 计算 step 持续时间 (毫秒)
const duration = (step: AgentStep): string => {
  if (!step.endTime) return ''
  const ms = step.endTime - step.startTime
  if (ms < 1000) return `${ms}ms`
  return `${(ms / 1000).toFixed(1)}s`
}

// 状态图标
const statusIcon = (status: AgentStep['status']): string => {
  switch (status) {
    case 'running': return '⟳'
    case 'success': return '✓'
    case 'error': return '✗'
    default: return '○'
  }
}

const statusClass = (status: AgentStep['status']): string => {
  return `agent-trail__step--${status}`
}

const handleStepClick = (step: AgentStep) => {
  emit('click', step)
}
</script>

<template>
  <div
    v-if="hasSteps"
    class="agent-trail"
    :class="[
      `agent-trail--${overallStatus}`,
      { 'agent-trail--expanded': isExpanded, 'agent-trail--compact': compact }
    ]"
  >
    <!-- 折叠态: 单行摘要 (★ 改为真实 button, 支持点击展开) -->
    <button
      v-if="!isExpanded"
      type="button"
      class="agent-trail__summary"
      :title="summaryTitle"
      :aria-expanded="false"
      @click="toggleExpanded"
    >
      <span class="agent-trail__summary-icon">{{ statusIcon(overallStatus as any) }}</span>
      <span class="agent-trail__summary-text">
        {{ summaryText }}
        <span v-if="steps[0]" class="agent-trail__summary-agents">
          ({{ steps.map(s => '@' + s.agentName).join(' → ') }})
        </span>
      </span>
      <span class="agent-trail__summary-toggle" aria-hidden="true">▾</span>
    </button>

    <!-- 展开态: 时间线 -->
    <div v-else class="agent-trail__timeline">
      <div class="agent-trail__header">
        <span class="agent-trail__title">
          🤖 Agent 执行轨迹
        </span>
        <span class="agent-trail__count">{{ steps.length }} 步</span>
        <!-- ★ 允许用户手动收起 (有 error 时不建议收起, 但仍允许) -->
        <button
          type="button"
          class="agent-trail__collapse"
          :title="overallStatus === 'error' ? '收起 (失败详情将隐藏)' : '收起'"
          :aria-expanded="true"
          @click="toggleExpanded"
        >
          ▴
        </button>
      </div>
      <div class="agent-trail__steps">
        <div
          v-for="(step, idx) in steps"
          :key="step.id"
          class="agent-trail__step"
          :class="statusClass(step.status)"
          @click="handleStepClick(step)"
        >
          <!-- 连接线 (非最后一条) -->
          <div v-if="idx < steps.length - 1" class="agent-trail__connector"></div>

          <!-- 状态圆点 -->
          <div class="agent-trail__dot">
            <span class="agent-trail__icon">{{ statusIcon(step.status) }}</span>
          </div>

          <!-- 步骤信息 -->
          <div class="agent-trail__info">
            <div class="agent-trail__name">
              @{{ step.agentName }}
              <span v-if="duration(step)" class="agent-trail__duration">
                {{ duration(step) }}
              </span>
            </div>
            <div v-if="step.errorMessage" class="agent-trail__error" :title="step.errorMessage">
              {{ step.errorMessage }}
            </div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* ============ 容器 ============ */
.agent-trail {
  width: 100%;
  font-size: 0.8rem;
  border-radius: var(--radius-md);
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  overflow: hidden;
  transition: all var(--transition-fast);
}

.agent-trail--compact {
  font-size: 0.75rem;
}

/* ============ 折叠态摘要 ============ */
.agent-trail__summary {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 10px;
  cursor: pointer;
  color: var(--text-muted);
  /* ★ 2026-10-21: 改为 <button> 后需要重置浏览器默认样式 */
  width: 100%;
  border: 0;
  background: transparent;
  font: inherit;
  font-family: inherit;
  text-align: left;
}

.agent-trail__summary:hover {
  background: var(--bg-card-hover);
}

/* ★ 展开态视觉差异 (此前无对应规则, 类名存在但样式缺失) */
.agent-trail--expanded {
  background: var(--bg-card);
  border-color: var(--border-default);
}

/* 错误态: 折叠时也必须明确标红, 不能让用户以为一切正常 */
.agent-trail--error {
  border-color: rgba(239, 68, 68, 0.35);
}

.agent-trail--error.agent-trail--expanded {
  background: rgba(239, 68, 68, 0.03);
}

/* 展开/收起 指示器 */
.agent-trail__summary-toggle {
  font-size: 0.7rem;
  opacity: 0.55;
  flex-shrink: 0;
  transition: transform var(--transition-fast);
}

.agent-trail__summary:hover .agent-trail__summary-toggle {
  opacity: 0.9;
}

.agent-trail__collapse {
  margin-left: auto;
  padding: 0 4px;
  border: 0;
  background: transparent;
  color: var(--text-muted);
  font: inherit;
  font-family: inherit;
  font-size: 0.7rem;
  line-height: 1;
  cursor: pointer;
  border-radius: 4px;
  opacity: 0.6;
  transition: opacity var(--transition-fast), background var(--transition-fast);
}

.agent-trail__collapse:hover {
  opacity: 1;
  background: var(--bg-tertiary);
}

.agent-trail__summary-icon {
  font-size: 0.9rem;
  font-weight: bold;
}

.agent-trail--success .agent-trail__summary-icon {
  color: #10b981;
}

.agent-trail--error .agent-trail__summary-icon {
  color: #ef4444;
}

.agent-trail--running .agent-trail__summary-icon {
  color: #3b82f6;
}

.agent-trail__summary-text {
  flex: 1;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.agent-trail__summary-agents {
  color: var(--text-muted);
  font-size: 0.75rem;
}

/* ============ 展开态时间线 ============ */
.agent-trail__timeline {
  padding: 8px 12px;
}

.agent-trail__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 8px;
  padding-bottom: 6px;
  border-bottom: 1px dashed var(--border-default);
}

.agent-trail__title {
  font-weight: 600;
  font-size: 0.85rem;
  color: var(--text-primary);
}

.agent-trail__count {
  font-size: 0.7rem;
  color: var(--text-muted);
}

.agent-trail__steps {
  display: flex;
  flex-direction: column;
  gap: 0;
}

/* ============ 单个步骤 ============ */
.agent-trail__step {
  position: relative;
  display: flex;
  align-items: flex-start;
  gap: 8px;
  padding: 4px 0;
  cursor: pointer;
  transition: background var(--transition-fast);
  border-radius: var(--radius-sm);
}

.agent-trail__step:hover {
  background: var(--bg-card-hover);
}

.agent-trail__dot {
  position: relative;
  z-index: 1;
  width: 20px;
  height: 20px;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 50%;
  background: var(--bg-card);
  border: 2px solid var(--border-default);
  font-size: 0.7rem;
  font-weight: bold;
  flex-shrink: 0;
}

.agent-trail__step--running .agent-trail__dot {
  border-color: #3b82f6;
  color: #3b82f6;
  animation: agent-trail-pulse 1.5s ease-in-out infinite;
}

.agent-trail__step--success .agent-trail__dot {
  border-color: #10b981;
  color: #10b981;
  background: rgba(16, 185, 129, 0.1);
}

.agent-trail__step--error .agent-trail__dot {
  border-color: #ef4444;
  color: #ef4444;
  background: rgba(239, 68, 68, 0.1);
}

.agent-trail__icon {
  font-size: 0.7rem;
  line-height: 1;
}

@keyframes agent-trail-pulse {
  0%, 100% { box-shadow: 0 0 0 0 rgba(59, 130, 246, 0.4); }
  50% { box-shadow: 0 0 0 4px rgba(59, 130, 246, 0); }
}

/* 连接线 */
.agent-trail__connector {
  position: absolute;
  left: 9px;  /* 圆点中心 */
  top: 24px;
  bottom: -4px;
  width: 2px;
  background: var(--border-default);
}

.agent-trail__step--success + .agent-trail__step .agent-trail__connector {
  background: #10b981;
}

.agent-trail__step--error + .agent-trail__step .agent-trail__connector {
  background: #ef4444;
}

.agent-trail__info {
  flex: 1;
  min-width: 0;
  padding-top: 1px;
}

.agent-trail__name {
  font-weight: 500;
  color: var(--text-primary);
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.8rem;
}

.agent-trail__duration {
  font-size: 0.7rem;
  color: var(--text-muted);
  font-variant-numeric: tabular-nums;
  font-weight: normal;
}

.agent-trail__error {
  font-size: 0.7rem;
  color: #ef4444;
  margin-top: 2px;
  /* ★ 2026-10-21: 原来是 nowrap + ellipsis, 长错误信息会被截断成一行,
     用户看不到失败原因. 改为自动换行完整展示 (最多 3 行),
     title 属性仍保留全文供 hover 查看. */
  white-space: pre-wrap;
  word-break: break-word;
  overflow-wrap: anywhere;
  line-height: 1.4;
  display: -webkit-box;
  -webkit-line-clamp: 3;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
</style>
