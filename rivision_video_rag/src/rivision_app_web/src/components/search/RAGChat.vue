/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/RAGChat.vue
 * @Brief     :    Conversational RAG over the video corpus. Streams
 *                 answers via SSE; supports tool calls (component_delta)
 *                 and multi-turn session_id reuse.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, nextTick, onMounted } from 'vue'
import { useRouter } from 'vue-router'
import { searchApi } from '@/api'
import { dispatchSSEEvents } from './chatStream'  // ★ P3: SSE 流式解析
import { AGENT_PATHS } from '@/api/paths'        // ★ P3: Agent 流式端点
import { useSearchStore } from '@/stores'
import { genId } from '@/utils'
import type { ParsedIntent } from '@/types'

interface Message {
  id: string
  role: 'user' | 'assistant'
  content: string
  sources?: Array<{ type: string; content: string; reference?: string; relevance?: number }>
  intent?: ParsedIntent
  timestamp: Date
}

const messages = ref<Message[]>([])
const inputText = ref('')
const isLoading = ref(false)
const streamingAnswer = ref('')  // ★ P3: 流式输出累积
const chatContainer = ref<HTMLElement | null>(null)
const currentSessionId = ref<string | null>(null)

const router = useRouter()
const searchStore = useSearchStore()

// P0-FIX: 初始化搜索会话（支持多轮对话上下文）
onMounted(async () => {
  try {
    const res = await searchApi.createSession('')
    currentSessionId.value = res.sessionId
    console.debug('[RAGChat] Session created:', currentSessionId.value)
  } catch (e) {
    console.warn('[RAGChat] Failed to create session, will use stateless mode')
  }
})

// 添加消息
const addMessage = (role: 'user' | 'assistant', content: string, sources?: Message['sources'], intent?: ParsedIntent) => {
  messages.value.push({
    id: genId('msg'),
    role,
    content,
    sources,
    intent,
    timestamp: new Date(),
  })
  scrollToBottom()
}

// 滚动到底部
const scrollToBottom = async () => {
  await nextTick()
  if (chatContainer.value) {
    chatContainer.value.scrollTop = chatContainer.value.scrollHeight
  }
}

// ★ P3: SSE 流式发送消息 - 逐字输出，体验追平 Kai
const sendMessage = async () => {
  const text = inputText.value.trim()
  if (!text || isLoading.value) return

  // 先加入用户消息
  addMessage('user', text)
  inputText.value = ''
  isLoading.value = true
  streamingAnswer.value = ''  // 清空累积

  // 预留 assistant 行（流式时会逐步更新）
  const assistantMsgId = genId('msg')
  const assistantMsg: Message = {
    id: assistantMsgId,
    role: 'assistant',
    content: '',
    timestamp: new Date(),
  }
  messages.value.push(assistantMsg)

  // 同步 searchStore 当前 query
  searchStore.setQuery(text)

  try {
    // ★ P3: 优先 SSE 流式（体验好）
    const useStream = true
    if (useStream) {
      const sessionId = currentSessionId.value ?? undefined
      const url = `${import.meta.env.VITE_API_BASE_URL || ''}${AGENT_PATHS.stream}`
      const body = JSON.stringify({
        query: text,
        session_id: sessionId,
        user_id: localStorage.getItem('user_id') ?? undefined,
      })

      const response = await fetch(url, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body,
      })

      if (!response.ok) {
        throw new Error(`HTTP ${response.status}`)
      }

      const { answer, sessionId: newSessionId } = await dispatchSSEEvents(response, {
        onTextDelta: (delta) => {
          streamingAnswer.value += delta
          // 实时更新 assistant 行
          const msg = messages.value.find(m => m.id === assistantMsgId)
          if (msg) msg.content = streamingAnswer.value
          scrollToBottom()
        },
        onDone: (summary) => {
          if (!streamingAnswer.value && summary) {
            streamingAnswer.value = summary
            const msg = messages.value.find(m => m.id === assistantMsgId)
            if (msg) msg.content = summary
          }
        },
        onError: (err) => {
          const msg = messages.value.find(m => m.id === assistantMsgId)
          if (msg) msg.content = `错误: ${err}`
        },
        onSession: (sid) => {
          currentSessionId.value = sid
        },
      })

      if (newSessionId) currentSessionId.value = newSessionId
    } else {
      // ★ P3 fallback: 非流式（兼容旧行为）
      const response = await searchApi.ragQuery(text, undefined, sessionId)
      if (response.session_id) currentSessionId.value = response.session_id
      const msg = messages.value.find(m => m.id === assistantMsgId)
      if (msg) msg.content = response.answer
    }
  } catch (e) {
    const msg = messages.value.find(m => m.id === assistantMsgId)
    if (msg) msg.content = '抱歉，RAG 服务暂时不可用。请稍后再试。'
  } finally {
    isLoading.value = false
    scrollToBottom()
  }
}

