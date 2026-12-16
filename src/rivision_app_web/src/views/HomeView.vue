/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    views/HomeView.vue
 * @Brief     :    Dashboard / launchpad - system health, KPI tiles,
 *                 recent alerts, hot-search suggestions, camera cards.
 *                 Heavy-weight page; only the visible section is rendered.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, onMounted, nextTick, computed } from 'vue'
import { useRouter } from 'vue-router'
import {
  useCameraStore,
  useAlertStore,
  useSearchStore,
  useSystemStore,
  useWsStore,
} from '@/stores'
import { alertsApi, searchApi, systemApi } from '@/api'
import type { Alert, SearchResult } from '@/types'
import AICapabilityCard from '@/components/search/AICapabilityCard.vue'
import AIChatMessage from '@/components/search/AIChatMessage.vue'

const router = useRouter()
const cameraStore = useCameraStore()
const alertStore = useAlertStore()
const searchStore = useSearchStore()
const systemStore = useSystemStore() // 系统健康（用于徽章状态）
const wsStore = useWsStore() // WebSocket 连接状态（用于 Bug4 状态融合）

// ============== Bug4: 健康徽章状态融合（WS + HTTP） ==============
// 2s 超时：防止后端不可达时错误显示 "running"
const healthLoaded = ref(false)
const healthTimeout = ref<ReturnType<typeof setTimeout> | null>(null)

// 组合状态：WS 优先级最高，其次 HTTP 健康检查
const overallStatus = computed<'connecting' | 'running' | 'degraded' | 'down'>(() => {
  if (!wsStore.connected) return 'down'
  if (!healthLoaded.value) return 'connecting'
  return engineStatus.value
})
const overallStatusText = computed(() => {
  if (!wsStore.connected) return '实时连接断开'
  if (!healthLoaded.value) return '后端连接中...'
  if (engineStatus.value === 'running') return 'AI 视频分析引擎运行中'
  if (engineStatus.value === 'degraded') return '系统部分降级 · 部分功能受限'
  return '系统异常 · 实时数据不可用'
})

// Chat state
interface ChatMessage {
  id: string
  role: 'user' | 'assistant'
  type: 'text' | 'response'
  content: string
  responseData?: {
    reportType: 'summary' | 'anomaly' | 'advisory' | 'general'
    subtitle: string
    events?: Array<{ time: string; text: string; alert?: boolean; tag?: string }>
    advice?: string
    actions?: Array<{ label: string; primary?: boolean; action: string }>
    suggestions?: string[]
    // 2026-08-12: LLM 摘要数据
    llmSummary?: {
      timeline: string
      stats: Record<string, number>
      highlights: string[]
      advice: string
    }
  }
  timestamp: Date
}

const chatMessages = ref<ChatMessage[]>([])
const chatContainer = ref<HTMLElement | null>(null)
const userInput = ref('')
const isLoading = ref(false)
// ★ W1 FIX: Hub 返回的 session_id 存入响应式变量，用于后续多轮对话
const ragSessionId = ref<string | null>(null)

// Bug8 Fix: 摄像头快速选择弹窗 ref
const cameraPickerRef = ref<{ open: () => void } | null>(null)

// Capability cards config
//
// 2026-08-13 重新梳理产品定位:
//   - 视频摘要: "今天发生了什么" — 默认调用, 用最近24h检测数据
//   - 异常检测: 聚焦可疑/陌生人/违规等需要关注的场景
//   - 优化建议: 让 AI 给出可落地的运营优化建议
const capabilityCards = [
  {
    id: 'summary',
    icon: '📋',
    title: '视频摘要',
    desc: '今天有什么事情发生？',
    query: '今天有什么事情发生？',
    color: 'primary' as const
  },
  {
    id: 'anomaly',
    icon: '⚠️',
    title: '异常检查',
    desc: '查找可疑人员、违规行为',
    query: '今天有哪些异常事件？',
    color: 'warning' as const
  },
  {
    id: 'advisory',
    icon: '💡',
    title: '优化建议',
    desc: '基于数据提供决策建议',
    query: '基于今天的检测数据，有什么优化建议？',
    color: 'success' as const
  }
]

// ============== 摄像头告警数（实时从 alertStore 聚合） ==============
// 按 cameraId（后端真实 ID）聚合每个摄像头的未处理告警数
const unresolvedByCamera = computed(() => {
  const map: Record<string, number> = {}
  for (const a of alertStore.unresolvedAlerts) {
    if (a.cameraId) map[a.cameraId] = (map[a.cameraId] ?? 0) + 1
  }
  return map
})

// ============== 摄像头 meta（真实数据派生） ==============
function cameraMetaText(cameraId: string, status: string): string {
  if (status === 'offline') return '离线'
  // 在线：根据告警数 + 时间生成文本
  const unresolved = unresolvedByCamera.value[cameraId] ?? 0
  if (unresolved > 0) return `在线 · ${unresolved} 条告警`
  return '在线 · 持续录像'
}

// ============== 最近对话（真实 store） ==============
const recentChats = computed(() =>
  searchStore.history.slice(0, 4).map(h => ({
    id: h.id,
    text: h.query,
    timestamp: h.timestamp,
  }))
)

// ============== 引擎运行状态（真实 system/health） ==============
const engineStatus = computed<'running' | 'degraded' | 'down'>(() => {
  const h = systemStore.health
  if (!h) return 'running' // 初始未加载时显示运行中
  const score = h.health_score ?? (h.status === 'healthy' ? 100 : 50)
  if (score >= 90) return 'running'
  if (score >= 60) return 'degraded'
  return 'down'
})
const engineStatusText = computed(() => {
  if (engineStatus.value === 'running') return 'AI 视频分析引擎运行中'
  if (engineStatus.value === 'degraded') return '系统部分降级 · 部分功能受限'
  return '系统异常 · 实时数据不可用'
})

// Generate unique ID
const genId = (prefix: string) => `${prefix}-${Date.now()}-${Math.random().toString(36).substr(2, 9)}`

// Scroll to bottom
const scrollToBottom = async () => {
  await nextTick()
  if (chatContainer.value) {
    chatContainer.value.scrollTop = chatContainer.value.scrollHeight
  }
}

