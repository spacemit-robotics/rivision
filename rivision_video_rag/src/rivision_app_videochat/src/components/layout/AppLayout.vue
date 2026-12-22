<script setup lang="ts">
import { ref, computed, onMounted, nextTick } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useChatStore } from '@/stores/chat'
import { useAgentsStore } from '@/stores/agents'
import { useTipsStore } from '@/stores/tips'
// ★ 2026-11-05: 摄像头单一真相源 (WS 推送后由它统一重拉)
import { useCameraStore } from '@/stores/camera'
import { useSmartTipSocket } from '@/composables/useSmartTipSocket'
import {
  AGENT_DEFS,
  RECENT_AGENT_DEFAULTS,
  groupByCategory,
  findAgentDef,
  filterAvailableAgents,
  type AgentDef,
} from '@/data/agents'
import { useRecentAgents } from '@/composables/useRecentAgents'
// P3-B: 智能提示 侧栏收件箱 + 顶部 toast
import SmartTipInbox from '@/components/notifications/SmartTipInbox.vue'
import SmartTipToast from '@/components/notifications/SmartTipToast.vue'
// ★ P0 FIX (2026-10-21): tip → chat 入口参数统一构造 (三入口共用)
import { buildTipChatRoute } from '@/utils/tipChat'

const route = useRoute()
const router = useRouter()
const chatStore = useChatStore()
const agentsStore = useAgentsStore()
const tipsStore = useTipsStore()
// ★ 2026-11-05: 摄像头 store (WS 推送 → reload → 所有视图收敛)
const cameraStore = useCameraStore()
const { recentAgents, trackUse } = useRecentAgents(RECENT_AGENT_DEFAULTS)

// P3-B: 全局挂载 WS 客户端 → 推送新 tip → tipsStore.add → SmartTipToast 弹窗 + SmartTipInbox 收件箱
//
// ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
//   同时订阅摄像头相关的两类 WS 事件:
//     - camera_list   : 摄像头集合变了 (增/删/改) ⇒ 重拉全表
//     - camera_status : 单个摄像头 online/offline ⇒ 只改那一条
//   ⇒ 摄像头是集群共享资源, 任意端新增后本端立即可见, 无需刷新页面.
useSmartTipSocket({
  onNewTip: (tip) => tipsStore.add(tip),
  onCameraListChanged: () => {
    void cameraStore.reload()
  },
  onCameraStatusChanged: (cameraId, status) => {
    cameraStore.applyStatus(cameraId, status)
  },
})

// P3-B: 处理 tip 跳转 (action_url) — 优先在 vue-router 内跳转, 否则 hard navigate
const onTipNavigate = (url: string) => {
  if (url.startsWith('/')) {
    router.push(url)
  } else {
    window.location.href = url
  }
}

// P3-B: 处理 tip 调起 chat (action_query) — 注入 preset query, ChatView watch 消费
// ★ P0 FIX (2026-10-21, bug #tip-query-not-consumed-when-on-chat):
//   原 dispatchEvent('smart-tip-chat') 是死代码, ChatView 完全没有监听.
//   改为直接注入 preset query, 由 ChatView 的 route.query watch 统一消费.
// ★ P0 FIX (2026-10-21, bug #llm-cannot-extract-alert-id-from-nl-query):
//   ctx (结构化 alert_id) 走 route state, 不走 URL; 见 utils/tipChat.ts.
const onTipChatTrigger = (tip: any) => {
  const route = buildTipChatRoute(tip)
  if (route) {
    router.push(route)
  }
}

// ★ 2026-10-16: "查看全部 N 个对话" 入口
//   当前路由 /chat 已是主页, 这里用 query 区分, 未来可做"全部对话"弹层
const onViewAllSessions = () => {
  router.push({ path: '/chat', query: { view: 'all-sessions' } })
}
// ★ P0 FIX (2026-10-16, bug #session-switch-silently-ignored):
//   流式中切换 session 时显示 loading, 给用户明确反馈, 防止误以为"无响应".
const messagesRefreshing = ref(false)
// ★ sidebar 摄像头范围选择器 (替代 ChatView composer 内的 CameraSelector)
import CameraPanelSidebar from '@/components/chat/CameraPanelSidebar.vue'

// 挂载时拉取后端 Agent 列表 (用于 N 计数 + enabled 状态)
onMounted(() => {
  agentsStore.loadAgents()
  chatStore.loadSessions()
  // ★ 2026-10-22: 一次请求恢复全部范围偏好 (摄像头 + 位置)
  //   原因: user_preferences 是稀疏行表, 未设置的键 per-key GET 会返回 404,
  //         而浏览器对任何 404 都打红色原生日志 (应用层无法抑制) → 污染控制台,
  //         长期会掩盖真正的 5xx 故障. list() 单个 200 即可覆盖所有键.
  chatStore.loadScopePrefs()
})