// P3: 点击来源 → 跳到搜索页对应 query
const handleSourceClick = (source: NonNullable<Message['sources']>[number]) => {
  if (!source.reference) return
  // reference 是文本形式：从最近一次问句跳转
  const q = messages.value.length > 0
    ? messages.value[messages.value.length - 1].content
    : ''
  if (!q) return
  searchStore.setQuery(q)
  router.push({ path: '/search', query: { q } })
}

// 清空对话
const clearChat = () => {
  messages.value = []
}

// 格式化时间
const formatTime = (date: Date) => {
  return date.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })
}

// 键盘发送
const handleKeydown = (e: KeyboardEvent) => {
  if (e.key === 'Enter' && !e.shiftKey) {
    e.preventDefault()
    sendMessage()
  }
}

// 初始化欢迎消息
onMounted(() => {
  addMessage('assistant', '您好！我是 RAG 智能问答助手。\n\n您可以问我关于：\n- 监控区域的情况\n- 特定时间段发生的事件\n- 人员或车辆的记录\n- 系统统计信息\n\n有什么可以帮助您的吗？')
})
</script>

<template>
  <div class="rag-chat">
    <!-- Header -->
    <div class="chat-header">
      <div class="header-info">
        <span class="ai-avatar">🤖</span>
        <div class="header-text">
          <span class="ai-name">RAG 智能助手</span>
          <span class="ai-status">在线</span>
        </div>
      </div>
      <button class="clear-btn" @click="clearChat" title="清空对话">
        🗑️
      </button>
    </div>

    <!-- Messages -->
    <div ref="chatContainer" class="chat-messages">
      <div
        v-for="msg in messages"
        :key="msg.id"
        class="message"
        :class="msg.role"
      >
        <div class="message-avatar">
          {{ msg.role === 'user' ? '👤' : '🤖' }}
        </div>
        <div class="message-content">
          <div class="message-bubble">
            <p>{{ msg.content }}</p>
          </div>

          <!-- Intent 显示 -->
          <div v-if="msg.intent && msg.role === 'assistant'" class="intent-preview">
            <span class="intent-label">解析意图：</span>
            <span v-if="msg.intent.object_types?.length" class="intent-tag">
              {{ msg.intent.object_types.join(', ') }}
            </span>
            <span v-if="msg.intent.camera_names?.length" class="intent-tag">
              📹 {{ msg.intent.camera_names.join(', ') }}
            </span>
          </div>

          <!-- Sources -->
          <div v-if="msg.sources?.length" class="sources">
            <span class="sources-label">📚 参考来源：</span>
            <div
              v-for="(source, index) in msg.sources"
              :key="index"
              class="source-item"
              :class="{ clickable: !!source.reference }"
              :title="source.reference || ''"
              @click="handleSourceClick(source)"
            >
              <span class="source-type">[{{ source.type }}]</span>
              <span class="source-content">{{ source.content?.slice(0, 100) }}{{ (source.content?.length ?? 0) > 100 ? '...' : '' }}</span>
              <span v-if="source.reference" class="source-ref">→ 跳转</span>
            </div>
          </div>

          <span class="message-time">{{ formatTime(msg.timestamp) }}</span>
        </div>
      </div>

      <!-- Loading -->
      <div v-if="isLoading" class="message assistant">
        <div class="message-avatar">🤖</div>
        <div class="message-content">
          <div class="message-bubble loading">
            <span class="loading-dot"></span>
            <span class="loading-dot"></span>
            <span class="loading-dot"></span>
          </div>
        </div>
      </div>
    </div>

    <!-- Input -->
    <div class="chat-input">
      <textarea
        v-model="inputText"
        placeholder="输入您的问题..."
        rows="2"
        @keydown="handleKeydown"
      />
      <button
        class="send-btn"
        :disabled="!inputText.trim() || isLoading"
        @click="sendMessage"
      >
        <span>✨</span>
        发送
      </button>
    </div>
  </div>
</template>