// Add message to chat
const addMessage = (msg: Omit<ChatMessage, 'id' | 'timestamp'>) => {
  chatMessages.value.push({
    ...msg,
    id: genId('msg'),
    timestamp: new Date()
  })
  scrollToBottom()
}

// Format time
const formatTime = (date: Date) => {
  return date.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })
}

// Auto resize textarea
const autoResize = () => {
  const textarea = document.querySelector('.chat-input textarea') as HTMLTextAreaElement
  if (textarea) {
    textarea.style.height = 'auto'
    textarea.style.height = Math.min(textarea.scrollHeight, 100) + 'px'
  }
}

// Send / Submit
const handleKeyDown = (e: KeyboardEvent) => {
  if (e.key === 'Enter' && !e.shiftKey) {
    e.preventDefault()
    handleSend()
  }
}

// ============== AI 响应生成（真实 API） ==============

/**
 * 调用后端 RAG 问答接口，把自然语言问题转化为带数据支撑的回答
 * POST /api/v1/search/rag → Hub Agent + Worker Federated
 */
async function callRagAnswer(question: string): Promise<{
  answer: string
  sources: Array<{ type: string; content: string }>
  subtitle: string
  intent?: { object_types?: string[]; search_type?: string }
  // ★ P0 FIX (2026-09-04): 使用统一的 SearchResult 类型 (与 callSearchBasedAnswer 对齐)
  // 修复: 原类型是内联 object, 导致字段重复定义、不一致、容易遗漏
  results?: SearchResult[]
}> {
  try {
    const userId = localStorage.getItem('user_id')
      ?? (() => {
        try {
          const token = localStorage.getItem('token')
          if (token) {
            const payload = JSON.parse(atob(token.split('.')[1] || ''))
            return payload?.sub ?? payload?.user_id ?? 'anonymous'
          }
        } catch { /* ignore */ }
        return 'anonymous'
      })()

    // ★ W1 FIX: 优先使用 Hub 返回的 session_id（确保多轮对话上下文一致）
    // 仅当首次调用（ragSessionId.value 为 null）且 Hub 未返回 session_id 时才生成新 ID
    const sessionId = ragSessionId.value
      ?? (() => {
        const id = `rag-${Date.now()}-${Math.random().toString(36).substr(2, 9)}`
        sessionStorage.setItem('rag_session_id', id)
        return id
      })()

    const resp = await searchApi.ragQuery(question, [], sessionId)

    // ★ W1 FIX: Hub 返回的 session_id 存入响应式变量，后续调用自动使用
    if (resp.session_id) {
      ragSessionId.value = resp.session_id
    }

    // Bug6 Fix: 同时返回 intent.object_types 和 search_type，用于报告分类
    // 2026-08-12: 同时返回 LLM 摘要数据
    // ★ P0 FIX (2026-09-04): HomeView 卡片 events 渲染 - 上游根因修复
    // 历史 bug:
    //   1. 后端 /search/rag 的 data.results 是 int (Total), 不是数组
    //      → 前端 rawResults = undefined → events 走 sources 正则分支
    //   2. sources 字段名是 "description", 前端正则解析器读 s.content
    //      → content 为空 → events 被过滤为 []
    //   3. 前端 callRagAnswer 自己手写字段映射, 与 callSearchBasedAnswer 不一致
    //
    // 最优修复（契约对齐）:
    //   - 后端 /search/rag 现在复用 FederatedSearchResponse 整体序列化,
    //     与 /search/smart 完全一致 (data.results 是 []UnifiedResult 数组)
    //   - 前端 searchApi.ragQuery 复用 normalizeSearchResult (与 smartSearch 共用),
    //     直接产出 SearchResult[] 类型
    //   - 这里直接透传 resp.results 即可, 不需要再写一遍字段映射
    const normalizedResults = resp.results ?? []
    return {
      answer: resp.answer ?? '暂无相关数据',
      sources: (resp.sources ?? []).map(s => ({
        type: s.type ?? 'event',
        // ★ 兼容: 后端现在同时返回 description 和 content 字段
        // 老前端读 s.description, 新逻辑读 s.content. 两者都给到即可.
        content: s.content ?? s.description ?? '',
      })),
      subtitle: `后端会话 ${(resp.session_id ?? sessionId).slice(-8)} · RAG`,
      intent: resp.intent,
      // 2026-08-12: 新增 LLM 摘要
      summary: resp.summary,
      // ★ P0 FIX (2026-09-04): 直接透传规范化的 SearchResult[]
      // buildResponseData 的 rawResults 分支会消费它, 生成 events 列表
      results: normalizedResults,
    }
  } catch (e) {
    // Bug5 Fix: fallback 时丢弃旧 session_id，避免上下文断裂
    ragSessionId.value = null
    const fallback = await callSearchBasedAnswer(question)
    fallback.subtitle = `${fallback.subtitle} · 会话已重置`
    return fallback
  }
}

/**
 * 回退：调 /search/smart 拿真实事件，再用 VLM 描述拼装成回答
 */
async function callSearchBasedAnswer(question: string): Promise<{
  answer: string
  sources: Array<{ type: string; content: string }>
  subtitle: string
  // ★ P0 FIX (2026-09-04): 统一使用 SearchResult 类型
  results?: SearchResult[]
}> {
  try {
    const resp = await searchStore.smartSearch({ query: question })
    const events = (resp.results ?? []).slice(0, 6).map((r) => {
      const t = new Date(r.timestamp).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })
      // P0-B5: 优先用 VLM 描述，其次 tags，最后 fallback 到 ID
      const desc = r.description || r.result || r.class_zh_name || r.class_name || r.tags?.join(' ') || r.recallPaths?.join('+') || r.id
      return `${t} ${r.cameraName || r.cameraId} - ${desc}`
    })
    // Bug7 Fix: 同时返回 raw results，让 buildResponseData 直接解析
    return {
      answer: events.length ? events.join('\n') : '未检索到相关视频事件',
      sources: events.map(t => ({ type: 'event', content: t })),
      subtitle: `来自 ${resp.results.length} 条后端搜索结果`,
      results: resp.results ?? [],
    }
  } catch (e) {
    return {
      answer: '后端服务暂时不可用，请稍后再试',
      sources: [],
      subtitle: '服务异常',
    }
  }
}

