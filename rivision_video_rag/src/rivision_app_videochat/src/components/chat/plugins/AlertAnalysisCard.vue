<script setup lang="ts">
// =============================================================================
// P0-C (2026-10-16) alert_analysis 专用组件
// 用途: 用户追问"那 2 个高危告警具体是?" 时, 后端 analyze action emit
//       的 alert_analysis plugin type. 区别于 alert_list 列表 (AlertCard 渲染),
//       这个是"单条告警深挖", 包含 5min 上下文 / LLM 决策 / VLM 描述全文.
// =============================================================================
import { computed, ref } from 'vue'
import AlertCard from './AlertCard.vue'
import type { Alert, AlertLevel } from '@/types/plugin'

interface NearbyEvent {
  timestamp: number
  type?: string
  confidence?: number
  camera_id?: string
  description?: string
}

interface NearbyAnomalies {
  window_seconds?: number
  camera_id?: string
  events?: NearbyEvent[]
  total_events?: number
}

interface LLMDecision {
  raw_decision?: string
  decided_at_ms?: number
  model?: string
  fallback_used?: boolean
}

interface Props {
  alert_id?: string
  alarm_id?: string
  type?: string
  level?: AlertLevel
  status?: string
  title?: string
  message?: string
  message_full?: string
  camera_id?: string
  // ★ P0 FIX (2026-10-22, bug #alert-card-shows-camera-id): 后端 emit 的可读名称(东门A)
  camera_name?: string
  node_id?: string
  rule_id?: string
  thumbnail?: string
  snapshot_url?: string
  timestamp?: number
  vlm_status?: string
  processed?: boolean
  level_description?: string
  nearby_anomalies?: NearbyAnomalies
  llm_decision?: LLMDecision
  degraded?: boolean
  degrade_reasons?: string[]
  // 直接复用 AlertCard 字段
  alert?: Alert
  // ★ P0 FIX (2026-10-26, bug #alert-analysis-card-blank):
  //   PluginRenderer 只传 :plugin, 而本组件历史上只声明了一组"扁平 props"
  //   (title / level / message / ...), **没有 plugin 这个 prop** ——
  //   Vue 会把未声明的 prop 丢进 attrs, 组件读到的一律是 undefined,
  //   于是全部回落默认值: 标题"未知告警"、等级"中级"、VLM ?、无截图、无描述.
  //
  //   实证 (2026-10-26, 真实浏览器 + SSE):
  //     SSE component.data 里 title='人' / level='high' / snapshot_url 齐全,
  //     但 DOM 渲染出 {title:'未知告警', level:'medium', 图片 0 张}.
  //   ⇒ 数据在传输层是好的, 断在**组件取数契约**.
  //
  //   修复: 补上 plugin prop, 并统一从 plugin.data / plugin.payload 三层兼容
  //   取值 (与 AlertListCard / AlertGroupCard 的既有约定一致).
  plugin?: any
}

const props = withDefaults(defineProps<Props>(), {
  level: 'medium',
  vlm_status: 'unknown',
  processed: false,
})

// ★ 三层兼容取值: 与 AlertListCard 的约定保持一致.
//   后端 NewDataEvent 的形状是 { type, data: {...} }, 经 chat store 的
//   onComponentDelta 摊平后变成 { ...data, type, data: {...} } —— 注意顶层
//   `type` 被改写成 plugin 类型 ('alert_analysis'), **不是** 告警的 type('alarm').
//   所以告警自身的字段必须以 data 为准, 顶层只做兜底.
const src = computed<Record<string, any>>(() => {
  const p = props.plugin
  if (!p) return {}
  const d = p.data || p.payload
  if (d && typeof d === 'object') return { ...p, ...d }
  return { ...p }
})

// ★ 解析后的业务字段: 显式扁平 prop 优先 (兼容既有调用方), 否则用 plugin 里的.
const v = <T,>(key: string, fallback?: T): T => {
  const flat = (props as any)[key]
  if (flat !== undefined && flat !== null) return flat as T
  const fromPlugin = src.value[key]
  if (fromPlugin !== undefined && fromPlugin !== null) return fromPlugin as T
  return fallback as T
}

