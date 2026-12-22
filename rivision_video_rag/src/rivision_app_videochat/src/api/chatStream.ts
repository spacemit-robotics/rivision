/**
 * SSE Stream Parser for Hub /api/v1/chat endpoint
 * (spec §13.1.1: POST /api/v1/chat 双模式, 由 body.stream 字段控制)
 * Compatible with spec.md §14.1
 *
 * 已知端点 (按 spec 排序):
 *   1. POST /api/v1/chat              主入口, 推荐 (SSE 双模式)
 *   2. POST /api/v1/chat/sync         同步 JSON
 *   3. POST /api/v1/agents/:name/invoke  直接调 agent
 *   4. [已弃用] POST /api/v1/agent/stream  旧关键词意图版, 待旧前端重写后删除
 */

export interface HubStreamEvent {
  // Common fields
  type?: string
  event_type?: string
  session_id?: string
  
  // Text delta
  delta?: string
  text?: string
  
  // Intent
  intent?: Record<string, any>
  
  // Tool calls
  tool?: Record<string, any>
  tool_call_id?: string
  
  // Component/Plugin data
  component?: Record<string, any>
  payload?: Record<string, any>
  
  // Done/Error
  summary?: string
  total_time_ms?: number
  message?: string
  code?: string
  
  // Agent events
  agent_name?: string
  
  // Image/Video/Chart
  url?: string
  alt?: string
  start?: number
  end?: number
}

/** SSE event type discriminators */
export type StreamEventType =
  | 'session'
  | 'intent'
  | 'text_delta'
  | 'tool_call_start'
  | 'tool_call_end'
  | 'component_delta'
  | 'data'
  | 'image'
  | 'video'
  | 'chart'
  | 'table'
  | 'action'
  | 'progress'
  | 'agent_start'
  | 'agent_end'
  | 'agent_error'
  | 'done'
  | 'error'
  | 'unknown'

export function parseStreamEventType(ev: HubStreamEvent): StreamEventType {
  return (ev.event_type || ev.type) as StreamEventType || 'unknown'
}

export interface StreamCallbacks {
  onSession?: (sessionId: string) => void
  onIntent?: (intent: Record<string, any>) => void
  onTextDelta?: (delta: string) => void
  onToolCallStart?: (tool: Record<string, any>) => void
  onToolCallEnd?: (tool: Record<string, any>) => void
  onComponentDelta?: (component: Record<string, any>) => void
  onData?: (payload: Record<string, any>) => void
  onImage?: (url: string, alt?: string) => void
  onVideo?: (url: string, start?: number, end?: number) => void
  onChart?: (type: string, data: Record<string, any>) => void
  onAction?: (label: string, actionType: string, payload: Record<string, any>) => void
  onProgress?: (percent: number, message?: string) => void
  onAgentStart?: (agentName: string, args?: Record<string, any>) => void
  onAgentEnd?: (agentName: string) => void
  onAgentError?: (agentName: string, error: string) => void
  onDone?: (summary: string, totalTimeMs?: number) => void
  onError?: (message: string) => void
}

/**
 * Parse SSE stream from Hub /api/v1/chat/stream
 * Supports both old event_type and new type format
 *
 * ★ P0 (2026-11-10, bug #stop-button-ineffective): signal 支持主动中断.
 *
 *   signal 被 abort 时, generator **抛出** AbortError (而不是把它转成
 *   error 事件). 理由:
 *     - "用户主动停止" 与 "连接意外中断" 对用户是**完全不同**的两件事;
 *     - 转成 error 事件会让前端弹红色错误提示, 而用户是自己点的停止,
 *       不该被当成故障;
 *     - 抛出 AbortError 让调用方能区分"主动停止"与"真故障".
 */
