/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    views/SearchView.vue
 * @Brief     :    Search & RAG cockpit - text/image mode tabs,
 *                 live chat, result grid + trajectory detail, and
 *                 search-history scrubber.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount, nextTick, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  useSearchStore,
  useCameraStore,
} from '@/stores'
import {
  searchApi,
  analyticsApi,
} from '@/api'
import type { SearchResult } from '@/types'

const route = useRoute()
const router = useRouter()
const searchStore = useSearchStore()
const cameraStore = useCameraStore()

// ============== 搜索模式 ==============
type SearchMode = 'text' | 'image'
const activeMode = ref<SearchMode>('text')
const modes: { id: SearchMode; label: string; icon: string }[] = [
  { id: 'text',  label: '文字搜索', icon: '📝' },
  { id: 'image', label: '以图搜图', icon: '🖼️' },
]

// ============== 输入状态 ==============
const searchInput = ref('')
const imageDescription = ref('')


// 上传预览
interface UploadFile {
  name: string
  size: string
  type: 'image'
  url?: string
  file?: File
}
const uploadFile = ref<UploadFile | null>(null)

// 文件输入引用
const imageFileInput = ref<HTMLInputElement | null>(null)
// ============== 过滤器 ==============
const filterCamera = ref('all')
const filterTimeRange = ref('today')
const filterType = ref('all')
const filterArea = ref('all')

// 摄像头选项（动态加载）
const cameraOptions = computed(() => [
  { value: 'all', label: '全部摄像头' },
  ...cameraStore.cameras.map(c => ({ value: c.id, label: c.name })),
])

const timeRangeOptions = [
  { value: 'today',  label: '今日' },
  { value: '7days',  label: '近7天' },
  { value: '30days', label: '近30天' },
  { value: 'custom', label: '自定义' },
]

const typeOptions = [
  { value: 'all',     label: '全部类型' },
  { value: 'person',  label: '人员' },
  { value: 'vehicle', label: '车辆' },
  { value: 'object',  label: '物品' },
  { value: 'event',   label: '事件' },
]

const areaOptions = computed(() => {
  // 区域从摄像头动态聚合
  const areas = new Set<string>()
  for (const c of cameraStore.cameras) {
    if (c.groupId) areas.add(c.groupId)
  }
  return [
    { value: 'all', label: '全部区域' },
    ...Array.from(areas).map(a => ({ value: a, label: a })),
  ]
})

// ============== 时间范围映射 ==============
function resolveTimeRange(): { start?: number; end?: number } {
  const now = Date.now()
  const end = now
  let start: number | undefined
  if (filterTimeRange.value === 'today') {
    const d = new Date()
    d.setHours(0, 0, 0, 0)
    start = d.getTime()
  } else if (filterTimeRange.value === '7days') {
    start = now - 7 * 86400 * 1000
  } else if (filterTimeRange.value === '30days') {
    start = now - 30 * 86400 * 1000
  }
  return { start, end }
}

// ============== 视图切换 ==============
const viewMode = ref<'grid' | 'list'>('grid')
const sortBy = ref<'time' | 'score' | 'duration'>('time')

// ============== 排序（前端兜底：后端已按 score 排，但支持切换） ==============
const sortedResults = computed<SearchResult[]>(() => {
  const list = [...searchStore.results]
  if (sortBy.value === 'score') {
    list.sort((a, b) => (b.score ?? 0) - (a.score ?? 0))
  } else if (sortBy.value === 'duration') {
    list.sort((a, b) => (b.duration ?? 0) - (a.duration ?? 0))
  } else {
    list.sort((a, b) => (b.timestamp ?? 0) - (a.timestamp ?? 0))
  }
  return list
})

// ============== 搜索提示 ==============
const searchTips = [
  '黑色宝马HDL标识',
  '红色衣服陌生人',
  '下午违停车辆',
  '人员聚集',
]

// ============== 搜索历史（来自 store / 后端） ==============
const searchHistory = computed(() => searchStore.history.map(h => h.query))

// ============== 计算属性 ==============
const isResultVisible = computed(() => searchStore.results.length > 0 || searchStore.loading)
const resultCount = computed(() => searchStore.total || searchStore.results.length)

// 生成唯一键：优先级 id > detectionId > cameraId+timestamp 组合
function getResultKey(result: SearchResult): string {
  if (result.id) return result.id
  if ((result as any).detectionId) return (result as any).detectionId
  return `${result.cameraId || 'unknown'}-${result.timestamp || 0}`
}

// ============== 模式切换 ==============
const switchMode = (mode: SearchMode) => {
  activeMode.value = mode
}

// ============== 文件上传 ==============
const triggerImageUpload = () => {
  imageFileInput.value?.click()
}


const handleImageUpload = (event: Event) => {
  const target = event.target as HTMLInputElement
  const file = target.files?.[0]
  if (!file) return

  uploadFile.value = {
    name: file.name,
    size: (file.size / 1024 / 1024).toFixed(1) + ' MB',
    type: 'image',
    url: URL.createObjectURL(file),
    file: file,
  }
}


const removeUpload = () => {
  if (uploadFile.value?.url) URL.revokeObjectURL(uploadFile.value.url)
  uploadFile.value = null
  if (imageFileInput.value) imageFileInput.value.value = ''
}

// ============== 搜索执行（真实 API + 过滤器透传） ==============
async function buildSearchParams() {
  const range = resolveTimeRange()
  return {
    cameraIds: filterCamera.value === 'all' ? [] : [filterCamera.value],
    timeStart: range.start,
    timeEnd: range.end,
    // ★ New-B FIX: objectTypes 改为数组（与 Hub ParsedIntent.object_types 对齐）
    objectTypes: filterType.value === 'all' ? undefined : [filterType.value],
    area: filterArea.value === 'all' ? undefined : filterArea.value,
  }
}

