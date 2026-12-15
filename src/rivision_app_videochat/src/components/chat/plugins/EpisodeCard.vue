<script setup lang="ts">
/**
 * EpisodeCard - 事件卡片 (知识层的可视化)
 *
 * 2026-10-30 新增. 之前 episode_results 事件**没有任何 UI 消费**:
 *   - composables/pluginRegistry.ts 里没有注册 handler
 *   - 后端投递的 episode_results 会落到 UnknownPlugin 分支
 *   ⇒ 用户看到的是"已找到 N 条事件记录"的一句文本, 点不开、看不懂.
 *
 * ★ 为什么 Episode 需要**专属**卡片 (而不是复用 VideoClipList):
 *
 *   VideoClipList 渲染的是**帧级截图** (detections):
 *     - 有 thumbnail_url
 *     - 有单帧 confidence
 *     - 语义 = "某时刻检测到了某个物体"
 *
 *   Episode 是**事件级叙事** (跨帧聚合):
 *     - 有 title / summary / outcome_type / outcome_label
 *     - 有 actors (谁) + actions (做了什么)
 *     - 有 duration (持续多久)
 *     - 语义 = "发生了什么事件, 结果如何"
 *
 *   ★ 强行复用会犯"张冠李戴"错误 (与本项目既有的
 *     alert_list→AlertCard 那次修复同类):
 *     用户会以为看到的是事件截图, 实际是叙事 ⇒ 误解.
 *
 * 后端 SSE payload:
 *   {type: "episode_results", data: {results: [...], total: N, query: "..."}}
 *
 * 单条 Episode 字段 (见 hub internal/agent/agents/common/search.go):
 *   { episode_id, id, camera_id, camera_name, title, summary,
 *     outcome_type, outcome_label, outcome_severity,
 *     started_at, ended_at, duration_ms,
 *     actors: string[], actor_details: string[], actions: string[] }
 */
import { computed } from 'vue'
import Tag from '@/components/ui/Tag.vue'

interface Props {
  /** 旧用法: 直接传 Episode[] */
  episodes?: any[]
  /** 新用法: 透传 plugin 对象 */
  plugin?: any
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  episodes: undefined,
  plugin: undefined,
  compact: false,
})

const rawEpisodes = computed<any[]>(() => {
  if (Array.isArray(props.episodes) && props.episodes.length > 0) return props.episodes
  const fromPlugin = props.plugin?.data?.results || props.plugin?.results
  if (Array.isArray(fromPlugin)) return fromPlugin
  return []
})

const total = computed(() => {
  const t = props.plugin?.data?.total
  return typeof t === 'number' ? t : rawEpisodes.value.length
})

const query = computed(() => props.plugin?.data?.query || '')

/**
 * outcome_type → 中文标签 + Tag 颜色.
 *
 * ★ 为什么要有映射表:
 *   后端是英文枚举 (pass_by / prolonged_stay / loitering / fall_detected ...),
 *   直接显示英文对普通用户不友好 —— 本项目的目标用户是"普通人".
 *
 * ★ 为什么 type 字段必须标注字面量联合类型:
 *   Tag 组件的 type prop 是 `'default' | 'primary' | 'success' | 'warning' | 'danger' | 'info'`.
 *   若推断成普通 string, vue-tsc 会报 TS2322 (string 不能赋给字面量联合类型).
 *   ⇒ 显式标注, 保证编译期检查.
 */
type TagType = 'default' | 'primary' | 'success' | 'warning' | 'danger' | 'info'

const OUTCOME_META: Record<string, { label: string; type: TagType }> = {
  pass_by: { label: '正常经过', type: 'default' },
  prolonged_stay: { label: '长时间停留', type: 'warning' },
  loitering: { label: '疑似徘徊', type: 'warning' },
  fall_detected: { label: '检测到跌倒', type: 'danger' },
  abnormal_presence: { label: '异常出现', type: 'danger' },
  interacted: { label: '发生交互', type: 'info' },
  empty: { label: '无目标', type: 'default' },
  unknown: { label: '待判定', type: 'default' },
}

function outcomeMeta(type: string): { label: string; type: TagType } {
  return OUTCOME_META[type] || { label: type || '事件', type: 'default' }
}

/**
 * 动作短语的可读化.
 *
 * ★ 后端投影格式 (见 search.go):
 *   "enter(person)" / "interact(person)→chair" / "stay(person)"
 *   前端拆掉 "verb(subject)→object" 的结构, 渲染成"进入 · 人 · 椅子".
 */
function parseAction(raw: string) {
  if (!raw) return null
  let verb = raw
  let subject = ''
  let object = ''

  // 拆 object (→ 之后).
  const arrowIdx = verb.indexOf('→')
  if (arrowIdx >= 0) {
    object = verb.slice(arrowIdx + 1)
    verb = verb.slice(0, arrowIdx)
  }
  // 拆 subject (括号内).
  const l = verb.indexOf('(')
  if (l >= 0 && verb.endsWith(')')) {
    subject = verb.slice(l + 1, verb.length - 1)
    verb = verb.slice(0, l)
  }
  return { verb, subject, object }
}