export async function* parseSSEStream(
  response: Response,
  signal?: AbortSignal
): AsyncGenerator<HubStreamEvent> {
  const reader = response.body!.getReader()
  const decoder = new TextDecoder()
  let buffer = ''

  try {
    while (true) {
      // ★ P0 (2026-11-10): 中断检查 —— 放在 read() 之前,
      //   让"停止"能在**下一批数据到达前**就退出, 而不必等网络往返.
      if (signal?.aborted) {
        throw createAbortError()
      }

      const { done, value } = await reader.read()
      if (done) break

      buffer += decoder.decode(value, { stream: true })
      const lines = buffer.split('\n')
      buffer = lines.pop() ?? ''

      for (const line of lines) {
        if (line.startsWith('data: ')) {
          try {
            const event = JSON.parse(line.slice(6)) as HubStreamEvent
            yield event
          } catch {
            // Skip malformed JSON
          }
        }
      }
    }
  } catch (err) {
    // ★ P0 (2026-11-10, bug #stop-button-ineffective):
    //   主动中断**不是**错误 —— 直接向上抛 AbortError, 让调用方识别为"已停止".
    //
    //   ⚠️ 若把它转成 error 事件 (下面的通用分支), 前端会:
    //     1) 弹红色错误提示 —— 但用户是自己点的停止, 不该被当成故障;
    //     2) 覆盖已经收到的内容 —— 白白丢掉已经流出来的答案.
    if (signal?.aborted || isAbortError(err)) {
      throw createAbortError()
    }

    // ★ P0 FIX (2026-10-16, bug #sse-input-stream-error):
    //   当后端 agent_error / 权限拒绝导致 SSE 流中途被关闭时, 浏览器原生
    //   ReadableStream.read() 会抛 "TypeError: Error in input stream".
    //   之前的代码没 catch, 直接传给 generator caller → unhandled promise.
    //   修复: 转成 SSE 错误事件, 让上层 chatStream 走错误分支显示友好提示.
    //
    //   字段名要兼容 dispatchSSEEvents case 'error' 的读取:
    //     message / error / payload.error 三选一都被读
    const rawMsg = err instanceof Error ? err.message : String(err)
    console.warn('[parseSSEStream] stream read error, convert to error event:', rawMsg)
    //
    // ★ P0 FIX (2026-11-03, bug #raw-typeerror-to-user):
    //   浏览器原生异常文案 ("TypeError: Error in input stream") 对用户**毫无意义**:
    //     - 用户不知道发生了什么;
    //     - 不知道该做什么 (重试? 换问法? 找管理员?);
    //     - 纯技术术语暴露了实现细节.
    //
    //   ★ 但也不能**无脑**替换: 后端主动发的错误事件 (带稳定 code 的可读文案)
    //     走的是另一条路径 (case 'error' 分支), 不经过这里.
    //     ⇒ 到达这里 = "流被中途掐断", 无论是 nginx 空闲超时 / 后端 WriteTimeout /
    //       网络断开 / 服务重启, 对用户而言都是同一件事:
    //       "连接中途断了, 没拿到完整结果".
    //
    //   ⇒ 统一映射为可行动的中文提示; 原始异常只留在 console (便于排查),
    //     并通过 payload.source 标记来源, 前端可据此埋点.
    const userMsg = describeStreamInterrupt(rawMsg)
    yield {
      type: 'error',
      event_type: 'error',
      message: userMsg,                                        // 主字段 (dispatchSSEEvents 读这个)
      error: userMsg,                                          // 备用
      code: 'stream_interrupted',                              // 稳定 code, 供前端差异化 UI / 埋点
      payload: { error: userMsg, source: 'sse_input_stream', raw: rawMsg },
    } as unknown as HubStreamEvent
  } finally {
    try { reader.releaseLock() } catch { /* ignore */ }
  }
}

/**
 * 创建一个符合 DOMException 语义的 AbortError.
 *
 * 为什么不用 `new DOMException(...)`:
 *   DOMException 在部分运行环境 (Node < 17 / 某些 SSR 环境) 不存在,
 *   直接 new 会抛 ReferenceError, 把"停止"变成"崩溃".
 */
export function createAbortError(): Error {
  const err = new Error('The user aborted a request.')
  err.name = 'AbortError'
  return err
}

/**
 * 判断一个异常是否是"主动中断"产生的 AbortError.
 *
 * 覆盖三种来源:
 *   1. fetch 被 abort ⇒ DOMException{name:"AbortError"}
 *   2. reader.read() 在流中断时抛 ⇒ 通常也是 AbortError
 *   3. 某些环境抛 TypeError 但带 "aborted" 信息
 */
export function isAbortError(err: unknown): boolean {
  if (!err) return false
  if (typeof DOMException !== 'undefined' && err instanceof DOMException) {
    return err.name === 'AbortError'
  }
  const e = err as { name?: string; message?: string }
  if (e.name === 'AbortError') return true
  // 兜底: 某些浏览器在 abort 时抛 "signal is aborted without reason".
  return typeof e.message === 'string' && e.message.includes('aborted')
}

/**
 * 把"流被中途掐断"的原生异常翻译成用户可行动的中文提示.
 *
 * ★ 为什么需要它 (2026-11-03 生产事故):
 *   用户问"你是什么模型", 等了 60 秒后看到
 *     "TypeError: Error in input stream"
 *   这条信息对用户零价值: 没说发生了什么, 也没说该做什么.
 *
 * ★ 为什么不能在这里判断"是不是超时":
 *   浏览器**无法**区分"nginx 空闲超时"与"网络断开" —— 两者都只是
 *   "ReadableStream 提前结束". 硬猜一个具体原因反而会误导用户.
 *   ⇒ 统一说"连接中断", 并给出**通用**的行动建议 (重试).
 *
 * @param rawMsg 浏览器原生异常文案 (仅用于日志/埋点, 不直接展示)
 */
