<script setup lang="ts">
import { computed, ref } from 'vue'
import type { Alert, AlertLevel } from '@/types/plugin'
import Button from '@/components/ui/Button.vue'
import Tag from '@/components/ui/Tag.vue'
import Modal from '@/components/ui/Modal.vue'
// ★ P0 根治 (2026-10-21): 等级定义收敛到单一权威源, 不再在本文件硬编码白名单.
//   详见 constants/alertLevel.ts 的根因说明 (历史上 76% 告警因此不显示截图).
import { shouldAutoExpand } from '@/constants/alertLevel'

interface Props {
  alert: Alert
  compact?: boolean
  // P0-C (2026-10-16): 拆出更多 props 来自后端 plugin emit
  snapshot_url?: string
  vlm_status?: string
  processed?: boolean
  // P0-C 父组件 (PluginRenderer) 也会传 plugin 自身 props
  type?: string
  // P0-C 跨多张卡片时显示序列号
  index?: number
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
  snapshot_url: '',
  vlm_status: 'unknown',
  processed: false,
  type: '',
  index: 0,
})

// ★ P0 FIX (2026-10-22, bug #alert-card-buttons-dead):
//   之前 emit 的是 4 个具名事件 (acknowledge/escalate/push/ignore), 而父组件
//   AlertListCard 只绑定了 @action, PluginRenderer 也只绑 @action/@error.
//   Vue 组件事件不冒泡 → 4 个按钮的点击事件被静默丢弃 (实测 200 个按钮 0 请求).
//   现在统一 emit('action', {type, payload}), 与 store.handlePluginAction 的
//   switch case 命名 (acknowledge_alert 等) 严格对齐.
const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// P0-C: 截图展开/折叠状态
const snapshotExpanded = ref(false)
const vlmExpanded = ref(false)

// ★ P0 FIX (2026-10-27, bug #alert-snapshot-cropped):
//
//	现象 (用户实测, 图1/图2):
//	  卡片里的告警截图「显示不全」——上下明显被切掉, 只看得到中间一条.
//	  但把同样的 URL 单独在浏览器打开, 图片是**完整的**.
//
//	根因 (纯前端 CSS, 后端无任何裁剪):
//	  旧样式:
//	      .alert-card__snapshot      { height: 160px; overflow: hidden; }
//	      .alert-card__snapshot img  { width: 100%; height: 100%; object-fit: cover; }
//	  缩略图真实尺寸是 640x360 (16:9, 实测 6 条全部一致).
//	  但容器**固定 160px 高**, 且 object-fit: cover 会「保持比例填满并裁掉溢出」:
//	      卡片宽 700px (图1 单栏) → 16:9 自然高度 ≈ 394px → 容器只有 160px
//	      → 纵向**裁掉 59%** (上下各切近 1/3).
//	      卡片宽 330px (图2 三列) → 自然高度 ≈ 186px → 仍被裁 14%.
//	  "单独打开链接正常"正是因为浏览器里没有这两个约束.
//
//	为什么不能只改成 object-fit: contain:
//	  contain 会完整显示, 但 16:9 图放进 160px 高的定高容器会被缩成
//	  中间一条小图 (宽 284px), 两侧留大片黑边/灰底 —— 可读性更差.
//	  必须同时**取消固定高度**, 让容器随图片比例自适应.
//
//	修复 (双管齐下):
//	  1. 容器去掉 height:160px, 改为 aspect-ratio: 16/9 自适应 (与源图比例一致);
//	     img 用 width:100%; height:100%; object-fit: contain —— 比例对齐时
//	     与源图完全一致, 不产生裁切; 即便源图比例不同 (如 4:3 摄像头),
//	     contain 也保证完整显示 (留白而非切图).
//	  2. 增加**点击看大图** (Modal + object-fit:contain) ——
//	     这是"完整查看"的最终兜底: 无论卡片多窄, 用户总能看全.
//	     范式直接复用 VideoClipList 的 screenshot-lightbox (已验证可用).