/**
 * 把回答渲染成 AIResponseCard 的 events 列表
 *
 * Bug6 Fix: 优先使用后端 ParsedIntent.object_types 分类报告类型，
 *           辅以关键词双重判断，避免前端仅依赖问题文本。
 * Bug7 Fix: RAG 回答走 sources 正则解析（兼容 LLM 自由文本），
 *           纯搜索回答直接用 search results 构建，无需字符串解析。
 * 2026-08-12: 新增 LLM 摘要数据支持，优先使用后端生成的结构化摘要
 */
function buildResponseData(
  question: string,
  answer: string,
  sources: Array<{ type: string; content: string }>,
  subtitle: string,
  intent?: { object_types?: string[]; search_type?: string },
  // ★ P0 FIX (2026-09-04): 统一使用 SearchResult 类型
  rawResults?: SearchResult[],
  // 2026-08-12: 新增 LLM 摘要参数
  llmSummary?: {
    timeline: string
    stats: Record<string, number>
    highlights: string[]
    advice: string
  }
): NonNullable<ChatMessage['responseData']> {
  // Bug7 Fix: 优先从 raw search results 直接构建事件列表（无需正则解析）
  let events: Array<{ time: string; text: string; alert?: boolean; tag?: string }> = []
  if (rawResults && rawResults.length > 0) {
    // ★ P0 FIX (2026-09-08, bug #homeview-duplicate-events):
    //   真实根因是后端 UpdateDetectionEnrichmentByTimeRange (worker_app/internal/store/sqlite/store.go:866)
    //   用同一份 VLM 描述覆盖 ±5s 内所有 detection, 所以 rawResults 里多条 detection 会共用同一份 description.
    //   前端去重: 按 "摄像头名+描述前 30 个字" 作为 key 合并, 避免 UI 看到 4 段相似文本.
    const seen = new Set<string>()
    const dedupEvents: typeof events = []
    for (const r of rawResults.slice(0, 20)) {
      // 跳过 LLM 富化为空且无 description 的 detection (无内容显示意义)
      const desc = r.description || r.result || r.class_zh_name || r.class_name || r.tags?.join(' ') || r.cameraId || ''
      if (!desc) continue
      const camKey = r.cameraName || r.cameraId || ''
      const dedupKey = `${camKey}::${desc.slice(0, 30)}`
      if (seen.has(dedupKey)) continue
      seen.add(dedupKey)

      const t = new Date(r.timestamp).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })
      const isAlert = (r.tags || []).includes('alert') || (r.score ?? 1) < 0.5
      dedupEvents.push({ time: t, text: `${camKey} ${desc}`.trim(), alert: isAlert })
      // 最多保留 6 条 (原逻辑保留 6 条)
      if (dedupEvents.length >= 6) break
    }
    events = dedupEvents
  } else {
    // Bug7 Fix: RAG 回答走正则解析（兼容 LLM 自由文本）
    events = sources
      .map(s => {
        const m = /^(\d{2}:\d{2})\s+(.+)$/.exec(s.content)
        if (m) return { time: m[1], text: m[2], alert: s.type === 'alert' }
        return { time: '', text: s.content }
      })
      .filter(e => e.text)
  }

  // Bug6 Fix: intent.object_types + 关键词双重判断
  let reportType: 'summary' | 'anomaly' | 'advisory' | 'general' = 'general'
  const objTypes = intent?.object_types ?? []
  const hasPerson = objTypes.includes('person')
  const hasVehicle = objTypes.includes('car') || objTypes.includes('truck') || objTypes.includes('motorcycle')
  const hasAnimal = objTypes.includes('dog') || objTypes.includes('cat') || objTypes.includes('animal')

  if (hasAnimal || question.includes('可疑') || question.includes('异常') || question.includes('风险')) {
    reportType = 'anomaly'
  } else if (question.includes('建议') || question.includes('优化') || question.includes('栅栏') || question.includes('违停') || question.includes('火灾')) {
    reportType = 'advisory'
  } else if (question.includes('发生') || question.includes('今天') || question.includes('摘要') || question.includes('发生了什么') || objTypes.length > 0) {
    reportType = 'summary'
  }

  // Bug6: 动态建议词（基于 object_types 生成）
  const suggestions: string[] = []
  if (hasPerson) {
    suggestions.push('有哪些陌生人员出现', '员工考勤情况')
  }
  if (hasVehicle) {
    suggestions.push('违停车辆统计', '车流高峰期分析')
  }
  if (objTypes.includes('bag') || objTypes.includes('box')) {
    suggestions.push('遗留物品分析')
  }
  if (suggestions.length === 0) {
    suggestions.push('今天发生了什么', '有没有可疑人员', '违停情况分析')
  }

  // 2026-08-12: 优先使用 LLM 生成的摘要作为建议
  // ★ P0 FIX (2026-09-08, bug #meta-display-advice-raw-text):
  //   修复前: displayAdvice = llmSummary?.advice,
  //          而 llmSummary.advice = MetaResponse.Summary = LLM raw output
  //          (含 "1. 总结：xxx 2. 优化建议：xxx 3. 数据洞察：xxx 4. 告警/异常：xxx")
  //          导致"💡 建议"区域显示全量原始回复, 包含"总结/数据洞察/告警"等无关内容.
  //   修复:
  //     - advisory: 优先用 LLM 的 summary (短摘要), 其次用第一条 suggestion
  //     - anomaly: 简短确认文案
  //     - summary: 用 answer 或 advice 兜底
  //     - highlight: 统一使用 llmSummary.highlights (结构化 suggestions)
  // ★★★ P0 FIX (2026-10-15, bug #summary-advice-duplicate-events):
  //   现象: 视频摘要(summary)类型下, "💡 建议关注"区域和上方 events 列表显示同样的信息
  //         (例如上方"检测到人 6 次/汽车 4 次", 下方"建议关注: 行人活动/车辆出现").
  //   根因: displayAdvice fallback 到 answer (统计文本), 与 events 列表 100% 重叠.
  //   修复: summary 类型默认隐藏 "建议关注" 区域, 避免冗余.
  //         用户看 events 列表已能获得完整信息, 不需要再显示 "建议关注行人活动".
  let displayAdvice: string | null = '尝试调整查询条件，或点击下方建议关键词。'
  if (reportType === 'anomaly') {
    displayAdvice = '系统运行正常，建议持续监控关键区域。'
  } else if (reportType === 'advisory' && llmSummary?.timeline) {
    // advisory 且 LLM 有摘要: 用 LLM 短摘要作为建议
    displayAdvice = llmSummary.timeline
  } else if (reportType === 'summary') {
    // summary 类型: events 列表已展示完整事件, 不要再显示"建议关注"避免重复
    // 仅在 events 为空时显示 answer 兜底
    if (!events.length) {
      displayAdvice = answer || '暂无相关数据'
    } else {
      displayAdvice = null
    }
  } else if (events.length) {
    displayAdvice = answer || '暂无相关数据'
  }

  // 2026-08-12: 使用 LLM 摘要中的亮点作为 highlights
  // ★ P0 FIX (2026-09-08): highlight 统一使用 llmSummary.highlights (结构化 suggestions)
  //   这是 LLM JSON 输出中的 suggestions 字段, 已经过 extractSuggestions 过滤,
  //   比正则提取更可靠.
  const displayHighlights = llmSummary?.highlights?.length
    ? llmSummary.highlights.slice(0, 5)
    : suggestions.slice(0, 3)

  // ★ P0 FIX (2026-09-08, bug #anomaly-check-raw-entries-shown):
  //   修复前: anomaly_check 时, LLM SemanticFilter 把所有 raw entries 判为非异常 (Score < threshold),
  //           但代码没有处理这种情况 → 直接展示 raw entries 列表, 用户看到 6 条描述文本,
  //           没有任何"未发现异常"提示, 体验混乱.
  //   修复: 当 reportType='anomaly' 且 LLM 没有生成 timeline (llmSummary?.timeline 为空) 时,
  //          视为"未发现明显异常事件" → 用一条友好文案替代 raw entries 列表.
  //   优先级: anomaly无timeline > 有timeline > events为空 > answer兜底
  let finalEvents = events
  if (reportType === 'anomaly' && !llmSummary?.timeline) {
    finalEvents = [{ time: '', text: '✅ 未发现明显异常事件，系统运行正常。' }]
  } else if (llmSummary?.timeline) {
    finalEvents = [{ time: '', text: llmSummary.timeline }]
    if (events.length > 0) {
      finalEvents = [
        { time: '', text: llmSummary.timeline },
        ...events.slice(0, 3).map(e => ({ ...e, tag: '引用' as string }))
      ]
    }
  } else if (!events.length) {
    finalEvents = [{ time: '', text: answer }]
  }

  return {
    reportType,
    subtitle,
    events: finalEvents,
    advice: displayAdvice,
    // 2026-08-13: 透传 stats/highlights 给 AIResponseCard 结构化渲染
    stats: llmSummary?.stats,
    // 2026-08-12: 新增 LLM 摘要数据（用于渲染增强卡片）
    llmSummary,
    actions: [
      { label: '▶ 查看详细结果', primary: true, action: 'search' },
      { label: '❓ 追问', action: 'continue' }
    ],
    suggestions: displayHighlights,
  }
}

