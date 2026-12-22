<script setup lang="ts">
/**
 * DataCard - 通用结构化数据卡片 (S-D, 2026-10-28)
 *
 * ═══════════════════════════════════════════════════════════════════════════
 * 为什么需要这个组件
 * ═══════════════════════════════════════════════════════════════════════════
 * 后端 11 个 Agent 一共 emit 77 种 data event type, 但前端只注册了 34 种.
 * 缺口 49 种 (经实测确认, 见 docs/solution-and-proof-20261027.md 附录 D).
 *
 * 为每个缺口类型写一个专用 .vue 组件是不可行的:
 *   - 49 个组件 × 平均 80 行 = 约 4000 行样板代码
 *   - 且大部分缺口的 payload 是**同构**的 (键值统计 / 对象列表 / 纯文本)
 *   - 后端每加一个 Agent 就会再产生一批新类型, 样板永远追不上
 *
 * 原理: 这 49 个类型的**渲染需求**本质上只有 3 类:
 *   (A) 键值对统计   → {a: 1, b: 2}
 *   (B) 对象列表     → [{...}, {...}]
 *   (C) 标量/文本    → "文本" 或 数字
 * DataCard 用**运行时形状检测**覆盖这三类, 因此 1 个组件即可承接全部缺口.
 *
 * 与专用组件的关系: 专用组件 (CustomerInsightCard / SOPComplianceCard ...)
 * 优先级更高 —— 只有当某个类型需要**专用视觉表达** (如热力图画布) 时
 * 才注册专用组件; 否则一律落到 DataCard.
 *
 * 设计原则 (与 UnknownPlugin 的根本区别):
 *   UnknownPlugin 渲染 JSON 原文 ⇒ 用户看到的是**数据结构**, 不是**内容**
 *   DataCard      渲染语义化卡片 ⇒ 用户看到的是**内容**
 */
import { computed } from 'vue'