// Level colors and icons
// ★ P0 FIX (2026-10-21, bug #alert-card-bg-undefined):
//   历史 levelConfig 漏了 info / warning, 后端 by_level 用这两个 key, 访问 .bg 即 throw.
const levelConfig: Record<AlertLevel, { color: string; bg: string; icon: string; label: string }> = {
  low: { color: 'info', bg: 'rgba(59, 130, 246, 0.15)', icon: 'ℹ️', label: '低' },
  medium: { color: 'warning', bg: 'rgba(245, 158, 11, 0.15)', icon: '⚠️', label: '中' },
  high: { color: 'danger', bg: 'rgba(239, 68, 68, 0.15)', icon: '🔶', label: '高' },
  critical: { color: 'danger', bg: 'rgba(239, 68, 68, 0.25)', icon: '🚨', label: '紧急' },
  // 兼容告警系统输出的非 spec level key
  info: { color: 'info', bg: 'rgba(59, 130, 246, 0.10)', icon: 'ℹ️', label: '信息' },
  warning: { color: 'warning', bg: 'rgba(245, 158, 11, 0.10)', icon: '⚠️', label: '警告' },
}

const level = computed(() => (props.alert.level || 'low') as AlertLevel)
const config = computed(() => levelConfig[level.value] || levelConfig.low)

// Format timestamp
const formattedTime = computed(() => {
  if (!props.alert.timestamp) return ''
  const date = new Date(props.alert.timestamp * 1000)
  return date.toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })
})

// P0-C: snapshot_url 优先用 prop (后端改写后的代理 URL), 缺省用 alert.snapshot_url (旧字段)
const snapshotSrc = computed(() => {
  return props.snapshot_url || (props.alert as any).snapshot_url || ''
})

// ★ P0 FIX (2026-10-22, bug #alert-card-empty-snapshot-box):
//   根因: 后端对**所有**告警都 emit snapshot_url, 但 thumbnail 为空的告警
//   (实测 2861 条中 36 条) 该 URL 返回 404 JSON. 旧代码 @error 只做
//   `img.style.display='none'`, 容器 .alert-card__snapshot 仍有 160px 高
//   + 灰底 → 用户看到「红框里一大片空白」.
//   修复: 后端已在无截图时不发 URL (snapshotURLForAlert); 这里再加一道前端
//   保险 —— 加载失败就把整个容器隐藏, 而不是只藏 img.
const imgFailed = ref(false)
const hasSnapshot = computed(() => !!snapshotSrc.value && !imgFailed.value)

// P0 FIX (2026-10-27, bug #alert-snapshot-cropped): 点击缩略图看完整大图
const lightboxOpen = ref(false)
const openLightbox = () => {
  if (hasSnapshot.value) lightboxOpen.value = true
}

const onSnapshotError = (e: Event) => {
  // ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
  //   旧实现只做 `img.style.display='none'` ⇒ 容器 (aspect-ratio 16/9 + 背景色)
  //   留下一个空白矩形 (用户看到的"白框"), 且不携带任何信息.
  //   现在: 记录失败状态 ⇒ 渲染"截图不可用"占位, 并隐藏 img 避免浏览器碎图图标.
  imgFailed.value = true
  const el = e.target as HTMLImageElement
  el.style.display = 'none'
}

// P0-C: VLM 描述优先 message_full (我加的字段, 完整), 否则 description
const vlmDescription = computed(() => {
  return (props.alert as any).message_full || props.alert.description || ''
})
const hasVLM = computed(() => !!vlmDescription.value && vlmDescription.value.length > 0)