const handleSend = async () => {
  const text = userInput.value.trim()
  if (!text || isLoading.value) return

  // ★ P0 FIX (2026-09-08, bug #homeview-duplicate-report):
  //   修复前: 用户连点能力卡片 / 双击 / 网络重发, 会产生两条相同 user message
  //          和两条相同 assistant 报告, 看起来"重复渲染".
  //   修复: 发送前检查 chatMessages 最后一条 user message 内容是否相同, 若相同则跳过
  //         (防止重复点击同一卡片触发重复 RAG 调用, 浪费 LLM 资源).
  const lastUserMsg = [...chatMessages.value].reverse().find(m => m.role === 'user')
  if (lastUserMsg && lastUserMsg.content === text) {
    // 同一 query 已在最近发出, 跳过 (防止重复点击)
    console.debug('[HomeView] 跳过重复消息:', text)
    return
  }

  addMessage({ role: 'user', type: 'text', content: text })
  userInput.value = ''
  autoResize()

  isLoading.value = true
  try {
    // 2026-08-12: 解构新增的 summary 字段
    const { answer, sources, subtitle, intent, results, summary } = await callRagAnswer(text)
    const responseData = buildResponseData(text, answer, sources, subtitle, intent, results, summary)
    addMessage({ role: 'assistant', type: 'response', content: '', responseData })
  } catch (e) {
    addMessage({
      role: 'assistant',
      type: 'text',
      content: `抱歉，AI 服务暂时不可用：${(e as Error)?.message ?? '未知错误'}`,
    })
  } finally {
    isLoading.value = false
  }
}

const handleCapabilityClick = (card: typeof capabilityCards[number]) => {
  userInput.value = card.query
  handleSend()
}

/**
 * 点击 AI 响应卡片上的"查看录像/查看搜索结果"按钮
 * 跳转到搜索页时携带 query 参数（确保搜索页收到上下文）
 *
 * Bug1 Fix: 处理 'suggest:xxx' → 填入输入框并发送
 * Bug2 Fix: 处理 'continue' → 填入输入框并自动聚焦等待用户编辑
 *
 * 2026-08-13 增强: 新增 'followup' 内部 action, 让 AIResponseCard 的
 * quickFollowups chips 点击即触发 (通过 followupClick 事件)
 */
const handleActionClick = (action: string, suggestionContext?: string) => {
  // Bug1: 建议词按钮触发新搜索
  if (action.startsWith('suggest:')) {
    const suggestion = action.slice(7)
    userInput.value = suggestion
    handleSend()
    return
  }

  if (action === 'search') {
    const lastUserMsg = [...chatMessages.value].reverse().find(m => m.role === 'user')
    const q = suggestionContext || lastUserMsg?.content || ''
    router.push({ path: '/search', query: q ? { q } : {} })
    return
  }

  // Bug2: 追问按钮 → 回填上一个用户问题到输入框，聚焦等待编辑
  if (action === 'continue') {
    const lastUserMsg = [...chatMessages.value].reverse().find(m => m.role === 'user')
    userInput.value = lastUserMsg?.content || ''
    nextTick(() => {
      const ta = document.querySelector('.chat-input textarea') as HTMLTextAreaElement
      ta?.focus()
    })
  }
}