const performSearch = async () => {
  const query = searchInput.value.trim()
  if (!query) {
    alert('请输入搜索内容')
    return
  }
  searchStore.setQuery(query)
  searchStore.setSearchMode(activeMode.value)
  const params = await buildSearchParams()
  try {
    await searchStore.smartSearch(params)
  } catch (e) {
    console.error('搜索失败:', e)
  }
}

const performImageSearch = async () => {
  if (!uploadFile.value || !uploadFile.value.file) {
    alert('请先上传图片')
    return
  }
  const query = imageDescription.value.trim() || '图片搜索'
  searchStore.setQuery(query)
  // ★ B1 FIX: 图片搜索同样应用摄像头和时间过滤器
  const params = await buildSearchParams()
  await searchStore.imageSearch(uploadFile.value.file, query, params)
}



const performModeSearch = () => {
  if (activeMode.value === 'text') return performSearch()
  if (activeMode.value === 'image') return performImageSearch()
}

// ============== 历史与提示 ==============
const restoreSearch = (query: string) => {
  searchInput.value = query
  switchMode('text')
  performSearch()
}

const setSearchQuery = (query: string) => {
  searchInput.value = query
  switchMode('text')
  performSearch()
}

const clearHistory = async () => {
  if (confirm('确定清空搜索历史？')) {
    await searchStore.clearHistory()
  }
}

// ============== 结果卡片 ==============
// ★ P0 FIX (2026-09-04, bug #search-modal-should-show-image):
//   修复前: Modal 调 getVideoPreview 拿 go2rtc 实时流 URL, 浏览器 <video> 解码失败.
//   原理: 搜索结果没有"录像回放"能力. /api/v1/search/video-preview 当前一律返回
//         fallback=true + 错误, 调它等于让前端显示红字错误, 而截图就在手边.
//   修复: Modal 直接静默渲染 thumbnailUrl (Hub 代理后的告警截图 = 报警瞬间),
//         + 完整文字描述区 (摄像头名/时间/类别/置信度/VLM描述).
//         handleResultClick 不再调用 getVideoPreview, 不再设 previewError.
const selectedResult = ref<SearchResult | null>(null)
const previewLoading = ref(false)
const previewError = ref<string | null>(null)

const handleResultClick = (result: SearchResult) => {
  selectedResult.value = result
  previewLoading.value = false
  previewError.value = null
  // 不调 getVideoPreview: 该接口当前 fallback=true, 调它只会污染 UX (红字错误).
  // 截图 + 文字描述就是当前能给的全部证据.
}

const closePreview = () => {
  selectedResult.value = null
  previewError.value = null
}

const formatTime = (ts: number) => {
  if (!ts) return ''
  // 后端返回秒级 timestamp，JS Date() 需要毫秒
  const date = new Date(ts * 1000)
  const now = new Date()
  const diffDays = Math.floor((now.getTime() - date.getTime()) / 86400000)
  const hhmm = date.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })
  if (diffDays === 0) return `今天 ${hhmm}`
  if (diffDays === 1) return `昨天 ${hhmm}`
  if (diffDays < 7) return `${diffDays}天前 ${hhmm}`
  return date.toLocaleString('zh-CN', {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit'
  })
}

// 修复 score 0-1/0-100 双语义：worker 返回 0-1，前端直接展示百分比
const getMatchPercent = (result: SearchResult): string => {
  const score = result.score ?? result.confidence ?? 0
  // 经验：如果 score > 1 则已经是 0-100 区间
  const normalized = score > 1 ? score : score * 100
  return Math.round(normalized) + '%'
}

const getResultIcon = (result: SearchResult): string => {
  // ★ B2 FIX: 从 class_name 关键字推断类型，完整映射所有常见类别
  // P1-BUG-FIX (2026-09-07): class_name 在 SQLite 中常为空 (vision-taskd 未写入 COCO 类名),
  // 必须 fallback 到 class_zh_name / rule_name / tags / description 任意含关键词的字段,
  // 否则所有告警结果都会回到默认 🎬 (电影胶片), 不能反映"人员出现"等真实类别.
  const candidates = [
    result.class_name ?? '',
    result.class_zh_name ?? '',
    // rule_name 不在 SearchResult 类型中 (Hub 序列化时未透传), 用 as any 兼容
    (result as any).rule_name ?? '',
    result.displayTitle ?? '',
    result.display_title ?? '',
    (result.tags ?? []).join(' '),
    result.description ?? '',
  ]
  const combined = candidates.join(' ').toLowerCase()
  if (/person|pedestrian|cyclist|runner|walker|woman|man|child|baby|人|行人|小孩|婴儿/.test(combined)) return '🚶'
  if (/car|truck|bus|bicycle|motorcycle|vehicle|taxi|ambulance|fire.?truck|车|汽车|车辆|卡车|货车|自行车|摩托/.test(combined)) return '🚗'
  if (/dog|cat|bird|animal|pet|狗|猫|鸟|动物|宠物/.test(combined)) return '🐕'
  if (/bag|box|packet|package|item|包|箱|物件|物品/.test(combined)) return '📦'
  return '🎬'
}

// ★ P1 FIX (2026-09-08, bug #search-result-no-source-label):
// 把 Hub 引擎打的 SearchPaths 标签翻译成 UI 友好的中文文本.
// 单路 SQLite-only → "📝 文本搜索"; 单路 vector-only → "🔍 向量搜索";
// 双路 (RouteHybridBoth 融合后) → 两个标签同时显示.
const getSourceLabel = (path: string): string => {
  switch (path) {
    case 'sqlite': return '📝 文本搜索'
    case 'vector': return '🔍 向量搜索'
    default: return path
  }
}