// ★ 2026-11-05: 后端 registry 是 Agent 可用性的**单一真相源**.
//
//   根因: 侧栏此前直接用 AGENT_DEFS (硬编码 17 条) 渲染, 与后端是否注册/启用完全脱钩.
//         线上 hub_app.toml 又把 8 个未实装 Agent 的 enabled 手工改成 true,
//         于是 UI 出现了"视频剪辑"等一点就报 backend unavailable 的死入口.
//
//   修法: registeredAgentNames 已经是从后端 /agents 拿到的 enabled=true 集合,
//         这里用它做**唯一**过滤依据 —— 后端没注册的, 前端一律不展示.
//
//   加载中/加载失败时 nameSet 为空 ⇒ 列表为空 (不显示死入口),
//   这比"先全显示再置灰"更安全: 用户不会点到必然失败的入口.
const registeredAgentNames = computed(() => {
  return new Set(agentsStore.agents.filter(a => a.enabled).map(a => a.name))
})

// 侧栏实际展示的 Agent 定义 (后端可用 ∩ 前端 UI 元数据)
const availableAgentDefs = computed(() =>
  filterAvailableAgents(AGENT_DEFS, registeredAgentNames.value)
)

// Agent 数量: 以后端实际可用数为准 (不再回退到前端硬编码的 17)
const agentCount = computed(() => availableAgentDefs.value.length)

// 侧栏智能体组: 默认显示 3 最近 (只保留后端已注册的)
const sidebarAgentDef = computed(() => {
  return recentAgents.value
    .map(name => findAgentDef(name))
    .filter((a): a is AgentDef => Boolean(a))
    .filter((a) => registeredAgentNames.value.has(a.name))
})

// 智能体组展开/收起 (不持久化, 默认收起)
const agentsExpanded = ref(false)
const agentSearchQuery = ref('')

// 🔍 按钮: 未展开则展开并 focus, 已展开则 focus 搜索框
const toggleAgentSearch = () => {
  if (!agentsExpanded.value) {
    agentsExpanded.value = true
  }
  nextTick(() => {
    document
      .querySelector<HTMLInputElement>('.app-sidebar__agent-search-input')
      ?.focus()
  })
}

// ⇅ 按钮: 切换展开/收起
const toggleAgentsExpanded = () => {
  agentsExpanded.value = !agentsExpanded.value
}

// 展开态过滤 (先按后端可用性收敛, 再按关键字过滤)
const filteredAgents = computed(() => {
  const q = agentSearchQuery.value.trim().toLowerCase()
  if (!q) return availableAgentDefs.value
  return availableAgentDefs.value.filter(
    a =>
      a.name.includes(q) ||
      a.label.toLowerCase().includes(q) ||
      a.description.toLowerCase().includes(q)
  )
})

// 展开态按 category 分组
const agentsByCategoryForExpanded = computed(() => groupByCategory(filteredAgents.value))

// 点击智能体 → 跳转到 /chat?agent=name, ChatView 解析后预填
const handleAgentClick = (agent: AgentDef) => {
  trackUse(agent.name) // 联动最近
  router.push({ path: '/chat', query: { agent: agent.name } })
}

// 点击历史会话 → 加载该 session 的所有消息
const handleSessionClick = async (id: string) => {
  if (id === chatStore.sessionId && messagesRefreshing.value === false) {
    // 点的是当前 session, 无需重载
    return
  }
  // ★ P0 FIX (2026-10-16, bug #session-switch-silently-ignored):
  //   之前: if (chatStore.isStreaming) return → 静默忽略, 用户以为没响应.
  //   现在: 给用户明确反馈 — 显示 "正在切换..." loading, 等待流结束后再切换.
  if (chatStore.isStreaming) {
    messagesRefreshing.value = true
    // 等待流结束 (最多 30s, 防止死等)
    const deadline = Date.now() + 30000
    while (chatStore.isStreaming && Date.now() < deadline) {
      await new Promise(r => setTimeout(r, 100))
    }
    messagesRefreshing.value = false
  }
  await chatStore.loadSession(id)
  // 路由跳到 /chat (确保在 /agents /settings 等页面也能切)
  if (route.path !== '/chat') {
    router.push('/chat')
  }
}