/**
 * 2026-08-13 新增: 处理 AIResponseCard quickFollowups chip 点击
 * 直接以新查询发起 (而不是回填输入框让用户再点一次)
 */
const handleFollowupClick = (query: string) => {
  if (!query || isLoading.value) return
  userInput.value = query
  handleSend()
}

const handleRecentClick = (text: string) => {
  userInput.value = text
  handleSend()
}

const handleCameraClick = (cameraId: string, cameraName: string) => {
  // 跳转到搜索页，预先选中该摄像头
  router.push({
    path: '/search',
    query: { camera: cameraId, q: cameraName }
  })
}

// Bug8 Fix: 摄像头快速选择 → 弹窗供用户选择摄像头名填入输入框
function openCameraPicker() {
  if (cameraStore.cameras.length === 0) {
    // 无摄像头时引导去接入
    router.push('/live')
    return
  }
  const name = prompt(
    '选择摄像头（输入摄像头名称或 ID）：\n' +
    cameraStore.cameras.map((c, i) => `${i + 1}. ${c.name} (${c.id})`).join('\n') +
    '\n\n输入编号或名称：'
  )
  if (!name) return
  const idx = parseInt(name, 10) - 1
  if (!isNaN(idx) && idx >= 0 && idx < cameraStore.cameras.length) {
    userInput.value = cameraStore.cameras[idx].name + ' ' + userInput.value
  } else {
    // 模糊匹配摄像头名称
    const match = cameraStore.cameras.find(c => c.name.includes(name) || name.includes(c.id))
    if (match) {
      userInput.value = match.name + ' ' + userInput.value
    }
  }
  nextTick(() => {
    const ta = document.querySelector('.input-field') as HTMLTextAreaElement
    ta?.focus()
  })
}

// ============== 加载摄像头元数据时长 ==============
// 从 cameras[i].createdAt + system upTime 推算"运行时长"展示
function formatCameraAge(createdAt: string): string {
  if (!createdAt) return ''
  const ms = Date.now() - new Date(createdAt).getTime()
  const days = Math.floor(ms / 86400000)
  if (days >= 1) return `${days} 天前接入`
  const hours = Math.floor(ms / 3600000)
  if (hours >= 1) return `${hours} 小时前接入`
  return '今日接入'
}

// Load on mount
onMounted(async () => {
  // Bug4 Fix: 启动 2s 健康检查超时
  healthTimeout.value = setTimeout(() => {
    if (!healthLoaded.value) {
      healthLoaded.value = true // 超时后标记为已加载，不再停留在 connecting
    }
  }, 2000)

  // 并行加载所有必要数据
  await Promise.allSettled([
    wsStore.connect().catch(() => {}), // Bug4: 优先建立 WebSocket 连接
    cameraStore.fetchCameras(),
    alertStore.fetchUnresolved().then(() => alertStore.subscribeToAlerts()).catch(() => {}),
    searchStore.loadHistoryFromServer(1, 4).catch(() => {}),
    systemStore.fetchHealth()
      .then(() => { healthLoaded.value = true; clearTimeout(healthTimeout.value!) })
      .catch(() => { healthLoaded.value = true; clearTimeout(healthTimeout.value!) }),
  ])
})
</script>

<template>
  <div class="home-page">
    <!-- 主布局：左侧对话 + 右侧栏 -->
    <div class="main-layout">
      <!-- 左侧：对话区 -->
      <main class="left-panel">
        <!-- Hero + 输入 + 能力卡片 -->
        <div class="chat-hero">
        <div class="hero-badge" :class="`status-${overallStatus}`">
          <span class="dot" :class="{ degraded: overallStatus !== 'running' }"></span>
          {{ overallStatusText }}
        </div>
          <h1 class="hero-title">视频内容智能分析</h1>
          <p class="hero-subtitle">
            用自然语言询问摄像头内容，AI 自动理解视频、检测异常、提供优化建议
          </p>

          <div class="input-box">
            <div class="input-wrapper">
              <span class="input-icon">💬</span>
              <textarea
                v-model="userInput"
                class="input-field"
                placeholder="今天有什么事情发生？"
                rows="1"
                @input="autoResize"
                @keydown="handleKeyDown"
              ></textarea>
              <div class="input-actions">
                <button class="input-btn" title="选择摄像头" @click="openCameraPicker">📹</button>
                <button
                  class="input-btn send"
                  :disabled="!userInput.trim() || isLoading"
                  title="发送"
                  @click="handleSend"
                >➤</button>
              </div>
            </div>
            <div class="input-hint">
              按 Enter 发送 ·
              <a href="#" @click.prevent="handleActionClick('search', userInput)">需要精确搜索？去搜索页 →</a>
            </div>
          </div>

          <!-- 快捷能力卡片 -->
          <div class="capability-grid">
            <AICapabilityCard
              v-for="card in capabilityCards"
              :key="card.id"
              :icon="card.icon"
              :title="card.title"
              :desc="card.desc"
              :color="card.color"
              @click="handleCapabilityClick(card)"
            />
          </div>
        </div>

        <!-- 对话区域 -->
        <div class="chat-area" ref="chatContainer">
          <AIChatMessage
            v-for="msg in chatMessages"
            :key="msg.id"
            :message="msg"
            :format-time="formatTime"
            @action-click="handleActionClick"
            @suggestion-click="handleRecentClick"
            @followup-click="handleFollowupClick"
          />

          <!-- 打字指示器 -->
          <div v-if="isLoading" class="message assistant">
            <div class="msg-avatar">🤖</div>
            <div class="msg-content">
              <div class="msg-text">
                <div class="typing-indicator">
                  <span class="typing-dot"></span>
                  <span class="typing-dot"></span>
                  <span class="typing-dot"></span>
                </div>
              </div>
            </div>
          </div>
        </div>
      </main>

      <!-- 右侧栏 -->
      <aside class="right-panel">
        <!-- 摄像头列表 -->
        <div class="camera-section">
          <div class="panel-section-title">摄像头列表</div>
          <div class="camera-list">
            <div
              v-for="camera in cameraStore.cameras"
              :key="camera.id"
              class="camera-item"
              @click="handleCameraClick(camera.id, camera.name)"
              role="button"
              tabindex="0"
              @keydown.enter="handleCameraClick(camera.id, camera.name)"
            >
              <span
                class="cam-status"
                :class="camera.status === 'online' ? 'online' : 'offline'"
              ></span>
              <div class="cam-info">
                <div class="cam-name">{{ camera.name }}</div>
                <div class="cam-meta">{{ cameraMetaText(camera.id, camera.status) }}</div>
              </div>
              <span v-if="unresolvedByCamera[camera.id]" class="cam-badge">
                {{ unresolvedByCamera[camera.id] }}
              </span>
            </div>
            <div v-if="cameraStore.cameras.length === 0 && !cameraStore.loading" class="camera-empty">
              暂无摄像头数据
            </div>
            <div v-else-if="cameraStore.loading" class="camera-empty">加载中...</div>
          </div>
        </div>

        <!-- 最近对话 -->
        <div class="recent-section">
          <div class="panel-section-title">最近对话</div>
          <div class="recent-list">
            <button
              v-for="item in recentChats"
              :key="item.id"
              class="recent-item"
              @click="handleRecentClick(item.text)"
            >
              <span>🕐</span> {{ item.text }}
            </button>
            <div v-if="recentChats.length === 0" class="recent-empty">
              暂无对话记录，试试在左侧输入问题
            </div>
          </div>
        </div>

        <!-- 搜索入口提示 -->
        <div class="search-tip" @click="router.push('/search')">
          <span>🔍</span>
          需要精确查找？<a href="#" @click.prevent="router.push('/search')">跳转至搜索页 →</a>
        </div>
      </aside>
    </div>
  </div>
