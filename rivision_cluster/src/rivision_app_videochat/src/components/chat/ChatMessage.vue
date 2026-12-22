<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { ChatMessage, PluginPayload } from '@/types'
import PluginRenderer from './plugins/PluginRenderer.vue'
import AgentTrail from './AgentTrail.vue'
import { useMarkdown } from '@/composables/useMarkdown'
import { useClipboard } from '@/composables/useClipboard'

interface Props {
  message: ChatMessage
}

const props = defineProps<Props>()

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'pluginError', error: any): void
}>()

const { render: renderMd } = useMarkdown()
const { copy } = useClipboard()

const formattedTime = computed(() => {
  const date = new Date(props.message.timestamp)
  return date.toLocaleTimeString('zh-CN', {
    hour: '2-digit',
    minute: '2-digit',
  })
})

const hasPlugins = computed(() => {
  return props.message.plugins && props.message.plugins.length > 0
})

// Markdown 渲染:
// - 只对 assistant 角色渲染 (user/error 保持纯文本)
// - streaming 期间用纯文本, 流结束切到 v-html
//   (避免每 chunk 重新 parse markdown, 解决长消息闪烁)
const renderedHtml = computed(() => {
  if (props.message.role !== 'assistant') return ''
  if (props.message.isStreaming) return ''  // streaming 期间不解析
  return renderMd(props.message.content)
})

// User 消息: 高亮 @mention (匹配 @合法 Agent 名字 或 @Agent 中文 label, 加 at-mention 类)
// ★ UX (2026-10-15, bug #mention-show-internal-name):
//   输入框现在显示 @label (e.g. "@事件搜索"), 所以高亮正则必须同时支持:
//     - 英文/数字/下划线开头的 name (e.g. "@search_events")
//     - 中文开头的 label (e.g. "@事件搜索")
//   否则中文 @label 不会高亮, 看起来跟普通文字一样.
const renderedUserHtml = computed(() => {
  if (props.message.role !== 'user') return ''
  // 转义 HTML 防 XSS, 再做 @mention 高亮
  const esc = props.message.content
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
  // ★ 兼容: 中文字符开头 (label) 或字母开头 (name), 后续字符允许中文/字母/数字/下划线/连字符
  return esc.replace(/@([a-zA-Z\u4e00-\u9fa5][a-zA-Z0-9_\-\u4e00-\u9fa5]*)/g, '<span class="at-mention">@$1</span>')
})

// 复制状态
const copied = ref(false)
let copyTimer: number | null = null

async function handleCopy() {
  if (!props.message.content) return
  const ok = await copy(props.message.content)
  if (ok) {
    copied.value = true
    if (copyTimer) window.clearTimeout(copyTimer)
    copyTimer = window.setTimeout(() => {
      copied.value = false
    }, 1800)
  }
}

// 流结束 (isStreaming 从 true 变 false) 时, 强制刷新渲染
const lastStreamingState = ref(props.message.isStreaming)
watch(() => props.message.isStreaming, (now) => {
  // streaming 关闭瞬间, html 已在 computed 里重算, 不需要额外动作
  lastStreamingState.value = now
})

const handlePluginAction = (action: { type: string; payload: any }) => {
  emit('action', action)
}

const handlePluginError = (error: any) => {
  emit('pluginError', error)
}
</script>

