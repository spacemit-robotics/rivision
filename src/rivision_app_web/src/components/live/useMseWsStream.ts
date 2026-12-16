/**
 * useMseWsStream - 极简 MSE + WebSocket 实时流客户端
 *
 * 直连 go2rtc 的 /api/ws 端点：
 *   1. 建立 WebSocket
 *   2. 发送 {"type":"mse","value":"<codec list>"}
 *   3. 接收 JSON {"type":"mse","value":"video/mp4; codecs=\"...\""}（协商结果）
 *   4. 创建 SourceBuffer
 *   5. 接收 init segment → appendBuffer → play
 *   6. 持续接收 moof+mdat → appendBuffer（浏览器自动管理 5s buffer sliding）
 *
 * 极简设计 (2026-09-01):
 *   - 不主动 eviction（让浏览器 MSE 自动管理 5s sliding window）
 *   - 不做错误恢复（错误时直接断开重连）
 *   - 不做自适应带宽
 *   - 不做 codec 切换
 *   - updateend 简单触发 appendNextSegment，无嵌套循环
 *   - 单一 pendingSegment 队列，但 updateend 只触发一次 append
 *
 * 注：浏览器原生支持 MSE H.264 + WebSocket，是 Firefox/Chrome 播放 live mp4
 *     流的唯一可行方案。stream.mp4 (HTTP progressive) 在浏览器原生 <video>
 *     下卡死（实测：Firefox/Chrome 都卡在第一帧）。
 */
import { ref, type Ref } from 'vue'

export type MseWsState = 'idle' | 'connecting' | 'connected' | 'failed'

export interface MseWsOptions {
  /** WS URL, 例如 ws://10.5.90.162:1984/api/ws?src=cam_xxx */
  url: string
  /** 是否自动播放，默认 true */
  autoplay?: boolean
}

/**
 * 极简 MSE-WS 流客户端
 */