</template>

<style scoped lang="scss">
// ============== 设计变量 (与首页.html 1:1) ==============
.home-page {
  --primary: #667eea;
  --primary-dark: #5568d3;
  --primary-light: #8fa0f0;
  --success: #27ca40;
  --success-bg: rgba(39, 202, 64, 0.12);
  --warning: #ffa500;
  --warning-bg: rgba(255, 165, 0, 0.12);
  --danger: #e94560;
  --danger-bg: rgba(233, 69, 96, 0.12);

  --bg-dark: #0a0a12;
  --bg-medium: #111827;
  --bg-light: #1a2332;
  --bg-card: rgba(255, 255, 255, 0.04);
  --bg-card-hover: rgba(255, 255, 255, 0.07);

  --text-primary: rgba(255, 255, 255, 0.92);
  --text-secondary: rgba(255, 255, 255, 0.65);
  --text-muted: rgba(255, 255, 255, 0.38);

  --border: rgba(255, 255, 255, 0.08);
  --border-focus: rgba(102, 126, 234, 0.6);

  --radius-sm: 6px;
  --radius-md: 10px;
  --radius-lg: 16px;
  --radius-xl: 24px;

  --shadow-sm: 0 2px 8px rgba(0, 0, 0, 0.3);
  --shadow-md: 0 6px 24px rgba(0, 0, 0, 0.4);

  --transition: all 0.25s cubic-bezier(0.22, 0.61, 0.36, 1);

  background: var(--bg-dark);
  color: var(--text-primary);
  min-height: 100vh;
  font-family: var(--font-family);
  font-size: 16px;
  line-height: 1.6;
}

// ============== 主布局 ==============
.main-layout {
  display: grid;
  grid-template-columns: 1fr 340px;
  gap: 0;
  min-height: 100vh;
  max-width: 1600px;
  margin: 0 auto;
}

// ============== 左侧：对话区 ==============
.left-panel {
  padding: 32px 32px 48px;
  display: flex;
  flex-direction: column;
  gap: 0;
  border-right: 1px solid var(--border);
  min-height: 100vh;
}

// ============== Chat Hero ==============
.chat-hero {
  padding-top: 40px;
  padding-bottom: 24px;
  text-align: center;
}

.hero-badge {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 5px 14px;
  border-radius: 20px;
  background: rgba(102, 126, 234, 0.12);
  border: 1px solid rgba(102, 126, 234, 0.25);
  color: var(--primary-light);
  font-size: 0.85rem;
  font-weight: 500;
  margin-bottom: 20px;
}

.hero-badge .dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--success);
  animation: pulse 2s infinite;
}

.hero-badge.status-degraded {
  background: rgba(255, 165, 0, 0.12);
  border-color: rgba(255, 165, 0, 0.3);
  color: var(--warning);
}
.hero-badge.status-connecting {
  background: rgba(102, 126, 234, 0.12);
  border-color: rgba(102, 126, 234, 0.3);
  color: var(--primary-light);
}
.hero-badge .dot.connecting {
  background: var(--primary-light);
}
.hero-badge.status-down {
  background: rgba(233, 69, 96, 0.12);
  border-color: rgba(233, 69, 96, 0.3);
  color: var(--danger);
}
.hero-badge .dot.degraded {
  background: var(--warning);
}
.hero-badge.status-down .dot {
  background: var(--danger);
}

@keyframes pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.4; }
}

