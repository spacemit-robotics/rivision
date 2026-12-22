<script setup lang="ts">
/*
 * 2026-10-14 P0+ 重构: 从硬编码 8 个 agent 改为从后端 /api/v1/agents 拉取 17 个
 *   - 数据源: agentsStore (per-user enabled 状态)
 *   - 启用/禁用: 调 store.toggleAgent → API → user_preferences 持久化
 *   - UI 增强: 用前端 AGENT_DEFS 提供 icon/label/category/color
 *   - 分组: 按 CATEGORY_ORDER (6 大类) 正确分组, 不再依赖 tags
 *   - 卡片布局: icon + label(中文) + name(英文小字) + description
 */
import { onMounted, computed } from 'vue'
import { storeToRefs } from 'pinia'
import { useAgentsStore } from '@/stores/agents'
import {
  CATEGORY_ORDER,
  findAgentDef,
  type AgentCategory,
  type AgentDef,
} from '@/data/agents'

// category → emoji (与 AppLayout group header 视觉保持一致)
const CATEGORY_ICON: Record<AgentCategory, string> = {
  '通用': '⚙️',
  'ToB 安防': '🛡️',
  'ToB 零售': '🛍️',
  'ToB 工业': '🏭',
  'ToC 家庭': '🏠',
  'ToC 媒体': '🎬',
}

const agentsStore = useAgentsStore()
const { agents, isLoading, error, agentCount, activeAgents } = storeToRefs(agentsStore)

onMounted(() => {
  // 进入页面时刷新一次 (确保拿到最新 per-user 状态)
  agentsStore.loadAgents()
})

// 切换: 调 store (乐观更新 + API 持久化)
async function onToggle(name: string) {
  const ok = await agentsStore.toggleAgent(name)
  if (!ok) {
    console.error('toggleAgent failed for', name, agentsStore.error)
    // TODO P2: 接入全局 toast 通知
  }
}

/**
 * 合并后端 agent + 前端增强 (AGENT_DEFS)
 * - 后端有但前端没定义 (罕见) → 用 backend 字段, icon 降级为 ⚙️
 * - 前端有但后端没注册 → 不显示 (灰色未注册)
 */
const enrichedAgents = computed<Array<{ backend: any; def: AgentDef | null }>>(() => {
  return agents.value.map((a) => ({
    backend: a,
    def: findAgentDef(a.name) || null,
  }))
})

/**
 * ★ 2026-10-14 P2: 过滤 admin-only / chat-tool agent
 *   - manage_*: 后端 admin chat agent (通过对话管理, 不是给用户启用/禁用的)
 *     例: manage_agents / manage_users / manage_cameras
 *   - admin_*:  未来可能加的其他 admin 工具
 * 这些 agent 不该出现在 "Agent 商店" 列表里, 否则会污染展示 (没 label/icon, 描述巨长)
 */
const HIDDEN_AGENT_PREFIXES = ['manage_', 'admin_']

function isHiddenAgent(name: string): boolean {
  return HIDDEN_AGENT_PREFIXES.some((p) => name.startsWith(p))
}

/**
 * 按 6 大类 (CATEGORY_ORDER) 分组, 保持顺序; 未定义归到 "其他"
 * 过滤掉 hidden (admin-only) agent
 */
const grouped = computed<Array<{ category: string; icon: string; items: Array<{ backend: any; def: AgentDef | null }> }>>(() => {
  const buckets: Record<string, Array<{ backend: any; def: AgentDef | null }>> = {}
  for (const cat of CATEGORY_ORDER) buckets[cat] = []
  buckets['其他'] = []

  for (const item of enrichedAgents.value) {
    // 过滤 admin-only / chat-tool agent
    if (isHiddenAgent(item.backend.name)) continue
    const cat = item.def?.category || '其他'
    if (!buckets[cat]) buckets[cat] = []
    buckets[cat].push(item)
  }

  // 转成 [{category, icon, items}] 格式, 过滤空组
  return CATEGORY_ORDER
    .map((cat) => ({
      category: cat as string,
      icon: CATEGORY_ICON[cat as AgentCategory],
      items: buckets[cat] || [],
    }))
    .concat(
      buckets['其他'].length > 0
        ? [{ category: '其他', icon: '📦', items: buckets['其他'] }]
        : []
    )
    .filter((g) => g.items.length > 0)
})

/** 隐藏 agent 数量 (用于显示 "还有 N 个管理类 agent, 请在 chat 中使用") */
const hiddenCount = computed(() => {
  return agents.value.filter((a) => isHiddenAgent(a.name)).length
})
</script>