// ★ BUG-FIX (2026-09-07): Modal 截图加载失败时显示友好占位符,
// 而不是出现一块空白区域. 与 list card 的 @error 处理对齐 (SearchView.vue:870).
const previewImageLoadFailed = ref(false)
const handlePreviewImageError = (e: Event) => {
  console.warn('[SearchView] Modal 截图加载失败:', (e.target as HTMLImageElement)?.src)
  previewImageLoadFailed.value = true
}
// 当 selectedResult 变更时重置, 避免错误状态遗留影响下一张.
watch(() => selectedResult.value?.id, () => {
  previewImageLoadFailed.value = false
})

// ============== 导出报告 ==============
const exportLoading = ref(false)

const handleExport = async () => {
  if (!searchStore.results.length) {
    alert('暂无搜索结果可导出')
    return
  }
  exportLoading.value = true
  try {
    const timestamps = searchStore.results
      .map(r => r.timestamp)
      .filter(t => typeof t === 'number')
      .sort((a, b) => a - b)
    const startTime = timestamps[0] ?? Date.now() - 86400000
    const endTime = timestamps[timestamps.length - 1] ?? Date.now()

    // ★ P1-B8: 导出报告包含完整搜索上下文
    await analyticsApi.exportReport({
      // 摄像头
      cameraId: filterCamera.value === 'all' ? undefined : filterCamera.value,
      // 搜索关键词
      query: searchStore.query,
      // 类型/区域过滤
      objectType: filterType.value === 'all' ? undefined : filterType.value,
      area: filterArea.value === 'all' ? undefined : filterArea.value,
      // 结果 ID 列表（用于精确导出当前结果）
      resultIds: searchStore.results.map(r => r.id),
      // 时间范围
      startTime,
      endTime,
    })
  } catch (e) {
    alert('导出失败：' + (e as Error).message)
  } finally {
    exportLoading.value = false
  }
}

// ============== 跳转搜索（带 query + camera） ==============
function goCameraSearch(cameraId: string, cameraName: string) {
  router.push({
    path: '/search',
    query: { camera: cameraId, q: cameraName },
  })
}

// ============== 生命周期 ==============
onMounted(async () => {
  await Promise.allSettled([
    cameraStore.fetchCameras(),
    searchStore.loadHistoryFromServer(1, 10),
  ])

  // URL ?q=xxx 自动搜索
  if (route.query.q) {
    const q = String(route.query.q)
    searchInput.value = q
    await setSearchQuery(q)
  }

  // ★ P2-B2: URL ?camera= 与 filterCamera 真正联动
  // 原本只赋值了 filterCamera 但没触发搜索，也没提示用户
  if (route.query.camera) {
    const camId = String(route.query.camera)
    filterCamera.value = camId
    // 如果摄像头还没加载完，等待加载完成后再触发一次自动搜索
    await nextTick()
    const cam = cameraStore.cameras.find(c => c.id === camId || c.cameraId === camId)
    if (cam && searchInput.value) {
      // 自动搜索：用当前 query + 选中的摄像头过滤
      setSearchQuery(searchInput.value)
    }
  }

  // ★ P2-B2: URL ?type= 与 filterType 联动
  if (route.query.type) {
    filterType.value = String(route.query.type)
  }

  // ★ P2-B2: URL ?area= 与 filterArea 联动
  if (route.query.area) {
    filterArea.value = String(route.query.area)
  }
})

onBeforeUnmount(() => {
if (uploadFile.value?.url) URL.revokeObjectURL(uploadFile.value.url)
})
</script>

