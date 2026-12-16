<script setup lang="ts">
/**
 * PluginRenderer v2 - 可插拔架构
 *
 * 与 v1 差异:
 *  1. 使用 usePluginRegistry 运行时注册, 取代硬编码 componentMap 字符串路由
 *  2. 通过 <component :is="handler.component"> 动态渲染
 *  3. 当 plugin.type 进度/状态变化时, 自动从 'progress' 骨架 → 'success' 真实数据
 *  4. 统一的 action/error 事件透传 (子组件无需感知父级)
 *
 * 保留兼容: 旧调用方式 (componentMap 字符串) 在 v1 文件中保留, 这里只走新架构.
 */
import { computed, defineAsyncComponent } from 'vue'
import { usePluginRegistry, LEGACY_COMPONENT_MAP } from '@/composables/usePluginRegistry'
import type { PluginPayload } from '@/types/plugin'

interface Props {
  plugin: PluginPayload | any
  compact?: boolean
  /** 是否最后一条 message (决定是否显示骨架) */
  isLastConv?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
  isLastConv: false,
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', error: any): void
}>()

const { getHandler, listRegisteredTypes } = usePluginRegistry()

const pluginType = computed(() => props.plugin?.type || '')

/** 从注册表查找 handler */
const handler = computed(() => getHandler(pluginType.value))

/** fallback 组件: 未知类型 → 通用占位 (优雅降级) */
const FallbackRenderer = defineAsyncComponent(() => import('./UnknownPlugin.vue'))

const isAction = computed(() => pluginType.value === 'action')

const actionLabel = computed(() => props.plugin?.label || '')
const actionType = computed(() => props.plugin?.action_type || '')

// ★ P0 FIX (2026-10-26, bug #plugin-flat-props-dropped):
//   历史契约断裂: PluginRenderer 只传 `:plugin`, 但有一批组件
//   (AcknowledgeCard / EscalateCard / IgnoreCard / PushCard / AlertAnalysisCard /
//    AdviceList / CustomerInsightCard / SOPComplianceCard / EfficiencyCard /
//    TrendChart) 声明的是**扁平 props** (title / level / alert_id / ...),
//   既没有 `plugin` prop 也不读 props.plugin.
//   Vue 对未声明的 prop 不会报错, 直接丢进 attrs → 组件内一律 undefined
//   → 全部回落默认值 (实测: 分析卡渲染成"未知告警 / 中级 / VLM ? / 无截图").
//
//   修复: 额外把 plugin.data (或 payload) 摊平后 v-bind 下去, 让扁平 props
//   直接命中. 注意**必须摊平 data 而不是顶层 plugin**:
//   顶层 `type` 已被 chat store 改写为 plugin 类型 ('alert_analysis'),
//   而告警自身的 type ('alarm') 在 data 里 —— 摊平顶层会让组件误读成
//   'alert_analysis'. 同时保留 :plugin, 让 UndoCard/AlertGroupCard 这类
//   读 props.plugin 的组件继续工作 (双契约并存, 互不破坏).
const flatProps = computed<Record<string, any>>(() => {
  const p = props.plugin
  if (!p || typeof p !== 'object') return {}
  const d = p.data || p.payload
  if (!d || typeof d !== 'object') return {}
  // 剔除会与组件自身/事件冲突的包装字段
  const { data: _d, payload: _p, ...rest } = d as Record<string, any>
  return rest
})

const handleAction = () => {
  emit('action', {
    type: actionType.value,
    payload: props.plugin?.payload || {},
  })
}

// 透传子组件事件
const onChildAction = (action: { type: string; payload: any }) => {
  emit('action', action)
}
const onChildError = (err: any) => {
  emit('error', err)
}

// 调试: 在开发环境打印未注册的 type
if (import.meta.env.DEV) {
  const _seen = new Set<string>()
  const _types = listRegisteredTypes()
  console.debug(
    `[PluginRenderer] 已注册 ${_types.length} 个 handler:`,
    _types,
    '| legacy 字符串映射 (仅兼容):',
    LEGACY_COMPONENT_MAP,
  )
}
</script>

<template>
  <div class="plugin-renderer" :class="{ 'plugin-renderer--compact': compact }">
    <!-- 1) Action 按钮 (type === 'action') -->
    <div v-if="isAction" class="plugin-action">
      <button class="plugin-action__button" @click="handleAction">
        {{ actionLabel }}
      </button>
    </div>

    <!-- 2) 已注册 handler: 动态渲染 -->
    <component
      v-else-if="handler"
      :is="handler.component"
      v-bind="flatProps"
      :plugin="props.plugin"
      :compact="compact"
      :is-last-conv="isLastConv"
      @action="onChildAction"
      @error="onChildError"
    />

    <!-- 3) 未知 type: 优雅降级 (不是红框) -->
    <FallbackRenderer v-else :plugin="props.plugin" :compact="compact" />
  </div>
</template>

<style scoped>
.plugin-renderer {
  width: 100%;
  /* ★ P0 FIX (2026-10-15, UI 4): 穿透 ChatMessage 的 max-width:720px 约束
   *   - min-width:0 配合 flex-shrink 取消默认 min-size 约束
   *   - max-width:none 显式取消父级 max-width 上限
   *   结果: plugin 区可撑满整屏, 4 列 grid 真正生效 */
  max-width: none;
  min-width: 0;
  animation: fadeInUp 0.3s ease-out;
}

.plugin-action {
  display: flex;
  justify-content: flex-start;
}

.plugin-action__button {
  padding: 10px 20px;
  background: linear-gradient(135deg, var(--primary-600), var(--primary-700));
  color: white;
  border: none;
  border-radius: var(--radius-md);
  font-weight: 500;
  cursor: pointer;
  transition: all var(--transition-fast);
  box-shadow: 0 4px 12px rgba(99, 102, 241, 0.3);
}

.plugin-action__button:hover {
  transform: translateY(-2px);
  box-shadow: 0 6px 20px rgba(99, 102, 241, 0.4);
}

@keyframes fadeInUp {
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