<template>
  <div
    class="message"
    :class="[
      `message--${message.role}`,
      { 'message--streaming': message.isStreaming,
        'message--has-plugins': hasPlugins }
    ]"
  >
    <!-- 头像 (始终顶部对齐, 不再 stretch) -->
    <div class="message__avatar">
      <span v-if="message.role === 'user'">A</span>
      <span v-else-if="message.role === 'error'">⚠</span>
      <span v-else>AI</span>
    </div>

    <!-- 内容 -->
    <div class="message__content">
      <!-- Header: 名字 + 时间 (用户消息隐藏 name, 只显时间) -->
      <div v-if="message.role !== 'user'" class="message__meta">
        <span class="message__name">
          {{ message.role === 'error' ? '系统提示' : '视频智能助手' }}
        </span>
        <span class="message__time">{{ formattedTime }}</span>
      </div>
      <div v-else class="message__meta message__meta--user">
        <span class="message__time">{{ formattedTime }}</span>
      </div>

      <!-- 气泡 (assistant 走 markdown, user/error 走纯文本) -->
      <div
        v-if="message.content && !(message.role === 'tool' && hasPlugins)"
        class="message__bubble"
        :class="`message__bubble--${message.role}`"
      >
        <!-- Assistant: streaming 时纯文本, 流结束渲染 markdown -->
        <template v-if="message.role === 'assistant' && !message.isStreaming">
          <div class="message__md" v-html="renderedHtml"></div>
        </template>
        <!-- User: 渲染时高亮 @mention (跳到 ChatView 解析的原文) -->
        <template v-else-if="message.role === 'user'">
          <p class="message__text" v-html="renderedUserHtml"></p>
        </template>
        <template v-else>
          <p class="message__text">{{ message.content }}</p>
        </template>

        <!-- ★ 操作栏: 复制按钮 (P-A 锚到 bubble, 紧贴气泡外侧) -->
        <div
          v-if="!message.isStreaming"
          class="message__actions"
        >
          <button
            class="message__action-btn"
            :class="{ 'message__action-btn--copied': copied }"
            :aria-label="copied ? '已复制' : '复制消息'"
            @click="handleCopy"
          >
            <span v-if="copied">✓ 已复制</span>
            <span v-else>📋 复制</span>
          </button>
        </div>
      </div>

      <!-- ★ Agent Trail: 显示 Agent 执行轨迹 (在 plugins 上方, 因为是"原因") -->
      <AgentTrail
        v-if="message.role === 'assistant' && message.agentSteps && message.agentSteps.length > 0"
        :steps="message.agentSteps"
        :status="message.isStreaming ? 'progress' : 'success'"
        :expanded="message.isStreaming"
        class="message__agent-trail"
      />

      <!-- Streaming -->
      <div v-if="message.isStreaming" class="message__streaming">
        <span class="message__streaming-dot animate-typing"></span>
        <span class="message__streaming-dot animate-typing" style="animation-delay: 0.2s"></span>
        <span class="message__streaming-dot animate-typing" style="animation-delay: 0.4s"></span>
      </div>

      <!-- Plugins -->
      <div v-if="hasPlugins" class="message__plugins">
        <PluginRenderer
          v-for="(plugin, index) in message.plugins"
          :key="index"
          :plugin="plugin"
          :is-last-conv="message.isStreaming"
          @action="handlePluginAction"
          @error="handlePluginError"
        />
      </div>
    </div>
  </div>
</template>

<style scoped>
/* ============ 整体容器 ============ */
.message {
  display: flex;
  gap: 12px;
  margin: 0 0 8px 0;           /* ★ 紧凑: 上一条 footer 8px (原 16px) */
  animation: fadeInUp 0.25s ease-out;
  align-items: flex-start;     /* 关键: 头像顶部对齐, 不再 stretch */
  position: relative;          /* ★ P-A: 锚点, 供 actions 绝对定位贴气泡外侧 */
}

.message--user {
  flex-direction: row-reverse;
}

/* 让"成对"对话更紧凑: 同一角色连续出现时, 合并 margin */
.message + .message--user.message--user,
.message + .message--assistant.message--assistant {
  margin-top: -6px;
}

/* ★ Q→A 间距: 用户问题与 AI 回复之间保留一点呼吸感 (12px), 但不要太大 */
.message--user + .message--assistant,
.message--assistant + .message--user {
  margin-top: 12px;
}

/* ============ 头像 ============ */
.message__avatar {
  width: 32px;
  height: 32px;
  border-radius: 50%;          /* 圆形头像 (现代 ChatGPT 风格) */
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 0.75rem;
  font-weight: 600;
  flex-shrink: 0;
  color: white;
  user-select: none;
  margin-top: 2px;             /* 视觉上与 meta 行基线对齐 */
}