// ★ 最近对话: 重命名
const renamingSessionId = ref<string | null>(null)
const renamingName = ref('')

const startRename = (s: { id: string; name?: string | null }) => {
  renamingSessionId.value = s.id
  renamingName.value = s.name || ''
}

const confirmRename = async () => {
  if (!renamingSessionId.value) return
  const id = renamingSessionId.value
  renamingSessionId.value = null
  if (renamingName.value.trim()) {
    // 后端 UpdateSessionRequest 字段是 title (写入 metadata["title"])
    await chatStore.updateSession(id, { title: renamingName.value.trim() })
  }
}

const cancelRename = () => {
  renamingSessionId.value = null
  renamingName.value = ''
}

// ★ 最近对话: 删除
const deleteSession = async (id: string) => {
  if (!confirm(`确定删除该对话？`)) return
  await chatStore.deleteSession(id)
}

// 新建对话: 清空 sessionId + messages, 跳到 /chat
const handleNewChat = () => {
  if (chatStore.isStreaming) return
  chatStore.clearSession()
  if (route.path !== '/chat') router.push('/chat')
}

// 顶栏极简 icon 按钮 (v18: 🔍🌓)
const topbarIconButtons = [
  { icon: '🔍', title: '搜索' },
  { icon: '🌓', title: '主题' },
]

// 侧栏底部导航 (摄像头管理移到了设置 tab, 这里不再单独入口)
//
// ★ 2026-11-05: 移除「收藏」与「Agent 商店」两个入口.
//   - 「收藏」原本就没有绑定任何跳转 (action: 'favorites' 在模板里无对应处理),
//     点击是空操作, 属于遗留死入口;
//   - 「Agent 商店」是社区贡献的 Agent 启用管理入口, 当前产品形态不开放,
//     对普通用户是干扰项.
//   ⇒ 底部只保留「设置」.
const sidebarBottomItems = [
  { icon: '⚙', label: '设置', path: '/settings' },
]

// 格式化时间戳
const formatTime = (ts: number | string | Date) => {
  const d = new Date(ts)
  const diff = Date.now() - d.getTime()
  if (diff < 3600_000) return `${Math.max(1, Math.floor(diff / 60_000))}分`
  if (diff < 86400_000) return `${Math.floor(diff / 3600_000)}时`
  return '昨日'
}
</script>