interface Props {
  plugin?: any
  data?: any
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

// ===== 兼容三种入参形状 (与 SummaryCard 一致) =====
const payload = computed<any>(() => {
  if (props.plugin?.data) return props.plugin.data
  if (props.plugin?.payload) return props.plugin.payload
  if (props.plugin) return props.plugin
  if (props.data) return props.data
  return {}
})

/** 事件类型 (用于标题与测试标识) */
const eventType = computed<string>(() => {
  return props.plugin?.type || payload.value?.type || ''
})

/** 人类可读标题: 把 snake_case 转成中文标签表 */
const TITLE_ZH: Record<string, string> = {
  activity_timeline: '活动时间线',
  anomaly_detection_result: '异常检测结果',
  attention_heatmap: '关注热力图',
  bottleneck_analysis: '瓶颈分析',
  camera_list: '摄像头列表',
  camera_status: '摄像头状态',
  customer_preference: '客户偏好',
  customer_profile: '客户画像',
  customer_segments: '客户分群',
  daily_health_report: '每日健康报告',
  daily_life_summary: '日常生活摘要',
  emergency_call_result: '紧急呼叫结果',
  emergency_check_result: '紧急检查结果',
  fall_detection_result: '跌倒检测结果',
  family_report: '家庭报告',
  frigate_alert_check: '告警检查',
  frigate_camera_status: '摄像头状态',
  frigate_daily_report: '每日报告',
  frigate_events: '告警事件',
  frigate_subscription: '订阅信息',
  health_summary: '健康摘要',
  live_stream: '实时画面',
  media_by_event: '按事件检索',
  media_by_location: '按位置检索',
  media_by_person: '按人物检索',
  media_favorites: '收藏夹',
  media_search_results: '媒体检索结果',
  media_timeline: '媒体时间线',
  member_activity_analysis: '成员活动分析',
  optimization_suggestions: '优化建议',
  product_recommendation: '产品推荐',
  routine_analysis: '日常分析',
  sales_coach_stage: '销售辅导',
  security_audit_report: '安全审计报告',
  snapshot: '抓拍画面',
  sop_checklist: 'SOP 检查清单',
  sop_comparison: 'SOP 对比',
  sop_compliance: 'SOP 合规情况',
  sop_progress: 'SOP 进度',
  violation_analysis: '违规分析',
  video_clip_result: '视频剪辑',
  video_compile_result: '视频合成',
  video_highlights_result: '精彩片段',
  video_merge_result: '视频合并',
  video_music_result: '背景音乐',
  video_playback: '录像回放',
  video_subtitles_result: '字幕生成',
  workstation_stats: '工位统计',
}

const title = computed<string>(() => {
  const t = eventType.value
  if (TITLE_ZH[t]) return TITLE_ZH[t]
  // 兜底: snake_case → 空格
  return t ? t.replace(/_/g, ' ') : '数据'
})

// ===== 形状检测 =====

/** 是否是对象数组 (列表) */
const isList = computed<boolean>(() => {
  const p = payload.value
  if (Array.isArray(p)) return true
  // 常见的"藏在字段里"的列表
  for (const key of ['items', 'list', 'results', 'rows', 'cameras', 'stages',
                     'hotspots', 'suggestions', 'events', 'entries', 'data']) {
    if (Array.isArray(p?.[key])) return true
  }
  return false
})

/** 取出实际列表内容 */
const listItems = computed<any[]>(() => {
  const p = payload.value
  if (Array.isArray(p)) return p
  for (const key of ['items', 'list', 'results', 'rows', 'cameras', 'stages',
                     'hotspots', 'suggestions', 'events', 'entries', 'data']) {
    if (Array.isArray(p?.[key])) return p[key]
  }
  return []
})

/**
 * 元数据字段: **不是**业务数据, 不应出现在键值表里.
 *
 * 例: plugin.type = 'unknown_x' 只是标识, 把它渲染成
 *     "type: unknown_x" 是一行无意义的信息, 还会让"空数据"看起来像"有数据".
 */
const META_KEYS = new Set(['type', 'event_type', 'plugin_type', 'component'])

/** 列表场景: 取出每项的键 (取第一项的键作为列定义) */
const listColumns = computed<string[]>(() => {
  const first = listItems.value.find(x => x && typeof x === 'object')
  if (!first) return []
  return Object.keys(first).filter(k => {
    if (META_KEYS.has(k)) return false
    const v = first[k]
    return typeof v !== 'object' || v === null
  })
})

/** 是否是标量/文本 */
const isScalar = computed<boolean>(() => {
  const p = payload.value
  if (p === null || p === undefined) return false
  if (typeof p === 'string' || typeof p === 'number' || typeof p === 'boolean') return true
  return false
})

/**
 * 元数据字段: **不是**业务数据, 不应出现在键值表里.
 *
 * 例: plugin.type = 'unknown_x' 只是标识, 把它渲染成
 *     "type: unknown_x" 是一行无意义的信息, 还会让"空数据"看起来像"有数据".
 */
/** 键值对 (统计) */
const keyValueEntries = computed<[string, any][]>(() => {
  const p = payload.value
  if (!p || typeof p !== 'object' || Array.isArray(p)) return []
  return Object.entries(p).filter(([k, v]) => {
    if (META_KEYS.has(k)) return false
    if (v === null || v === undefined) return false
    if (typeof v === 'object') return false
    if (typeof v === 'string' && v.length > 300) return false
    return true
  })
})

/** 有图片则显示 */
const imageUrl = computed<string>(() => {
  const p = payload.value
  for (const key of ['thumbnail_url', 'image_url', 'snapshot_url', 'url', 'stream_url']) {
    if (typeof p?.[key] === 'string' && p[key]) return p[key]
  }
  return ''
})

/** 数值字段是否值得高亮 (作为 KPI) */
const kpiEntries = computed<[string, any][]>(() => {
  return keyValueEntries.value.filter(([, v]) => typeof v === 'number')
})

/** 把 key 变成可读标签 */
function humanize(key: string): string {
  const LABELS: Record<string, string> = {
    count: '数量', total: '总数', total_events: '事件总数',
    total_cameras: '摄像头数', anomaly_count: '异常数',
    sample_size: '样本量', camera_id: '摄像头', camera_name: '摄像头名称',
    class_zh_name: '类别', class_name: '类别', timestamp: '时间',
    time_start: '开始时间', time_end: '结束时间', hour: '小时',
    count_desc: '说明', status: '状态', level: '级别', title: '标题',
    description: '描述', message: '消息', name: '名称', id: 'ID',
    score: '得分', confidence: '置信度', rule_name: '规则',
    acknowledged: '已确认', resolved: '已处理',
    spatial_available: '有空间数据', temporal_available: '有时间分布',
    source: '数据来源', note: '说明', label: '标签',
    x: 'X 坐标', y: 'Y 坐标', intensity: '强度',
    hotspot_count: '热点数', peak_hour: '高峰时段',
  }
  if (LABELS[key]) return LABELS[key]
  return key.replace(/_/g, ' ')
}
</script>

<template>
  <div class="data-card" :class="{ 'data-card--compact': compact }">
    <header class="data-card__header">
      <span class="data-card__title">{{ title }}</span>
      <code v-if="!compact" class="data-card__type">{{ eventType }}</code>
    </header>

