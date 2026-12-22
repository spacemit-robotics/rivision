/**
 * Chat Store - manages chat messages and SSE streaming
 */

import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import client, { chatApi, sessionApi, agentApi, getCurrentUserId, preferencesApi } from '@/api/client'
import { dispatchSSEEvents, isAbortError, type StreamCallbacks } from '@/api/chatStream'
import type { ChatMessage, PluginPayload, Session, AgentStep } from '@/types'
import { getSessions, deleteSession as apiDeleteSession, createSession, updateSession as apiUpdateSession } from '@/api/sessions'
// ★ P0-2 (2026-10-23): 已移除 `import { computeConfirmTokenKey } from '@/utils/security'`.
//   该函数依赖 crypto.subtle, 在 HTTP (非 secure context) 下为 undefined,
//   且其 JS 实现无法复现 Go 的 json.Marshal 规则 (key 排序 + HTML 转义).
//   confirm_key 现由后端下发并原样回传 —— 见 sendMessageWithConfirm 的注释.

export const useChatStore = defineStore('chat', () => {
  // State
  const messages = ref<ChatMessage[]>([])
  const sessionId = ref<string>('')
  const currentMessage = ref<string>('')
  // ★ 摄像头范围选择 (供 CameraPanelSidebar 组件双向绑定).
  //   空数组 = broadcast (搜索所有摄像头); 非空 = 限定 camera_ids 传给 Hub.
  //   Hub 端在 chat/router.go:179 写入 sess.CameraIDs, 各 Agent 透传到 SearchEngine.
  //   不持久化到 localStorage: 用户每次刷新页面可重选, 避免"上次选择已失效"误导.
  const currentCameraIds = ref<string[]>([])
  // ★ 方案 B (2026-10-21): 位置范围选择 (供 CameraPanelSidebar / composer 绑定).
  //   与 currentCameraIds 并存, 语义是 "选中整个位置", 而非位置下的具体摄像头.
  //   空数组 = 不按位置过滤; 非空 = 该位置下的所有摄像头都纳入查询范围.
  //   与 currentCameraIds 是 **并集** 关系 (Hub 端 router.go 会做 union).
  //   持久化策略与 camera_ids 一致: 写 hub preferences, 失败降级 localStorage.
  const currentLocations = ref<string[]>([])
  // ★ FIX (2026-10-21): 时间范围选择 (供 ChatHeader/工具栏绑定).
  //   null = 不传 time_range, 让后端 IntentParser 用自然语言解析 (默认).
  //   非 null = 时间范围已选, 前端直接传 Hub, 不依赖 NLP (可靠性).
  //   预置选项 (今天/昨天/本周/自定义), 不持久化, 每次会话新选.
  const currentTimeRange = ref<{ start: number; end: number } | null>(null)
  const isStreaming = ref(false)
  const isLoading = ref(false)
  const error = ref<string | null>(null)
  const currentPlugins = ref<PluginPayload[]>([])
  const currentAgentSteps = ref<AgentStep[]>([])  // ★ Agent Trail 累积
  const sessions = ref<Session[]>([])

  // ============================================================
  // ★★★ P0 (2026-11-10, bug #stop-button-ineffective): 中断控制
  // ============================================================
  //
  // ★ 问题:
  //   "停止"按钮此前**完全没有接任何逻辑** ——
  //   onSendClick → handleSend → `if (chatStore.isStreaming) return` 直接返回;
  //   且 SSE 用裸 fetch + reader.read(), 没有 AbortController ⇒ 无从中断.
  //   用户点停止后只能干等后端跑完 (实测 35-40s).
  //
  // ★ 三层中断 (从外到内):
  //   1. AbortController.abort()  → 断开 fetch + 中断流读取 (最快, 立即)
  //   2. POST /api/v1/chat/cancel → 服务端主动 cancel 该 request_id 的 ctx
  //      (兜底: AbortController 依赖 TCP 断开, nginx 缓冲/网络半开时不可靠)
  //   3. 后端 ctx 取消 → 全链路级联 (LLM 流 / Agent / Worker HTTP 检索)
  //
  // ★ 为什么 request_id 必须由前端生成并随请求带上:
  //   服务端需要一把"钥匙"才能知道该取消哪个 ctx. 它不能自己生成 ——
  //   因为取消请求是**另一次** HTTP 请求, 服务端无从把两次请求关联起来.
  let abortController: AbortController | null = null
  // 当前请求的标识 —— 供 /chat/cancel 端点定向取消.
  let currentRequestId: string | null = null
  // ★ 用户是否**主动请求过停止** (P0, 2026-11-10).
  //
  // ★ 为什么需要这个显式标志 (而不只看 AbortError):
  //   stopStreaming() 会把 abortController 置为 null (释放资源),
  //   于是 catch 块里 `abortController?.signal.aborted` 读到 undefined.
  //   而某些环境在 abort 时抛的异常未必带 name="AbortError"
  //   (例如 fetch 已 resolve 后再 abort, 抛的是 TypeError).
  //   ⇒ 用显式标志兜底, 保证"用户主动停止"**永远**被识别为停止而非故障.
  let stopRequested = false

  /**
   * 中断当前进行中的请求 (P0, 2026-11-10).
   *
   * 用户点"停止"时调用. 三层中断同时触发, 见上方说明.
   *
   * ★ 语义要点: **不报错**.
   *   用户主动停止不是故障 ⇒ 不设置 error, 不弹红色提示, 保留已收到的内容.
   *   (对比: 连接意外中断才应该报错 —— 那是真故障)
   */
  const stopStreaming = async () => {
    if (!isStreaming.value) {
      console.info('[chatStore.stopStreaming] nothing to stop')
      return
    }

    const requestId = currentRequestId
    console.info('[chatStore.stopStreaming] aborting stream', { requestId })

    // ★ 标记"用户主动停止" —— 供 catch 块识别, 避免误报为故障.
    stopRequested = true

    // 1) 立即断开前端 (中止 fetch 与流读取)
    if (abortController) {
      abortController.abort()
    }

    // 2) 通知服务端主动取消 (不依赖 TCP 断开)
    //
    // ⚠️ 失败**不影响** UI: 用户点停止的心愿是"别再跑了".
    //   若请求其实已跑完, 心愿已达成 ⇒ 静默忽略错误.
    if (requestId) {
      try {
        await chatApi.cancelMessage(requestId)
      } catch (e) {
        console.warn('[chatStore.stopStreaming] cancel endpoint failed (ignored):', e)
      }
    }

    // ★★★ 只清理"自己那一次请求"的状态 (竞态修复).
    //
    //   【问题】上面的 await 期间, 用户可以发出下一条消息 (abort 让旧请求
    //   的 finally 先跑完并解除发送限制). 若无条件把 isStreaming/isLoading
    //   置 false, 新请求的"停止"按钮会消失, 甚至允许再发一条.
    //
    //   【修法】仅在 currentRequestId 仍是本次请求 (或已被清空) 时才收尾.
    //   新请求会写入新的 id, 此时这里什么都不做.
    if (currentRequestId === requestId || currentRequestId === null) {
      isStreaming.value = false
      isLoading.value = false
    } else {
      console.info('[chatStore.stopStreaming] a newer request is in flight; keeping its streaming state', {
        stoppedRequestId: requestId,
        currentRequestId,
      })
    }
  }

  /**
   * 是否可以停止 (供 UI 决定按钮态).
   *
   * 与 isStreaming 的区别: isStreaming 覆盖整个"请求中"周期,
   * 而"停止"只在**流式输出中**才有意义.
   */
  const canStop = computed(() => isStreaming.value)

  // ============================================================
  // 危险操作二次确认 Tokens
  // confirmTokens: { [confirm_key]: { agent_name, action_name, args, confirm_key } }
  //
  // ★ P0-2 (2026-10-23): confirm_key 由**后端下发**, 前端不再自己算 hash.
  //   旧实现要本地算 SHA-256, 但 (a) crypto.subtle 在 HTTP 下不可用,
  //   (b) Go/JS 的 JSON 序列化规则不同 (排序/HTML 转义) 算出不同值.
  // ============================================================
  const confirmTokens = ref<Record<string, {
    messageId: string         // 哪个 message 需要更新
    agentName: string         // 发起请求的 agent
    actionName: string        // 操作名 (如 "escalate")
    args: Record<string, any> // 原始参数 (确认时的那份, 回传时不得重建)
    confirmKey: string        // ★ P0-2: 后端下发的 TokenForArgs, 原样回传
    // ★ G-17 (2026-10-30): 确认后走哪条通道.
    //
    //   'chat'   —— LLM 路径: 走 /chat 的 confirmed_tool_calls 直执行通道.
    //   'invoke' —— 直调路径: 走 /agents/:name/invoke 带 confirm_key 再次调用.
    //
    //   ★ 为什么必须区分 (不是"都行"):
    //     后端票据绑定 (agent, args, session, user) 且**一次性**.
    //     直调路径签发的票据绑定的是**直调会话**; 若确认后改走 /chat,
    //     校验用的是聊天会话的 session id ⇒ session 绑定可能不匹配
    //     (ErrTicketScopeMismatch) ⇒ 用户点了确认却报错.
    //     ⇒ 票据从哪来, 就回哪去.
    via?: 'chat' | 'invoke'
    // ★ G-17 (2026-10-30): 票据绑定的 session_id (直调路径下由后端下发).
    //
    //   后端票据绑定 session ⇒ 确认时必须用**同一个** session_id 才能通过校验.
    //   直调路径每次可能新建会话, 客户端无法预先知道 ⇒ 由后端在
    //   confirm_required 事件里下发 ⇒ 这里原样带回.
    //
    //   ★ 不带这个字段 ⇒ 确认往返 100% 失败 ("确认凭证不属于当前会话").
    sessionId?: string
  }>>({})

  /** 存储待确认的 token */
  const addConfirmToken = (token: string, ctx: {
    messageId: string; agentName: string; actionName: string
    args: Record<string, any>; confirmKey: string
    via?: 'chat' | 'invoke'; sessionId?: string
  }) => {
    confirmTokens.value[token] = ctx
    console.log('[confirmTokens] added', token, ctx)
  }

  /** 获取并清除已使用的 token (一次性) */
  const consumeConfirmToken = (token: string) => {
    const ctx = confirmTokens.value[token]
    delete confirmTokens.value[token]
    return ctx
  }

  /** 检查是否有待确认的 token */
  const hasConfirmToken = (token: string) => token in confirmTokens.value

  // Computed
  const hasMessages = computed(() => messages.value.length > 0)
  const lastMessage = computed(() => messages.value[messages.value.length - 1])

  // Generate unique ID
  // 注意: window.crypto.randomUUID 仅在 secure context (https / localhost) 可用
  // 187 部署为 http:// 内网, 必须用 fallback 否则 sendMessage 同步抛 TypeError
  const generateId = (): string => {
    try {
      if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
        return crypto.randomUUID()
      }
    } catch { /* fallthrough */ }
    // Fallback: RFC4122 v4-ish UUID
    return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, c => {
      const r = (Math.random() * 16) | 0
      const v = c === 'x' ? r : (r & 0x3) | 0x8
      return v.toString(16)
    })
  }

  // Format current time
  const now = () => new Date()

  // ============================================================
  // ★ P0 (2026-11-10, bug #stop-button-ineffective): 中断相关工具
  // ============================================================

  /**
   * 生成请求标识 (P0, 2026-11-10).
   *
   * 复用 generateId 的实现 (crypto.randomUUID + RFC4122 fallback),
   * 因为它在 HTTP (非 secure context) 下也能工作 ——
   * 而 crypto.randomUUID 在部分环境下不可用.
   */
  const generateRequestId = (): string => generateId()

  /**
   * 判断异常是否是"主动中断"产生的 AbortError.
   *
   * ★ 2026-11-10: 原本此处有一份**独立副本** (与 api/chatStream.ts 的
   *   isAbortError 语义重复). 现统一改为 import 共享实现, 消除双份逻辑漂移风险:
   *   · 两处语义必须严格一致 (一处漏改就会让"停止"被当成故障);
   *   · 共享实现覆盖三种来源 (DOMException / name / message).
   */

  /**
   * 在被主动停止的消息末尾追加"已停止"标记 (P0, 2026-11-10).
   *
   * ★ 为什么**保留**已收到的内容而不是清空:
   *   用户点停止时, 前面已经流出来的部分可能是有效结果 (如已渲染的卡片、
   *   已得出的结论). 清空等于让用户白等.
   *
   * ★ 为什么需要一个显式标记:
   *   否则用户看到一段戛然而止的内容, 不知道是"回答就这么多"还是"被截断了".
   *   标记消除了这种歧义 —— 这是"可解释性"的基本要求.
   */
  const markMessageStopped = (msg: ChatMessage | undefined) => {
    if (!msg) return
    msg.isStreaming = false
    // 已有"已停止"标记则不重复追加.
    if (msg.content.includes(STOPPED_MARKER)) return
    const prefix = msg.content.trim() ? msg.content + '\n\n' : ''
    msg.content = prefix + STOPPED_MARKER
  }

  // 停止标记文案 (P0, 2026-11-10).
  const STOPPED_MARKER = '⏹️ 已停止生成'

  // ★ P0 FIX (2026-10-14): 清洗 LLM 复读 tool result 的 JSON 块
  // 触发场景: search_events 返回 tool result (一段 JSON 字符串) → LLM 总结时
  //   在 content 里复读, 出现 "找到 1 条相关记录... [{...},{...}]"
  // 策略: 在流结束后, 扫描 content 末尾的 JSON 块 ([...] / {...}) 截断到它之前
  //   - 优先按 [ 或 { 截断 (常见 tool result 模式)
  //   - 如果 content 里有正常段落, 保留前面 summary 文本
  //   - trim 末尾空白
  const stripTrailingJsonDump = (text: string, plugins?: any[]): string => {
    if (!text) return text
    let cleaned = text

    // 检测 "LLM 复读 tool result" 模式:
    //   "找到 N 条相关记录... [{\"data\":...}]"
    //   "找到 N 条相关记录... {\"data\":...}"
    // 截断策略: 找到最后一个 [\n 或 {\n (行首 JSON) 之前
    const lines = cleaned.split('\n')
    let cutAt = -1
    for (let i = lines.length - 1; i >= 0; i--) {
      const line = lines[i].trim()
      if (line.startsWith('[') || line.startsWith('{')) {
        // 验证: 这一行的内容确实是 JSON (首尾配对)
        const bracket = line[0]
        const close = bracket === '[' ? ']' : '}'
        if (line.endsWith(close) || line.endsWith(close + ',')) {
          cutAt = i
        }
        break
      }
      // 遇到非 JSON 起头的行就停止扫描
      if (line.length > 0 && !line.match(/^[\s,[\{]/)) break
    }
    if (cutAt > 0) {
      cleaned = lines.slice(0, cutAt).join('\n')
    }

    // 二次清洗: 如果有 plugins (说明 data event 已渲染卡片), 清除任何残余
    // "...时间范围: ...\n[{\"data\":...}]" 模式 (无换行的紧凑形式)
    if (plugins && plugins.length > 0) {
      // 查找 content 中第一个孤立的 [ 或 { (前面不是标点)
      const idx = cleaned.search(/[\[\{]\s*[\{\[]/)
      if (idx > 20) {
        // 保留前 20 字符以上才截断, 避免误伤短文本
        cleaned = cleaned.slice(0, idx)
      }
    }

    return cleaned.replace(/[\s\n]+$/, '')
  }

  // Load sessions
  // 后端实际返回: { sessions: SessionListItem[], total, limit, offset }
  //   SessionListItem = {id, user_id, messages, created_at, updated_at}
  //   created_at/updated_at 是 ISO 时间字符串, 转成 number (ms timestamp)
  // 兼容两种格式: 纯数组 (旧) 或包装对象 (新)
  const loadSessions = async () => {
    try {
      // P0: 优先用登录用户的 ID
      const userId = getCurrentUserId()
      const data = await getSessions(userId)
      let list: any[] = []
      if (Array.isArray(data)) {
        list = data
      } else if (data && typeof data === 'object') {
        const anyData = data as any
        list = anyData.sessions ?? anyData.data ?? anyData.items ?? []
      }
      // 转换: SessionListItem (created_at=string ISO, 含 title) → Session (created_at=number)
      sessions.value = (Array.isArray(list) ? list : []).map((s: any) => {
        const created = typeof s.created_at === 'string'
          ? new Date(s.created_at).getTime()
          : (s.created_at ?? Date.now())
        const updated = typeof s.updated_at === 'string'
          ? new Date(s.updated_at).getTime()
          : (s.updated_at ?? created)
        // title: 后端从首条 user message 提取 (前 30 字)
        // 兜底: 兼容历史数据 (无 title) 用消息数生成
        const msgs = s.messages ?? 0
        const serverTitle = (s.title ?? '').toString().trim()
        const name = serverTitle || (msgs > 0 ? `对话 (${msgs} 条消息)` : '新对话')
        return {
          id: s.id,
          user_id: s.user_id ?? '',
          name,
          created_at: created,
          updated_at: updated,
          messages_count: msgs,
        } as Session
      })
    } catch (e) {
      console.error('Failed to load sessions:', e)
      sessions.value = []
    }
  }

  // Load session - 真正加载历史消息
  // 1) GET /api/v1/sessions/:id/messages 拿到完整对话
  // 2) 把消息装到 messages.value
  // 3) 把 session id 写到 sessionId.value, 后续 sendMessage 会续接
  const loadSession = async (id: string) => {
    // ★ P0 FIX (2026-10-16, bug #messages-not-cleared-on-switch):
    //   之前: 直接 await, 然后赋值 messages. 失败 catch 时 messages 保留旧数据
    //   → 切换到空 session 时显示旧内容. 同时 set sessionId 前先清 messages,
    //   防止 ChatView 在 await 期间渲染旧 messages.
    //   修复: 进入时立即清空 (loading 状态), 拿到结果再赋值, 失败时 messages 保持空.
    const previousSessionId = sessionId.value
    const previousMessages = messages.value
    // 1) 立即清空 (loading 态), 避免渲染旧消息
    messages.value = []
    currentMessage.value = ''
    currentPlugins.value = []
    currentAgentSteps.value = []
    error.value = null
    // 2) 标识正在加载, ChatView 可显示 loading (可选, 目前不显示避免抖动)

    try {
      // 拿消息
      const res = await client.get<{ session_id: string; messages: any[]; total: number }>(
        `/sessions/${id}/messages`
      )
      const data = res.data
      const msgs = (data?.messages || []).map((m: any, idx: number) => {
        // 后端返回 {role, content, timestamp, plugins}, timestamp 是 ISO string
        const ts = typeof m.timestamp === 'string'
          ? new Date(m.timestamp).getTime()
          : (m.timestamp ?? Date.now())
        return {
          id: `${id}-${idx}-${ts}`,
          role: (m.role || 'user') as ChatMessage['role'],
          content: m.content || '',
          timestamp: ts,
          // ★ P0 FIX (2026-10-15, bug #history-missing-plugin): 从后端返回的 plugins 字段读取,
          //   后端在 session 存储时已将 agent 原始 plugin 数据写入 tool 消息.
          plugins: Array.isArray(m.plugins) ? m.plugins : [],
          isStreaming: false,
        } as ChatMessage
      })
      // ★ 防 race: 如果 await 期间用户又切了别的 session, 丢弃旧结果
      if (sessionId.value !== previousSessionId && sessionId.value !== id) {
        console.warn('[loadSession] session changed during await, dropping result',
          { previous: previousSessionId, requested: id, current: sessionId.value })
        // 把 previousMessages 恢复 (用户切回去会看到)
        return
      }
      sessionId.value = id
      messages.value = msgs
    } catch (e) {
      console.error('Failed to load session:', e, { id })
      // 兜底: 保持 messages.value = [] (不要回退到 previousMessages, 因为可能是别的 session 的内容)
      // 但还是把 sessionId 设上, 用户能从侧栏看到这是当前 session
      sessionId.value = id
    }
  }

  // Delete session
  const deleteSession = async (id: string) => {
    try {
      await apiDeleteSession(id)
      sessions.value = sessions.value.filter(s => s.id !== id)
      if (sessionId.value === id) {
        sessionId.value = ''
        messages.value = []
      }
    } catch (e) {
      console.error('Failed to delete session:', e)
    }
  }

  // Update session (重命名, 后端字段是 title)
  const updateSession = async (id: string, data: { title?: string }) => {
    try {
      await apiUpdateSession(id, data)
      // 重新拉取 sessions, 让侧栏展示新名称 (后端从 metadata["title"] 读)
      await loadSessions()
    } catch (e) {
      console.error('Failed to update session:', e)
    }
  }

  // Actions
  const sendMessage = async (
    query: string,
    options?: {
      agent_names?: string[]
      // ★ P0-FIX: 透传 camera_ids — 让用户从 UI 选定的摄像头范围传到 Hub,
      //   Hub 端 chat/router.go:179 写入 sess.CameraIDs, 各 Agent (search/summarize/advice/report/trend)
      //   已在 internal/agent/agents/common/*.go 全部支持 session.CameraIDs 透传到 SearchEngine.
      //   SearchEngine 再根据 camera_ids 在 Worker 端 SQLite/向量库上做 IN 过滤.
      //   之前前端 store 漏接这个字段, 即便 api/client.ts 已经声明, 也传不到 Hub.
      camera_ids?: string[]
      // ★ 方案 B (2026-10-21): 位置范围透传 (如 "前区").
      //   Hub 端 router.go 展开成 CameraIDs 后写入 session, 与 camera_ids 是并集.
      //   优先级: options.locations 优先 (临时覆盖), 否则用 store.currentLocations.
      locations?: string[]
      attachments?: Array<{ url: string; type: string; name: string; media_id: string }>
      // ★ P1: 危险操作二次确认 token (旧协议, 保留兼容)
      confirm_tokens?: Record<string, string>
      // ★★★ P0-3 (2026-10-23): 已确认调用的直执行通道 (新协议).
      //   用户点"确认"后, 把 confirm 事件里的 (agent_name, args, confirm_key)
      //   **原样**回传, 后端直接执行, **不再经过 LLM**.
      //   与 confirm_tokens 的区别: 后者依赖 LLM 重新生成相同 args,
      //   实测不可能做到 (args 每次都不同) ⇒ 永远不放行.
      confirmed_tool_calls?: Array<{
        agent_name: string
        args: Record<string, any>
        confirm_key: string
      }>
      // ★ FIX (2026-10-21): 时间范围临时覆盖 (TimeRangeSelector / ChatHeader 选定).
      //   优先级: options.time_range > store.currentTimeRange > undefined (走后端 NLP).
      //   单位是 Unix 秒, 与后端 ResolveTimeRange 的契约一致.
      time_range?: { start: number; end: number } | null
      // ★ UX (2026-10-15, bug #mention-show-internal-name):
      //   user message 在 UI 上显示的文本. 通常包含 @label (e.g. "@事件搜索 行人"),
      //   而 query (传给后端) 是 cleanQuery (剥掉 @label/name, 只剩 "行人").
      //   历史回查时, 用户看到的是 display_text, 才知道当时选了哪个 agent.
      //   如果不传, 退化用 query.
      display_text?: string
    },
  ) => {
    // ★★ 2026-10-30 (G-17): 空 query **不总是**非法.
    //
    //	直执行通道 (confirmed_tool_calls) 的语义是"用用户确认过的那份 args
    //	直接执行", **不需要**自然语言 query —— 后端 HandleChat 也已放开
    //	"query 为空但有 confirmed_tool_calls ⇒ 合法".
    //
    //	★ 旧实现 `if (!query.trim()) return` 会让**确认后的重发根本没发出去**:
    //	  store.sendMessageWithConfirm 正是用空 query 调 sendMessage 的
    //	  ⇒ 用户点"确认"后什么都没发生 (断链现象).
    //
    //	★ 修复: 仅当既没有 query **也没有**已确认调用时才 return.
    const hasConfirmedCalls = !!options?.confirmed_tool_calls?.length
    if (!query.trim() && !hasConfirmedCalls) return

    // myRequestId 记录本次请求的 id, 供 finally 判断"这些全局状态是否还属于我".
    let myRequestId: string | null = null

    // Add user message
    //
    // ★ 2026-10-30 (G-17): 直执行通道 (confirmed_tool_calls) 没有 query,
    //   此时**不创建空的用户消息** —— 否则聊天记录里会出现一条空消息,
    //   用户看到"自己发了一条空白消息却执行了操作", 语义混乱.
    //   真正的语义由 sendMessageWithConfirm 插入的"⏳ 正在执行: …"承担.
    if (query.trim() || options?.display_text) {
      const userMessage: ChatMessage = {
        id: generateId(),
        role: 'user',
        // ★ UX (2026-10-15): 用 display_text (含 @label) 渲染, 让历史回查时
        //   能看出当时选了什么 agent. 比如 "@事件搜索 行人" 而不是 "行人".
        content: options?.display_text || query,
        timestamp: now(),
        plugins: [],
      }
      messages.value.push(userMessage)
    }

    // Optimistic: 立即在侧栏显示新对话 (避免后端未返回 sessionId 时侧栏空白)
    // ★ P0 FIX (2026-10-15, bug #session-id-lost-in-sse): 后端 ToSSEEvent 已修复,
    //   SSE session 事件会正确带回 session_id. 这里不预占 UUID, 避免前端/后端 ID 失配
    //   导致的"侧栏出现两个 session"问题. 而是用一个 sentinel id 标记 optimistic session,
    //   loadSessions 完成后会被后端真实 session 覆盖.
    const optimisticSession: Session = {
      id: sessionId.value || `optimistic-${generateId()}`,  // 仅前端临时占位
      name: query.slice(0, 24),  // 取前 24 字符作为对话名
      created_at: now().getTime(),
      updated_at: now().getTime(),
      user_id: '',
      messages_count: 1,
    }
    // 去重: 同 id 不重复 push
    if (!sessions.value.find(s => s.id === optimisticSession.id)) {
      sessions.value.unshift(optimisticSession)
    }
    
    // Reset streaming state
    isStreaming.value = true
    isLoading.value = true
    error.value = null
    currentMessage.value = ''
    currentPlugins.value = []
    currentAgentSteps.value = []  // ★ 重置 Agent Trail
    
    // Create placeholder for assistant message
    const assistantMessageId = generateId()
    const assistantMessage: ChatMessage = {
      id: assistantMessageId,
      role: 'assistant',
      content: '',
      timestamp: now(),
      plugins: [],
      isStreaming: true,
      agentSteps: [],  // ★ 初始化空 trail
    }
    messages.value.push(assistantMessage)
    
    try {
      // Send SSE request (★ 透传 agent_names 以支持 @mention 指定 Agent, attachments 多模态, camera_ids 限定摄像头范围)
      // ★ P0-FIX: 合并显式 options.camera_ids 与 store 中 currentCameraIds 状态
      //   - options.camera_ids 优先 (调用方可临时覆盖, 比如单次查询)
      //   - 否则用 store.currentCameraIds (CameraPanelSidebar 组件绑定的状态)
      //   - 都为空 → undefined → 后端 broadcast
      const cameraIdsToSend = (options?.camera_ids && options.camera_ids.length > 0)
        ? options.camera_ids
        : (currentCameraIds.value.length > 0 ? currentCameraIds.value : undefined)
      // ★ 方案 B (2026-10-21): 位置范围透传.
      //  - options.locations 优先 (临时覆盖, 如 @菜单里点了某个位置)
      //  - 否则用 store.currentLocations (sidebar 位置组复选)
      //  - 都为空 → undefined → 后端不按位置过滤
      // 与 camera_ids 是并集关系, 两者会同时发给 Hub.
      const locationsToSend = (options?.locations && options.locations.length > 0)
        ? options.locations
        : (currentLocations.value.length > 0 ? currentLocations.value : undefined)
      // ★ FIX (2026-10-21): 透传 time_range (如果用户在工具栏选了)
      //  - options.time_range 优先 (临时覆盖)
      //  - 否则用 store.currentTimeRange (ChatHeader 选定的)
      //  - 都为 null → undefined → 后端 IntentParser 自然语言解析
      const timeRangeToSend = options?.time_range ?? currentTimeRange.value ?? undefined

      // ★★★ P0 (2026-11-10, bug #stop-button-ineffective): 建立中断句柄.
      //
      //	每次请求一个独立的 AbortController + request_id:
      //	  - AbortController → 让"停止"能真正中断 fetch 与流读取;
      //	  - request_id     → 让"停止"能触发服务端的主动取消 (兜底 TCP 不可靠).
      //
      //	⚠️ 必须**每次新建**而不是复用同一个:
      //	  AbortController 一旦 abort 就永久 aborted, 复用会让第二次请求
      //	  立刻失败 (实测症状: 停止一次后再也发不出消息).
      abortController = new AbortController()
      currentRequestId = generateRequestId()
      // ★ 记下本次请求的 id: finally 只能清理属于**自己**的全局状态,
      //   否则会误清后一条请求的状态 (见 finally 中的说明).
      myRequestId = currentRequestId
      // ★ 重置"用户主动停止"标志 —— 上一次的停止不应影响本次请求.
      stopRequested = false

      const response = await chatApi.sendMessage({
        query,
        session_id: sessionId.value || undefined,
        stream: true,
        agent_names: options?.agent_names,
        camera_ids: cameraIdsToSend,
        locations: locationsToSend,
        time_range: timeRangeToSend || undefined,
        attachments: options?.attachments,
        confirm_tokens: options?.confirm_tokens,
        // ★ P0-3: 直执行通道 (与 query 互斥时也可单独成立)
        confirmed_tool_calls: options?.confirmed_tool_calls,
        // ★ P0 (2026-11-10): 中断信号 + 请求标识
        signal: abortController.signal,
        request_id: currentRequestId,
      })
      // ★ DEBUG (2026-10-15): 追踪 sessionId 在 sendMessage 时的实际值
      console.log('[chatStore.sendMessage] request body', {
        sessionId_at_request: sessionId.value || undefined,
        query,
        agent_names: options?.agent_names,
      })
      
      if (!response.ok) {
        throw new Error(`HTTP error! status: ${response.status}`)
      }
      
      // Stream callbacks
      const callbacks: StreamCallbacks = {
        onSession: (id) => {
          // ★ DEBUG (2026-10-15): 追踪 SSE session 事件
          console.log('[chatStore.sendMessage] SSE session event', { newSessionId: id, before: sessionId.value })
          sessionId.value = id
        },
        
        onTextDelta: (delta) => {
          currentMessage.value += delta
          // Update assistant message content
          const msg = messages.value.find(m => m.id === assistantMessageId)
          if (msg) {
            msg.content = currentMessage.value
          }
        },
        
        onData: (payload) => {
          // Handle data event with plugin payload
          // ★ P0 FIX (2026-10-21): 同 onComponentDelta, 摊平 data/payload
          if (payload?.type) {
            const normalized = (payload as any).data || (payload as any).payload
              ? { ...(payload as any).data, ...(payload as any).payload, type: payload.type,
                  data: (payload as any).data ?? (payload as any).payload }
              : payload
            currentPlugins.value.push(normalized as PluginPayload)
            const msg = messages.value.find(m => m.id === assistantMessageId)
            if (msg) {
              msg.plugins = [...currentPlugins.value]
            }
          }
        },
        
        onComponentDelta: (component) => {
            // ★ P0 FIX (2026-10-21, bug #plugin-data-not-flattened):
            //   后端 NewDataEvent 的 payload 形状是 { type: "alert_list", data: {...} },
            //   即业务字段被包在 data 里. 但所有 plugin 组件 (AlertGroupCard 等)
            //   都按 plugin.xxx 读平铺字段 → 读不到 → 渲染空白.
            //   这里统一把 data/payload 摊平到 plugin 顶层 (data 保留, 兼容双读).
            const normalized = component?.data || component?.payload
              ? { ...(component as any).data, ...(component as any).payload, type: component.type,
                  data: (component as any).data ?? (component as any).payload }
              : component
            // Merge component deltas
            if (normalized?.type) {
              const existingIndex = currentPlugins.value.findIndex(
                p => p.type === normalized.type
              )
              if (existingIndex >= 0) {
                currentPlugins.value[existingIndex] = {
                  ...currentPlugins.value[existingIndex],
                  ...normalized,
                }
              } else {
                currentPlugins.value.push(normalized as PluginPayload)
              }
              
              const msg = messages.value.find(m => m.id === assistantMessageId)
              if (msg) {
                msg.plugins = [...currentPlugins.value]
              }
            }
          },
        
        onIntent: (intent) => {
          // ★ P1 FIX (2026-10-16, bug #intent-event-missing):
          //   后端 PreRouter 命中后 emit intent 事件, 前端 chatStream.ts 的 onIntent 回调触发.
          //   用来:
          //   1) UI 显示"🎯 正在调用 [事件摘要] Agent" (让用户感知 LLM 选了什么)
          //   2) 累积到 currentAgentSteps, 配合 onAgentStart/onAgentEnd 形成完整 Agent Trail
          //   3) Source=none 时显示"未识别明确意图, 尝试通用模式..."
          const source = intent.source as string
          const agentNames = (intent.agent_names as string[]) || []
          const confidence = intent.confidence as number | undefined
          const reason = intent.reason as string | undefined
          
          console.log('[chatStore.sendMessage] SSE intent event',
            { source, agentNames, confidence, reason })
          
          if (agentNames.length > 0) {
            // 预创建一个 "pending" 状态的 Agent Step, 后续 onAgentStart 会更新它
            agentNames.forEach(agentName => {
              const step: AgentStep = {
                id: `${agentName}-preroute-${Date.now()}`,
                agentName,
                status: 'pending',
                startTime: Date.now(),
                args: { source, confidence, reason },
              }
              currentAgentSteps.value = [...currentAgentSteps.value, step]
            })
            const msg = messages.value.find(m => m.id === assistantMessageId)
            if (msg) {
              msg.agentSteps = [...currentAgentSteps.value]
            }
          } else if (source === 'none') {
            // Fallthrough 提示
            console.info('[PreRouter] no clear intent, falling through to soft path:', reason)
          }
        },
        
        onAction: (label, actionType, actionPayload) => {
          // ★ P0 FIX (2026-10-22, bug #sse-action-event-dropped):
          //   后端 AlertAgent.handleAnalyze 会发 3 个 action 事件
          //   (acknowledge_alert / escalate_alert / ignore_alert, alert.go:606-613),
          //   走 EventAction → chat.EventAction → SSE event_type=action.
          //   chatStream.ts 的 case 'action' 会调本回调, 但之前**没有实现**,
          //   事件被静默丢弃 —— 走 LLM 路径做告警分析时看不到可点按钮.
          //   现在: 转成 plugin 追加到消息, 渲染成可点击的 action 卡片.
          console.log('[chatStore.sendMessage] SSE action event', { label, actionType })
          const plugin = {
            type: 'action',
            label,
            action_type: actionType,
            payload: actionPayload,
          }
          currentPlugins.value.push(plugin as PluginPayload)
          const msg = messages.value.find(m => m.id === assistantMessageId)
          if (msg) {
            msg.plugins = [...currentPlugins.value]
          }
        },

        onAgentStart: (agentName, args) => {
          // ★ Agent Trail: 累积到 currentAgentSteps
          const step: AgentStep = {
            id: `${agentName}-${Date.now()}`,
            agentName,
            status: 'running',
            startTime: Date.now(),
            args,
          }
          currentAgentSteps.value = [...currentAgentSteps.value, step]
          const msg = messages.value.find(m => m.id === assistantMessageId)
          if (msg) {
            msg.agentSteps = [...currentAgentSteps.value]
          }
        },
        
        onAgentEnd: (agentName) => {
          // ★ Agent Trail: 标记为 success
          currentAgentSteps.value = currentAgentSteps.value.map(s => {
            if (s.agentName === agentName && s.status === 'running') {
              return { ...s, status: 'success', endTime: Date.now() }
            }
            return s
          })
          const msg = messages.value.find(m => m.id === assistantMessageId)
          if (msg) {
            msg.agentSteps = [...currentAgentSteps.value]
          }
        },
        
        onAgentError: (agentName, errorMsg) => {
          // ★ Agent Trail: 标记为 error
          currentAgentSteps.value = currentAgentSteps.value.map(s => {
            if (s.agentName === agentName && s.status === 'running') {
              return { ...s, status: 'error', endTime: Date.now(), errorMessage: errorMsg }
            }
            return s
          })
          const msg = messages.value.find(m => m.id === assistantMessageId)
          if (msg) {
            msg.agentSteps = [...currentAgentSteps.value]
          }
        },

        onProgress: (percent, message) => {
          // ★ P1-FIX: Progress 事件独立存储, 不依赖 plugin 数组
          // 用于 videoCard / AgentTrail 显示 "正在查询摄像头列表... 20%"
          const msg = messages.value.find(m => m.id === assistantMessageId)
          if (msg) {
            // 始终更新 progress, 即使还没有 plugin (防止先 progress 后 data 的 race)
            msg.progress = { percent, message: message || '' }
            if (currentPlugins.value.length > 0) {
              // 同时更新最后一个 plugin 的状态 (向后兼容)
              const lastIdx = currentPlugins.value.length - 1
              const updated = { ...currentPlugins.value[lastIdx] }
              updated.status_message = message || ''
              updated.percent = percent
              msg.plugins = [
                ...currentPlugins.value.slice(0, lastIdx),
                updated,
                ...currentPlugins.value.slice(lastIdx + 1),
              ]
            }
          }
        },
        
        onDone: (summary, totalMs) => {
          console.log('Stream done', { summary, totalMs })
        },
        
        onError: (errorMsg) => {
          error.value = errorMsg
          console.error('Stream error:', errorMsg)
        },
      }
      
      // Process SSE stream
      //
      // ★ P0 (2026-11-10, bug #stop-button-ineffective):
      //   传入 abort signal ⇒ "停止"能真正中断流读取.
      await dispatchSSEEvents(response, callbacks, abortController?.signal)

      } catch (e) {
        // ★★★ P0 (2026-11-10, bug #stop-button-ineffective): 区分"主动停止"与"真故障".
        //
        //	用户点"停止" ⇒ fetch 抛 AbortError ⇒ 这里捕获.
        //	★ 这**不是**错误:
        //	  - 不设 error (不弹红色横幅);
        //	  - 不 push "连接中断" 的错误消息;
        //	  - 保留已经收到的内容, 并在消息末尾标记"已停止".
        //
        //	理由: 用户是自己点的停止, 把它当故障汇报等于"冤枉"用户,
        //	同时还会把已经流出来的有效内容 (比如已渲染的结果卡片) 搞乱.
        //
		//	★ 三重判据 (任一命中即视为"主动停止"):
		//	  1. stopRequested   —— 显式标志 (最可靠)
		//	  2. AbortError      —— 标准中断异常
		//	  3. signal.aborted  —— 浏览器层的 abort 状态
		if (stopRequested || isAbortError(e) || abortController?.signal.aborted) {
          console.info('[chatStore.sendMessage] stream aborted by user (not an error)')
          markMessageStopped(messages.value.find(m => m.id === assistantMessageId))
          return
        }

        // ★ P0 FIX (2026-10-16, bug #double-error-banner):
        //   parseSSEStream 已把 stream 异常转成 error 事件 yield 出来, onError 回调
        //   会设 chatStore.error. 这里的 catch 块是兜底, 只处理 onError 漏掉的情况.
        //   之前每次都 push "后端 /api/v1/chat 当前不可用" 红条 + 设 error,
        //   导致用户同时看到红条 + 错误 banner, 而且即使报告成功也显示错误.
        const errText = e instanceof Error ? e.message : '未知错误'
        // 只在 error 还没设过时, 才设为 banner (避免与 onError 重复)
        if (!error.value) {
          messages.value.push({
            id: generateId(),
            role: 'error',
            content: `⚠️ 连接中断: ${errText}\n\n请检查网络或重新发送.`,
            timestamp: now(),
            plugins: [],
            isStreaming: false,
          })
          error.value = errText
        }
        console.error('[chatStore.sendMessage] outer catch (likely post-onError):', e)
      } finally {
      // ★ 只清理属于本次请求的全局状态.
      //
      //   停止按钮的取消请求是异步的: abort 之后旧请求的 finally 先跑完,
      //   用户可能已经发出下一条消息. 若无条件清空, 新请求的
      //   abortController / requestId 会被置 null ⇒ 停止按钮失效,
      //   isStreaming 也被误置 false.
      const isCurrentRequest = currentRequestId === myRequestId
      if (isCurrentRequest) {
        isStreaming.value = false
        isLoading.value = false
        abortController = null
        currentRequestId = null
        stopRequested = false
      }

      // Update streaming state
      const msg = messages.value.find(m => m.id === assistantMessageId)
      if (msg) {
        msg.isStreaming = false
        // ★ P0 FIX (2026-10-14, bug #tool-result-dumped-in-content):
        //   LLM 在收到 search_events 的 tool result (一段 JSON 字符串) 后, 总结时常常
        //   把原始 JSON 复读到 content, 表现:
        //     "找到 1 条相关记录...时间范围: ... [{...},{...}]"
        //   这冗余且干扰用户. 流结束后清洗:
        //     - 检测 content 末尾紧跟的 [...] 或 {...} JSON 块, 截断到它之前
        //     - 同时如果有 plugins (说明已有 data event 渲染了卡片), 截断更激进
        msg.content = stripTrailingJsonDump(msg.content, msg.plugins)
      }
      // 流结束后, 重新拉一次 sessions, 让侧栏对话名/消息数同步
      // (乐观推送的临时 Session 与后端真实 id/name 可能不同, 以服务端为准)
      try {
        await loadSessions()
      } catch { /* 容错: 不影响主流程 */ }
    }
  }

  // ============================================================
  // 危险操作二次确认 → 直执行 (P0-2 + P0-3 + P1-1)
  // ============================================================
  //
  // ★★★ 为什么这里不再调用 computeConfirmTokenKey (2026-10-23):
  //
  //	旧实现有三处致命缺陷, 任何一处都足以让"用户点确认"后什么都不发生:
  //
  //	① crypto.subtle 在**非 secure context** 下是 undefined.
  //	   187 是 HTTP 部署 (nginx 只 listen 80, 无 443), 浏览器判定为
  //	   insecure context ⇒ crypto.subtle 直接 undefined ⇒ TypeError.
  //	   而这行代码恰好在**乐观消息已推送之后**才执行 ⇒ 用户看到
  //	   "✅ 已确认执行" 却没有任何请求发出 —— 即用户报告的**假成功**.
  //
  //	② 即便 crypto.subtle 可用, Go 与 JS 的哈希算法也不等价:
  //	   Go: json.Marshal(map) 按 key 排序 + HTML 转义 <, >, &
  //	   JS: JSON.stringify 保持插入顺序 + 不转义
  //	   实测 4 个用例中 3 个算出不同的值 ⇒ key 永远匹配不上.
  //
  //	③ 重发的 query 是"请执行操作"这种**无参指令**, LLM 必须重新臆造
  //	   原始参数 (alert_123 → alert_id_1234567890), 而 confirm key 绑定的
  //	   是用户确认时的那份 args ⇒ 必然不匹配.
  //
  //	★ 现在的做法 (P0-2 + P0-3): 后端在 confirm 事件里直接下发
  //	  confirm_key 与完整 args, 前端**原样回传**给 confirmed_tool_calls,
  //	  由后端直接执行 —— 不算 hash, 不经 LLM.
  //	  这样确认流程**不再依赖部署形态** (HTTP/HTTPS 都行), 也不再依赖
  //	  模型能否复现参数 —— 确定性操作回归确定性路径.
  const sendMessageWithConfirm = async (confirmToken: string) => {
    const ctx = consumeConfirmToken(confirmToken)
    if (!ctx) {
      console.error('[sendMessageWithConfirm] token not found:', confirmToken)
      error.value = '确认令牌无效或已过期, 请重试'
      return
    }

    console.log('[sendMessageWithConfirm] executing confirmed action:', ctx)

    // ★ P1-1 (2026-10-23, bug #fake-success-on-confirm):
    //   旧文案是"✅ 已确认执行: xxx", 在请求发出**之前**就显示,
    //   而真正执行可能失败/根本没发生 ⇒ 用户被误导.
    //   正确语义: "正在执行" 表示进行中, 真实结果由后端 SSE 事件决定.
    const pendingMsgId = generateId()
    messages.value.push({
      id: pendingMsgId,
      role: 'system',
      content: `⏳ 正在执行: ${ctx.actionName}…`,
      timestamp: now(),
      plugins: [],
      isStreaming: false,
    })

    try {
      // ★ G-17 (2026-10-30): 按票据来源分流.
      //
      //   'invoke' (直调路径签发) ⇒ 必须回到 /agents/:name/invoke.
      //     原因: 后端票据绑定 (agent, args, session, user) 且一次性.
      //     直调票据绑定的是**直调会话**; 若改走 /chat, 校验用的是
      //     聊天会话的 session id ⇒ session 绑定不匹配
      //     (ErrTicketScopeMismatch) ⇒ 用户点了确认却报错.
      //     ⇒ 票据从哪来, 就回哪去.
      if (ctx.via === 'invoke') {
        await invokeAlertActionWithArgs(ctx.args, ctx.confirmKey, ctx.sessionId)
      } else {
        // query 传空 —— 后端直执行通道不需要自然语言 (P0-3 已放开校验)
        await sendMessage('', {
          confirmed_tool_calls: [{
            agent_name: ctx.agentName,
            args: ctx.args,          // 原样回传, 不得重建
            confirm_key: ctx.confirmKey,  // 后端下发, 原样回传
          }],
        })
      }

      // 请求成功发起后, 把"正在执行"改成中性表述,
      // 避免它一直挂在聊天记录里像个未完成的承诺.
      // 真实结果 (成功/失败) 由后续 SSE 事件作为独立消息呈现.
      const msg = messages.value.find(m => m.id === pendingMsgId)
      if (msg && msg.content.startsWith('⏳ 正在执行')) {
        msg.content = `✅ 已提交: ${ctx.actionName}`
      }
    } catch (e: any) {
      error.value = `执行失败: ${e?.message || '未知错误'}`
      const msg = messages.value.find(m => m.id === pendingMsgId)
      if (msg) {
        msg.content = `❌ 执行失败: ${ctx.actionName}`
      }
    }
  }

  const clearMessages = () => {
    messages.value = []
    currentMessage.value = ''
    currentPlugins.value = []
    error.value = null
  }

  // 新建对话: 生成乐观 UUID 预填充 sessionId, 确保后续消息复用同一 session
  // - 旧: sessionId='' → 后端每次创建新 session (bug)
  // - 新: sessionId=UUID → 后端 LoadOrCreate 识别已有 UUID 直接复用
  // - onSession 回调仅做防御性同步 (防止并发), 不再是唯一来源
  const clearSession = () => {
    sessionId.value = generateId()
    clearMessages()
  }

  // ★ FIX (2026-10-21): 时间范围 setter (ChatHeader 调用)
  function setCurrentTimeRange(range: { start: number; end: number } | null) {
    currentTimeRange.value = range
  }

  function clearCurrentTimeRange() {
    currentTimeRange.value = null
  }

  // ★ P0 FIX (2026-10-22, bug #alert-card-buttons-dead):
  //   通过 POST /api/v1/agents/manage_alert/invoke 执行单个告警写操作.
  //
  //   为什么不走 REST /alerts/:id/ack 与 /alerts/:id/resolve:
  //     1. ignore / push 根本没有 REST 端点 (server.go 只注册了 ack/resolve/delete/batch-ack).
  //     2. escalate 走 REST 会调 /resolve 把告警结案, 而 agent 语义是
  //        MarkEscalated (写升级记录 + 通知值班, status 保持 pending).
  //        alert.go:1126 明确写了「不再 Resolve」—— 两者语义相反.
  //     3. agent 路径自带 canWriteAlert 鉴权 + 幂等 (重复确认返回 already_acknowledged).
  //
  //   SSE 流里的 component_delta (结果卡片) 会被摊平成 plugin 追加到消息,
  //   用户能看到「✅ 已确认 / ⬆️ 已升级」卡片, 与 LLM 路径视觉一致.
  const invokeAlertAction = async (
    op: string,
    alertId: string,
    reason?: string,
  ): Promise<void> => {
    const args: Record<string, any> = { action: op, alert_id: alertId }
    if (reason) args.reason = reason
    return invokeAlertActionWithArgs(args)
  }

  // invokeAlertActionWithArgs 执行 manage_alert agent 并把结果卡片追加到会话.
  //
  // ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
  //   抽出 withArgs 版本, 让「整组确认」(batch_acknowledge, 需要传 alert_ids 数组)
  //   能复用同一套 SSE 摊平 + 结果卡片逻辑, 不必复制一份.
  //
  // ★★ G-17 (2026-10-30): 危险操作现在需要**人工确认**.
  //   后端 /agents/:name/invoke 对危险操作 (acknowledge/escalate/ignore/push/
  //   delete/batch_resolve) 会先下发 confirm_required 事件 + confirm_key,
  //   **不执行**; 前端弹 ConfirmDialog, 用户点确认后带 confirm_key 重发.
  //
  //   ⇒ 本函数必须能识别 confirm_required 事件并把票据交给 store,
  //     否则告警卡片的按钮会"点了没反应".
  const invokeAlertActionWithArgs = async (
    args: Record<string, any>,
    confirmKey?: string,
    confirmSessionId?: string,
  ): Promise<void> => {
    // 结果卡片作为独立 assistant 消息追加, 不污染正在流式输出的那条.
    const resultMessageId = generateId()
    messages.value.push({
      id: resultMessageId,
      role: 'assistant',
      content: '',
      timestamp: now(),
      plugins: [],
      isStreaming: true,
    })

    try {
      const response = await agentApi.invoke(
        'manage_alert',
        args,
        // ★ G-17: 确认时必须用**票据绑定的那个 session_id**,
        //   否则后端 session 绑定校验失败 ("确认凭证不属于当前会话").
        confirmSessionId || sessionId.value || undefined,
        undefined,
        confirmKey,
      )
      if (!response.ok) {
        throw new Error(`invoke failed: ${response.status}`)
      }

      const resultPlugins: PluginPayload[] = []
      let resultText = ''

      await dispatchSSEEvents(response, {
        onTextDelta: (delta) => { resultText += delta },
        onComponentDelta: (component) => {
          // 与 sendMessage 里的 onComponentDelta 保持同样的摊平逻辑:
          // 后端 NewDataEvent 的形状是 { type, data: {...} }, 组件按平铺字段读.
          const normalized = component?.data || component?.payload
            ? {
                ...(component as any).data,
                ...(component as any).payload,
                type: component.type,
                data: (component as any).data ?? (component as any).payload,
              }
            : component
          if (normalized?.type) {
            resultPlugins.push(normalized as PluginPayload)
          }
        },
        // ★ G-17: 后端要求人工确认 —— 记录票据, 由 ConfirmDialog 弹框.
        //
        //   onAction 的第三个参数 (payload) 现在**同时**包含平铺字段
        //   (confirm_key / agent_name / args) 与嵌套字段 (告警按钮的 payload).
        onAction: (label, actionType, actionPayload) => {
          if (actionType !== 'confirm_required') {
            console.log('[invokeAlertAction] action event', { actionType, label })
            return
          }
          const p: any = actionPayload || {}
          const token: string = p.confirm_key || p.confirm_token || ''
          const agentName: string = p.agent_name || 'manage_alert'
          const actionName: string = p.action_name || String(args.action || '')
          if (!token) {
            console.warn('[invokeAlertAction] confirm_required 缺少 confirm_key')
            return
          }
          // 存进 store 的 confirmTokens ⇒ ChatView 的 watch 会自动弹 ConfirmDialog.
          //
          // ★ via: 'invoke' —— 票据是**直调路径**签发的, 确认后必须回到
          //   /agents/:name/invoke (后端票据绑定 session, 换通道会 scope 不匹配).
          //
          // ★ sessionId —— 后端在 confirm_required 事件里下发的 session_id,
          //   确认时必须原样带回, 否则 session 绑定校验失败.
          addConfirmToken(token, {
            messageId: resultMessageId,
            agentName,
            actionName,
            args: p.args || args,
            confirmKey: token,
            via: 'invoke',
            sessionId: p.session_id || '',
          })
          console.log('[invokeAlertAction] awaiting confirmation', { agentName, actionName })
        },
        onError: (msg) => {
          console.warn('[invokeAlertAction] agent error:', msg)
          error.value = msg
        },
      })

      const msg = messages.value.find((m) => m.id === resultMessageId)
      if (msg) {
        msg.content = resultText
        msg.plugins = resultPlugins
        msg.isStreaming = false
      }
      console.log(`[invokeAlertAction] ${args.action} done, plugins=${resultPlugins.length}`)
    } catch (e: any) {
      // ★ P0 (2026-11-10, bug #stop-button-ineffective):
      //   主动停止**不是**故障 —— 不弹"操作失败"红条, 保留已有内容.
      //   (dispatchSSEEvents 现在会把 AbortError 向上抛, 让调用方能识别.)
      if (isAbortError(e)) {
        console.info('[invokeAlertAction] aborted by user')
        const abortedMsg = messages.value.find((m) => m.id === resultMessageId)
        if (abortedMsg) {
          abortedMsg.isStreaming = false
        }
        return
      }
      const msg = messages.value.find((m) => m.id === resultMessageId)
      if (msg) {
        msg.content = `⚠️ 操作失败: ${e?.message || e}`
        msg.isStreaming = false
      }
      error.value = `告警操作失败: ${e?.message || e}`
      console.error('[invokeAlertAction] failed:', e)
    }
  }

  const handlePluginAction = async (action: { type: string; payload: any }) => {
    console.log('[Plugin action]', action)
    try {
      switch (action.type) {
        // ============================================================
        // ★ P0 FIX (2026-10-22, bug #alert-card-buttons-dead):
        //   4 个告警写操作统一走 manage_alert agent (POST /agents/manage_alert/invoke).
        //
        //   为什么不用 REST /alerts/:id/ack 和 /alerts/:id/resolve:
        //     1. ignore / push **根本没有 REST 接口** —— server.go 只注册了
        //        GET/POST/PUT(:id/ack)/PUT(:id/resolve)/DELETE/batch-ack.
        //        走 REST 的话这两个动作无法实现.
        //     2. escalate 走 REST 会**做错事**: /resolve 把告警标记为 resolved (结案),
        //        但后端 agent 的语义是 MarkEscalated —— 写升级记录 + 通知值班,
        //        **status 保持 pending 等人处理** (alert.go:1126 注释「不再 Resolve」).
        //        两者语义相反: REST 路径下"升级"等于"关闭".
        //     3. agent 路径还自带 canWriteAlert 角色鉴权 + 幂等处理
        //        (重复确认返回 already_acknowledged 而非报错).
        //
        //   invokeAlertAction 走 SSE 流, 把结果卡片 (acknowledge_result 等)
        //   追加到当前会话, 与 LLM 路径的视觉反馈保持一致.
        case 'acknowledge_alert':
        case 'escalate_alert':
        case 'push_alert':
        case 'ignore_alert':
        case 'undo_acknowledge_alert':
        case 'undo_ignore_alert':
        case 'undo_escalate_alert': {
          const opMap: Record<string, string> = {
            acknowledge_alert: 'acknowledge',
            escalate_alert: 'escalate',
            push_alert: 'push',
            ignore_alert: 'ignore',
            undo_acknowledge_alert: 'undo_acknowledge',
            undo_ignore_alert: 'undo_ignore',
            undo_escalate_alert: 'undo_escalate',
          }
          const alertId = action.payload?.id || action.payload?.alert_id
          if (!alertId) { console.warn(`${action.type}: missing alert id`); return }
          // ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
          //   push 的 channel 之前被丢弃 (PushCard 点了通道 chip 但后端收到空 channel),
          //   现在透传. 其它 op 不带 channel, 故单独处理.
          if (action.type === 'push_alert') {
            await invokeAlertActionWithArgs({
              action: opMap[action.type],
              alert_id: String(alertId),
              channel: action.payload?.channel || '',
            })
            break
          }
          await invokeAlertAction(opMap[action.type], String(alertId), action.payload?.reason)
          break
        }
        // ============================================================
        // ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
        //   AlertGroupCard 的「整组确认」. 之前卡片 emit 的是具名事件
        //   'ack_group', 而 PluginRenderer 只透传 @action/@error,
        //   Vue 组件事件不冒泡 → 事件被静默丢弃, 按钮点了完全没反应.
        //   且后端 agent 原本没有批量入口 (只有无鉴权的 REST batch-ack).
        //   现在: 统一 action 契约 + 后端 batch_acknowledge 动作.
        // ============================================================
        case 'ack_group_alert': {
          const alertIds: string[] = action.payload?.alert_ids || []
          if (!Array.isArray(alertIds) || alertIds.length === 0) {
            console.warn('ack_group_alert: missing alert_ids')
            error.value = '整组确认失败: 没有可确认的告警'
            return
          }
          await invokeAlertActionWithArgs({
            action: 'batch_acknowledge',
            alert_ids: alertIds,
            group_id: action.payload?.group_id || '',
          })
          break
        }
        // 「查看」单条告警 = 走 analyze agent 深挖 (无前端路由可跳, 后端出分析卡片)
        case 'view_alert': {
          const alertId = action.payload?.alert_id || action.payload?.id
          if (!alertId) { console.warn('view_alert: missing alert id'); return }
          await invokeAlertActionWithArgs({
            action: 'analyze',
            alert_id: String(alertId),
          })
          break
        }
        case 'play_video':
          // Play action is handled locally in VideoCard (toggle showPlayer)
          // No backend call needed
          break
        case 'download_clip':
          // Download handled by browser native (create 'a' with download attr)
          // No backend call needed
          break
        case 'export_clip': {
          // Call backend to concat multiple video URLs into a single MP4
          const url = action.payload?.url
          if (!url) { console.warn('export_clip: missing url'); return }
          const { data } = await client.post('/chat/export', {
            urls: [url],
            titles: [action.payload?.title || 'clip'],
            camera_id: action.payload?.camera_id,
            format: 'mp4',
            quality: action.payload?.quality || 'high',
          })
          console.log('[export_clip] queued', data)
          // Poll until ready, then trigger browser download
          pollExportAndDownload(data.export_id, data.url)
          break
        }
        case 'retry_load': {
          // Re-send the last query via sync endpoint
          const query = action.payload?.query || action.payload?.last_query
          if (!query) { console.warn('retry_load: missing query'); return }
          const { data } = await client.post('/chat/retry', {
            session_id: action.payload?.session_id || sessionId.value,
            query,
            agent_ids: action.payload?.agent_ids,
          })
          console.log('[retry_load] done', data)
          break
        }
        case 'copy_link':
          // Handled locally in VideoCard (clipboard API)
          break
        // =============================================
        // P1: 危险操作二次确认
        // =============================================
        case 'confirm_required': {
          // ★ P0-1 (2026-10-23): 后端已把业务字段**平铺**到 payload 顶层.
          //   旧版后端嵌在 payload.payload 里, 这里读单层永远是 undefined
          //   ⇒ 确认框**永不弹出** (断链①). 两条分支都保留以兼容灰度期.
          const p: any = (action as any).payload ?? {}
          const inner: any = (p.payload && typeof p.payload === 'object') ? p.payload : {}
          const src = Object.keys(inner).length ? { ...p, ...inner } : p

          // ★ P0-2: 优先用 confirm_key (新契约), 回退 confirm_token (兼容)
          const token: string = src.confirm_key || src.confirm_token || ''
          const agentName: string = src.agent_name || ''
          const actionName: string = src.action_name || src.action || ''
          const messageId: string = src.message_id || ''
          // args 包含原始操作参数 (不含 confirm_key, 由 Hub 计算)
          const args: Record<string, any> = src.args || {}
          if (!token) {
            console.warn('[confirm_required] missing confirm_key/confirm_token in payload')
            return
          }
          if (!agentName) {
            console.warn('[confirm_required] missing agent_name in payload')
            return
          }
          // 存储到 confirmTokens, 等待用户在 ConfirmDialog 确认
          addConfirmToken(token, { messageId, agentName, actionName, args, confirmKey: token })
          console.log('[confirm_required] stored key, waiting for user confirmation')
          break
        }
        default:
          console.log('Unknown action:', action)
      }
    } catch (e: any) {
      console.error(`[Plugin action ${action.type}] failed:`, e?.response?.data || e)
      error.value = `操作失败: ${action.type} (${e?.message || 'unknown'})`
    }
  }

  // Poll export status and trigger browser download when ready
  let _pollTimer: number | null = null
  const stopPolling = () => {
    if (_pollTimer !== null) {
      clearTimeout(_pollTimer)
      _pollTimer = null
    }
  }
  const pollExportAndDownload = async (exportId: string, url: string) => {
    stopPolling()
    let attempts = 0
    const maxAttempts = 60 // 60 * 1s = 60s timeout
    const poll = async () => {
      try {
        const res = await client.get(url, { responseType: 'blob' })
        const blob = res.data as Blob
        if (blob && blob.size && blob.size > 0) {
          const dlUrl = URL.createObjectURL(blob)
          const a = document.createElement('a')
          a.href = dlUrl
          a.download = `export_${exportId}.mp4`
          document.body.appendChild(a)
          a.click()
          document.body.removeChild(a)
          URL.revokeObjectURL(dlUrl)
          console.log('[export] downloaded', exportId)
          _pollTimer = null
          return
        }
      } catch {
        // Still processing, retry
      }
      if (++attempts < maxAttempts) {
        _pollTimer = window.setTimeout(poll, 1000)
      } else {
        console.warn('[export] timeout', exportId)
        error.value = '导出超时, 请稍后重试'
        _pollTimer = null
      }
    }
    poll()
  }

  /**
   * 设置摄像头范围 (sidebar CameraPanelSidebar 用)
   * 写入后 ChatView.sendMessage 会自动读取并透传 camera_ids
   *
   * 2026-10-14: 同步持久化到 hub (用户偏好), 跨设备可用
   *   失败时降级到 localStorage, 不阻塞 UI
   */
  function setCameraIds(ids: string[]) {
    currentCameraIds.value = [...ids]
    // 异步持久化到 hub, 失败时降级 localStorage
    void persistCameraIds([...ids])
  }

  /**
   * ★ 2026-10-22: 拉取用户全部偏好 (单个 200 覆盖所有键).
   *
   * ★ 原理性根源 —— 为什么不能逐 key GET:
   *   1) user_preferences 是 **稀疏行** 表: 只有被显式写过的键才有行.
   *      后端 Get 对不存在的键返回 404 ("preference not set"), 这本身是正确的 REST 语义.
   *   2) 但浏览器对任何 404 都会打印红色原生日志
   *      "Failed to load resource: 404", 应用层的 console.debug **无法抑制**.
   *      长期会训练开发者忽略红色错误, 掩盖真正的 5xx 故障.
   *   3) GET /preferences (list) 一次返回全部已设置键, 单个 200 即可覆盖所有场景,
   *      从根上消除 404 噪音, 同时请求数 2 -> 1.
   *
   * 返回 null = hub 不可用 (调用方降级 localStorage)
   */
  async function fetchPrefMap(): Promise<Record<string, string> | null> {
    try {
      const res = await preferencesApi.list()
      return res?.preferences ?? null
    } catch (e: any) {
      console.warn('[chatStore] fetch preferences from hub failed', e?.message)
      return null
    }
  }

  /**
   * 从 hub 加载摄像头范围 (登录后调用, 恢复用户的会话级偏好)
   * 如果 hub 不可用, 回退到 localStorage
   *
   * @param prefetched 已由 list() 预取的整表.
   *                   - undefined: 未预取 → 自行拉取一次
   *                   - object:    直接使用 (零额外请求)
   *                   - null:      已知 hub 不可用 → 跳过拉取, 直接降级 localStorage
   */
  async function loadCameraIds(prefetched?: Record<string, string> | null): Promise<void> {
    try {
      // 优先从 hub 拉 (走 list 一次拿全, 无 404 噪音)
      const map = prefetched === undefined ? await fetchPrefMap() : prefetched
      const raw = map?.['chat.camera_ids']
      if (raw) {
        try {
          const ids = JSON.parse(raw) as string[]
          if (Array.isArray(ids)) {
            currentCameraIds.value = ids
            return
          }
        } catch {
          console.warn('[chatStore] parse camera_ids from hub failed, fallback to localStorage')
        }
      }
    } catch (e: any) {
      // 404 (未设置) 不算错; 其它错误降级 localStorage
      if (e?.response?.status !== 404) {
        console.warn('[chatStore] load camera_ids from hub failed, fallback to localStorage', e?.message)
      }
    }
    // 降级: localStorage
    try {
      const stored = localStorage.getItem('chat.camera_ids')
      if (stored) {
        const ids = JSON.parse(stored) as string[]
        if (Array.isArray(ids)) {
          currentCameraIds.value = ids
          // 顺便同步到 hub (迁移)
          void persistCameraIds(ids)
        }
      }
    } catch {
      // ignore
    }
  }

  /**
   * 内部: 持久化摄像头 id 到 hub + 同步到 localStorage
   */
  async function persistCameraIds(ids: string[]): Promise<void> {
    // 1) 始终写 localStorage (作为本地备份 + 离线降级)
    try {
      if (ids.length === 0) {
        localStorage.removeItem('chat.camera_ids')
      } else {
        localStorage.setItem('chat.camera_ids', JSON.stringify(ids))
      }
    } catch {
      // ignore
    }
    // 2) 异步写 hub
    try {
      if (ids.length === 0) {
        await preferencesApi.delete('chat.camera_ids')
      } else {
        await preferencesApi.setJSON('chat.camera_ids', ids)
      }
    } catch (e: any) {
      // 写入失败不影响 UI, 本地已有 localStorage
      console.warn('[chatStore] persist camera_ids to hub failed (localStorage retained)', e?.message)
    }
  }

  /**
   * 设置位置范围 (方案 B, 2026-10-21)
   * 写入后 ChatView.sendMessage 会自动读取并透传 locations
   *
   * 持久化策略与 setCameraIds 一致:
   *   - 优先写 hub preferences (跨设备)
   *   - 失败时降级 localStorage, 不阻塞 UI
   */
  function setLocations(locations: string[]) {
    const clean = locations
      .map(l => (l || '').trim())
      .filter(l => l.length > 0)
    // 去重
    currentLocations.value = Array.from(new Set(clean))
    void persistLocations([...currentLocations.value])
  }

  /**
   * 从 hub 加载位置范围 (登录后调用)
   * 如果 hub 不可用, 回退到 localStorage
   *
   * @param prefetched 已由 list() 预取的整表, 见 loadCameraIds
   */
  async function loadLocations(prefetched?: Record<string, string> | null): Promise<void> {
    try {
      // 优先从 hub 拉 (走 list 一次拿全, 无 404 噪音)
      const map = prefetched === undefined ? await fetchPrefMap() : prefetched
      const raw = map?.['chat.locations']
      if (raw) {
        try {
          const locs = JSON.parse(raw) as string[]
          if (Array.isArray(locs)) {
            currentLocations.value = locs
            return
          }
        } catch {
          console.warn('[chatStore] parse locations from hub failed, fallback to localStorage')
        }
      }
    } catch (e: any) {
      if (e?.response?.status !== 404) {
        console.warn('[chatStore] load locations from hub failed, fallback to localStorage', e?.message)
      }
    }
    // 降级: localStorage
    try {
      const stored = localStorage.getItem('chat.locations')
      if (stored) {
        const locs = JSON.parse(stored) as string[]
        if (Array.isArray(locs)) {
          currentLocations.value = locs
          // 顺便同步到 hub (迁移)
          void persistLocations(locs)
        }
      }
    } catch {
      // ignore
    }
  }

  /**
   * ★ 2026-10-22: 一次性恢复全部会话级范围偏好 (摄像头 + 位置).
   *
   * 用 list() 单个请求覆盖所有键:
   *   - 请求数: 2 -> 1
   *   - 404 噪音: 完全消除 (未设置的键根本不会产生请求)
   *
   * hub 不可用时, 各键分别降级 localStorage (语义与原实现一致).
   */
  async function loadScopePrefs(): Promise<void> {
    const map = await fetchPrefMap()
    if (!map) {
      // hub 不可用: 全部降级 localStorage (传 null → 子函数不再重复请求)
      await loadCameraIds(null)
      await loadLocations(null)
      return
    }
    // hub 可用: 复用既有解析/降级路径, 仅把整表喂进去, 不再发 per-key 请求
    await loadCameraIds(map)
    await loadLocations(map)
  }

  /**
   * 内部: 持久化位置范围到 hub + 同步到 localStorage
   */
  async function persistLocations(locations: string[]): Promise<void> {
    // 1) 始终写 localStorage (作为本地备份 + 离线降级)
    try {
      if (locations.length === 0) {
        localStorage.removeItem('chat.locations')
      } else {
        localStorage.setItem('chat.locations', JSON.stringify(locations))
      }
    } catch {
      // ignore
    }
    // 2) 异步写 hub
    try {
      if (locations.length === 0) {
        await preferencesApi.delete('chat.locations')
      } else {
        await preferencesApi.setJSON('chat.locations', locations)
      }
    } catch (e: any) {
      console.warn('[chatStore] persist locations to hub failed (localStorage retained)', e?.message)
    }
  }

  return {
    // State
    messages,
    sessionId,
    currentMessage,
    // ★ 摄像头范围选择 (CameraPanelSidebar v-model 用)
    currentCameraIds,
    // ★ 方案 B (2026-10-21): 位置范围选择 (CameraPanelSidebar v-model 用)
    currentLocations,
    // ★ FIX (2026-10-21): 时间范围选择 (ChatHeader v-model 用)
    currentTimeRange,
    isStreaming,
    isLoading,
    error,
    sessions,
    
    // Computed
    hasMessages,
    lastMessage,
    // ★ P0 (2026-11-10, bug #stop-button-ineffective): 停止能力.
    //   ChatView 的发送按钮按此在"发送"/"停止"两种形态间切换.
    canStop,
    stopStreaming,  // ★ P0 (2026-11-10): 中断当前请求
    confirmTokens,  // ★ P1: 导出给 ConfirmDialog 使用
    // ★ P0-2 (2026-10-23): 导出带 fallback 的 id 生成器.
    //   ChatView 的"取消确认"原本直接调 crypto.randomUUID(), 在 HTTP
    //   (非 secure context) 下为 undefined 会抛 TypeError. 让它复用
    //   store 内已有的安全实现, 全应用保持一致.
    generateId,

    // Actions
    sendMessage,
    sendMessageWithConfirm,  // ★ P1: 二次确认重发
    clearMessages,
    clearSession,
    handlePluginAction,
    // ★ FIX (2026-10-21): 时间范围操作
    setCurrentTimeRange,
    clearCurrentTimeRange,
    addConfirmToken,
    consumeConfirmToken,
    hasConfirmToken,
    loadSessions,
    loadSession,
    deleteSession,
    updateSession,  // ★ 重命名 session
    setCameraIds,  // ★ 摄像头范围 (sidebar 用)
    loadCameraIds, // ★ 2026-10-14: 从 hub 恢复摄像头范围
    setLocations,  // ★ 方案 B (2026-10-21): 位置范围
    loadLocations, // ★ 方案 B (2026-10-21): 从 hub 恢复位置范围
    loadScopePrefs, // ★ 2026-10-22: 一次请求恢复全部范围偏好 (消除 404 噪音)
  }
})