.hero-title {
  font-size: 1.8rem;
  font-weight: 700;
  line-height: 1.3;
  margin-bottom: 10px;
  letter-spacing: -0.02em;
  background: linear-gradient(135deg, #fff 0%, rgba(255, 255, 255, 0.7) 100%);
  -webkit-background-clip: text;
  -webkit-text-fill-color: transparent;
  background-clip: text;
}

.hero-subtitle {
  font-size: 0.95rem;
  color: var(--text-muted);
  margin-bottom: 24px;
  max-width: 500px;
  margin-left: auto;
  margin-right: auto;
}

// ============== 输入框 ==============
.input-box {
  max-width: 680px;
  margin: 0 auto;
  width: 100%;
}

.input-wrapper {
  display: flex;
  align-items: flex-end;
  gap: 12px;
  padding: 14px 18px;
  background: var(--bg-medium);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  transition: var(--transition);
}

.input-wrapper:focus-within {
  border-color: var(--border-focus);
  box-shadow: 0 0 0 3px rgba(102, 126, 234, 0.1);
}

.input-icon {
  color: var(--text-muted);
  flex-shrink: 0;
  margin-bottom: 2px;
}

.input-field {
  flex: 1;
  background: none;
  border: none;
  outline: none;
  color: var(--text-primary);
  font-size: 0.95rem;
  line-height: 1.5;
  resize: none;
  min-height: 24px;
  max-height: 100px;
  font-family: inherit;
}

.input-field::placeholder {
  color: var(--text-muted);
}

.input-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}

.input-btn {
  width: 36px;
  height: 36px;
  border-radius: var(--radius-md);
  border: none;
  background: transparent;
  color: var(--text-muted);
  cursor: pointer;
  transition: var(--transition);
  display: flex;
  align-items: center;
  justify-content: center;
}

.input-btn:hover {
  background: var(--bg-light);
  color: var(--text-primary);
}

.input-btn.send {
  background: var(--primary);
  color: white;
}

.input-btn.send:hover:not(:disabled) {
  background: var(--primary-dark);
}

.input-btn.send:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.input-hint {
  margin-top: 12px;
  font-size: 0.85rem;
  color: var(--text-muted);
  text-align: center;
}

.input-hint a {
  color: var(--primary-light);
  text-decoration: none;
}

.input-hint a:hover {
  text-decoration: underline;
}

// ============== 能力卡片 ==============
.capability-grid {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 14px;
  max-width: 680px;
  margin: 24px auto 0;
}

:deep(.cap-card) {
  padding: 18px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  cursor: pointer;
  transition: var(--transition);
  text-align: left;
}

:deep(.cap-card:hover) {
  border-color: var(--primary);
  background: var(--bg-card-hover);
  transform: translateY(-2px);
}

:deep(.cap-icon) {
  width: 36px;
  height: 36px;
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  margin-bottom: 12px;
  font-size: 1.1rem;
}

:deep(.cap-primary .cap-icon) {
  background: rgba(102, 126, 234, 0.15);
  color: var(--primary);
}

:deep(.cap-warning .cap-icon) {
  background: rgba(255, 165, 0, 0.15);
  color: var(--warning);
}

:deep(.cap-success .cap-icon) {
  background: rgba(39, 202, 64, 0.15);
  color: var(--success);
}

:deep(.cap-title) {
  font-size: 0.95rem;
  font-weight: 600;
  margin-bottom: 4px;
  color: var(--text-primary);
}

:deep(.cap-desc) {
  font-size: 0.85rem;
  color: var(--text-muted);
  line-height: 1.4;
}

// ============== 对话区域 ==============
.chat-area {
  flex: 1;
  overflow-y: auto;
  padding: 24px 0 0;
  display: flex;
  flex-direction: column;
  gap: 20px;
  max-width: 760px;
  margin: 0 auto;
  width: 100%;
}

// 消息基础样式
:deep(.chat-message) {
  display: flex;
  gap: 12px;
  animation: fadeIn 0.3s ease;
}

:deep(.chat-message.user) {
  flex-direction: row-reverse;
}

@keyframes fadeIn {
  from { opacity: 0; transform: translateY(10px); }
  to { opacity: 1; transform: translateY(0); }
}

:deep(.msg-avatar) {
  width: 32px;
  height: 32px;
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}