<template>
  <div class="app-layout">
    <!-- ===== 左侧 v18 浅色侧边栏 ===== -->
    <aside class="app-sidebar">
      <!-- Logo + SPACEMIT -->
      <div class="app-sidebar__logo">
        <svg class="app-sidebar__logo-svg" viewBox="0 0 32 48" fill="none" aria-label="SPACEMIT">
          <path fill="#b0e237" d="m13.391 38.35-9.83-4.915a1.83 1.83 0 0 1-1.012-1.638V22.4a1.83 1.83 0 0 1 2.649-1.638l9.83 4.916a1.83 1.83 0 0 1 1.013 1.637v9.399a1.83 1.83 0 0 1-2.65 1.637"/>
          <path fill="#c0e767" d="m20.077 19.214 7.628-3.815a1.83 1.83 0 0 0 1.012-1.637V6.527a1.625 1.625 0 0 0-2.348-1.449L18.74 8.89a1.83 1.83 0 0 0-1.012 1.637v7.235a1.624 1.624 0 0 0 2.35 1.452"/>
          <path fill="#d0ee90" d="m19.715 28.464 4.131-2.065a1.83 1.83 0 0 0 1.012-1.637v-3.776a1.374 1.374 0 0 0-1.989-1.23l-4.13 2.066a1.83 1.83 0 0 0-1.012 1.637v3.774a1.374 1.374 0 0 0 1.988 1.231"/>
        </svg>
        <div class="app-sidebar__logo-text">
          <div class="app-sidebar__logo-brand">SPACEMIT</div>
          <div class="app-sidebar__logo-sub">进迭时空 · 视频智能</div>
        </div>
      </div>

      <!-- 新建对话按钮 (黑底) -->
      <button class="app-sidebar__new-btn" @click="handleNewChat">
        <span>✏️</span>
        <span>新建对话</span>
      </button>

      <!-- 最近对话 (默认展开, 无工具按钮) -->
      <div class="app-sidebar__group">
        <div class="app-sidebar__group-header">
          <span class="app-sidebar__group-title">最近对话</span>
          <!-- ★ 2026-10-16 (recent-chats-scroll): 当总数 > 4 时显示 "共 N 个" 计数 -->
          <span
            v-if="chatStore.sessions.length > 4"
            class="app-sidebar__group-count"
            :title="`共 ${chatStore.sessions.length} 个对话`"
          >{{ chatStore.sessions.length }}</span>
        </div>
        <!-- ★ 2026-10-16 (recent-chats-scroll): 用户要求收紧到 4 个
             截图诊断: 显示 6 个 + 智能提示 6 个 + 智能体 17 个 = 29 行 → 超出屏
             原则: 最近对话是主动操作, 智能提示是系统通知; 主动操作应紧凑
             之前: 280px 滚动容器 (4 个高度) 全量显示; 矛盾 — 容器装 4 个, 数据给 6+ 个
             现在: 硬截 4 个, 不滚动; 配合"查看全部 N 个"链接 (智能提示用同样模式)
             理由: 视频监控场景下, "今天最关心的 4 个对话" > "找到上周的对话";
             真要找历史的, 顶部"搜索"或"全部对话"页面解决, 侧栏只放高频. -->
        <div class="app-sidebar__items">
          <div
            v-for="s in chatStore.sessions.slice(0, 4)"
            :key="s.id"
            class="app-sidebar__item"
            :class="{
              'app-sidebar__item--active': chatStore.sessionId === s.id
            }"
            :title="`${s.name || '新对话'}\n${s.messages_count ?? 0} 条消息 · ${formatTime(s.updated_at)}`"
            @click="handleSessionClick(s.id)"
          >
            <span class="app-sidebar__item-icon">💬</span>
            <div class="app-sidebar__item-main">
              <!-- 重命名模式: 输入框 -->
              <input
                v-if="renamingSessionId === s.id"
                v-model="renamingName"
                class="app-sidebar__rename-input"
                @keyup.enter="confirmRename"
                @keyup.esc="cancelRename"
                @blur="confirmRename"
                @click.stop
                autofocus
              />
              <!-- 正常显示: 名称 -->
              <span v-else class="app-sidebar__item-name">{{ s.name || '新对话' }}</span>
              <span class="app-sidebar__item-sub">
                {{ s.messages_count ?? 0 }} 条消息 · {{ formatTime(s.updated_at) }}
              </span>
            </div>
            <!-- Hover 工具按钮 -->
            <div class="app-sidebar__item-tools" @click.stop>
              <!-- 重命名 -->
              <button
                v-if="renamingSessionId !== s.id"
                class="app-sidebar__item-tool-btn"
                title="重命名"
                @click="startRename(s)"
              >✏️</button>
              <!-- 删除 -->
              <button
                class="app-sidebar__item-tool-btn app-sidebar__item-tool-btn--danger"
                title="删除"
                @click="deleteSession(s.id)"
              >🗑️</button>
            </div>
          </div>
          <div
            v-if="chatStore.sessions.length === 0"
            class="app-sidebar__item app-sidebar__item--empty"
          >
            <span class="app-sidebar__item-name app-sidebar__item-name--muted">
              暂无对话
            </span>
          </div>
        </div>
        <!-- ★ 2026-10-16: 当总数 > 4 时显示 "查看全部 N 个对话" 入口 -->
        <div
          v-if="chatStore.sessions.length > 4"
          class="app-sidebar__more-link"
          @click="onViewAllSessions"
        >查看全部 {{ chatStore.sessions.length }} 个对话 →</div>
      </div>

      <!-- ★ P3-B (2026-10-16) 智能提示 (smart_tip 通用信息推送)
           位置: "最近对话" 与 "智能体" 之间, 极简版.
           客观依据: 智能提示是系统通知, 视觉权重应低于"最近对话" (用户主动操作).
           设计: 组件自带 header (🔔 + badge + 折叠按钮), 不再外层包 group header.
           行为: 紧急未读时自动展开, 默认折叠 2 条. -->
      <div class="app-sidebar__group app-sidebar__group--tips">
        <SmartTipInbox
          @navigate="onTipNavigate"
          @tip-click="onTipChatTrigger"
        />
      </div>

      <!-- ★ 核心: 智能体 (N) 组 -->
      <div class="app-sidebar__group app-sidebar__group--agents">
        <div class="app-sidebar__group-header">
          <span class="app-sidebar__group-title">智能体 ({{ agentCount }})</span>
          <div class="app-sidebar__group-tools">
            <button
              class="app-sidebar__group-tool"
              @click="toggleAgentSearch"
              title="搜索"
            >🔍</button>
            <button
              class="app-sidebar__group-tool"
              @click="toggleAgentsExpanded"
              title="展开/收起"
            >⇅</button>
          </div>
        </div>

        <!-- 搜索框 (展开后才显示) -->
        <div v-if="agentsExpanded" class="app-sidebar__agent-search">
          <span class="app-sidebar__agent-search-icon">🔍</span>
          <input
            v-model="agentSearchQuery"
            class="app-sidebar__agent-search-input"
            :placeholder="`搜索 ${agentCount} 个智能体...`"
          />
        </div>

        <!-- 默认显示 3 个最近 -->
        <div v-if="!agentsExpanded" class="app-sidebar__items">
          <div
            v-for="agent in sidebarAgentDef"
            :key="agent.name"
            class="app-sidebar__agent-item"
            @click="handleAgentClick(agent)"
          >
            <span class="app-sidebar__agent-icon">{{ agent.icon }}</span>
            <span class="app-sidebar__agent-name">{{ agent.label }}</span>
            <span class="app-sidebar__agent-tag app-sidebar__agent-tag--recent">最近</span>
          </div>
        </div>

        <!-- 展开态: 按 category 分组 -->
        <div v-else class="app-sidebar__items">
          <template
            v-for="[cat, agents] in agentsByCategoryForExpanded"
            :key="cat"
          >
            <div class="app-sidebar__agent-category">{{ cat }}</div>
            <div
              v-for="agent in agents"
              :key="agent.name"
              class="app-sidebar__agent-item"
              :title="agent.description"
              @click="handleAgentClick(agent)"
            >
              <span class="app-sidebar__agent-icon">{{ agent.icon }}</span>
              <span class="app-sidebar__agent-name">{{ agent.label }}</span>
              <span
                v-if="agent.official === false"
                class="app-sidebar__agent-tag app-sidebar__agent-tag--ext"
              >扩展</span>
            </div>
          </template>
        </div>
      </div>

      <!--
        ★ 摄像头范围选择器 (会话级上下文, 放在智能体之后, 底部导航之前)
        设计: 三态 collapsed/half/full, 与智能体组视觉对称
        状态: 直接绑定 chatStore.currentCameraIds (跨组件共享)
      -->
      <CameraPanelSidebar />

      <div class="app-sidebar__spacer"></div>

      <!-- 底部导航 -->
      <div class="app-sidebar__bottom">
        <button
          v-for="item in sidebarBottomItems"
          :key="item.label"
          class="app-sidebar__bottom-item"
          @click="router.push(item.path)"
        >
          <span>{{ item.icon }}</span>
          <span>{{ item.label }}</span>
        </button>
      </div>

      <!-- 用户区 -->
      <div class="app-sidebar__user">
        <div class="app-sidebar__user-avatar">A</div>
        <div class="app-sidebar__user-info">
          <div class="app-sidebar__user-name">Admin</div>
          <div class="app-sidebar__user-status">在线</div>
        </div>
      </div>
    </aside>

    <!-- ===== 右侧主区 ===== -->
    <div class="app-layout__main">
      <!-- 极简顶栏 -->
      <header class="app-topbar app-topbar--minimal">
        <div class="app-topbar__brand">
          <div class="app-topbar__brand-name">视频知识智能助手</div>
          <div class="app-topbar__brand-sub">v0.1 Beta</div>
        </div>
        <div class="app-topbar__spacer"></div>
        <button
          v-for="btn in topbarIconButtons"
          :key="btn.title"
          class="app-topbar__icon-btn"
          :title="btn.title"
        >{{ btn.icon }}</button>
      </header>

      <!-- 内容区 -->
      <main class="app-layout__content">
        <!--
          嵌套路由 child 渲染:
          必须是 <router-view />, 不能是 <slot />.
          之前用 <slot /> 导致 /chat /agents /settings 页面全部不渲染 (DOM 中 main 为空).
          vue-router 文档: "嵌套路由的 child component 必须在父 route 的 component 模板里通过 <router-view> 渲染."

          ★ 2026-10-26: 仅缓存 Chat 页.
          目的: 切到 /agents、/settings 再回来时, 输入框草稿与对话状态不丢
          (此前 <router-view /> 无缓存, 组件每次重建, inputText 归零).

          为什么 include 只放 Chat: 其它页面无"未提交草稿"需求, 缓存只会
          白占内存并让数据陈旧 (如 AgentStore 的启用状态).
          组件名取自文件名 ChatView.vue (script setup 的隐式 name).
        -->
        <router-view v-slot="{ Component }">
          <keep-alive :include="['ChatView']">
            <component :is="Component" />
          </keep-alive>
        </router-view>
      </main>
    </div>

    <!-- P3-B (2026-10-16) 全局智能提示 toast (Teleport 到 body, 不影响布局) -->
    <SmartTipToast />
  </div>