// ★ P0 FIX (2026-10-22, bug #alert-card-buttons-dead):
//   AlertCard 已统一 emit('action', {type, payload}), 本组件若仍绑定
//   @acknowledge/@escalate/@ignore 则这些监听器永远不触发 (Vue 组件事件不冒泡).
//   这里同样改为透传 'action', 与 AlertListCard / PluginRenderer 的契约一致.
const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

const showContext = ref(true)
const showLLM = ref(true)

// 把 props 适配为 AlertCard 期望的 alert 形态
//
// ★ P0 FIX (2026-10-26): 全部字段改走 v() —— 既读扁平 prop, 也读 plugin.data.
//   历史上这里只读 props.xxx, 而 PluginRenderer 传的是 plugin, 导致整卡空白.
const cardAlert = computed<Alert>(() => {
  return {
    ...((props.alert || {}) as any),
    id: v('alert_id', ''),
    alarm_id: v('alarm_id', ''),
    // ★ 注意: 后端告警的 title 是识别类别 (如 '人'), 不是告警标题文案.
    title: v('title', ''),
    type: v('type', ''),
    // message_full = VLM 完整描述; 缺失时回落到 message.
    message: v('message_full') || v('message') || '',
    description: v('message', ''),
    level: v('level', 'medium'),
    status: v('status', ''),
    timestamp: v('timestamp', 0),
    camera_id: v('camera_id', ''),
    camera_name: v('camera_name', ''),
    tags: v('tags', []),
  } as unknown as Alert
})

const cardProps = computed(() => ({
  alert: cardAlert.value,
  snapshot_url: v('snapshot_url', ''),
  // 后端字段名是 vlm_status; metadata 里也有, buildAlertAnalysis 已提到顶层.
  vlm_status: v('vlm_status', 'unknown'),
  processed: v('processed', false),
}))

const formattedTime = computed(() => {
  const ts = v<number>('timestamp', 0)
  if (!ts) return ''
  return new Date(ts * 1000).toLocaleString('zh-CN', {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit',
  })
})

// ★ P0 FIX (2026-10-26): 模板里原本直接引用 `degraded` / `degrade_reasons` /
//   `nearby_anomalies` / `llm_decision` 等裸标识符 —— 它们既不是 props 也不是
//   局部变量, 模板求值为 undefined, 所以降级提示、5min 上下文、LLM 决策三块
//   **永远不会显示**. 现在统一换成走 v() 的计算属性.
//   注意: `level` 已是 prop 名, 不能重名, 故模板改用 resolvedLevel.
const resolvedLevel = computed(() => v<string>('level', 'medium'))
const degraded = computed(() => v<boolean>('degraded', false))
const degradeReasons = computed<string[]>(() => v('degrade_reasons', []))
const nearbyAnomalies = computed<NearbyAnomalies | null>(() => v('nearby_anomalies', null))
const llmDecision = computed<LLMDecision | null>(() => v('llm_decision', null))

// ★ P0 FIX (2026-10-22): 透传 AlertCard 的 'action' 事件, 事件名与 store 契约一致.
const onCardAction = (action: { type: string; payload: any }) => {
  emit('action', action)
}
</script>