    <!-- (C) 标量 / 文本 -->
    <div v-if="isScalar" class="data-card__text">
      {{ payload }}
    </div>

    <!-- 图片 -->
    <div v-else-if="imageUrl" class="data-card__media">
      <img :src="imageUrl" :alt="title" class="data-card__image" />
    </div>

    <!-- (B) 列表 -->
    <div v-else-if="isList" class="data-card__list">
      <div v-if="listItems.length === 0" class="data-card__empty">（无数据）</div>
      <table v-else class="data-card__table">
        <thead>
          <tr>
            <th v-for="c in listColumns" :key="c">{{ humanize(c) }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="(item, i) in listItems.slice(0, 50)" :key="i">
            <td v-for="c in listColumns" :key="c">
              {{ item?.[c] ?? '—' }}
            </td>
          </tr>
        </tbody>
      </table>
      <div v-if="listItems.length > 50" class="data-card__more">
        共 {{ listItems.length }} 条，已显示前 50 条
      </div>
    </div>

    <!-- (A) 键值统计 -->
    <div v-else class="data-card__stats">
      <div v-if="kpiEntries.length" class="data-card__kpis">
        <div v-for="[k, v] in kpiEntries" :key="k" class="data-card__kpi">
          <span class="data-card__kpi-value">{{ v }}</span>
          <span class="data-card__kpi-label">{{ humanize(k) }}</span>
        </div>
      </div>
      <dl v-if="keyValueEntries.length" class="data-card__kv">
        <template v-for="[k, v] in keyValueEntries" :key="k">
          <dt>{{ humanize(k) }}</dt>
          <dd>{{ v === true ? '是' : v === false ? '否' : v }}</dd>
        </template>
      </dl>
      <div v-if="!keyValueEntries.length" class="data-card__empty">（无数据）</div>
    </div>
  </div>
</template>

<style scoped>
.data-card {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 14px 16px;
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-lg);
}

.data-card--compact {
  padding: 8px 12px;
  gap: 6px;
}

.data-card__header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.data-card__title {
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-primary);
}

.data-card__type {
  font-size: 0.7rem;
  color: var(--text-tertiary);
  background: var(--bg-secondary);
  padding: 1px 6px;
  border-radius: 4px;
}

.data-card__text {
  font-size: 0.9rem;
  line-height: 1.6;
  color: var(--text-primary);
  white-space: pre-wrap;
}

.data-card__media {
  display: flex;
}

.data-card__image {
  max-width: 100%;
  max-height: 320px;
  border-radius: var(--radius-md);
  object-fit: contain;
}

.data-card__list {
  overflow-x: auto;
}

.data-card__table {
  width: 100%;
  border-collapse: collapse;
  font-size: 0.82rem;
}

.data-card__table th,
.data-card__table td {
  padding: 6px 10px;
  text-align: left;
  border-bottom: 1px solid var(--border-default);
  color: var(--text-primary);
  white-space: nowrap;
}

.data-card__table th {
  font-weight: 600;
  color: var(--text-secondary);
  font-size: 0.75rem;
}

.data-card__more,
.data-card__empty {
  font-size: 0.78rem;
  color: var(--text-tertiary);
  padding-top: 6px;
}

.data-card__kpis {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
}

.data-card__kpi {
  display: flex;
  flex-direction: column;
  align-items: center;
  padding: 8px 14px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  min-width: 72px;
}

.data-card__kpi-value {
  font-size: 1.15rem;
  font-weight: 700;
  color: var(--text-primary);
}

.data-card__kpi-label {
  font-size: 0.7rem;
  color: var(--text-tertiary);
}

.data-card__kv {
  display: grid;
  grid-template-columns: minmax(88px, auto) 1fr;
  gap: 4px 12px;
  margin: 0;
  font-size: 0.82rem;
}

.data-card__kv dt {
  color: var(--text-secondary);
}

.data-card__kv dd {
  margin: 0;
  color: var(--text-primary);
  word-break: break-word;
}
</style>