<style scoped lang="scss">
.rag-chat {
  display: flex;
  flex-direction: column;
  height: 100%;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.chat-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  background: var(--bg-secondary);
  border-bottom: 1px solid var(--border-subtle);

  .header-info {
    display: flex;
    align-items: center;
    gap: 12px;

    .ai-avatar {
      font-size: 1.5rem;
    }

    .header-text {
      display: flex;
      flex-direction: column;

      .ai-name {
        font-weight: 600;
        font-size: 0.95rem;
      }

      .ai-status {
        font-size: 0.75rem;
        color: var(--success);
      }
    }
  }

  .clear-btn {
    background: none;
    border: none;
    padding: 8px;
    cursor: pointer;
    font-size: 1rem;
    opacity: 0.6;
    transition: opacity 0.2s;

    &:hover {
      opacity: 1;
    }
  }
}

.chat-messages {
  flex: 1;
  overflow-y: auto;
  padding: 20px;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.message {
  display: flex;
  gap: 12px;
  max-width: 85%;

  &.user {
    align-self: flex-end;
    flex-direction: row-reverse;
  }

  &.assistant {
    align-self: flex-start;
  }
}

.message-avatar {
  width: 36px;
  height: 36px;
  border-radius: 50%;
  background: var(--bg-secondary);
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 1.1rem;
  flex-shrink: 0;
}

.message-content {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.message-bubble {
  padding: 12px 16px;
  border-radius: 12px;
  font-size: 0.9rem;
  line-height: 1.5;

  p {
    margin: 0;
    white-space: pre-wrap;
  }

  .user & {
    background: var(--primary-500);
    color: white;
    border-bottom-right-radius: 4px;
  }

  .assistant & {
    background: var(--bg-secondary);
    color: var(--text-primary);
    border-bottom-left-radius: 4px;
  }

  &.loading {
    display: flex;
    gap: 6px;
    padding: 16px 20px;
  }
}

.loading-dot {
  width: 8px;
  height: 8px;
  background: var(--text-muted);
  border-radius: 50%;
  animation: bounce 1.4s infinite ease-in-out both;

  &:nth-child(1) {
    animation-delay: -0.32s;
  }

  &:nth-child(2) {
    animation-delay: -0.16s;
  }
}

@keyframes bounce {
  0%, 80%, 100% {
    transform: scale(0);
  }
  40% {
    transform: scale(1);
  }
}

.intent-preview {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  padding: 8px 12px;
  background: var(--bg-secondary);
  border-radius: 8px;
  font-size: 0.8rem;

  .intent-label {
    color: var(--text-muted);
  }

  .intent-tag {
    padding: 2px 8px;
    background: var(--primary-500);
    color: white;
    border-radius: 10px;
  }
}

.sources {
  padding: 8px 12px;
  background: var(--bg-secondary);
  border-radius: 8px;
  font-size: 0.8rem;

  .sources-label {
    color: var(--text-muted);
    display: block;
    margin-bottom: 6px;
  }

  .source-item {
    padding: 4px 0;
    border-bottom: 1px solid var(--border-subtle);

    &:last-child {
      border-bottom: none;
    }

    .source-type {
      color: var(--primary-500);
      font-weight: 500;
    }

    .source-content {
      color: var(--text-secondary);
    }

    &.clickable {
      cursor: pointer;
      transition: background 0.15s ease;
      padding: 6px 8px;
      border-radius: var(--radius-sm);

      &:hover {
        background: rgba(99, 102, 241, 0.08);
        .source-content { color: var(--primary-300); }
      }
    }

    .source-ref {
      margin-left: 6px;
      font-size: 0.7rem;
      color: var(--primary-400);
      font-weight: 500;
    }
  }
}

.message-time {
  font-size: 0.7rem;
  color: var(--text-muted);
  padding: 0 4px;
}

.chat-input {
  display: flex;
  gap: 12px;
  padding: 16px 20px;
  background: var(--bg-secondary);
  border-top: 1px solid var(--border-subtle);

  textarea {
    flex: 1;
    padding: 12px 16px;
    background: var(--bg-card);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-md);
    resize: none;
    font-size: 0.9rem;
    font-family: inherit;
    color: var(--text-primary);

    &:focus {
      outline: none;
      border-color: var(--primary-500);
    }

    &::placeholder {
      color: var(--text-muted);
    }
  }

  .send-btn {
    padding: 12px 20px;
    background: var(--primary-500);
    color: white;
    border: none;
    border-radius: var(--radius-md);
    font-size: 0.9rem;
    font-weight: 500;
    cursor: pointer;
    display: flex;
    align-items: center;
    gap: 8px;
    transition: all 0.2s;

    &:hover:not(:disabled) {
      background: var(--primary-600);
    }

    &:disabled {
      opacity: 0.5;
      cursor: not-allowed;
    }
  }
}
</style>