<template>
  <div class="alert-analysis" :class="`alert-analysis--${resolvedLevel}`">
    <!-- 降级提示 (P2) -->
    <div v-if="degraded" class="alert-analysis__degraded">
      ⚠️ 部分上下文加载失败:
      <ul>
        <li v-for="(r, i) in degradeReasons" :key="i">{{ r }}</li>
      </ul>
    </div>

    <!-- 主卡片 (复用 AlertCard 渲染告警本体 + 截图 + VLM 描述) -->
    <AlertCard
      v-bind="cardProps"
      :compact="false"
      @action="onCardAction"
    />

    <!-- 5 分钟同摄像头上下文 (P1 2026-10-16 客观证据) -->
    <div v-if="nearbyAnomalies && nearbyAnomalies.events && nearbyAnomalies.events.length > 0" class="alert-analysis__context">
      <button class="alert-analysis__toggle" @click="showContext = !showContext">
        🔍 5 分钟同摄像头上下文 ({{ nearbyAnomalies.total_events || nearbyAnomalies.events.length }} 条)
        <span class="alert-analysis__arrow">{{ showContext ? '▲' : '▼' }}</span>
      </button>
      <div v-if="showContext" class="alert-analysis__context-list">
        <div
          v-for="(e, idx) in nearbyAnomalies.events"
          :key="idx"
          class="alert-analysis__event"
        >
          <span class="alert-analysis__event-time">
            {{ new Date(e.timestamp * 1000).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', second: '2-digit' }) }}
          </span>
          <span class="alert-analysis__event-type">{{ e.type || '异常' }}</span>
          <span v-if="e.confidence !== undefined" class="alert-analysis__event-conf">
            置信 {{ e.confidence.toFixed(2) }}
          </span>
          <span v-if="e.description" class="alert-analysis__event-desc">{{ e.description }}</span>
        </div>
      </div>
    </div>

    <!-- LLM 推送决策 (P1 2026-10-16 改造) -->
    <div v-if="llmDecision" class="alert-analysis__llm">
      <button class="alert-analysis__toggle" @click="showLLM = !showLLM">
        🤖 LLM 推送决策
        <span class="alert-analysis__arrow">{{ showLLM ? '▲' : '▼' }}</span>
      </button>
      <div v-if="showLLM" class="alert-analysis__llm-body">
        <pre>{{ llmDecision.raw_decision }}</pre>
        <div v-if="llmDecision.model" class="alert-analysis__llm-meta">
          模型: {{ llmDecision.model }} · 决策时间: {{ new Date((llmDecision.decided_at_ms || 0)).toLocaleString('zh-CN') }}
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.alert-analysis {
  display: flex;
  flex-direction: column;
  gap: 12px;
  margin: 8px 0;
}
.alert-analysis--critical { /* 复用 AlertCard 已有红色 */ }
.alert-analysis__degraded {
  padding: 10px 12px;
  background: rgba(245, 158, 11, 0.12);
  border: 1px solid rgba(245, 158, 11, 0.3);
  border-radius: var(--radius-sm);
  color: rgb(245, 158, 11);
  font-size: 0.85rem;
}
.alert-analysis__degraded ul { margin: 4px 0 0 16px; padding: 0; }
.alert-analysis__toggle {
  display: flex;
  justify-content: space-between;
  align-items: center;
  width: 100%;
  padding: 10px 14px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.9rem;
  font-weight: 500;
  cursor: pointer;
}
.alert-analysis__toggle:hover { background: var(--bg-tertiary); }
.alert-analysis__arrow { color: var(--text-muted); font-size: 0.75rem; }
.alert-analysis__context-list {
  margin-top: 8px;
  padding: 8px 12px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  max-height: 200px;
  overflow-y: auto;
}
.alert-analysis__event {
  display: flex;
  gap: 12px;
  align-items: center;
  padding: 4px 0;
  font-size: 0.85rem;
  border-bottom: 1px dashed var(--border-subtle);
}
.alert-analysis__event:last-child { border-bottom: none; }
.alert-analysis__event-time { color: var(--text-muted); font-family: monospace; min-width: 70px; }
.alert-analysis__event-type { color: var(--text-primary); min-width: 80px; }
.alert-analysis__event-conf { color: var(--warning); }
.alert-analysis__event-desc { color: var(--text-secondary); flex: 1; }
.alert-analysis__llm-body {
  margin-top: 8px;
  padding: 10px 12px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
}
.alert-analysis__llm-body pre {
  margin: 0;
  font-size: 0.85rem;
  color: var(--text-primary);
  white-space: pre-wrap;
  word-break: break-word;
}
.alert-analysis__llm-meta {
  margin-top: 6px;
  font-size: 0.75rem;
  color: var(--text-muted);
}
</style>
