/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/search.ts
 * @Brief     :    Search state — query, parsed intent, results, mode,
 *                 loading flags, history scrubber. Single source of
 *                 truth for SearchView, RAGChat, SearchBox.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { SearchMode, ParsedIntent, SearchResult, SearchHistory } from '@/types'
import { searchApi, type SmartSearchParams } from '@/api'
import { genId } from '@/utils'

export const useSearchStore = defineStore('search', () => {
  // State - 搜索状态
  const query = ref('')
  const intent = ref<ParsedIntent | null>(null)
  const cameras = ref<string[]>([])
  const timeRange = ref<[number, number] | null>(null)
  const mode = ref<SearchMode>('smart')

  // State - 结果状态
  const results = ref<SearchResult[]>([])
  const total = ref(0)
  const loading = ref(false)
  const error = ref<string | null>(null)
  const searchTimeMs = ref(0)
  const sessionId = ref<string>('')

  // State - 历史记录
  const history = ref<SearchHistory[]>([])
  const historyTotal = ref(0)
  const historyPage = ref(1)
  const historyPageSize = ref(20)
  const maxHistorySize = 20

  // 当前用户（用于后端历史区分）
  const getCurrentUserId = () => {
    try {
      const token = localStorage.getItem('token')
      if (token) {
        const payload = JSON.parse(atob(token.split('.')[1] || ''))
        return payload?.sub ?? payload?.user_id ?? 'anonymous'
      }
    } catch { /* ignore */ }
    return 'anonymous'
  }

  // Getters
  const hasResults = computed(() => results.value.length > 0)
  const resultCount = computed(() => results.value.length)
  const isSearching = computed(() => loading.value)
  const hasIntent = computed(() => !!intent.value)
  const canLoadMore = computed(() => results.value.length < total.value)

  // ====== Actions ======

  async function smartSearch(params?: Partial<SmartSearchParams> & { offset?: number }) {
    const searchQuery = params?.query || query.value
    if (!searchQuery) {
      error.value = '请输入搜索内容'
      return
    }

    loading.value = true
    error.value = null
    try {
      // ★ New-A FIX: 支持 offset 分页参数；首次搜索 offset=0，翻页时传入已加载数量
      // ★ New-B FIX: objectTypes 改为数组（与 Hub ParsedIntent.object_types 对齐）
      const response = await searchApi.smartSearch({
        query: searchQuery,
        cameraIds: params?.cameraIds || cameras.value,
        timeStart: params?.timeStart || timeRange.value?.[0],
        timeEnd: params?.timeEnd || timeRange.value?.[1],
        enableVlmRerank: params?.enableVlmRerank,
        topK: params?.topK ?? 50,
        offset: params?.offset ?? 0,
        userId: getCurrentUserId(),
        objectTypes: params?.objectTypes,
        area: params?.area,
      })

      results.value = response.results
      total.value = response.total
      intent.value = response.intent
      searchTimeMs.value = response.searchTimeMs
      if (response.sessionId) sessionId.value = response.sessionId

      // 同步本地缓存 + 触发后端历史记录（addSearchHistory 已在后端 smartSearch 中执行）
      addToHistory({
        id: genId('hist'),
        query: searchQuery,
        intent: response.intent,
        mode: mode.value,
        resultCount: response.total,
        timestamp: Date.now(),
      })

      return response
    } catch (e: any) {
      error.value = e?.response?.data?.message ?? e?.message ?? '搜索失败'
      throw e
    } finally {
      loading.value = false
    }
  }

  async function retrospectiveSearch(params?: Partial<SmartSearchParams>) {
    const searchQuery = params?.query || query.value
    if (!searchQuery) return
    mode.value = 'replay'
    loading.value = true
    error.value = null
    try {
      const response = await searchApi.retrospectiveSearch({
        query: searchQuery,
        cameraIds: params?.cameraIds ?? cameras.value,
        timeStart: params?.timeStart ?? timeRange.value?.[0],
        timeEnd: params?.timeEnd ?? timeRange.value?.[1],
      })
      results.value = response.results
      total.value = response.total
      intent.value = response.intent
      searchTimeMs.value = response.searchTimeMs
      return response
    } catch (e: any) {
      error.value = e?.response?.data?.message ?? e?.message ?? '回溯搜索失败'
      throw e
    } finally {
      loading.value = false
    }
  }

  // ★ B1 FIX: imageSearch 接受过滤器参数并转发到 API
  async function imageSearch(imageFile: File, additionalQuery?: string, params?: {
    cameraIds?: string[]
    timeStart?: number
    timeEnd?: number
  }) {
    loading.value = true
    error.value = null
    try {
      const formData = new FormData()
      formData.append('image', imageFile)
      if (additionalQuery) formData.append('query', additionalQuery)
      // ★ B1 FIX: 传递过滤参数
      if (params?.cameraIds?.length) formData.append('camera_ids', params.cameraIds[0])
      if (params?.timeStart) formData.append('time_start', String(params.timeStart))
      if (params?.timeEnd) formData.append('time_end', String(params.timeEnd))

      const response = await searchApi.imageSearch(formData)
      results.value = response.results
      total.value = response.total
      intent.value = response.intent
      searchTimeMs.value = response.searchTimeMs
      mode.value = 'image'
      query.value = additionalQuery ?? `图片搜索 ${imageFile.name}`
      return response
    } catch (e: any) {
      error.value = e?.response?.data?.message ?? e?.message ?? '图像搜索失败'
      throw e
    } finally {
      loading.value = false
    }
  }

  async function hybridSearch(imageFile: File, queryText: string) {
    loading.value = true
    error.value = null
    try {
      const formData = new FormData()
      formData.append('image', imageFile)
      formData.append('query', queryText)

      const response = await searchApi.hybridSearch(formData)
      results.value = response.results
      total.value = response.total
      intent.value = response.intent
      searchTimeMs.value = response.searchTimeMs
      mode.value = 'image'
      query.value = queryText
      return response
    } catch (e: any) {
      error.value = e?.response?.data?.message ?? e?.message ?? '混合搜索失败'
      throw e
    } finally {
      loading.value = false
    }
  }

  async function parseIntent(q: string) {
    try {
      intent.value = await searchApi.parseIntent(q)
      return intent.value
    } catch (e) {
      console.error('Intent parsing failed:', e)
      return null
    }
  }

  /**
   * 加载更多：基于后端 top_k 参数重新拉取更大窗口，
   * 简单实现：把现有 limit 翻倍重发 search。
   * 后端没有分页参数，因此这里重新发起请求替换 results（去重后追加）。
   */
  // ★ New-A FIX: loadMore 改为 offset 增量分页，不再翻倍 topK 重取全量数据
  async function loadMore() {
    if (loading.value || !canLoadMore.value) return
    if (!query.value) return
    loading.value = true
    try {
      // 首次加载 50 条（topK=50），后续每次从 offset=50,100,150... 增量拉取
      const topK = 50
      const offset = results.value.length  // 已加载数量 = 下一页起点
      const response = await searchApi.smartSearch({
        query: query.value,
        cameraIds: cameras.value,
        timeStart: timeRange.value?.[0],
        timeEnd: timeRange.value?.[1],
        topK,
        offset,  // ← 关键修复：传入已加载数量而非翻倍
        userId: getCurrentUserId(),
      })
      // 增量追加（理论上后端已去重，前端再保险去重一次）
      const seen = new Set(results.value.map(r => r.id))
      const newOnes = response.results.filter(r => !seen.has(r.id))
      results.value = [...results.value, ...newOnes]
      total.value = Math.max(total.value, response.total)

      // ★ FIX: 后端返回 0 条结果时强制停止翻页（避免后端 total 字段不准确导致死循环）
      if (newOnes.length === 0) {
        total.value = results.value.length
      }
    } catch (e: any) {
      error.value = e?.message ?? '加载更多失败'
    } finally {
      loading.value = false
    }
  }

  // ===== Setters =====
  function setQuery(q: string) { query.value = q }
  function setIntent(newIntent: ParsedIntent | null) { intent.value = newIntent }
  function setMode(newMode: SearchMode) { mode.value = newMode }
  function setSearchMode(m: SearchMode) { mode.value = m }
  function setCameras(cameraIds: string[]) { cameras.value = cameraIds }
  function setTimeRange(range: [number, number] | null) { timeRange.value = range }

  // ===== 本地缓存历史（向后端拉取之前的过渡） =====
  function addToHistory(item: SearchHistory) {
    const existingIndex = history.value.findIndex((h) => h.query === item.query)
    if (existingIndex !== -1) history.value.splice(existingIndex, 1)
    history.value.unshift(item)
    if (history.value.length > maxHistorySize) history.value.pop()
    saveHistoryToStorage()
  }

  function removeFromHistoryLocal(id: string) {
    history.value = history.value.filter((h) => h.id !== id)
    saveHistoryToStorage()
  }

  function clearLocalHistory() {
    history.value = []
    localStorage.removeItem('search_history')
  }

  // ===== 后端历史 API =====

  /**
   * 从后端加载历史（按当前用户）
   *
   * ★ FIX: 后端字段名 (latency_ms / result_cnt) 与前端类型 (search_time_ms / resultCount) 不一致，
   * 因此做兼容映射；getHistory 已经扁平化处理 {items, total, page, pageSize}。
   */
  async function loadHistoryFromServer(page = 1, pageSize = 20) {
    try {
      const res = await searchApi.getHistory({ page, pageSize, userId: getCurrentUserId() })
      history.value = (res.items ?? []).map((it: any) => ({
        id: it.id,
        query: it.query,
        intent_summary: it.intent_summary,
        resultCount: it.resultCount ?? it.results_count ?? it.result_cnt,
        timestamp: it.timestamp,
        search_time_ms: it.search_time_ms ?? it.latency_ms,
      }))
      historyTotal.value = res.total ?? history.value.length
      historyPage.value = res.page ?? page
      historyPageSize.value = res.pageSize ?? pageSize
      return res
    } catch (e: any) {
      // 后端不可用时回退到本地
      console.warn('loadHistoryFromServer failed, fallback to local:', e)
      loadHistoryFromStorage()
      return null
    }
  }

  /**
   * 删除某条历史（调后端 + 同步本地）
   */
  async function removeFromHistory(id: string) {
    try {
      await searchApi.clearHistory(id, getCurrentUserId())
    } catch (e) {
      console.warn('clearHistory remote failed:', e)
    }
    removeFromHistoryLocal(id)
  }

  /**
   * 清空所有历史
   */
  async function clearHistory() {
    try {
      await searchApi.clearHistory(undefined, getCurrentUserId())
    } catch (e) {
      console.warn('clearHistory remote failed:', e)
    }
    clearLocalHistory()
  }

  // ===== Trajectory =====
  /**
   * 获取某目标轨迹 - 调后端 /api/v1/search/tracklet/{id}
   */
  async function getTrajectory(targetId: string, startTime?: number, endTime?: number) {
    try {
      const data = await searchApi.getTrajectory({ targetId, startTime, endTime })
      return data
    } catch (e: any) {
      error.value = e?.message ?? '获取轨迹失败'
      return null
    }
  }

  // ===== Feedback =====
  /**
   * 提交反馈 - 调后端 /api/v1/search/feedback
   */
  async function submitFeedback(resultId: string, helpful: boolean, comment?: string) {
    try {
      await searchApi.feedback({
        resultId,
        helpful,
        sessionId: sessionId.value,
        query: query.value,
        comment,
      })
    } catch (e: any) {
      console.warn('submitFeedback failed:', e)
      throw e
    }
  }

  // ===== 持久化（本地备份） =====
  function loadHistoryFromStorage() {
    const stored = localStorage.getItem('search_history')
    if (stored) {
      try { history.value = JSON.parse(stored) } catch {
        localStorage.removeItem('search_history')
      }
    }
  }
  function saveHistoryToStorage() {
    localStorage.setItem('search_history', JSON.stringify(history.value))
  }

  // ===== 视频预览 =====
  async function getVideoPreview(detectionId: string) {
    return searchApi.getVideoPreview(detectionId)
  }

  async function crossCameraTrack(params: { target_id: string; start_time?: number; end_time?: number; camera_ids?: string[] }) {
    try {
      return await searchApi.crossCameraTrack(params)
    } catch (e: any) {
      error.value = e?.message ?? '跨摄像头追踪失败'
      throw e
    }
  }

  // ===== 相似目标搜索 =====
  async function similarSearch(params: { target_id: string; top_k?: number; threshold?: number }) {
    try {
      return await searchApi.similarSearch(params)
    } catch (e: any) {
      error.value = e?.message ?? '相似目标搜索失败'
      throw e
    }
  }

  // ===== 行为搜索 =====
  async function behaviorSearch(params: { behavior_type: string; camera_ids?: string[]; start_time?: number; end_time?: number; top_k?: number }) {
    try {
      return await searchApi.behaviorSearch(params)
    } catch (e: any) {
      error.value = e?.message ?? '行为搜索失败'
      throw e
    }
  }

  // ===== 缺席检测 =====
  async function absenceSearch(params: { library: string; start_time: number; end_time: number; camera_ids?: string[] }) {
    try {
      return await searchApi.absenceSearch(params)
    } catch (e: any) {
      error.value = e?.message ?? '缺席检测失败'
      throw e
    }
  }

  function reset() {
    query.value = ''
    intent.value = null
    cameras.value = []
    timeRange.value = null
    results.value = []
    total.value = 0
    searchTimeMs.value = 0
    sessionId.value = ''
    error.value = null
  }

  // 初始化：先本地加载；SearchView 挂载时会再从后端拉
  loadHistoryFromStorage()

  return {
    // State
    query, intent, cameras, timeRange, mode,
    results, total, loading, error, searchTimeMs, sessionId,
    history, historyTotal, historyPage, historyPageSize,
    // Getters
    hasResults, resultCount, isSearching, hasIntent, canLoadMore,
    // Actions
    smartSearch, retrospectiveSearch, imageSearch, hybridSearch,
    parseIntent, loadMore,
    getTrajectory, submitFeedback,
    getVideoPreview,
    crossCameraTrack, similarSearch, behaviorSearch, absenceSearch,
    setQuery, setIntent, setMode, setSearchMode, setCameras, setTimeRange,
    addToHistory, removeFromHistory, clearHistory,
    loadHistoryFromServer, loadHistoryFromStorage,
    reset,
  }
})