<template>
  <div class="agent-store-view">
    <!-- Header -->
    <header class="agent-store-view__header">
      <div>
        <h1 class="agent-store-view__title">🛒 Agent 商店</h1>
        <p class="agent-store-view__subtitle">
          启用或禁用业务 Agent 以自定义您的视频知识智能助手
          <span class="agent-store-view__count">
            (已启用 {{ activeAgents.length }} / {{ agentCount }})
          </span>
        </p>
      </div>
      <p
        v-if="hiddenCount > 0"
        class="agent-store-view__hint"
        :title="'管理类 agent (如 manage_agents / manage_users) 是 admin 通过 chat 调用的工具, 不在商店中显示'"
      >
        🛡️ 还有 {{ hiddenCount }} 个管理类 agent (通过对话使用, 不在此处显示)
      </p>
    </header>

    <!-- Loading / Error -->
    <div v-if="isLoading && agents.length === 0" class="agent-store-view__status">
      加载中…
    </div>
    <div v-else-if="error && agents.length === 0" class="agent-store-view__status agent-store-view__status--error">
      加载失败: {{ error }}
      <button class="agent-store-view__retry" @click="agentsStore.loadAgents">重试</button>
    </div>

    <!-- Agent Grid (按 category 分组) -->
    <main v-else class="agent-store-view__content">
      <div
        v-if="agents.length === 0"
        class="agent-store-view__status"
      >
        暂无 Agent
      </div>

      <div v-else class="agent-store-view__groups">
        <section
          v-for="group in grouped"
          :key="group.category"
          class="agent-store-view__group"
        >
          <h2 class="agent-store-view__group-title">
            <span class="agent-store-view__group-icon">{{ group.icon }}</span>
            {{ group.category }}
            <span class="agent-store-view__group-count">{{ group.items.length }}</span>
          </h2>

          <div class="agent-store-view__grid">
            <article
              v-for="item in group.items"
              :key="item.backend.name"
              class="agent-card"
              :class="{ 'agent-card--enabled': item.backend.enabled }"
            >
              <!-- 卡片头: icon + label + 状态 toggle -->
              <div class="agent-card__head">
                <div class="agent-card__icon-wrap">
                  <span class="agent-card__icon">{{ item.def?.icon || '⚙️' }}</span>
                </div>
                <div class="agent-card__title-block">
                  <h3 class="agent-card__label">
                    {{ item.def?.label || item.backend.name }}
                    <span
                      v-if="item.def?.official === false"
                      class="agent-card__badge agent-card__badge--ext"
                    >扩展</span>
                  </h3>
                  <code class="agent-card__name">{{ item.backend.name }}</code>
                </div>
                <button
                  class="agent-card__toggle"
                  :class="{ 'agent-card__toggle--enabled': item.backend.enabled }"
                  :disabled="isLoading"
                  :aria-label="item.backend.enabled ? '点击禁用' : '点击启用'"
                  @click="onToggle(item.backend.name)"
                >
                  <span class="agent-card__toggle-dot"></span>
                </button>
              </div>

              <!-- 描述 -->
              <p class="agent-card__description">
                {{ item.def?.description || item.backend.description || '暂无描述' }}
              </p>

              <!-- 卡片底部: tags 区域 (P2: 接入真实 tags 后启用) -->
              <div v-if="item.backend.tags && item.backend.tags.length > 0" class="agent-card__tags">
                <span
                  v-for="tag in item.backend.tags"
                  :key="tag"
                  class="agent-card__tag"
                >{{ tag }}</span>
              </div>

              <!-- 卡片底部: 操作按钮 -->
              <div class="agent-card__footer">
                <span
                  class="agent-card__status"
                  :class="{ 'agent-card__status--on': item.backend.enabled }"
                >
                  {{ item.backend.enabled ? '● 已启用' : '○ 未启用' }}
                </span>
                <button
                  class="agent-card__action"
                  :disabled="isLoading"
                  @click="onToggle(item.backend.name)"
                >
                  {{ item.backend.enabled ? '禁用' : '启用' }}
                </button>
              </div>
            </article>
          </div>
        </section>
      </div>
    </main>
  </div>
</template>

<style scoped>
.agent-store-view {
  flex: 1;
  overflow-y: auto;
  background: var(--bg-primary);
  padding: 24px;
}