</template>

<style scoped>
/* ============================================================
   v18 极简浅色变量 (局部作用域, 不污染全局深色主题)
   ============================================================ */
.app-layout {
  --v18-bg-page: #ffffff;
  --v18-bg-sidebar: #fafafa;
  --v18-bg-card: #ffffff;
  --v18-bg-card-hover: #f5f5f5;
  --v18-bg-muted: #f5f5f5;
  --v18-bg-button-primary: #1a1a1a;
  --v18-bg-button-primary-text: #ffffff;
  --v18-text-primary: #1a1a1a;
  --v18-text-secondary: #4b5563;
  --v18-text-muted: #9ca3af;
  --v18-border-default: #e5e5e5;
  --v18-border-strong: #d4d4d4;
  --v18-border-divider: #ececec;
  --v18-cat-general: #3b82f6;
  --v18-cat-security: #ef4444;
  --v18-cat-retail: #8b5cf6;
  --v18-cat-industrial: #f59e0b;
  --v18-cat-home: #10b981;
  --v18-cat-media: #ec4899;

  display: flex;
  height: 100vh;
  background: var(--v18-bg-page);
  color: var(--v18-text-primary);
  font-size: 14px;
  line-height: 1.5;
  -webkit-font-smoothing: antialiased;
  overflow: hidden;
}