// ★ P0 FIX (2026-10-27, bug #alert-card-duplicate-description):
//
//	现象 (用户截图, 图中红框 A): 卡片上**同一段 VLM 描述显示了两遍** ——
//	  上方 `alert-card__description` 显示前 80 字 + "…",
//	  下方展开的 "VLM 推理全文" 又是同一段文字.
//
//	根因 (双重):
//	  1. 数据层同源: AlertAnalysisCard.vue 里
//	       message:     v('message_full') || v('message') || ''
//	       description: v('message', '')
//	     —— description 与 message_full 最终都来自**同一个** alert.Message.
//	     而 Hub 的 alerts 表只有 message 列, **根本没有 description 列**
//	     (schema 实测: id/alarm_id/type/level/status/title/message/... ),
//	     所以 description 永远等于 message.
//	  2. 渲染层无判重: AlertCard 无条件渲染 description, 又无条件渲染
//	     VLM 全文区块 (取 message_full || description —— 同一个值).
//
//	为什么不能只删掉一处:
//	  两处语义本应不同 —— description 是"一句话摘要" (卡片正文),
//	  VLM 推理全文 是"完整描述" (可展开). 是**数据缺失**导致它们撞成一样的.
//	  但既然当前后端只有一个 message 字段, 强行展示两处就是纯冗余.
//
//	修复 (前端兜底, 兼容旧数据):
//	  若 description 与 VLM 全文**实质相同**, 则只渲染 VLM 区块
//	  (它带折叠/展开 + 预览, 信息量严格更大), 不再重复渲染 description.
//
//	为什么用"实质相同"而非严格相等:
//	  两者可能一个带 "中文：" 前缀、一个不带, 或末尾省略号不同.
const normText = (s: string) => s.replace(/\s+/g, '').replace(/[。.!！?？,，、；;：:…]/g, '')
const isDuplicateDescription = computed(() => {
  const desc = (props.alert.description || '').trim()
  if (!desc) return false
  if (!hasVLM.value) return false
  const a = normText(desc)
  const b = normText(vlmDescription.value)
  if (!a || !b) return false
  // 一方是另一方的前缀 (描述常是全文的前 N 字) → 视为重复
  return a === b || a.startsWith(b) || b.startsWith(a)
})

// P0-C: VLM 状态徽标
const vlmStatusBadge = computed(() => {
  switch (props.vlm_status) {
    case 'completed': return { text: 'VLM ✓', cls: 'vlm-badge--ok' }
    case 'pending':   return { text: 'VLM ⏳', cls: 'vlm-badge--pending' }
    case 'dropped':   return { text: 'VLM ❌', cls: 'vlm-badge--failed' }
    default:          return { text: 'VLM ?', cls: 'vlm-badge--unknown' }
  }
})

const hasCamera = computed(() => !!props.alert.camera_name || !!props.alert.camera_id)

// ★ P0 根治 (2026-10-21, bug #snapshot-not-shown-for-most-alerts):
//   历史代码: `level === 'critical' || level === 'high'`
//   问题: critical 在实际数据里 **0 条** (幻觉等级), 而 info+warning 合计 76%,
//         都不在白名单 → **绝大多数告警看不到截图**, 用户误判为"没截图".
//   现在: 基于优先级门槛, 与实际等级体系对齐. 详见 constants/alertLevel.ts.
const autoExpandSnapshot = computed(() => shouldAutoExpand(level.value))
const showSnapshot = computed(() => !props.compact && (snapshotExpanded.value || autoExpandSnapshot.value))
// P0-C: VLM 描述默认折叠 (避免视觉淹没)
const showVLM = computed(() => vlmExpanded.value)

const handleAcknowledge = () => emit('action', { type: 'acknowledge_alert', payload: props.alert })
const handleEscalate = () => emit('action', { type: 'escalate_alert', payload: props.alert })
const handlePush = () => emit('action', { type: 'push_alert', payload: props.alert })
const handleIgnore = () => emit('action', { type: 'ignore_alert', payload: props.alert })

const toggleSnapshot = () => { snapshotExpanded.value = !snapshotExpanded.value }
const toggleVLM = () => { vlmExpanded.value = !vlmExpanded.value }

// P0-C: 描述截断长度
const VLM_PREVIEW_LEN = 80
const vlmPreview = computed(() => {
  const t = vlmDescription.value
  return t.length > VLM_PREVIEW_LEN ? t.slice(0, VLM_PREVIEW_LEN) + '…' : t
})
</script>