<template>
  <div class="search-page">
    <!-- 主布局 -->
    <div class="main-layout">
      <!-- 左侧：搜索区 -->
      <main class="left-panel">
        <!-- 搜索标题 -->
        <div class="search-header">
          <h1 class="search-title">
            <span>🔍</span> 多模态精确搜索
          </h1>
          <p class="search-subtitle">支持文字、图片、视频片段、语音等多种搜索方式</p>
    </div>

        <!-- 多模态搜索框 -->
        <div class="search-box">
          <!-- 模式切换 -->
          <div class="mode-tabs">
            <button
              v-for="mode in modes"
              :key="mode.id"
              class="mode-tab"
              :class="{ active: activeMode === mode.id }"
              @click="switchMode(mode.id)"
            >
              {{ mode.icon }} {{ mode.label }}
            </button>
          </div>

          <!-- 文字搜索 -->
          <div v-if="activeMode === 'text'" class="input-area">
            <div class="input-row">
              <div class="input-wrapper">
                <span>🔍</span>
                <input
                  v-model="searchInput"
                  type="text"
                  placeholder="描述你要查找的内容，如：黑色宝马HDL标识"
                  @keydown.enter="performSearch"
                />
              </div>
              <button class="search-btn" @click="performSearch">搜索</button>
            </div>
          </div>

          <!-- 图片搜索 -->
          <div v-else-if="activeMode === 'image'" class="input-area">
            <input
              ref="imageFileInput"
              type="file"
              accept="image/*"
              style="display: none"
              @change="handleImageUpload"
            />
            <div
              v-if="!uploadFile || uploadFile.type !== 'image'"
              class="upload-area"
              @click="triggerImageUpload"
            >
              <div class="upload-icon">🖼️</div>
              <div class="upload-text">
                点击上传图片，或将图片拖拽到此处<br>
                <span>支持 JPG、PNG、WebP 格式</span>
              </div>
            </div>
            <div v-else class="upload-preview active">
              <div class="preview-thumb">🖼️</div>
              <div class="preview-info">
                <div class="preview-name">{{ uploadFile.name }}</div>
                <div class="preview-size">{{ uploadFile.size }}</div>
              </div>
              <button class="preview-remove" @click="removeUpload">✕</button>
            </div>
            <div class="input-row" style="margin-top: 12px">
              <div class="input-wrapper">
                <span>💬</span>
                <input
                  v-model="imageDescription"
                  type="text"
                  placeholder="补充描述（可选）：车型、颜色等特征"
                />
              </div>
              <button class="search-btn" @click="performImageSearch">搜索</button>
            </div>
          </div>


        </div>

        <!-- 过滤器 -->
        <div class="filters-bar">
          <div class="filter-group">
            <span class="filter-label">📹</span>
            <select v-model="filterCamera" class="filter-select">
              <option v-for="opt in cameraOptions" :key="opt.value" :value="opt.value">
                {{ opt.label }}
              </option>
            </select>
          </div>
          <div class="filter-group">
            <span class="filter-label">📅</span>
            <select v-model="filterTimeRange" class="filter-select">
              <option v-for="opt in timeRangeOptions" :key="opt.value" :value="opt.value">
                {{ opt.label }}
              </option>
            </select>
          </div>
          <div class="filter-group">
            <span class="filter-label">🚗</span>
            <select v-model="filterType" class="filter-select">
              <option v-for="opt in typeOptions" :key="opt.value" :value="opt.value">
                {{ opt.label }}
              </option>
            </select>
          </div>
          <div class="filter-group">
            <span class="filter-label">📍</span>
            <select v-model="filterArea" class="filter-select">
              <option v-for="opt in areaOptions" :key="opt.value" :value="opt.value">
                {{ opt.label }}
              </option>
            </select>
          </div>
        </div>

        <!-- 搜索历史 -->
        <div class="history-section">
          <div class="section-header">
            <span class="section-title">搜索历史</span>
            <span class="section-action" @click="clearHistory">清空</span>
          </div>
          <div v-if="searchHistory.length === 0" class="history-empty">
            暂无搜索历史
          </div>
          <div v-else class="history-list">
            <button
              v-for="item in searchHistory"
              :key="item"
              class="history-item"
              @click="restoreSearch(item)"
            >
              <span>🔍</span> {{ item }}
            </button>
          </div>
        </div>

        <!-- 结果区 -->
        <div v-if="isResultVisible" class="results-area active">
          <div class="results-header">
            <div class="results-count">
              找到 <strong>{{ resultCount }}</strong> 条结果
            </div>
            <div class="results-actions">
              <div class="view-toggle">
                <button
                  class="view-btn"
                  :class="{ active: viewMode === 'grid' }"
                  @click="viewMode = 'grid'"
                >▦</button>
                <button
                  class="view-btn"
                  :class="{ active: viewMode === 'list' }"
                  @click="viewMode = 'list'"
                >☰</button>
              </div>
              <select v-model="sortBy" class="sort-select">
                <option value="time">按时间排序</option>
                <option value="score">按匹配度排序</option>
                <option value="duration">按时长排序</option>
              </select>
              <button
                class="export-btn"
                :disabled="exportLoading || searchStore.results.length === 0"
                @click="handleExport"
              >
                {{ exportLoading ? '导出中...' : '📥 导出' }}
              </button>
            </div>
          </div>

          <div v-if="searchStore.loading" class="results-grid">
            <div v-for="i in 6" :key="i" class="result-card skeleton" />
          </div>

          <div v-else class="results-grid">
            <div
              v-for="result in sortedResults"
              :key="getResultKey(result)"
              class="result-card"
              @click="handleResultClick(result)"
            >
              <div class="result-thumb">
                <!-- ★ P0 FIX (2026-09-04, bug #search-result-no-thumbnails):
                     原代码只显示 emoji 占位符 (🎬), 用户看不出哪个摄像头/哪个瞬间.
                     修复: 优先渲染 <img> 真实缩略图, 加载失败/无图时降级为 emoji 占位符.
                     thumbnailUrl 已在 normalizeSearchResult 中转换为 Hub 代理 URL. -->
                <img
                  v-if="result.thumbnailUrl"
                  :src="result.thumbnailUrl"
                  :alt="result.cameraName || result.cameraId"
                  class="result-thumb-img"
                  @error="(e) => ((e.target as HTMLImageElement).style.display = 'none')"
                  loading="lazy"
                />
                <span
                  v-if="!result.thumbnailUrl"
                  class="result-thumb-placeholder"
                >{{ getResultIcon(result) }}</span>
                <span class="result-badge">{{ result.cameraName || result.cameraId || '未知摄像头' }}</span>
                <span class="result-match">{{ getMatchPercent(result) }}</span>
                <!-- ★ P1 FIX (2026-09-08, bug #search-result-no-source-label):
                     暴露搜索路径标签 (sqlite/vector), 让用户理解结果来自哪个引擎.
                     双路 (RouteHybridBoth) 时同时打两个标签. -->
                <span
                  v-if="result.recallPaths && result.recallPaths.length"
                  class="result-source-tags"
                >
                  <span
                    v-for="p in result.recallPaths"
                    :key="p"
                    :class="['result-source-tag', `source-${p}`]"
                  >{{ getSourceLabel(p) }}</span>
                </span>
              </div>
              <div class="result-body">
                <div class="result-title">
                  <!-- ★ P0 FIX (2026-09-04, bug #search-card-title-too-long):
                       原优先级 description > result > class_zh_name, 导致大段 VLM 文本
                       作为卡片标题渲染, 撑爆卡片布局.
                       修复: 标题用 class_zh_name 优先 (简短, 如 "人员出现"),
                       description 仅在 Modal 详细区展示. -->
                  <!-- ★ P1 FIX (2026-09-08, bug #search-result-no-rule-name):
                       增加 rule_name 字段 (Worker SQLite JOIN alerts.title),
                       解决 class_zh_name 为空时 fallback 到 rule_name,
                       避免退化到 "检测目标". -->
                  {{ result.class_zh_name || result.displayTitle || result.display_title || result.rule_name || result.class_name || result.tags?.[0] || result.recallPaths?.[0] || '检测目标' }}
                </div>
                <div class="result-meta">
                  <span class="result-meta-item">🕐 {{ formatTime(result.timestamp || 0) }}</span>
                </div>
              </div>
            </div>
        </div>
    </div>

    <!-- 空状态 -->
        <div v-else class="empty-state">
        <div class="empty-icon">🔍</div>
          <div class="empty-title">开始搜索</div>
          <div class="empty-desc">
            使用文字、图片、视频片段或语音进行搜索，精确定位目标内容
      </div>
          <div class="search-tips">
            <button
              v-for="tip in searchTips"
              :key="tip"
              class="tip-item"
              @click="setSearchQuery(tip)"
            >{{ tip }}</button>
    </div>
        </div>
      </main>

      <!-- 右侧栏 -->
      <aside class="right-panel">
        <div class="camera-section">
          <div class="camera-section-title">摄像头列表</div>
          <div class="camera-list">
            <div
              v-for="camera in cameraStore.cameras"
              :key="camera.id"
              class="camera-item"
              role="button"
              tabindex="0"
              @click="goCameraSearch(camera.id, camera.name)"
              @keydown.enter="goCameraSearch(camera.id, camera.name)"
            >
              <span
                class="cam-status"
                :class="camera.status === 'online' ? 'online' : 'offline'"
              ></span>
              <div class="cam-info">
                <div class="cam-name">{{ camera.name }}</div>
                <div class="cam-meta">
                  {{ camera.status === 'online' ? '在线' : '离线' }}
                </div>
              </div>
            </div>
            <div v-if="cameraStore.cameras.length === 0 && !cameraStore.loading" class="camera-empty">
              暂无摄像头数据
            </div>
            <div v-else-if="cameraStore.loading" class="camera-empty">加载中...</div>
          </div>
    </div>

        <div class="home-tip" @click="router.push('/')">
          <span>🤖</span>
          需要 AI 智能分析？<a href="#" @click.prevent="router.push('/')">返回首页 →</a>
        </div>
      </aside>
    </div>

    <!-- 详情 Modal: 截图 + 文字描述 -->
    <Teleport to="body">
      <div v-if="selectedResult" class="preview-modal-mask" @click.self="closePreview">
        <div class="preview-modal preview-modal-v2">
          <div class="preview-header">
            <div class="preview-title">
              🔍 {{ selectedResult.cameraName || selectedResult.cameraId || '检测结果' }}
              <span class="preview-match">{{ getMatchPercent(selectedResult) }}</span>
            </div>
            <button class="preview-close" @click="closePreview">✕</button>
          </div>

          <!--
            ★ P0 FIX (2026-09-04, bug #search-modal-should-show-image):
            新版 UX: 左图 + 右文 (而非之前的全屏视频/截图).

            设计原则:
              1) 左侧: 报警瞬间截图大图 (thumbnailUrl)
                 - 不调 /api/v1/search/video-preview (该接口当前 fallback)
                 - 不显示任何错误信息 (截图就是合法证据)
              2) 右侧: 详细的文字描述, 包含:
                 - 时间
                 - 检测目标 (class_name/class_zh_name/description)
                 - 匹配度 (score)
                 - VLM 富化描述 (description)
                 - 来源摄像头/位置
                 - 检测列表 (detections[].label + confidence)
                 - 标签 (tags)
              3) 兜底: 既无视频也无截图时显示文字占位
          -->
          <div class="preview-body preview-body-v2">
            <!-- 左: 截图 -->
            <div class="preview-image-col">
              <div v-if="previewLoading" class="preview-loading">正在加载...</div>
              <img
                v-else-if="selectedResult.thumbnailUrl && !previewImageLoadFailed"
                :src="selectedResult.thumbnailUrl"
                alt="报警瞬间截图"
                class="preview-image"
                @error="handlePreviewImageError"
              />
              <div v-else-if="previewImageLoadFailed" class="preview-no-image">
                <div class="preview-no-image-icon">⚠️</div>
                <div>证据图加载失败</div>
                <div class="preview-no-image-hint">文件可能已被清理或代理不可用</div>
              </div>
              <div v-else class="preview-no-image">
                <div class="preview-no-image-icon">🖼️</div>
                <div>暂无证据图</div>
              </div>
            </div>

            <!-- 右: 文字描述 -->
            <div class="preview-detail-col">
              <!-- 类别 / 标题 -->
              <div class="detail-section">
                <div class="detail-label">检测目标</div>
                <div class="detail-value detail-title">
                  {{ selectedResult.class_zh_name || selectedResult.class_name || selectedResult.tags?.join('、') || selectedResult.displayTitle || selectedResult.display_title || '检测目标' }}
                </div>
              </div>

              <!-- VLM 富化描述 (如果有) -->
              <div v-if="selectedResult.description || selectedResult.result" class="detail-section">
                <div class="detail-label">详细描述</div>
                <div class="detail-value detail-description">
                  {{ selectedResult.description || selectedResult.result }}
                </div>
              </div>

              <!-- 元信息 -->
              <div class="detail-section detail-meta">
                <div class="meta-grid">
                  <div class="meta-item">
                    <span class="meta-label">📍 位置</span>
                    <span class="meta-value">{{ selectedResult.location || selectedResult.cameraName || selectedResult.cameraId || '—' }}</span>
                  </div>
                  <div class="meta-item">
                    <span class="meta-label">🕐 时间</span>
                    <span class="meta-value">{{ formatTime(selectedResult.timestamp || 0) }}</span>
                  </div>
                  <div class="meta-item">
                    <span class="meta-label">🎯 匹配度</span>
                    <span class="meta-value">{{ getMatchPercent(selectedResult) }}</span>
                  </div>
                  <div v-if="selectedResult.duration" class="meta-item">
                    <span class="meta-label">⏱️ 时长</span>
                    <span class="meta-value">{{ selectedResult.duration }}s</span>
                  </div>
                </div>
              </div>

              <!-- 检测列表 (如有) -->
              <div v-if="selectedResult.detections && selectedResult.detections.length" class="detail-section">
                <div class="detail-label">检测明细</div>
                <div class="detection-list">
                  <div
                    v-for="(det, idx) in selectedResult.detections"
                    :key="det.id || idx"
                    class="detection-row"
                  >
                    <span class="detection-label">{{ det.label }}</span>
                    <span v-if="det.confidence !== undefined" class="detection-confidence">
                      {{ Math.round(det.confidence * 100) }}%
                    </span>
                  </div>
                </div>
              </div>

              <!-- 标签 -->
              <div v-if="selectedResult.tags && selectedResult.tags.length" class="detail-section">
                <div class="detail-label">标签</div>
                <div class="tag-list">
                  <span v-for="tag in selectedResult.tags" :key="tag" class="tag-chip">{{ tag }}</span>
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>
    </Teleport>
  </div>
</template>

<style scoped lang="scss">
// ============== 设计变量 ==============
.search-page {
  --primary: #667eea;
  --primary-dark: #5568d3;
  --primary-light: #8fa0f0;
  --success: #27ca40;
  --success-bg: rgba(39, 202, 64, 0.12);
  --warning: #ffa500;
  --warning-bg: rgba(255, 165, 0, 0.12);
  --danger: #e94560;
  --danger-bg: rgba(233, 69, 96, 0.12);
  --info: #0ea5e9;
  --info-bg: rgba(14, 165, 233, 0.12);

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
  --shadow-lg: 0 12px 48px rgba(0, 0, 0, 0.5);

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
  grid-template-columns: 1fr 320px;
  gap: 0;
  min-height: 100vh;
  max-width: 1600px;
  margin: 0 auto;
}

// ============== 左侧 ==============
.left-panel {
  padding: 28px 32px 48px;
  border-right: 1px solid var(--border);
  min-height: 100vh;
  overflow-y: auto;
}

.search-header {
  margin-bottom: 24px;
}

.search-title {
  font-size: 1.8rem;
  font-weight: 700;
  margin-bottom: 6px;
  display: flex;
  align-items: center;
  gap: 10px;
}

.search-title span {
  font-size: 1.5rem;
}

.search-subtitle {
  font-size: 0.95rem;
  color: var(--text-muted);
}

// ============== 搜索框 ==============
.search-box {
  background: var(--bg-medium);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  overflow: hidden;
  margin-bottom: 16px;
}

.mode-tabs {
  display: flex;
  border-bottom: 1px solid var(--border);
}

.mode-tab {
  flex: 1;
  padding: 12px 16px;
  background: transparent;
  border: none;
  color: var(--text-secondary);
  font-size: 0.9rem;
  font-weight: 500;
  cursor: pointer;
  transition: var(--transition);
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  border-bottom: 2px solid transparent;
  margin-bottom: -1px;
}

.mode-tab:hover {
  background: var(--bg-light);
  color: var(--text-primary);
}

.mode-tab.active {
  color: var(--primary);
  border-bottom-color: var(--primary);
  background: rgba(102, 126, 234, 0.08);
}

.input-area {
  padding: 16px;
}

.input-row {
  display: flex;
  gap: 10px;
}

.input-wrapper {
  flex: 1;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 14px;
  background: var(--bg-light);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  transition: var(--transition);
}

.input-wrapper:focus-within {
  border-color: var(--border-focus);
  box-shadow: 0 0 0 3px rgba(102, 126, 234, 0.1);
}

.input-wrapper input {
  flex: 1;
  background: none;
  border: none;
  outline: none;
  color: var(--text-primary);
  font-size: 0.95rem;
  line-height: 1.5;
  font-family: inherit;
}

.input-wrapper input::placeholder {
  color: var(--text-muted);
}

.search-btn {
  padding: 10px 20px;
  background: var(--primary);
  border: none;
  border-radius: var(--radius-md);
  color: white;
  font-size: 0.9rem;
  font-weight: 600;
  cursor: pointer;
  transition: var(--transition);
  display: flex;
  align-items: center;
  gap: 6px;
}

.search-btn:hover {
  background: var(--primary-dark);
}

// ============== 上传区域 ==============
.upload-area {
  padding: 28px;
  border: 2px dashed var(--border);
  border-radius: var(--radius-md);
  text-align: center;
  cursor: pointer;
  transition: var(--transition);
}

.upload-area:hover {
  border-color: var(--primary);
  background: rgba(102, 126, 234, 0.05);
}

.upload-icon {
  width: 48px;
  height: 48px;
  margin: 0 auto 12px;
  background: var(--bg-light);
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 1.4rem;
}

.upload-text {
  font-size: 0.95rem;
  color: var(--text-secondary);
}

.upload-text span {
  color: var(--primary-light);
}

.upload-preview {
  align-items: center;
  gap: 12px;
  padding: 10px;
  background: var(--bg-light);
  border-radius: var(--radius-md);
  margin-bottom: 12px;
  display: flex;
}

.preview-thumb {
  width: 60px;
  height: 45px;
  background: var(--bg-medium);
  border-radius: 6px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 1.2rem;
}

.preview-info {
  flex: 1;
}

.preview-name {
  font-size: 0.9rem;
  font-weight: 500;
}

.preview-size {
  font-size: 0.8rem;
  color: var(--text-muted);
  margin-top: 2px;
}

.preview-remove {
  padding: 6px;
  background: none;
  border: none;
  color: var(--text-muted);
  cursor: pointer;
  transition: var(--transition);
}

.preview-remove:hover {
  color: var(--danger);
}

// ============== 过滤器 ==============
.filters-bar {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
  margin-bottom: 24px;
}

.filter-group {
  display: flex;
  align-items: center;
  gap: 8px;
}

.filter-label {
  font-size: 0.85rem;
  color: var(--text-muted);
  white-space: nowrap;
}

.filter-select {
  padding: 6px 10px;
  background: var(--bg-medium);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.8rem;
  cursor: pointer;
  transition: var(--transition);
  outline: none;
}

.filter-select:hover {
  border-color: var(--border-focus);
}

.filter-select:focus {
  border-color: var(--border-focus);
}

// ============== 历史 ==============
.history-section {
  margin-bottom: 24px;
}

.section-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 12px;
}

.section-title {
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-primary);
}