/* ============================================================
   侧栏 (280px, 浅灰)
   ============================================================ */
.app-sidebar {
  width: 280px;
  background: var(--v18-bg-sidebar);
  padding: 12px;
  display: flex;
  flex-direction: column;
  flex-shrink: 0;
  border-right: 1px solid var(--v18-border-divider);
  overflow-y: auto;
}

/* Logo */
.app-sidebar__logo {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 8px 12px;
}
.app-sidebar__logo-svg {
  width: 22px;
  height: 32px;
  flex-shrink: 0;
}
.app-sidebar__logo-text {
  display: flex;
  flex-direction: column;
  gap: 1px;
}
.app-sidebar__logo-brand {
  font-weight: 700;
  font-size: 14px;
  letter-spacing: 0.04em;
  color: var(--v18-text-primary);
}
.app-sidebar__logo-sub {
  font-size: 10px;
  color: var(--v18-text-secondary);
}

/* 新建对话 */
.app-sidebar__new-btn {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  padding: 8px 12px;
  background: var(--v18-bg-button-primary);
  color: var(--v18-bg-button-primary-text);
  border: none;
  border-radius: 8px;
  font-size: 13px;
  font-weight: 600;
  margin-bottom: 16px;
  cursor: pointer;
  transition: opacity 0.15s;
}
.app-sidebar__new-btn:hover {
  opacity: 0.85;
}

/* 分组通用 */
.app-sidebar__group {
  display: flex;
  flex-direction: column;
  gap: 2px;
  margin-bottom: 14px;
}
.app-sidebar__group-header {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 8px 4px;
}
.app-sidebar__group-title {
  font-size: 11px;
  color: var(--v18-text-muted);
  font-weight: 600;
  letter-spacing: 0.04em;
  flex: 1;
}
.app-sidebar__group-tools {
  display: flex;
  gap: 2px;
}
.app-sidebar__group-tool {
  width: 22px;
  height: 22px;
  background: transparent;
  border: none;
  color: var(--v18-text-muted);
  border-radius: 4px;
  display: flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  font-size: 12px;
  transition: background 0.15s;
}
.app-sidebar__group-tool:hover {
  background: var(--v18-bg-muted);
  color: var(--v18-text-primary);
}
.app-sidebar__items {
  display: flex;
  flex-direction: column;
  gap: 1px;
}