const ACTION_ZH: Record<string, string> = {
  enter: '进入',
  leave: '离开',
  stay: '停留',
  loiter: '徘徊',
  fall: '跌倒',
  interact: '交互',
  pick: '取物',
  put_back: '放回',
}

function actionLabel(raw: string) {
  const p = parseAction(raw)
  if (!p) return ''
  return ACTION_ZH[p.verb] || p.verb
}

function formatTime(ts: number) {
  if (!ts) return ''
  return new Date(ts * 1000).toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

function formatDuration(ms: number) {
  if (!ms || ms <= 0) return ''
  const s = Math.round(ms / 1000)
  if (s < 60) return `${s}秒`
  const m = Math.floor(s / 60)
  const rs = s % 60
  if (m < 60) return rs === 0 ? `${m}分钟` : `${m}分${rs}秒`
  return `${Math.floor(m / 60)}小时${m % 60}分`
}

/**
 * 参与者展示.
 *
 * ★ 优先用 actor_details (含外观): "人(红色衣服、双肩包)".
 *   退回到 actors: "人".
 */
function actorDisplay(ep: any): string[] {
  if (Array.isArray(ep.actor_details) && ep.actor_details.length > 0) {
    return ep.actor_details
  }
  if (Array.isArray(ep.actors)) return ep.actors
  return []
}
</script>

<template>
  <div
    v-if="rawEpisodes.length > 0"
    class="episode-list"
    :class="{ 'episode-list--compact': compact }"
  >
    <!-- Header -->
    <div class="episode-list__header">
      <h3 class="episode-list__title">🧩 事件记录</h3>
      <span class="episode-list__count">{{ total }} 条</span>
    </div>

    <p v-if="query" class="episode-list__query">查询：{{ query }}</p>

    <!-- Episode Cards -->
    <div class="episode-list__items">
      <div
        v-for="(ep, idx) in rawEpisodes"
        :key="ep.episode_id || ep.id || idx"
        class="episode-item"
      >
        <!-- 标题行 -->
        <div class="episode-item__head">
          <span class="episode-item__title">
            {{ ep.title || '未命名事件' }}
          </span>
          <Tag :type="outcomeMeta(ep.outcome_type).type" size="small">
            {{ ep.outcome_label || outcomeMeta(ep.outcome_type).label }}
          </Tag>
        </div>

        <!-- 摘要 -->
        <p v-if="ep.summary" class="episode-item__summary">
          {{ ep.summary }}
        </p>

        <!-- 元信息 -->
        <div class="episode-item__meta">
          <span v-if="ep.camera_name || ep.camera_id" class="episode-item__camera">
            📹 {{ ep.camera_name || ep.camera_id }}
          </span>
          <span v-if="ep.started_at" class="episode-item__time">
            🕐 {{ formatTime(ep.started_at) }}
          </span>
          <span v-if="ep.duration_ms" class="episode-item__duration">
            ⏱ {{ formatDuration(ep.duration_ms) }}
          </span>
        </div>

        <!-- 参与者 (含外观) -->
        <div v-if="actorDisplay(ep).length > 0" class="episode-item__actors">
          <span class="episode-item__label">参与者</span>
          <Tag
            v-for="(a, ai) in actorDisplay(ep)"
            :key="ai"
            type="default"
            size="small"
          >
            {{ a }}
          </Tag>
        </div>

        <!-- 动作 -->
        <div v-if="Array.isArray(ep.actions) && ep.actions.length > 0" class="episode-item__actions">
          <span class="episode-item__label">动作</span>
          <span
            v-for="(act, ai) in ep.actions"
            :key="ai"
            class="episode-item__action"
          >
            {{ actionLabel(act) }}
          </span>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.episode-list {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.episode-list__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 10px 14px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}

.episode-list__title {
  font-size: 0.92rem;
  font-weight: 600;
  color: var(--text-primary);
  margin: 0;
}

.episode-list__count {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.episode-list__query {
  margin: 0;
  padding: 8px 14px 0;
  font-size: 0.78rem;
  color: var(--text-muted);
}

.episode-list__items {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 12px;
}

.episode-item {
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  padding: 12px;
  transition: all var(--transition-fast);
}

.episode-item:hover {
  border-color: var(--primary-500);
}

.episode-item__head {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  gap: 8px;
  margin-bottom: 6px;
}

.episode-item__title {
  font-size: 0.9rem;
  font-weight: 600;
  color: var(--text-primary);
  line-height: 1.4;
}

.episode-item__summary {
  margin: 0 0 8px;
  font-size: 0.82rem;
  color: var(--text-secondary);
  line-height: 1.5;
}

.episode-item__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  font-size: 0.76rem;
  color: var(--text-muted);
  margin-bottom: 8px;
}

.episode-item__actors,
.episode-item__actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  margin-top: 6px;
}

.episode-item__label {
  font-size: 0.74rem;
  color: var(--text-muted);
  margin-right: 2px;
}

.episode-item__action {
  font-size: 0.76rem;
  color: var(--text-secondary);
  background: var(--bg-primary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  padding: 2px 7px;
}

/* compact 模式: 更紧凑的行距, 适合侧栏 */
.episode-list--compact .episode-list__items {
  gap: 8px;
  padding: 8px;
}

.episode-list--compact .episode-item {
  padding: 9px 10px;
}
</style>