<template>
  <div
    class="alert-card"
    :class="[`alert-card--${level}`, { 'alert-card--compact': compact }]"
    :style="{ '--alert-bg': config.bg }"
  >
    <!-- Header -->
    <div class="alert-card__header">
      <div class="alert-card__level">
        <span class="alert-card__icon">{{ config.icon }}</span>
        <Tag :type="(config.color as any)" size="small">{{ config.label }}级</Tag>
      </div>
      <div v-if="hasCamera" class="alert-card__camera">
        📹 {{ alert.camera_name || alert.camera_id }}
      </div>
    </div>

    <!-- Snapshot (P0-C: 显式渲染, critical/high 自动展开, 其他默认折叠) -->
    <div v-if="hasSnapshot || imgFailed" class="alert-card__snapshot-wrap">
      <button
        v-if="!autoExpandSnapshot && !compact"
        class="alert-card__snapshot-toggle"
        type="button"
        @click="toggleSnapshot"
      >
        {{ showSnapshot ? '收起截图' : '📷 查看截图' }}
      </button>
      <div v-if="showSnapshot" class="alert-card__snapshot">
        <!-- P0 FIX (2026-10-27, bug #alert-snapshot-cropped):
             容器改为 16:9 自适应, 不再固定 160px 高 (原会把 16:9 的 640x360
             缩略图纵向裁掉 59%). 点击可看完整大图. -->
        <img
          v-if="!imgFailed"
          :src="snapshotSrc"
          :alt="`Snapshot for ${alert.title}`"
          class="alert-card__snapshot-img"
          title="点击查看完整大图"
          @error="onSnapshotError"
          @click="openLightbox"
        />
        <!-- ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
             截图加载失败 ⇒ 用有信息的占位替换空白区域.
             旧实现 @error 直接把整个容器藏掉, 用户既看不到截图,
             也不知道"曾经有过截图" —— 无信息的静默失败.
             现在明确告知: 截图不可用 + 可能原因. -->
        <div v-else class="alert-card__snapshot-failed">
          <span class="alert-card__snapshot-failed-icon">🖼️</span>
          <span class="alert-card__snapshot-failed-text">截图不可用</span>
          <span class="alert-card__snapshot-failed-hint">相机已删除或证据已过期</span>
        </div>
      </div>
    </div>

    <!-- P0 FIX (2026-10-27, bug #alert-snapshot-cropped): 大图查看 -->
    <Modal
      v-model="lightboxOpen"
      :title="`告警截图 - ${alert.camera_name || alert.camera_id || '未知摄像头'}`"
      width="900px"
    >
      <div class="alert-card__lightbox">
        <img
          v-if="hasSnapshot && !imgFailed"
          :src="snapshotSrc"
          :alt="`Snapshot for ${alert.title}`"
          class="alert-card__lightbox-img"
          @error="onSnapshotError"
        />
        <div v-else class="alert-card__lightbox-failed">
          <p>🖼️ 截图不可用（相机已删除或证据已过期）</p>
        </div>
        <div class="alert-card__lightbox-meta">
          <p v-if="hasCamera"><b>摄像头:</b> {{ alert.camera_name || alert.camera_id }}</p>
          <p v-if="formattedTime"><b>时间:</b> {{ formattedTime }}</p>
          <p v-if="alert.title"><b>告警:</b> {{ alert.title }}</p>
        </div>
      </div>
    </Modal>

    <!-- Content -->
    <div class="alert-card__content">
      <div class="alert-card__title-row">
        <h3 class="alert-card__title">{{ alert.title || '未知告警' }}</h3>
        <!-- P0-C: VLM 状态徽标 -->
        <span class="vlm-badge" :class="vlmStatusBadge.cls">{{ vlmStatusBadge.text }}</span>
        <!-- P0-C: 已处理徽标 -->
        <span v-if="processed" class="processed-badge" title="已处理">✓</span>
      </div>

      <!-- ★ P0 FIX (2026-10-27, bug #alert-card-duplicate-description):
           仅当 description 与 VLM 全文**不是**同一内容时才渲染正文.
           两者同源时会显示两遍相同文字 (用户截图红框 A). -->
      <p v-if="alert.description && !isDuplicateDescription" class="alert-card__description">
        {{ alert.description }}
      </p>

      <!-- P0-C: VLM 推理全文 (折叠) -->
      <div v-if="hasVLM" class="alert-card__vlm">
        <button
          class="alert-card__vlm-toggle"
          type="button"
          @click="toggleVLM"
        >
          🧠 VLM 推理全文 <span class="alert-card__vlm-arrow">{{ showVLM ? '▲' : '▼' }}</span>
        </button>
        <div v-if="showVLM" class="alert-card__vlm-body">
          {{ vlmDescription }}
        </div>
        <div v-else class="alert-card__vlm-preview">
          {{ vlmPreview }}
        </div>
      </div>

      <!-- Tags -->
      <div v-if="alert.tags && alert.tags.length > 0" class="alert-card__tags">
        <Tag v-for="tag in alert.tags" :key="tag" type="default" size="small">
          {{ tag }}
        </Tag>
      </div>
    </div>

    <!-- Footer -->
    <div class="alert-card__footer">
      <div class="alert-card__time">🕐 {{ formattedTime }}</div>
      <!-- P0-C: 已处理告警的操作按钮全部禁用 -->
      <div class="alert-card__actions">
        <Button
          v-if="!alert.acknowledged && !processed"
          variant="primary"
          size="small"
          @click="handleAcknowledge"
        >
          确认
        </Button>
        <Button
          v-if="!processed"
          variant="warning"
          size="small"
          @click="handleEscalate"
        >
          升级
        </Button>
        <Button
          v-if="!processed"
          variant="ghost"
          size="small"
          @click="handlePush"
        >
          推送
        </Button>
        <Button
          v-if="!processed"
          variant="ghost"
          size="small"
          @click="handleIgnore"
        >
          忽略
        </Button>
        <span v-if="processed" class="alert-card__processed-label">已处理</span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.alert-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-left: 4px solid var(--border-default);
  border-radius: var(--radius-lg);
  overflow: hidden;
  transition: all var(--transition-normal);
}

.alert-card--low {
  border-left-color: var(--info);
}

.alert-card--medium {
  border-left-color: var(--warning);
}

.alert-card--high {
  border-left-color: var(--error);
}

.alert-card--critical {
  border-left-color: var(--error);
  animation: pulse-border 2s ease-in-out infinite;
}

.alert-card--compact {
  /* Compact styles */
}

.alert-card__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 16px;
  background: var(--alert-bg);
  border-bottom: 1px solid var(--border-subtle);
}

.alert-card__level {
  display: flex;
  align-items: center;
  gap: 8px;
}

.alert-card__icon {
  font-size: 1.2rem;
}

.alert-card__camera {
  font-size: 0.8rem;
  color: var(--text-secondary);
}

.alert-card__snapshot {
  width: 100%;
  /* ★ P0 FIX (2026-10-27, bug #alert-snapshot-cropped):
     原: height: 160px; overflow: hidden;
     问题: 缩略图是 640x360 (16:9). 在 700px 宽的卡片里, 16:9 应显示为
       394px 高, 但容器只有 160px, 配合 object-fit:cover 纵向裁掉 59%.
     修正: 用 aspect-ratio 让容器跟随源图比例自适应 —— 高度由宽度决定,
       不再有硬约束, 也就不存在裁切. 16/9 与实测源图 (640x360) 完全一致.
     兼容性: aspect-ratio 在 Chrome 88+ / Safari 15+ / Firefox 89+ 均支持,
       本项目目标浏览器满足; 若需兼容更旧版本, 可退回 padding-top 百分比方案. */
  aspect-ratio: 16 / 9;
  overflow: hidden;
  background: var(--bg-secondary);
}

.alert-card__snapshot-img {
  width: 100%;
  height: 100%;
  /* contain 而非 cover: 即便某天源图比例不是 16:9 (如 4:3 摄像头),
     也保证**完整显示**, 不裁切. 多出的空白由背景色填充.
     这是"显示不全"问题的本质修复方向: 宁可留白, 不可切图. */
  object-fit: contain;
  display: block;
  cursor: zoom-in;
  transition: opacity var(--transition-fast);
}

.alert-card__snapshot-img:hover { opacity: 0.92; }

/* ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
   截图加载失败时的占位样式.
   旧实现 @error 藏掉 <img> 后, 容器 (aspect-ratio 16/9 + background) 留下
   一个纯色空白矩形 —— 用户报告的"白框". 现在用带说明的占位替代. */
.alert-card__snapshot-failed {
  width: 100%;
  height: 100%;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 6px;
  background: var(--bg-secondary);
  color: var(--text-muted);
  text-align: center;
  padding: 12px;
}
.alert-card__snapshot-failed-icon { font-size: 2rem; opacity: 0.5; }
.alert-card__snapshot-failed-text {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-secondary);
}
.alert-card__snapshot-failed-hint { font-size: 0.75rem; color: var(--text-muted); }