/* 最近对话 */
.app-sidebar__item {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 6px 10px;
  border-radius: 6px;
  color: var(--v18-text-primary);
  font-size: 13px;
  cursor: pointer;
}
.app-sidebar__item:hover {
  background: var(--v18-bg-muted);
}
.app-sidebar__item--active {
  background: var(--v18-bg-muted);
  font-weight: 500;
  color: var(--v18-text-primary, #111);
}
.app-sidebar__item--active .app-sidebar__item-icon {
  filter: hue-rotate(0deg);
}

/* ★ 2026-10-16 (recent-chats-scroll): 局部滚动容器
   - max-height: 280px ≈ 4 个 .app-sidebar__item 高度 (70px × 4)
   - 少于 4 个: 容器自然高度 (无滚动条)
   - 多于 4 个: 出现局部滚动条, 不影响其他 nav 项的位置
   - 2026-10-16 update: 硬截 4 个, 不再滚动 (用户偏好"能 1 屏看完")
*/
/* 保留样式以备后用 (智能体可展开处可能复用) */
.app-sidebar__items--scrollable {
  max-height: 280px;
  overflow-y: auto;
  scrollbar-width: thin;
  scrollbar-color: rgba(0, 0, 0, 0.18) transparent;
  scrollbar-gutter: stable;
}
.app-sidebar__items--scrollable::-webkit-scrollbar {
  width: 4px;
}
.app-sidebar__items--scrollable::-webkit-scrollbar-track {
  background: transparent;
}
.app-sidebar__items--scrollable::-webkit-scrollbar-thumb {
  background: rgba(0, 0, 0, 0.18);
  border-radius: 2px;
}
.app-sidebar__items--scrollable::-webkit-scrollbar-thumb:hover {
  background: rgba(0, 0, 0, 0.32);
}
.app-sidebar__items--scrollable {
  padding-right: 2px;
}

/* ★ 2026-10-16: "查看全部 N 个对话" 链接
   - 比 group header 小 1px (10px vs 11px)
   - 缩进与 item 对齐 (12px)
   - 颜色: var(--primary) 与 group 标题呼应
   - hover: 下划线 + 浅底色 */
.app-sidebar__more-link {
  font-size: 11px;
  color: var(--v18-text-muted);
  padding: 6px 12px 8px;
  cursor: pointer;
  text-align: left;
  transition: color 0.15s, background 0.15s;
  border-radius: 0 0 var(--v18-radius-sm, 6px) var(--v18-radius-sm, 6px);
}
.app-sidebar__more-link:hover {
  color: var(--primary);
  background: var(--v18-bg-hover, rgba(0, 0, 0, 0.04));
  text-decoration: underline;
}

/* ★ 2026-10-16 (recent-chats-scroll): 标题旁的计数 badge
   仅当 > 4 时显示, 让用户知道有更多历史 */
.app-sidebar__group-count {
  font-size: 11px;
  color: var(--v18-text-muted);
  background: var(--v18-bg-muted);
  padding: 1px 6px;
  border-radius: 8px;
  margin-left: auto;
  font-weight: 500;
  flex-shrink: 0;
}
.app-sidebar__item-icon {
  font-size: 13px;
  color: var(--v18-text-secondary);
  flex-shrink: 0;
}
.app-sidebar__item-name {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  display: block;            /* 主标题单独一行, 在 main 内 */
}
.app-sidebar__item-name--muted {
  color: var(--v18-text-muted);
  text-align: center;
  display: block;
  flex: 0;
}

/* ★ 最近对话: Hover 工具按钮 */
.app-sidebar__item-tools {
  display: none;
  gap: 2px;
  flex-shrink: 0;
}
.app-sidebar__item:hover .app-sidebar__item-tools {
  display: flex;
}
.app-sidebar__item-tool-btn {
  width: 22px;
  height: 22px;
  background: transparent;
  border: none;
  border-radius: 4px;
  cursor: pointer;
  font-size: 11px;
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--v18-text-muted);
  transition: background 0.15s, color 0.15s;
}
.app-sidebar__item-tool-btn:hover {
  background: var(--v18-bg-muted);
  color: var(--v18-text-primary);
}
.app-sidebar__item-tool-btn--danger:hover {
  background: #fee2e2;
  color: #dc2626;
}

