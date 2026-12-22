/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/AIChatMessage.vue
 * @Brief     :    Single chat bubble inside the RAG conversation -
 *                 renders either plain text or a structured AIResponseCard.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import AIResponseCard from './AIResponseCard.vue'

interface ChatMessage {
  id: string
  role: 'user' | 'assistant'
  type: 'text' | 'response'
  content: string
  responseData?: {
    reportType: 'summary' | 'anomaly' | 'advisory' | 'general'
    subtitle: string
    events?: Array<{ time: string; text: string; alert?: boolean; tag?: string }>
    advice?: string
    actions?: Array<{ label: string; primary?: boolean; action: string }>
    suggestions?: string[]
  }
  timestamp: Date
}

defineProps<{
  message: ChatMessage
  formatTime: (date: Date) => string
}>()

const emit = defineEmits<{
  (e: 'actionClick', action: string): void
  (e: 'suggestionClick', suggestion: string): void
  (e: 'followupClick', query: string): void
}>()
</script>

<template>
  <div class="chat-message" :class="message.role">
    <!-- Avatar -->
    <div class="msg-avatar">
      {{ message.role === 'user' ? '👤' : '🤖' }}
    </div>

    <!-- Content -->
    <div class="msg-content">
      <!-- Text Message -->
      <div v-if="message.type === 'text'" class="msg-bubble">
        <p>{{ message.content }}</p>
      </div>

      <!-- Response Card -->
      <AIResponseCard
        v-else-if="message.responseData"
        :data="message.responseData"
        @action-click="(action: string) => emit('actionClick', action)"
        @followup-click="(query: string) => emit('followupClick', query)"
      />

      <!-- Time -->
      <span class="msg-time">{{ formatTime(message.timestamp) }}</span>
    </div>
  </div>
</template>

<style scoped lang="scss">
.chat-message {
  display: flex;
  gap: 12px;
  animation: fadeIn 0.3s ease;

  &.user {
    flex-direction: row-reverse;

    .msg-content {
      align-items: flex-end;
    }

    .msg-bubble {
      background: var(--primary-500);
      color: white;
      border-bottom-right-radius: 4px;

      p {
        margin: 0;
      }
    }
  }

  &.assistant {
    .msg-content {
      align-items: flex-start;
    }

    .msg-bubble {
      background: var(--bg-card);
      border: 1px solid var(--border-subtle);
      border-bottom-left-radius: 4px;

      p {
        margin: 0;
        white-space: pre-wrap;
      }
    }
  }
}

.msg-avatar {
  width: 32px;
  height: 32px;
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  background: var(--bg-card-hover);
  font-size: 0.9rem;
}

.msg-content {
  display: flex;
  flex-direction: column;
  gap: 4px;
  max-width: 85%;
}

.msg-bubble {
  padding: 12px 16px;
  border-radius: var(--radius-lg);
  font-size: 0.9rem;
  line-height: 1.5;
}

.msg-time {
  font-size: 0.7rem;
  color: var(--text-muted);
  padding: 0 4px;
}

@keyframes fadeIn {
  from {
    opacity: 0;
    transform: translateY(10px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}
</style>