/* 大图查看 (Modal 内) */
.alert-card__lightbox-failed {
  padding: 40px;
  text-align: center;
  color: var(--text-muted);
  font-size: 0.9rem;
}
.alert-card__lightbox {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.alert-card__lightbox-img {
  width: 100%;
  max-height: 65vh;
  object-fit: contain;
  background: #000;
  border-radius: var(--radius-md);
}
.alert-card__lightbox-meta {
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.7;
}
.alert-card__lightbox-meta p { margin: 0; }

.alert-card__content {
  padding: 16px;
}

.alert-card__title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 8px;
}

.alert-card__description {
  font-size: 0.9rem;
  color: var(--text-secondary);
  line-height: 1.5;
}

.alert-card__tags {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 12px;
}

.alert-card__footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 16px;
  background: var(--bg-secondary);
  border-top: 1px solid var(--border-subtle);
}

.alert-card__time {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.alert-card__actions {
  display: flex;
  gap: 8px;
}

@keyframes pulse-border {
  0%, 100% {
    box-shadow: 0 0 0 0 rgba(239, 68, 68, 0.4);
  }
  50% {
    box-shadow: 0 0 0 4px rgba(239, 68, 68, 0.1);
  }
}

/* ==========================================================
 * P0-C (2026-10-16) 新增样式: VLM 描述折叠 / 截图显隐 / 状态徽标
 * ========================================================== */
.alert-card__snapshot-wrap {
  background: var(--bg-secondary);
  border-bottom: 1px solid var(--border-subtle);
}
.alert-card__snapshot-toggle {
  width: 100%;
  padding: 8px 16px;
  background: transparent;
  border: none;
  color: var(--text-secondary);
  font-size: 0.85rem;
  cursor: pointer;
  text-align: left;
}
.alert-card__snapshot-toggle:hover { color: var(--text-primary); }

.alert-card__title-row {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
  flex-wrap: wrap;
}
.alert-card__title { flex: 1 1 auto; margin: 0; }

/* VLM 状态徽标 */
.vlm-badge {
  display: inline-flex;
  align-items: center;
  padding: 2px 8px;
  font-size: 0.7rem;
  border-radius: 10px;
  font-weight: 500;
  white-space: nowrap;
}
.vlm-badge--ok      { background: rgba(34, 197, 94, 0.15); color: rgb(34, 197, 94); }
.vlm-badge--pending { background: rgba(245, 158, 11, 0.15); color: rgb(245, 158, 11); }
.vlm-badge--failed  { background: rgba(239, 68, 68, 0.15); color: rgb(239, 68, 68); }
.vlm-badge--unknown { background: var(--bg-tertiary);        color: var(--text-muted); }

/* 已处理徽标 */
.processed-badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 18px; height: 18px;
  background: rgba(34, 197, 94, 0.15);
  color: rgb(34, 197, 94);
  border-radius: 50%;
  font-size: 0.75rem;
  font-weight: bold;
}
.alert-card__processed-label {
  font-size: 0.8rem;
  color: var(--text-muted);
  font-style: italic;
}

/* VLM 描述折叠 */
.alert-card__vlm {
  margin-top: 12px;
  padding: 8px 12px;
  background: var(--bg-tertiary);
  border-radius: var(--radius-sm);
  border-left: 3px solid var(--info);
}
.alert-card__vlm-toggle {
  background: transparent;
  border: none;
  color: var(--text-primary);
  font-size: 0.85rem;
  font-weight: 500;
  cursor: pointer;
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 0;
}
.alert-card__vlm-arrow { font-size: 0.7rem; color: var(--text-muted); }
.alert-card__vlm-preview {
  margin-top: 6px;
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.5;
}
.alert-card__vlm-body {
  margin-top: 6px;
  font-size: 0.85rem;
  color: var(--text-primary);
  line-height: 1.6;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 240px;
  overflow-y: auto;
}
</style>