.section-action {
  font-size: 0.85rem;
  color: var(--text-muted);
  cursor: pointer;
  transition: var(--transition);
}

.section-action:hover {
  color: var(--text-secondary);
}

.history-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.history-item {
  padding: 8px 12px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  color: var(--text-secondary);
  font-size: 0.85rem;
  text-align: left;
  cursor: pointer;
  transition: var(--transition);
  display: flex;
  align-items: center;
  gap: 8px;
}

.history-item:hover {
  background: var(--bg-card-hover);
  color: var(--text-primary);
}

.history-empty {
  font-size: 0.85rem;
  color: var(--text-muted);
  padding: 8px;
  text-align: center;
}

// ============== 结果区 ==============
.results-area {
  display: block;
}

.results-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 16px;
}

.results-count {
  font-size: 0.95rem;
  color: var(--text-secondary);
}

.results-count strong {
  color: var(--text-primary);
  font-size: 1.1rem;
}

.results-actions {
  display: flex;
  align-items: center;
  gap: 10px;
}

.view-toggle {
  display: flex;
  padding: 4px;
  background: var(--bg-medium);
  border-radius: var(--radius-sm);
  gap: 2px;
}

.view-btn {
  padding: 6px 12px;
  background: transparent;
  border: none;
  color: var(--text-muted);
  cursor: pointer;
  border-radius: 4px;
  transition: var(--transition);
  font-size: 0.85rem;
}