export function describeStreamInterrupt(rawMsg: string): string {
  const lower = rawMsg.toLowerCase()
  // 这些关键词来自浏览器/Node 的网络层异常, 不代表业务语义, 只用于微调措辞.
  const looksLikeNetwork = lower.includes('network') || lower.includes('fetch')
  if (looksLikeNetwork) {
    return '网络连接中断, 本次回复没有传完。请检查网络后重试。'
  }
  return '与服务器的连接中途断开, 本次回复没有传完。请稍后重试。'
}

/**
 * Dispatch SSE events to typed callbacks
 * Handles both old protocol and new plugin events
 */
export async function dispatchSSEEvents(
  response: Response,
  callbacks: StreamCallbacks,
  signal?: AbortSignal
): Promise<{ answer: string; sessionId: string }> {
  let answer = ''
  let sessionId = ''

  try {
    for await (const event of parseSSEStream(response, signal)) {
      const eventType = parseStreamEventType(event)
      
      switch (eventType) {
        case 'session':
          sessionId = event.session_id || event.payload?.session_id || ''
          callbacks.onSession?.(sessionId)
          break
          
        case 'intent':
          callbacks.onIntent?.(event.intent || event.payload || {})
          break
          
        case 'text_delta':
          if (event.delta) {
            answer += event.delta
            callbacks.onTextDelta?.(event.delta)
          } else if (event.text) {
            answer += event.text
            callbacks.onTextDelta?.(event.text)
          }
          break
          
        case 'tool_call_start':
          callbacks.onToolCallStart?.(event.tool || event.payload || {})
          break
          
        case 'tool_call_end':
          callbacks.onToolCallEnd?.(event.tool || event.payload || {})
          break
          
        case 'component_delta':
          callbacks.onComponentDelta?.(event.component || event.payload || {})
          break
          
        case 'data':
          // New protocol: data event with plugin payload
          const payload = event.payload || event.component || {}
          callbacks.onData?.(payload)
          break
          
        case 'image':
          callbacks.onImage?.(event.url || '', event.alt)
          break
          
        case 'video':
          callbacks.onVideo?.(event.url || '', event.start, event.end)
          break
          
        case 'chart':
          callbacks.onChart?.('line', event.payload || {})
          break
          
        case 'action':
          // ★★ 2026-10-30 (G-17): action 事件的 payload 形状**后端已平铺**.
          //
          //	后端 internal/chat/events.go 的 ToSSEEvent (case EventAction)
          //	直接把 ChatEvent.Payload 平铺进 SSEEvent.Payload:
          //
          //	  {"event_type":"action","payload":{
          //	     "label":"…", "action_type":"confirm_required",
          //	     "agent_name":"manage_alert", "args":{…},
          //	     "confirm_key":"…", "critical":true, …}}
          //
          //	★ 旧实现读 `actionPayload.payload` (嵌套一层) ⇒ 恒为 undefined
          //	  ⇒ onAction 的第三个参数 (payload) 永远是 {}.
          //
          //	★ 后果 (实测, 2026-10-30):
          //	  · store.handlePluginAction 的 case 'confirm_required' 读
          //	    src.confirm_key ⇒ undefined ⇒ **确认框永远不弹**;
          //	  · 用户点告警卡片的"确认"按钮 → 直调路径直接执行危险操作,
          //	    因为前端拿不到任何确认线索.
          //
          //	修复: 优先读**平铺**字段; 兼容旧后端的嵌套形状.
          //
          //	★ 为什么不能只读平铺:
          //	  agent.NewActionEvent 的形状是 { label, type, action_type, payload }
          //	  —— 告警按钮 (acknowledge_alert 等) 的业务数据在**嵌套** payload 里
          //	  (如 payload.id = 告警 ID). 而 confirm_required 是 router 构造的,
          //	  业务字段**平铺**在顶层.
          //	  ⇒ 两种形状都必须支持, 靠"哪个存在"来区分.
          const actionPayload = event.payload || {}
          // 平铺优先, 嵌套兜底 (合并, 平铺优先).
          const nested = (actionPayload.payload && typeof actionPayload.payload === 'object')
            ? actionPayload.payload as Record<string, any>
            : {}
          const merged: Record<string, any> = { ...nested, ...actionPayload }
          callbacks.onAction?.(
            merged.label || '',
            merged.action_type || '',
            merged
          )
          break
          
        case 'progress':
          const progressPayload = event.payload || {}
          callbacks.onProgress?.(
            progressPayload.percent || 0,
            progressPayload.message
          )
          break
          
        case 'agent_start':
          callbacks.onAgentStart?.(
            event.agent_name || '',
            event.payload?.args
          )
          break
          
        case 'agent_end':
          callbacks.onAgentEnd?.(event.agent_name || '')
          break
          
        case 'agent_error':
          callbacks.onAgentError?.(
            event.agent_name || '',
            event.payload?.error || 'Unknown error'
          )
          break
          
        case 'done':
          callbacks.onDone?.(event.summary || answer, event.total_time_ms)
          break
          
        case 'error':
          // ★ P0 FIX (2026-10-16, bug #unknown-error-after-stream-fail):
          //   兼容 3 种错误字段名:
          //     1. event.message         - 后端发的事件
          //     2. event.error           - 我在 parseSSEStream catch 块里加的
          //     3. event.payload.error   - 通用 payload 字段
          //   之前只读 event.message, 字段名不匹配时降级到 "Unknown error" (字面量).
          callbacks.onError?.(
            event.message
              || (event as any).error
              || event.payload?.error
              || 'SSE stream error'
          )
          break
          
        case 'unknown':
        default:
          // Fallback: try to parse as component_delta or data
          if (event.component || event.payload) {
            callbacks.onComponentDelta?.(event.component || event.payload || {})
          }
          break
      }
    }
  } catch (e) {
    // ★ P0 FIX (2026-10-16, bug #double-error-from-releaseLock):
    //   parseSSEStream 已经把 reader.read() 抛的 TypeError 转成 error 事件 yield 出来,
    //   这里 for-await 的 try-catch 不应该再把它当 onError 抛出去.
    //   之前 callbacks.onError?.(String(e)) 会让 chatStore.error 显示 "Error in input stream" 两次.
    //   修复: 只在异常是"非 generator yield 出来的"时, 才当成 onError (比如 JSON.parse 等).
    //   简化: 不在这里 catch, 让 generator 自己 yield 错误事件, 这里静默吞掉即可.
    //
    // ★ P0 (2026-11-10, bug #stop-button-ineffective):
    //   AbortError 必须**向上抛**, 不能在这里吞掉.
    //
    //	为何要抛 (而不是 return):
    //	  parseSSEStream 在 signal.aborted 时会**抛出** AbortError (不 yield 错误事件),
    //	  因为"用户主动停止"不该被当成故障. 若本层把它吞掉并正常 return,
    //	  则调用方 (chatStore.sendMessage) 的 catch 块**永远不会执行** ⇒
    //	  markMessageStopped 不会被调用 ⇒ 用户看不到"⏹️ 已停止生成"标记,
    //	  也无法区分"主动停止"与"正常结束".
    //	  ★ 实测 (2026-11-10 生产验证): 停止后 UI 里没有停止标记, 就是这个原因.
    //
    //	抛出去之后由 chatStore 决定如何呈现 (保留内容 + 标记已停止, 不报错).
    //
    //	⚠️ 非 AbortError 仍然静默吞掉: 那类异常已由 parseSSEStream 转成
    //	  error 事件 yield 出来 (走 case 'error' 分支), 在此再抛会导致
    //	  "double-error-banner" (2026-10-16 修过的 bug).
    if (isAbortError(e) || signal?.aborted) {
      console.info('[dispatchSSEEvents] stream aborted by user, rethrowing to caller')
      throw createAbortError()
    }
    console.warn('[dispatchSSEEvents] for-await terminated with error (already converted to event by parseSSEStream):', e)
  }

  return { answer, sessionId }
}

/**
 * Create a chat message from SSE events
 * Returns accumulated text and plugins
 */
export async function createChatMessageFromSSE(
  response: Response,
  onStreamingText?: (text: string) => void
): Promise<{
  content: string
  plugins: Record<string, any>[]
  sessionId: string
}> {
  const plugins: Record<string, any>[] = []
  let content = ''
  let sessionId = ''
  
  await dispatchSSEEvents(response, {
    onSession: (id) => { sessionId = id },
    onTextDelta: (delta) => {
      content += delta
      onStreamingText?.(delta)
    },
    onData: (payload) => {
      plugins.push(payload)
    },
    onComponentDelta: (component) => {
      // Merge component deltas
      const existingPlugin = plugins.find(p => p.type === component.type)
      if (existingPlugin) {
        Object.assign(existingPlugin, component)
      } else {
        plugins.push(component)
      }
    },
  })
  
  return { content, plugins, sessionId }
}