.agent-store-view__header {
  max-width: 100%;
  margin: 0 auto 24px;
  text-align: left;
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.agent-store-view__title {
  font-size: 1.5rem;
  font-weight: 700;
  color: var(--text-primary);
  margin-bottom: 0;
}

.agent-store-view__subtitle {
  font-size: 1rem;
  color: var(--text-secondary);
}

.agent-store-view__count {
  margin-left: 8px;
  font-size: 0.85rem;
  color: var(--success, #10b981);
  font-weight: 500;
}

.agent-store-view__hint {
  font-size: 0.85rem;
  color: var(--text-muted);
  background: var(--bg-subtle);
  border: 1px solid var(--border-subtle);
  padding: 6px 12px;
  border-radius: var(--radius-sm);
  margin: 0;
}

.agent-store-view__status {
  text-align: center;
  padding: 60px 20px;
  color: var(--text-secondary);
  font-size: 0.95rem;
}

.agent-store-view__status--error {
  color: var(--error, #ef4444);
}

.agent-store-view__retry {
  margin-left: 12px;
  padding: 4px 12px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  cursor: pointer;
}

.agent-store-view__content {
  max-width: 100%;
  margin: 0 auto;
}

.agent-store-view__header {
  max-width: 100%;
  margin: 0 auto 24px;
  display: flex;
  align-items: center;
  justify-content: space-between;
}

/* 卡片容器宽度约束 (max-width: 800px 让单卡片不至于太宽) */
.agent-store-view__content .agent-card {
  max-width: 100%;
}

.agent-store-view__groups {
  display: flex;
  flex-direction: column;
  gap: 28px;
}

.agent-store-view__group {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.agent-store-view__group-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-primary);
  letter-spacing: 0.02em;
  padding-left: 4px;
}

.agent-store-view__group-icon {
  font-size: 1rem;
}

.agent-store-view__group-count {
  font-size: 0.75rem;
  color: var(--text-muted);
  background: var(--bg-subtle);
  padding: 1px 8px;
  border-radius: 10px;
  font-weight: 500;
  margin-left: auto;
}

.agent-store-view__grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 14px;
}

/* ====== Agent 卡片 ====== */
.agent-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 16px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  transition: all var(--transition-fast);
}

.agent-card:hover {
  border-color: var(--primary-400, #818cf8);
  box-shadow: 0 4px 12px rgba(99, 102, 241, 0.08);
  transform: translateY(-1px);
}

.agent-card--enabled {
  border-color: rgba(16, 185, 129, 0.3);
  background: linear-gradient(135deg, var(--bg-card) 0%, rgba(16, 185, 129, 0.03) 100%);
}

.agent-card__head {
  display: flex;
  align-items: flex-start;
  gap: 10px;
}

.agent-card__icon-wrap {
  width: 40px;
  height: 40px;
  border-radius: var(--radius-md);
  background: linear-gradient(135deg, var(--primary-50, #eef2ff), var(--primary-100, #e0e7ff));
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}

.agent-card__icon {
  font-size: 1.4rem;
  line-height: 1;
}

.agent-card__title-block {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.agent-card__label {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
  display: flex;
  align-items: center;
  gap: 6px;
  line-height: 1.3;
}

.agent-card__badge {
  font-size: 0.65rem;
  font-weight: 600;
  padding: 1px 5px;
  border-radius: 3px;
  background: var(--bg-subtle);
  color: var(--text-muted);
  letter-spacing: 0.04em;
}

.agent-card__badge--ext {
  background: #dbeafe;
  color: #1e40af;
}

.agent-card__name {
  font-size: 0.7rem;
  color: var(--text-muted);
  font-family: var(--font-mono, 'SF Mono', Menlo, Consolas, monospace);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* Toggle 开关 */
.agent-card__toggle {
  width: 36px;
  height: 20px;
  background: var(--bg-subtle);
  border: 1px solid var(--border-subtle);
  border-radius: 10px;
  position: relative;
  cursor: pointer;
  padding: 0;
  flex-shrink: 0;
  transition: all var(--transition-fast);
}

.agent-card__toggle-dot {
  position: absolute;
  top: 2px;
  left: 2px;
  width: 14px;
  height: 14px;
  background: var(--text-muted);
  border-radius: 50%;
  transition: all var(--transition-fast);
}

.agent-card__toggle--enabled {
  background: var(--success, #10b981);
  border-color: var(--success, #10b981);
}

.agent-card__toggle--enabled .agent-card__toggle-dot {
  left: 18px;
  background: white;
}

.agent-card__toggle:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

/* 描述 */
.agent-card__description {
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.55;
  flex: 1;
  margin: 0;
}

/* tags */
.agent-card__tags {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}

.agent-card__tag {
  font-size: 0.7rem;
  padding: 1px 6px;
  border-radius: 3px;
  background: var(--bg-subtle);
  color: var(--text-muted);
  font-weight: 500;
}

/* Footer: 状态 + 操作 */
.agent-card__footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding-top: 10px;
  border-top: 1px solid var(--border-subtle);
}

.agent-card__status {
  font-size: 0.75rem;
  color: var(--text-muted);
  font-weight: 500;
}

.agent-card__status--on {
  color: var(--success, #10b981);
  font-weight: 600;
}

.agent-card__action {
  padding: 4px 12px;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.78rem;
  font-weight: 500;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.agent-card__action:hover:not(:disabled) {
  border-color: var(--primary-500, #6366f1);
  color: var(--primary-600, #4f46e5);
  background: var(--bg-subtle);
}

.agent-card__action:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
</style>