.view-btn.active {
  background: var(--bg-light);
  color: var(--text-primary);
}

.sort-select {
  padding: 6px 10px;
  background: var(--bg-medium);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.8rem;
  cursor: pointer;
  outline: none;
}

.export-btn {
  padding: 6px 14px;
  background: transparent;
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  color: var(--text-secondary);
  font-size: 0.8rem;
  cursor: pointer;
  transition: var(--transition);
  display: flex;
  align-items: center;
  gap: 6px;
}

.export-btn:hover {
  border-color: var(--primary);
  color: var(--primary);
}

.results-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(240px, 1fr));
  gap: 16px;
  margin-bottom: 28px;
}

.result-card {
  background: var(--bg-medium);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  overflow: hidden;
  cursor: pointer;
  transition: var(--transition);
}

.result-card.skeleton {
  height: 220px;
  background: linear-gradient(90deg, var(--bg-medium) 0%, var(--bg-light) 50%, var(--bg-medium) 100%);
  background-size: 200% 100%;
  animation: shimmer 1.4s infinite linear;
}

@keyframes shimmer {
  0% { background-position: 200% 0; }
  100% { background-position: -200% 0; }
}

.result-card:hover {
  border-color: var(--primary);
  transform: translateY(-2px);
  box-shadow: var(--shadow-md);
}