.message--user .message__avatar {
  background: linear-gradient(135deg, #6366f1, #8b5cf6);
}

.message--assistant .message__avatar {
  background: linear-gradient(135deg, #10b981, #059669);  /* 绿/品牌色, 区别于 user */
}

.message--error .message__avatar {
  background: var(--error, #ef4444);
}

/* ============ Content 列 ============ */
/* ★ P0 FIX (2026-10-15, UI 6): 原理性重构 - 彻底解决 message 容器宽度
 *   之前方案: .message__content { max-width: min(75%,720px) } + .message--has-plugins { max-width: none }
 *   问题: 依赖 hasPlugins class 切换, 任何插件渲染时序问题都会让 max-width 720px 仍生效
 *         → 截图列表只有 720px / 220px/列 = 3 列 (用户看到的 3 列问题)
 *
 *   新方案 (原理性修复):
 *   1. .message__content 默认 max-width: 100% 撑满 message 行 (message 是 flex 容器)
 *   2. .message__bubble (文本气泡) 用 width: fit-content 收缩到内容宽度,
 *      不影响兄弟节点 (.message__plugins) 撑满父容器
 *   3. 永远不再需要 .message--has-plugins hack
 *   4. 行为: 有 plugins → content 占满 → 4 列 grid 自然铺开
 *           无 plugins → content 占满 → 气泡 fit-content 收缩 → 视觉效果不变 */
.message__content {
  display: flex;
  flex-direction: column;
  gap: 4px;
  max-width: 100%;       /* ★ 改: 撑满 message 行剩余空间, 不再 720px 限制 */
  min-width: 0;
  flex: 1 1 auto;        /* ★ 新: 配合父 .message (flex), 主动 grow 撑满 */
}

.message--user .message__content {
  align-items: flex-end;       /* 用户消息右对齐 */
}

.message--assistant .message__content,
.message--error .message__content {
  align-items: flex-start;
}

/* ============ Meta (name + time) ============ */
.message__meta {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 0 6px;             /* 略增加与 bubble 的水平对齐感 */
  height: 18px;                /* 固定 meta 高度, 头像垂直基线更准 */
}

.message__meta--user {
  padding: 0 6px;
}

.message__name {
  font-size: 0.78rem;
  font-weight: 600;
  color: var(--text-primary);
}

.message__time {
  font-size: 0.7rem;
  color: var(--text-muted);
  font-variant-numeric: tabular-nums;
}

/* ★ P0 FIX (2026-10-15, UI 6): 已废弃 - 新方案让 .message__content 默认撑满,
 *   不再需要 has-plugins 标志 */
/* .message--has-plugins .message__content {
  max-width: none;
  flex: 1 1 auto;
  min-width: 0;
} */

/* ============ Bubble ============ */
.message__bubble {
  /* 关键: 改用 inline-block 思路, 让宽度跟随内容 */
  display: inline-block;
  width: fit-content;
  max-width: 100%;
  padding: 9px 14px;
  border-radius: 14px;
  font-size: 0.9rem;
  line-height: 1.55;
  word-wrap: break-word;
  white-space: pre-wrap;
}

/* 用户气泡: 主导色, 圆角不对称 (尾巴朝右下) */
.message__bubble--user {
  background: linear-gradient(135deg, var(--primary-500), var(--primary-600, #4f46e5));
  color: white;
  border-bottom-right-radius: 4px;
  box-shadow: 0 1px 2px rgba(0, 0, 0, 0.05);
}

/* AI 气泡: 浅灰, 尾巴朝左下 */
.message__bubble--assistant {
  background: var(--bg-secondary, #f4f4f5);
  color: var(--text-primary, #18181b);
  border-bottom-left-radius: 4px;
}

/* Error 气泡: 红色 */
.message__bubble--error {
  background: var(--error-bg, #fee2e2);
  color: var(--error, #b91c1c);
  border: 1px solid var(--error, #ef4444);
  border-bottom-left-radius: 4px;
  font-size: 0.85rem;
}

.message__text {
  margin: 0;
  white-space: pre-wrap;
  word-break: break-word;
}

.message__text p {
  margin: 0;
}

/* ============ Markdown 渲染 (assistant 消息) ============ */
.message__md {
  font-size: 0.9rem;
  line-height: 1.6;
  color: inherit;
}
.message__md > :first-child { margin-top: 0; }
.message__md > :last-child { margin-bottom: 0; }
.message__md p { margin: 0.4em 0; }
.message__md h1, .message__md h2, .message__md h3 {
  margin: 0.8em 0 0.4em;
  font-weight: 600;
  line-height: 1.3;
}
.message__md h1 { font-size: 1.15em; }
.message__md h2 { font-size: 1.05em; }
.message__md h3 { font-size: 1em; }
.message__md ul, .message__md ol {
  margin: 0.4em 0;
  padding-left: 1.4em;
}
.message__md li { margin: 0.15em 0; }
.message__md blockquote {
  margin: 0.5em 0;
  padding: 0.2em 0.8em;
  border-left: 3px solid var(--border-default, #e4e4e7);
  color: var(--text-muted, #71717a);
  background: rgba(0,0,0,0.02);
  border-radius: 0 4px 4px 0;
}
.message__md code {
  padding: 0.1em 0.35em;
  background: rgba(0,0,0,0.06);
  border-radius: 3px;
  font-family: ui-monospace, SFMono-Regular, "SF Mono", Consolas, monospace;
  font-size: 0.85em;
}
.message__md pre {
  margin: 0.5em 0;
  padding: 0.7em 0.9em;
  background: rgba(0,0,0,0.04);
  border-radius: 6px;
  overflow-x: auto;
  font-size: 0.85em;
  line-height: 1.5;
}
.message__md pre code {
  padding: 0;
  background: transparent;
  font-size: inherit;
}
.message__md a {
  color: var(--primary-500, #6366f1);
  text-decoration: underline;
  text-underline-offset: 2px;
}
.message__md a:hover { opacity: 0.8; }
.message__md hr {
  margin: 0.8em 0;
  border: none;
  border-top: 1px solid var(--border-default, #e4e4e7);
}
.message__md table {
  border-collapse: collapse;
  margin: 0.5em 0;
}
.message__md th, .message__md td {
  border: 1px solid var(--border-default, #e4e4e7);
  padding: 0.3em 0.6em;
}

/* ============ 操作栏 (复制按钮) — P-A: 锚到 bubble, 紧贴气泡外侧 ============ */
/* 原理: actions 嵌在 .message__bubble 内 (而非 content), 这样锚点是"气泡实际宽度",
   不论 bubble 内容多寡, 按钮永远紧贴气泡边缘, 不会悬空.
   - AI 消息: 按钮出现在 bubble 右外侧 (视觉一致: 复制操作在文本外侧)
   - user 消息: 按钮出现在 bubble 左外侧 (远离头像) */
.message__bubble {
  position: relative;          /* ★ P-A: 锚点改为 bubble, 让 actions 贴气泡实际边 */
}
.message__actions {
  position: absolute;
  top: auto;
  bottom: 2px;                 /* 距气泡底部 2px, 给点呼吸 */
  display: flex;
  gap: 4px;
  opacity: 0;
  transition: opacity 0.15s ease;
  pointer-events: none;         /* hover 不可见时不阻挡下层选区/事件 */
  z-index: 1;
  white-space: nowrap;          /* 防文字竖排 */
  flex-shrink: 0;
}
.message:hover .message__actions,
.message__action-btn:focus {
  opacity: 1;
  pointer-events: auto;         /* 显形后恢复可点 */
}
/* 移动端无 hover, 常驻显示 */
@media (hover: none) {
  .message__actions {
    opacity: 1;
    pointer-events: auto;
  }
}

/* AI / error 消息: 贴气泡右外侧 (左对齐 bubble) */
.message--assistant .message__actions,
.message--error .message__actions {
  left: 100%;
  margin-left: 8px;
}
/* user 消息: 贴气泡左外侧 (右对齐 bubble, 远离头像) */
.message--user .message__actions {
  right: 100%;
  margin-right: 8px;
}

.message__action-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 3px 9px;
  font-size: 0.72rem;
  color: var(--text-muted, #71717a);
  background: var(--bg-secondary, #f4f4f5);
  border: 1px solid var(--border-default, #e4e4e7);
  border-radius: 6px;
  cursor: pointer;
  transition: all 0.15s ease;
  user-select: none;
  white-space: nowrap;          /* ★ 修复: 禁止中文逐字竖排 */
  flex-shrink: 0;               /* ★ 不被 flex 容器挤压变形 */
  min-width: max-content;       /* ★ 最小宽度 = 内容宽, 防止被挤窄 */
}
.message__action-btn:hover {
  color: var(--text-primary, #18181b);
  background: var(--bg-tertiary, #e4e4e7);
  border-color: var(--text-muted, #a1a1aa);
}
.message__action-btn--copied {
  color: #059669;
  border-color: #059669;
  background: rgba(5, 150, 105, 0.08);
}
.message__action-btn:active { transform: scale(0.97); }

/* ============ Streaming ============ */
.message__streaming {
  display: inline-flex;
  gap: 4px;
  padding: 12px 16px;
  background: var(--bg-secondary, #f4f4f5);
  border-bottom-left-radius: 4px;
  border-radius: 14px;
  align-items: center;
  width: fit-content;
}

.message__streaming-dot {
  width: 6px;
  height: 6px;
  background: var(--text-tertiary, #a1a1aa);
  border-radius: 50%;
}

/* ============ Plugins ============ */
.message__plugins {
  display: flex;
  flex-direction: column;
  gap: 12px;
  width: 100%;
  max-width: none;  /* ★ P0 FIX (2026-10-15, UI 7): 原 max-width:720px 硬限, 造成截图列表只有 720px/222px=3 列
                       *   改为 none 让 plugins 撑满 .message__content (1532px), 截图 grid 可铺开 6+ 列 */
  margin-top: 4px;
}

/* ============ 入场动画 ============ */
@keyframes fadeInUp {
  from {
    opacity: 0;
    transform: translateY(4px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}

.animate-typing {
  animation: typing 1.4s infinite ease-in-out;
}
@keyframes typing {
  0%, 60%, 100% { opacity: 0.3; transform: translateY(0); }
  30% { opacity: 1; transform: translateY(-2px); }
}

/* ============ @mention 高亮 (P1) ============ */
.message__text .at-mention {
  display: inline-block;
  padding: 0 4px;
  margin: 0 1px;
  background: rgba(59, 130, 246, 0.12);
  color: var(--primary-600, #2563eb);
  border-radius: 4px;
  font-weight: 500;
  font-family: ui-monospace, SFMono-Regular, monospace;
  font-size: 0.92em;
}
.message__text .at-mention::before {
  content: '@';
  font-weight: 600;
}
</style>