/* ★ 最近对话: 重命名输入框 */
.app-sidebar__rename-input {
  flex: 1;
  min-width: 0;
  padding: 2px 6px;
  font-size: 13px;
  border: 1px solid var(--v18-border-color, #d1d5db);
  border-radius: 4px;
  background: var(--v18-bg-primary);
  color: var(--v18-text-primary);
  outline: none;
}
.app-sidebar__rename-input:focus {
  border-color: var(--v18-accent-color, #3b82f6);
}

/* 主区域: 主标题 + 副标题 (消息数 · 时间) */
.app-sidebar__item-main {
  flex: 1;
  min-width: 0;              /* 关键: 配合 ellipsis 生效 */
  display: flex;
  flex-direction: column;
  gap: 2px;
  line-height: 1.3;
}
.app-sidebar__item-sub {
  font-size: 10.5px;
  color: var(--v18-text-muted);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  display: block;
}

/* 智能体项 */
.app-sidebar__agent-item {
  padding: 5px 10px;
  font-size: 12px;
  color: var(--v18-text-secondary);
  border-radius: 5px;
  cursor: pointer;
  display: flex;
  align-items: center;
  gap: 8px;
  position: relative;
  transition: background 0.15s;
}
.app-sidebar__agent-item:hover {
  background: var(--v18-bg-muted);
  color: var(--v18-text-primary);
}
.app-sidebar__agent-item--disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.app-sidebar__agent-icon {
  font-size: 12px;
  flex-shrink: 0;
}
.app-sidebar__agent-name {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.app-sidebar__agent-tag {
  font-size: 9px;
  padding: 1px 5px;
  border-radius: 3px;
  background: var(--v18-bg-muted);
  color: var(--v18-text-muted);
  font-weight: 600;
  flex-shrink: 0;
}
.app-sidebar__agent-tag--recent {
  background: #fef3c7;
  color: #a16207;
}
.app-sidebar__agent-tag--ext {
  background: #dbeafe;
  color: #1e40af;
}

/* 搜索框 */
.app-sidebar__agent-search {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 4px 8px;
  margin: 4px 0 6px;
  background: var(--v18-bg-card);
  border: 1px solid var(--v18-border-default);
  border-radius: 6px;
}
.app-sidebar__agent-search:focus-within {
  border-color: var(--v18-text-primary);
}
.app-sidebar__agent-search-icon {
  font-size: 11px;
  color: var(--v18-text-muted);
}
.app-sidebar__agent-search-input {
  flex: 1;
  background: none;
  border: none;
  outline: none;
  font-size: 12px;
  color: var(--v18-text-primary);
  padding: 3px 0;
  min-width: 0;
}
.app-sidebar__agent-search-input::placeholder {
  color: var(--v18-text-muted);
}

/* 类别分隔 */
.app-sidebar__agent-category {
  font-size: 10px;
  color: var(--v18-text-muted);
  padding: 8px 10px 2px;
  font-weight: 600;
  letter-spacing: 0.04em;
}

/* 底部 */
.app-sidebar__spacer {
  flex: 1;
}
.app-sidebar__bottom {
  border-top: 1px solid var(--v18-border-divider);
  padding-top: 10px;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.app-sidebar__bottom-item {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 6px 10px;
  border-radius: 6px;
  font-size: 13px;
  cursor: pointer;
  background: transparent;
  border: none;
  width: 100%;
  text-align: left;
  color: var(--v18-text-primary);
  transition: background 0.15s;
}
.app-sidebar__bottom-item:hover {
  background: var(--v18-bg-muted);
}

/* 用户区 */
.app-sidebar__user {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 10px;
  border-radius: 6px;
  cursor: pointer;
  margin-top: 4px;
}
.app-sidebar__user-avatar {
  width: 26px;
  height: 26px;
  border-radius: 50%;
  background: linear-gradient(135deg, #6366f1, #8b5cf6);
  color: white;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 11px;
  font-weight: 600;
  flex-shrink: 0;
}
.app-sidebar__user-info {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-width: 0;
}
.app-sidebar__user-name {
  font-size: 12px;
  font-weight: 600;
  color: var(--v18-text-primary);
}
.app-sidebar__user-status {
  font-size: 10px;
  color: var(--v18-text-muted);
}

/* ============================================================
   主区
   ============================================================ */
.app-layout__main {
  flex: 1;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  background: var(--v18-bg-page);
  min-width: 0;
}
.app-layout__content {
  flex: 1;
  min-height: 0;
  overflow: hidden;
  display: flex;
}

/* ============================================================
   极简顶栏 (48px)
   ============================================================ */
.app-topbar {
  display: flex;
  align-items: center;
  padding: 0 16px;
  height: 48px;
  border-bottom: 1px solid var(--v18-border-divider);
  flex-shrink: 0;
  background: var(--v18-bg-page);
}
.app-topbar__brand {
  display: flex;
  align-items: center;
  gap: 8px;
}
.app-topbar__brand-name {
  font-size: 15px;
  font-weight: 700;
  color: var(--v18-text-primary);
}
.app-topbar__brand-sub {
  font-size: 11px;
  color: var(--v18-text-muted);
  padding: 2px 8px;
  background: var(--v18-bg-muted);
  border-radius: 4px;
  font-weight: 500;
}
.app-topbar__spacer {
  flex: 1;
}
.app-topbar__icon-btn {
  width: 32px;
  height: 32px;
  background: transparent;
  border: none;
  color: var(--v18-text-secondary);
  cursor: pointer;
  border-radius: 6px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 14px;
  transition: background 0.15s;
}
.app-topbar__icon-btn:hover {
  background: var(--v18-bg-muted);
}
</style>