.result-thumb {
  position: relative;
  height: 130px;
  background: var(--bg-light);
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
}

// ★ P0 FIX (2026-09-04): 真实缩略图样式 (替换/补充 emoji 占位符)
.result-thumb-img {
  width: 100%;
  height: 100%;
  object-fit: cover;
  display: block;
}

.result-thumb-placeholder {
  font-size: 2rem;
  opacity: 0.3;
}

.result-badge {
  position: absolute;
  top: 10px;
  left: 10px;
  padding: 3px 10px;
  background: rgba(0, 0, 0, 0.6);
  border-radius: 12px;
  font-size: 0.65rem;
  color: white;
  backdrop-filter: blur(4px);
}

.result-match {
  position: absolute;
  top: 10px;
  right: 10px;
  padding: 3px 10px;
  background: var(--primary);
  border-radius: 12px;
  font-size: 0.65rem;
  font-weight: 600;
  color: white;
}

// ★ P1 FIX (2026-09-08): 搜索来源标签样式 (sqlite / vector)
.result-source-tags {
  position: absolute;
  bottom: 8px;
  left: 8px;
  display: flex;
  gap: 4px;
  flex-wrap: wrap;
}

.result-source-tag {
  padding: 2px 8px;
  border-radius: 8px;
  font-size: 0.62rem;
  font-weight: 600;
  background: rgba(0, 0, 0, 0.6);
  backdrop-filter: blur(4px);
  -webkit-backdrop-filter: blur(4px);
  color: #fff;
  letter-spacing: 0.2px;
  // ★ 双路 (sqlite + vector) 同时命中时高亮区分
  &.source-sqlite {
    background: rgba(39, 202, 64, 0.85); // 绿色 — 文本精确匹配
    color: #04240c;
  }
  &.source-vector {
    background: rgba(102, 126, 234, 0.85); // 紫色 — 向量语义召回
    color: #fff;
  }
}

.result-body {
  padding: 14px;
}

.result-title {
  font-size: 1rem;
  font-weight: 600;
  margin-bottom: 8px;
  /* ★ P0 FIX (2026-09-04): 2 行截断, 防止长标题撑爆卡片 */
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  text-overflow: ellipsis;
  word-break: break-word;
  line-height: 1.35;
}

.result-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
  font-size: 0.8rem;
  color: var(--text-muted);
}

.result-meta-item {
  display: flex;
  align-items: center;
  gap: 4px;
}

// ============== 空状态 ==============
.empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 60px 40px;
  text-align: center;
}

.empty-icon {
  width: 64px;
  height: 64px;
  background: var(--bg-light);
  border-radius: var(--radius-lg);
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 1.6rem;
  margin-bottom: 16px;
  opacity: 0.5;
}

.empty-title {
  font-size: 1rem;
  font-weight: 600;
  margin-bottom: 6px;
}

.empty-desc {
  font-size: 0.85rem;
  color: var(--text-muted);
  max-width: 320px;
}

