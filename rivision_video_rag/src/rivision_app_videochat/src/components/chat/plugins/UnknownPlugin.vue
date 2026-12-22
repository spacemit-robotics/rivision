<script setup lang="ts">
/**
 * UnknownPlugin - 优雅降级组件
 *
 * 当 plugin.type 没有对应 handler 时, 显示一个低干扰的提示,
 * 而不是红框错误或静默失败.
 *
 * 模式: 来自 videodb-chat 的 DefaultScreen fallback 思想
 *   (README.md 中提到 "To add support for additional content types,
 *    please refer to the Custom Message Handler section")
 *
 * 设计原则:
 *  1. 不要吓到用户 (没有红色/感叹号)
 *  2. 暴露 type 让开发者/测试能发现"未注册"
 *  3. 在 compact 模式只显示一行, 不暴露 payload
 */
interface Props {
  plugin: any
  compact?: boolean
}

defineProps<Props>()
</script>

<template>
  <div class="unknown-plugin" :class="{ 'unknown-plugin--compact': compact }">
    <div class="unknown-plugin__icon">📦</div>
    <div class="unknown-plugin__text">
      <span class="unknown-plugin__type">{{ plugin?.type || 'unknown' }}</span>
      <span class="unknown-plugin__hint"> (此类型暂未注册渲染组件)</span>
    </div>
    <pre v-if="!compact" class="unknown-plugin__data">{{ JSON.stringify(plugin, null, 2) }}</pre>
  </div>
</template>

<style scoped>
.unknown-plugin {
  display: flex;
  flex-direction: column;
  align-items: center;
  padding: 20px;
  background: var(--bg-card);
  border: 1px dashed var(--border-default);
  border-radius: var(--radius-lg);
  text-align: center;
  color: var(--text-secondary);
}

.unknown-plugin--compact {
  padding: 8px 12px;
  flex-direction: row;
  gap: 8px;
  justify-content: flex-start;
}

.unknown-plugin__icon {
  font-size: 1.5rem;
  opacity: 0.5;
}

.unknown-plugin--compact .unknown-plugin__icon {
  font-size: 1rem;
}

.unknown-plugin__text {
  font-size: 0.85rem;
  margin-top: 4px;
}

.unknown-plugin--compact .unknown-plugin__text {
  margin-top: 0;
}

.unknown-plugin__type {
  font-weight: 600;
  color: var(--text-muted);
  text-transform: uppercase;
  letter-spacing: 0.05em;
  font-size: 0.75rem;
}

.unknown-plugin__hint {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.unknown-plugin__data {
  margin-top: 12px;
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
  font-size: 0.75rem;
  text-align: left;
  overflow-x: auto;
  color: var(--text-secondary);
  max-width: 100%;
  max-height: 200px;
  overflow-y: auto;
}
</style>