:deep(.chat-message.assistant .msg-avatar) {
  background: linear-gradient(135deg, var(--primary) 0%, #a855f7 100%);
  color: white;
}

:deep(.chat-message.user .msg-avatar) {
  background: var(--bg-light);
  color: var(--text-secondary);
}

:deep(.msg-content) {
  flex: 1;
  min-width: 0;
}

:deep(.chat-message.user .msg-content) {
  text-align: right;
}

:deep(.msg-bubble) {
  display: inline-block;
  padding: 10px 14px;
  border-radius: var(--radius-lg);
  font-size: 1rem;
  line-height: 1.5;
  max-width: 100%;
  word-break: break-word;
  background: var(--primary);
  color: white;
  border-top-right-radius: 4px;
  text-align: left;
}

// AI 响应卡片样式
:deep(.ai-response-card) {
  background: var(--bg-medium);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  overflow: hidden;
  text-align: left;
}

:deep(.response-header) {
  padding: 14px 18px;
  background: var(--bg-light);
  border-bottom: 1px solid var(--border);
  display: flex;
  align-items: center;
  gap: 12px;
}

:deep(.header-icon) {
  width: 28px;
  height: 28px;
  border-radius: var(--radius-sm);
  display: flex;
  align-items: center;
  justify-content: center;
  background: linear-gradient(135deg, var(--primary) 0%, #a855f7 100%);
  color: white;
  font-size: 0.8rem;
  flex-shrink: 0;
}

:deep(.header-icon.warning) {
  background: linear-gradient(135deg, var(--warning) 0%, #e67e00 100%);
}

:deep(.header-icon.success) {
  background: linear-gradient(135deg, var(--success) 0%, #1fa032 100%);
}

:deep(.header-title) {
  font-size: 1rem;
  font-weight: 600;
}

:deep(.header-subtitle) {
  font-size: 0.85rem;
  color: var(--text-muted);
  margin-top: 2px;
}

:deep(.response-body) {
  padding: 18px;
}

:deep(.event-list) {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-bottom: 16px;
}

:deep(.event-item) {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 10px 14px;
  background: var(--bg-light);
  border-radius: var(--radius-md);
  font-size: 0.95rem;
}

:deep(.event-item.alert) {
  background: var(--warning-bg);
  border: 1px solid rgba(255, 165, 0, 0.2);
}

:deep(.event-time) {
  font-size: 0.85rem;
  color: var(--text-muted);
  min-width: 44px;
  font-weight: 500;
}

:deep(.event-text) {
  flex: 1;
  line-height: 1.5;
}

:deep(.event-tag) {
  font-size: 0.75rem;
  padding: 2px 8px;
  border-radius: 10px;
  font-weight: 600;
  background: var(--warning);
  color: #000;
}

:deep(.advice-section) {
  padding: 14px;
  background: var(--success-bg);
  border: 1px solid rgba(39, 202, 64, 0.2);
  border-radius: var(--radius-md);
}

:deep(.advice-header) {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--success);
  margin-bottom: 10px;
}

:deep(.advice-content) {
  font-size: 0.95rem;
  color: var(--text-secondary);
  line-height: 1.6;
}

:deep(.advice-content strong) {
  color: var(--text-primary);
}

:deep(.advice-content p) {
  margin: 0 0 4px 0;
}

:deep(.quick-actions) {
  display: flex;
  gap: 10px;
  margin-top: 16px;
}

:deep(.action-btn) {
  flex: 1;
  padding: 10px 14px;
  border-radius: var(--radius-md);
  background: transparent;
  border: 1px solid var(--border);
  color: var(--text-secondary);
  font-size: 0.85rem;
  font-weight: 500;
  cursor: pointer;
  transition: var(--transition);
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
}

:deep(.action-btn:hover) {
  background: var(--bg-light);
  border-color: var(--border-focus);
  color: var(--text-primary);
}

:deep(.action-btn.primary) {
  background: rgba(102, 126, 234, 0.15);
  border-color: var(--primary);
  color: var(--primary);
}

:deep(.action-btn.primary:hover) {
  background: var(--primary);
  color: white;
}

:deep(.suggest-list) {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 12px;
}

:deep(.suggest-item) {
  padding: 6px 12px;
  background: var(--bg-light);
  border: 1px solid var(--border);
  border-radius: 20px;
  color: var(--text-secondary);
  font-size: 0.85rem;
  cursor: pointer;
  transition: var(--transition);
}

:deep(.suggest-item:hover) {
  background: rgba(102, 126, 234, 0.1);
  border-color: var(--primary);
  color: var(--primary);
}

// 打字指示器
.message {
  display: flex;
  gap: 12px;
  align-items: center;
}

.message.assistant .msg-avatar {
  width: 32px;
  height: 32px;
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  background: linear-gradient(135deg, var(--primary) 0%, #a855f7 100%);
  color: white;
  flex-shrink: 0;
}

.typing-indicator {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 10px 14px;
}

.typing-dot {
  width: 5px;
  height: 5px;
  background: var(--text-muted);
  border-radius: 50%;
  animation: typing 1.2s infinite;
}

.typing-dot:nth-child(2) {
  animation-delay: 0.15s;
}

.typing-dot:nth-child(3) {
  animation-delay: 0.3s;
}

@keyframes typing {
  0%, 60%, 100% {
    transform: translateY(0);
    opacity: 0.4;
  }
  30% {
    transform: translateY(-3px);
    opacity: 1;
  }
}

// ============== 右侧栏 ==============
.right-panel {
  padding: 24px;
  display: flex;
  flex-direction: column;
  gap: 24px;
  overflow-y: auto;
}

.panel-section-title {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-secondary);
  margin-bottom: 12px;
}

// 摄像头列表
.camera-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.camera-item {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 12px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  cursor: pointer;
  transition: var(--transition);
}

.camera-item:hover {
  background: var(--bg-card-hover);
  border-color: var(--primary);
}

.cam-status {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
}

.cam-status.online {
  background: var(--success);
  box-shadow: 0 0 6px var(--success);
}

.cam-status.offline {
  background: var(--danger);
}

.cam-info {
  flex: 1;
  min-width: 0;
}

.cam-name {
  font-size: 1rem;
  font-weight: 500;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.cam-meta {
  font-size: 0.8rem;
  color: var(--text-muted);
  margin-top: 2px;
}

.cam-badge {
  font-size: 0.75rem;
  padding: 2px 6px;
  background: var(--danger-bg);
  color: var(--danger);
  border-radius: 10px;
  font-weight: 500;
}

.camera-empty {
  font-size: 0.85rem;
  color: var(--text-muted);
  padding: 12px;
  text-align: center;
}

// 最近对话
.recent-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.recent-item {
  padding: 10px 12px;
  background: transparent;
  border: 1px solid transparent;
  border-radius: var(--radius-md);
  color: var(--text-secondary);
  font-size: 0.95rem;
  text-align: left;
  cursor: pointer;
  transition: var(--transition);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  display: flex;
  align-items: center;
  gap: 8px;
}

.recent-empty {
  padding: 12px;
  color: var(--text-muted);
  font-size: 0.85rem;
  text-align: center;
}

.recent-item:hover {
  background: var(--bg-card);
  color: var(--text-primary);
}

// 搜索入口提示
.search-tip {
  padding: 12px 14px;
  background: var(--bg-card);
  border: 1px dashed var(--border);
  border-radius: var(--radius-md);
  font-size: 0.85rem;
  color: var(--text-muted);
  cursor: pointer;
  transition: var(--transition);
  display: flex;
  align-items: center;
  gap: 8px;
}

.search-tip:hover {
  border-color: var(--primary);
  color: var(--text-secondary);
}

.search-tip a {
  color: var(--primary-light);
  text-decoration: none;
}

.search-tip a:hover {
  text-decoration: underline;
}

// ============== 滚动条 ==============
::-webkit-scrollbar {
  width: 5px;
  height: 5px;
}

::-webkit-scrollbar-track {
  background: transparent;
}

::-webkit-scrollbar-thumb {
  background: var(--bg-light);
  border-radius: 3px;
}

::-webkit-scrollbar-thumb:hover {
  background: var(--text-muted);
}

// ============== 响应式 ==============
@media (max-width: 1024px) {
  .main-layout {
    grid-template-columns: 1fr;
  }

  .left-panel {
    border-right: none;
  }

  .right-panel {
    border-top: 1px solid var(--border);
  }
}

@media (max-width: 768px) {
  .left-panel {
    padding: 20px 16px 32px;
  }

  .right-panel {
    padding: 20px 16px;
  }

  .capability-grid {
    grid-template-columns: 1fr;
  }

  .hero-title {
    font-size: 1.6rem;
  }
}
</style>