.search-tips {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  justify-content: center;
  margin-top: 20px;
}

.tip-item {
  padding: 6px 12px;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: 16px;
  color: var(--text-secondary);
  font-size: 0.85rem;
  cursor: pointer;
  transition: var(--transition);
}

.tip-item:hover {
  background: rgba(102, 126, 234, 0.1);
  border-color: var(--primary);
  color: var(--primary);
}

// ============== 右侧栏 ==============
.right-panel {
  padding: 24px;
  display: flex;
  flex-direction: column;
  gap: 20px;
  overflow-y: auto;
}

.camera-section-title {
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-secondary);
  margin-bottom: 12px;
}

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

.camera-empty {
  font-size: 0.8rem;
  color: var(--text-muted);
  padding: 12px;
  text-align: center;
}

.home-tip {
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

.home-tip:hover {
  border-color: var(--primary);
  color: var(--text-secondary);
}

.home-tip a {
  color: var(--primary-light);
  text-decoration: none;
}

.home-tip a:hover {
  text-decoration: underline;
}

// ============== 视频预览 Modal ==============
.preview-modal-mask {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.7);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 1000;
  backdrop-filter: blur(4px);
}

.preview-modal {
  width: 720px;
  max-width: 95vw;
  background: var(--bg-medium);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow-lg);
  overflow: hidden;
}

.preview-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 16px 20px;
  border-bottom: 1px solid var(--border);
}

.preview-title {
  font-size: 1.1rem;
  font-weight: 600;
  display: flex;
  align-items: center;
  gap: 12px;
}

.preview-match {
  font-size: 0.85rem;
  background: var(--primary);
  color: white;
  padding: 2px 10px;
  border-radius: 12px;
}

.preview-close {
  background: transparent;
  border: none;
  color: var(--text-secondary);
  font-size: 1.4rem;
  cursor: pointer;
  padding: 0 8px;
}

.preview-body {
  background: black;
  min-height: 360px;
  display: flex;
  align-items: center;
  justify-content: center;
}

// ★ P0 FIX (2026-09-04, bug #search-modal-should-show-image):
//   Modal v2: 左图 + 右文 两栏布局
.preview-body-v2 {
  display: grid;
  grid-template-columns: minmax(360px, 1.1fr) minmax(280px, 1fr);
  background: #0e0f12;
  min-height: 420px;
  max-height: 70vh;
  align-items: stretch;
  padding: 0;
  gap: 0;
}

.preview-image-col {
  background: #0a0b0d;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 12px;
  min-height: 360px;
  max-height: 70vh;
  overflow: hidden;
}

// ★ P0 FIX (2026-09-04, bug #search-modal-should-show-image):
//   替换原 .preview-video 样式: 原生 <img> 显示告警瞬间截图
.preview-image {
  max-width: 100%;
  max-height: 480px;
  display: block;
  object-fit: contain;
  border-radius: 6px;
}

.preview-no-image {
  color: #6b7280;
  text-align: center;
  font-size: 0.95rem;
}
.preview-no-image-icon {
  font-size: 3rem;
  margin-bottom: 8px;
  opacity: 0.5;
}

.preview-no-image-hint {
  font-size: 0.78rem;
  color: var(--text-muted);
  margin-top: 6px;
  opacity: 0.7;
}

.preview-detail-col {
  background: #14161a;
  color: #e5e7eb;
  padding: 18px 22px;
  overflow-y: auto;
  max-height: 70vh;
}

.detail-section {
  margin-bottom: 16px;
}
.detail-section:last-child {
  margin-bottom: 0;
}
.detail-label {
  font-size: 0.78rem;
  color: #9ca3af;
  margin-bottom: 6px;
  text-transform: uppercase;
  letter-spacing: 0.5px;
}
.detail-value {
  font-size: 0.95rem;
  color: #e5e7eb;
  line-height: 1.55;
}
.detail-title {
  font-size: 1.15rem;
  font-weight: 600;
  color: #f3f4f6;
}
.detail-description {
  white-space: pre-wrap;
  word-break: break-word;
  background: rgba(255, 255, 255, 0.04);
  padding: 10px 12px;
  border-radius: 6px;
  border-left: 3px solid var(--primary);
  font-size: 0.92rem;
}

.detail-meta {
  background: rgba(255, 255, 255, 0.03);
  padding: 10px 12px;
  border-radius: 6px;
}
.meta-grid {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 8px 16px;
}
.meta-item {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.88rem;
}
.meta-label {
  color: #9ca3af;
  font-size: 0.85rem;
}
.meta-value {
  color: #e5e7eb;
}

.detection-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.detection-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  background: rgba(255, 255, 255, 0.04);
  padding: 6px 10px;
  border-radius: 4px;
  font-size: 0.88rem;
}
.detection-label {
  color: #e5e7eb;
}
.detection-confidence {
  color: #27ca40;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}

.tag-list {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.tag-chip {
  background: rgba(102, 126, 234, 0.18);
  color: #8fa0f0;
  padding: 3px 10px;
  border-radius: 12px;
  font-size: 0.82rem;
}

.preview-modal-v2 {
  width: 92vw;
  max-width: 1080px;
}

.preview-loading,
.preview-error {
  color: var(--text-secondary);
  padding: 40px;
  text-align: center;
}

.preview-error {
  color: var(--danger);
}

.preview-info {
  display: flex;
  justify-content: space-between;
  padding: 14px 20px;
  border-top: 1px solid var(--border);
  font-size: 0.9rem;
}

.preview-time {
  color: var(--text-muted);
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

  .right-panel {
    border-top: 1px solid var(--border);
    border-left: none;
  }
}

@media (max-width: 768px) {
  .left-panel {
    padding: 20px 16px 32px;
  }

  .results-grid {
    grid-template-columns: 1fr;
  }

  .filters-bar {
    overflow-x: auto;
    flex-wrap: nowrap;
  }
}
</style>