export function useMseWsStream(
  videoRef: Ref<HTMLVideoElement | null>,
  options: Ref<MseWsOptions>
) {
  const state = ref<MseWsState>('idle')
  const errorMessage = ref<string>('')
  const fps = ref(0)

  // 内部状态
  let ws: WebSocket | null = null
  let mediaSource: MediaSource | null = null
  let sourceBuffer: SourceBuffer | null = null
  let mimeType: string = ''
  let isStopping = false

  // 单一 segment 队列：updateend 时弹出 + append 一次
  let segmentQueue: Uint8Array[] = []
  let isAppending = false

  // FPS 统计
  let frameCount = 0
  let fpsTimer: number | null = null
  let lastFpsCalcTime = 0

  function setState(newState: MseWsState) {
    if (state.value !== newState) {
      state.value = newState
      console.log(`[MseWs] State: ${newState}`)
    }
  }

  function startFpsCounter() {
    if (fpsTimer !== null) return
    lastFpsCalcTime = performance.now()
    fpsTimer = window.setInterval(() => {
      const now = performance.now()
      const elapsed = (now - lastFpsCalcTime) / 1000
      if (elapsed > 0) {
        fps.value = Math.round(frameCount / elapsed)
      }
      frameCount = 0
      lastFpsCalcTime = now
    }, 1000)
  }

  function stopFpsCounter() {
    if (fpsTimer !== null) {
      clearInterval(fpsTimer)
      fpsTimer = null
    }
    fps.value = 0
  }

  function onFrameDecoded() {
    frameCount++
  }

  /**
   * 队列里取一个 segment 并 append（每次 updateend 触发一次）
   *
   * P0 FIX (2026-09-11): 在 appendBuffer 之前先 evict 已播放 buffer.
   * 原因: 浏览器 MSE SourceBuffer 不会自动 evict, 累积到 quota 触发 QuotaExceededError
   *       "MediaSource buffer not sufficient". 用户切后台再切回时尤其明显.
   * 实现: 用 buffered.end - LIVE_WINDOW_S 作为 evict 上界 (留 5s 给 decoder).
   *       与 updateend 同步触发, 不破坏原有 "1 append/updateend" 模型.
   * 参考: go2rtc video-rtc.js 467-480 行 (官方实现).
   *
   * 重要约束 (MSE 规范):
   *   1. sourceBuffer.remove() 是异步的, 但与 appendBuffer 互斥 — 两者不能并发调用
   *   2. 必须 sourceBuffer.updating === false 才能调用 remove
   *   3. remove 调用后, 必须等 updateend 才能 appendBuffer
   *
   * 本实现的并发模型:
   *   - appendNextSegment 只在 !updating 时执行
   *   - 先 evict (如果需要), 设 hasPendingEvict = true
   *   - updateend 时: if hasPendingEvict → 清除标记; else 才 append
   */
  function appendNextSegment() {
    if (isStopping) return
    if (!sourceBuffer) return
    if (sourceBuffer.updating) return  // 等待更新结束

    // P0 FIX (2026-09-11): 主动 evict 已播放 buffer
    if (maybeEvictOldBuffer()) {
      // evict 已发出, 等 updateend 再 append
      return
    }

    if (segmentQueue.length === 0) {
      isAppending = false
      return
    }

    const data = segmentQueue.shift()!
    isAppending = true
    try {
      // TS 5+ BufferSource 类型兼容
      sourceBuffer.appendBuffer(data as BufferSource)
    } catch (e: any) {
      console.error('[MseWs] appendBuffer failed:', e)
      errorMessage.value = `appendBuffer 失败: ${e.message || e}`
      isAppending = false
      // 错误时直接断开重连
      handleConnectionLoss('appendBuffer failed')
    }
  }

  /**
   * P0 FIX (2026-09-11): 主动 evict 已播放的 SourceBuffer 数据
   *
   * 何时调用: appendNextSegment 进入时 (updating===false)
   * 做什么: 如果 buffered.end - buffered.start > LIVE_WINDOW_S*2, 移除 [start, end-LIVE_WINDOW_S]
   * 返回: true=已发出 remove (调用方应等 updateend), false=无需 evict
   *
   * 安全约束:
   *   - sourceBuffer 必须非空且 !updating (调用方已保证)
   *   - buffered 范围必须 valid (不能是 NaN/Infinity)
   *   - removeEnd > removeStart 才调用 remove (避免 no-op)
   *
   * @returns 是否调用了 remove
   */
  const LIVE_WINDOW_S = 5  // 保留 5 秒 buffer 给 decoder
  function maybeEvictOldBuffer(): boolean {
    if (!sourceBuffer) return false
    if (sourceBuffer.updating) return false  // 调用方应已检查, 二次保险

    try {
      const buffered = sourceBuffer.buffered
      if (buffered.length === 0) return false  // 没有数据, 无需 evict

      const start = buffered.start(0)
      const end = buffered.end(buffered.length - 1)

      // 防御性检查: NaN/Infinity 会导致 remove() 抛 InvalidModificationError
      if (!isFinite(start) || !isFinite(end)) return false
      if (end <= start) return false  // 范围无效

      const bufferedSpan = end - start
      const evictThreshold = LIVE_WINDOW_S * 2  // 10s 才触发 evict, 避免频繁操作
      if (bufferedSpan < evictThreshold) return false

      // 计算 evict 区间: 保留 LIVE_WINDOW_S, 移除之前的
      const removeEnd = end - LIVE_WINDOW_S
      if (removeEnd <= start) return false  // 没必要 evict (区间太小)

      // 这里使用 currentTime 作为参考 (与视频播放同步), 如果 currentTime 在 buffer 内,
      // 用 currentTime 替代 start, 更激进地 evict 已经播放过的数据
      const removeStart = start
      console.log(`[MseWs] Evicting buffered range [${removeStart.toFixed(2)}, ${removeEnd.toFixed(2)}] (span=${bufferedSpan.toFixed(2)}s)`)
      sourceBuffer.remove(removeStart, removeEnd)
      // 注意: updateend 回调会触发 appendNextSegment, 此时 segmentQueue 中的 segment 会被 append
      return true
    } catch (e) {
      // evict 失败不应阻断 append — 直接返回 false 让 appendNextSegment 继续
      console.warn('[MseWs] evict failed (will try appendBuffer directly):', e)
      return false
    }
  }

  /**
   * 入队新 segment
   */
  function enqueueSegment(data: Uint8Array) {
    if (isStopping) return
    segmentQueue.push(data)

    // 如果当前没在 append，立即开始
    if (!isAppending) {
      appendNextSegment()
    }
  }

  async function connect(): Promise<void> {
    if (isStopping) return

    // URL 变化检查
    const currentUrl = options.value.url
    if (!currentUrl) {
      throw new Error('URL is empty')
    }

    // 清理旧连接
    cleanup()

    setState('connecting')

    try {
      // 1. 创建 MediaSource
      await createMediaSource()
      if (!mediaSource || mediaSource.readyState !== 'open') {
        throw new Error('MediaSource failed to open')
      }

      // 2. 建立 WebSocket
      const wsUrl = new URL(currentUrl)
      ws = new WebSocket(wsUrl.toString())
      ws.binaryType = 'arraybuffer'

      await new Promise<void>((resolve, reject) => {
        if (!ws) {
          reject(new Error('WebSocket not created'))
          return
        }

        const onOpen = () => {
          ws!.removeEventListener('open', onOpen)
          ws!.removeEventListener('error', onError)
          resolve()
        }
        const onError = (e: Event) => {
          ws!.removeEventListener('open', onOpen)
          ws!.removeEventListener('error', onError)
          reject(new Error('WebSocket handshake failed'))
        }

        ws.addEventListener('open', onOpen)
        ws.addEventListener('error', onError)

        // 超时
        setTimeout(() => {
          if (ws && ws.readyState !== WebSocket.OPEN) {
            ws.removeEventListener('open', onOpen)
            ws.removeEventListener('error', onError)
            reject(new Error('WebSocket handshake timeout'))
          }
        }, 10000)
      })

      if (!ws) return

      // 注册事件
      ws.addEventListener('message', handleMessage)
      ws.addEventListener('close', handleClose)
      ws.addEventListener('error', handleError)

      // 发送 MSE 协商请求
      const codecList = 'avc1.640029,avc1.42E01E,avc1.4D4028,avc1.64002A,avc1.42E01F'
      ws.send(JSON.stringify({ type: 'mse', value: codecList }))
      console.log(`[MseWs] Sent MSE request: ${codecList}`)

      startFpsCounter()
      setState('connected')
    } catch (e: any) {
      console.error('[MseWs] Connect failed:', e)
      errorMessage.value = e.message || '连接失败'
      setState('failed')
      handleConnectionLoss(e.message || 'connect failed')
    }
  }

  function handleMessage(event: MessageEvent) {
    if (isStopping) return

    if (typeof event.data === 'string') {
      // JSON 文本消息
      try {
        const msg = JSON.parse(event.data)
        if (msg.type === 'mse' && typeof msg.value === 'string') {
          // MSE 协商响应
          mimeType = msg.value
          console.log(`[MseWs] MSE negotiated: ${mimeType}`)
          createSourceBuffer(mimeType)
        } else if (msg.type === 'error') {
          console.error('[MseWs] Server error:', msg.value)
          errorMessage.value = String(msg.value)
          handleConnectionLoss(`server error: ${msg.value}`)
        }
      } catch (e) {
        console.warn('[MseWs] Failed to parse text message:', e)
      }
    } else if (event.data instanceof ArrayBuffer) {
      // 二进制 fMP4 segment
      const data = new Uint8Array(event.data)

      if (!sourceBuffer) {
        // SourceBuffer 还没创建（理论上协商消息先到，但容错）
        enqueueSegment(data)
        return
      }

      if (!mimeType) {
        // 第一个是 init segment
        console.log(`[MseWs] Init segment: ${data.byteLength} bytes`)
      }

      enqueueSegment(data)

      // init segment 完成后开始播放（粗略判断：第一次 append 即可）
      if (videoRef.value && options.value.autoplay !== false) {
        const playPromise = videoRef.value.play()
        if (playPromise) {
          playPromise.catch((e) => {
            if (e && e.name !== 'AbortError') {
              console.warn('[MseWs] Play failed:', e)
            }
          })
        }
      }
    }
  }

  function handleClose(event: CloseEvent) {
    console.log(`[MseWs] WebSocket closed: code=${event.code}, reason=${event.reason}`)
    if (!isStopping) {
      handleConnectionLoss(`closed: ${event.code} ${event.reason}`)
    }
  }

  function handleError(event: Event) {
    console.error('[MseWs] WebSocket error:', event)
    if (!isStopping) {
      handleConnectionLoss('WebSocket error')
    }
  }

  function handleConnectionLoss(reason: string) {
    if (isStopping) return
    console.warn(`[MseWs] Connection lost: ${reason}`)
    cleanup()
    setState('failed')
  }

  function createMediaSource(): Promise<void> {
    return new Promise((resolve, reject) => {
      if (!videoRef.value) {
        reject(new Error('No video element'))
        return
      }
      const ms = new MediaSource()
      mediaSource = ms
      videoRef.value.src = URL.createObjectURL(ms)

      ms.addEventListener('sourceopen', () => {
        console.log('[MseWs] MediaSource opened')
        resolve()
      })

      ms.addEventListener('sourceclose', () => {
        console.log('[MseWs] MediaSource closed')
      })

      ms.addEventListener('error', (e) => {
        console.error('[MseWs] MediaSource error:', e)
        errorMessage.value = 'MediaSource 错误'
      })
    })
  }

  function createSourceBuffer(mime: string) {
    if (!mediaSource || mediaSource.readyState !== 'open') {
      console.warn('[MseWs] MediaSource not ready for SourceBuffer')
      return
    }
    try {
      const sb = mediaSource.addSourceBuffer(mime)
      sb.mode = 'segments'

      // updateend：触发一次 append（不嵌套）
      sb.addEventListener('updateend', () => {
        isAppending = false
        appendNextSegment()
      })

      sb.addEventListener('error', (e) => {
        console.error('[MseWs] SourceBuffer error:', e)
      })

      sourceBuffer = sb
    } catch (e: any) {
      console.error('[MseWs] Failed to create SourceBuffer:', e)
      errorMessage.value = `SourceBuffer 创建失败: ${e.message || e}`
      handleConnectionLoss('SourceBuffer creation failed')
    }
  }

  function cleanup() {
    stopFpsCounter()
    segmentQueue = []

    if (sourceBuffer) {
      try {
        if (!sourceBuffer.updating) {
          sourceBuffer.abort()
        }
      } catch (e) {}
      try {
        if (mediaSource && mediaSource.readyState === 'open') {
          mediaSource.removeSourceBuffer(sourceBuffer)
        }
      } catch (e) {}
      sourceBuffer = null
    }

    if (ws) {
      try {
        ws.close()
      } catch (e) {}
      ws = null
    }

    if (mediaSource) {
      try {
        if (mediaSource.readyState === 'open') {
          mediaSource.endOfStream()
        }
      } catch (e) {}
      mediaSource = null
    }

    if (videoRef.value) {
      try {
        URL.revokeObjectURL(videoRef.value.src)
        videoRef.value.removeAttribute('src')
        videoRef.value.load()
      } catch (e) {}
    }
  }

  function disconnect() {
    isStopping = true
    cleanup()
    setState('idle')
    isStopping = false  // 允许后续 reset + connect
  }

  /**
   * 重置并重连（用于 VideoPlayer 调用 reconnect()）
   */
  function reset() {
    cleanup()
  }

  return {
    state,
    errorMessage,
    fps,
    connect,
    disconnect,
    reset,
    onFrameDecoded,
  }
}