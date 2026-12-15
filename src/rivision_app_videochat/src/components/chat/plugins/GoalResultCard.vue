<script setup lang="ts">
/**
 * GoalResultCard - 目标编译结果卡片 (价值层的入口)
 *
 * ═══════════════════════════════════════════════════════════════════════════
 * 2026-11-02 新增. 修复 bug #goal-result-not-rendered.
 * ═══════════════════════════════════════════════════════════════════════════
 *
 * 【问题】实测 (浏览器端 e2e, 2026-11-02):
 *   用户在聊天框说"巡查一下东门昨天有没有异常" ⇒ 后端 Goal Agent
 *   产出 goal_result 事件 + 文本"已开始执行「夜间巡查」(任务 task-xxx)".
 *   但前端 **没有 goal_result 的 handler** ⇒ 落到 UnknownPlugin ⇒
 *   界面显示 "goal_result (此类型暂未注册渲染组件)".
 *
 *   后果: 用户只看到一句文本, 看不到:
 *     - 匹配到哪个流程 (recipe) / 匹配置信度
 *     - 流程的人机分工 (SOP: 谁做哪一步)
 *     - 任务 id (用于跟踪)
 *     - 缺什么输入 (status=needs_input 时)
 *     - 有哪些候选流程 (alternatives)
 *
 *   ⇒ "说句话实现目标" 的第一步 (意图 → 流程) 在 UI 上是**黑盒**.
 *
 * 【为什么不能复用 DataCard (通用卡片)]
 *   DataCard 按 payload 形状**运行时识别**, 对
 *   {goal_id, status, confidence, recipe{...}, sop_preview{...}} 这种
 *   嵌套结构只能渲染成扁平的键值表, 丢掉:
 *     - SOP 步骤的顺序/责任人/话术 (sop_preview.steps 是有序数组)
 *     - status 的语义 (ready / needs_input / ambiguous / no_match 差别巨大)
 *     - alternatives 的候选对比
 *   ⇒ 必须专用组件.
 *
 * 【后端 payload 契约】(hub internal/agent/agents/goal/goal.go: goalResultPayload)
 *   {
 *     goal_id: string,
 *     status: 'ready'|'needs_input'|'ambiguous'|'no_match',
 *     confidence: number,
 *     missing: string[],
 *     recipe?: {id, slug, name, version, summary},
 *     task_id?: string,
 *     sop_preview?: {summary, prereq[], roles[], steps[]},
 *     alternatives: [{recipe_id, recipe_name, score, reason}]
 *   }
 */
import { computed, ref, watch, nextTick, onMounted, onUnmounted } from 'vue'
import Tag from '@/components/ui/Tag.vue'
import { listApprovals, decideApproval, type Approval } from '@/api/approvals'

interface Props {
  /** 透传 plugin 对象 (PluginRenderer 约定) */
  plugin?: any
}

const props = defineProps<Props>()

/**
 * 兼容两种取数路径.
 *
 * ★ 为什么两种都要支持:
 *   PluginRenderer 传的是 plugin 对象 (含 .data),
 *   但历史上也有组件直接吃扁平 payload.
 *   ⇒ 先认 .data, 再退回自身.
 */
const payload = computed<any>(() => props.plugin?.data ?? props.plugin ?? {})

const goalId = computed(() => payload.value.goal_id || '')
const status = computed(() => payload.value.status || '')
const confidence = computed(() => payload.value.confidence as number | undefined)
const recipe = computed<any>(() => payload.value.recipe || null)
const taskId = computed(() => payload.value.task_id || '')
const missing = computed<string[]>(() => payload.value.missing || [])
const alternatives = computed<any[]>(() => payload.value.alternatives || [])
const sop = computed<any>(() => payload.value.sop_preview || null)

type TagType = 'default' | 'primary' | 'success' | 'warning' | 'danger' | 'info'

/**
 * status → 中文标签 + 颜色.
 *
 * ★ 为什么要区分这 4 种状态:
 *   ready       = 意图明确, 已建任务 → 用户只需等待
 *   needs_input = 缺关键输入 → 用户**必须**补, 否则任务跑不动
 *   ambiguous   = 有多个候选 → 用户**必须**选
 *   no_match    = 没有匹配的流程 → 用户需要换个说法 / 走别的路径
 *
 *   ⇒ 4 种状态对用户的**下一步动作**完全不同, 不能都渲染成"已执行".
 */
const STATUS_META: Record<string, { label: string; type: TagType; hint: string }> = {
  ready: { label: '已匹配流程', type: 'success', hint: '任务已创建, 执行中如需人工确认会提示你' },
  needs_input: { label: '需要补充信息', type: 'warning', hint: '补齐以下信息后才能执行' },
  ambiguous: { label: '有多个候选', type: 'info', hint: '请选择要执行的流程' },
  no_match: { label: '未找到匹配流程', type: 'danger', hint: '可以换个说法, 或先创建对应流程' },
}

const statusMeta = computed(() => STATUS_META[status.value] || { label: status.value || '未知', type: 'default' as TagType, hint: '' })

/**
 * 置信度格式化.
 *
 * ★ 2026-11-02 修正 (bug #goal-confidence-unnormalized):
 *   原实现 `(confidence * 10).toFixed(0) + '/10'` 假设后端返回 0-1 的**比例**,
 *   但后端实际返回的是**原始加权命中分** (实测 7.5) ⇒ 渲染成 "75/10".
 *
 *   后端已改为归一化到 [0,1] (见 goal_compiler.go 的 normalizeConfidence),
 *   这里按百分比渲染.
 *
 * ★ 为什么加一道**防御性钳制**:
 *   置信度是**对外的信任信号**. 若后端再出现越界值 (比如回归),
 *   前端应当**降级显示**而不是渲染出 "7500%" 这种荒唐数字.
 *   ⇒ 钳到 [0, 100].
 */
function formatConfidence(c: number): string {
  if (typeof c !== 'number' || Number.isNaN(c)) return '-'
  // 兼容: 若后端仍在返回 0-1 的比例, 直接当百分比用.
  const pct = Math.round(Math.max(0, Math.min(1, c)) * 100)
  return `${pct}%`
}

/**
 * owner_role (机器角色 id) → 中文名.
 *
 * ★ 为什么需要映射:
 *   后端 Recipe 的 owner_role 是**角色 id** (如 "store_manager"),
 *   直接显示给用户是英文机器标识 —— 本项目目标用户是"普通人".
 *
 * ★ 未知角色**原样透出**而不是隐藏:
 *   隐藏会让用户以为这个步骤"没人负责" (错误解读);
 *   原样显示至少是可搜索的 id, 便于运维排查.
 */
const ROLE_ZH: Record<string, string> = {
  store_manager: '店长',
  sales_rep: '销售',
  security_officer: '安保员',
  security_guard: '保安',
  inspector: '巡检员',
  supervisor: '主管',
  operator: '操作员',
  technician: '技术员',
  manager: '经理',
  admin: '管理员',
  night_guard: '夜班保安',
}

function roleLabel(role: string): string {
  if (!role) return ''
  return ROLE_ZH[role] ?? role
}

// ──────────────────── HITL 审批 ────────────────────
//
// ★ 为什么这张卡要内嵌审批:
//
//   价值层的目标是"说句话实现目标, 给出操作流程, 人在回路审批".
//   其中"人在回路审批"要求**审批入口与目标上下文同屏** ——
//   用户不必切页面、不必去查任务 id 就能确认.
//
//   后端链路 (已线上验证, 2026-11-02):
//     StepHuman 挂起 → TaskApproval(pending) → /orch/approvals/:id/decide
//     → 后端自动 resume 任务 → 终态 → Deliverer 投递.
//
//   ⇒ 前端只需提交决定, 不需手动 resume.

const approvals = ref<Approval[]>([])
const loadingApprovals = ref(false)
const deciding = ref<string>('')
const decideError = ref('')

/** 拉取该任务下的待审批. */
async function loadApprovals() {
  if (!taskId.value) return
  loadingApprovals.value = true
  try {
    const all = await listApprovals('pending')
    approvals.value = all.filter(a => a.task_id === taskId.value)
  } catch (e) {
    // 拉取失败不阻塞卡片渲染 (审批是增强, 不是必需).
    console.warn('[GoalResultCard] 拉取审批失败:', e)
  } finally {
    loadingApprovals.value = false
  }
}

/**
 * ★ 2026-11-02 修正 (bug #approval-card-never-polls):
 *
 *   原实现把"首次加载"和"轮询刷新"合并成一个 syncApprovals(),
 *   且开头有 `if (taskId.value === lastTaskId) return`.
 *
 *   ⇒ taskId 从挂载起就不再变化 ⇒ **每次轮询都在第一行 return**
 *   ⇒ 轮询完全失效.
 *
 *   ⇒ 后果 (浏览器实测, 2026-11-02):
 *     goal_result 事件在任务**刚创建**时就发出 (审批此刻还不存在),
 *     卡片首屏拉一次 ⇒ 空 ⇒ 显示"暂无待审批项";
 *     随后 StepHuman 在 ~90s 后挂起产生了审批,
 *     但轮询因为上面的 early-return 从未真正再拉过
 *     ⇒ **用户永远看不到审批按钮**, "人在回路"彻底断链.
 *
 *   ⇒ 修复: 把两者分开.
 *     - loadApprovals(): 无条件重新拉取 (轮询用).
 *     - syncApprovals(): 只在 taskId **变化**时触发一次加载 (避免重复).
 *   轮询直接调 loadApprovals(), 不再经过 syncApprovals 的 early-return.
 */

/** 提交审批决定 (后端会自动恢复任务). */
async function decide(appr: Approval, decision: 'approve' | 'reject') {
  deciding.value = appr.id
  decideError.value = ''
  try {
    await decideApproval(appr.id, decision, decision === 'approve' ? '确认执行' : '拒绝执行')
    // 决策成功 ⇒ 本地状态立即更新 (后端已落库).
    appr.status = decision === 'approve' ? 'approved' : 'rejected'
    appr.decided_at = Math.floor(Date.now() / 1000)
  } catch (e: any) {
    decideError.value = e?.message || String(e)
  } finally {
    deciding.value = ''
  }
}

// ★ 何时拉审批:
//   1) 挂载时 (页面刷新后审批仍在 pending, 必须能捞回来);
//   2) taskId 变化时 (新任务).
//
// ★ 注意: syncApprovals 只负责"taskId 变化时触发一次",
//   **不能**用它做轮询 (它有 early-return, 见上方 bug 说明).
let lastTaskId = ''
async function syncApprovals() {
  if (taskId.value === lastTaskId) return
  lastTaskId = taskId.value
  await loadApprovals()
}

void (async () => {
  await syncApprovals()
})()

// 轮询: 任务执行中可能**稍后**才产生审批 (StepHuman 在第 3 步).
//
// ★ 为什么需要轮询而不是只拉一次:
//   goal_result 事件在**任务刚创建时**就发出了, 而 StepHuman 挂起
//   发生在若干步骤之后 (实测 s1 12s + s2 75s).
//   ⇒ 卡片首次渲染时审批还不存在, 必须持续观察.
//
// ★ 为什么轮询 5s 而不是更短:
//   后端步骤本身耗时以秒计, 5s 足够; 再短只是浪费请求.
const pollTimer = ref<number | null>(null)
function startPolling() {
  if (pollTimer.value !== null) return
  pollTimer.value = window.setInterval(async () => {
    // ★ 直接调 loadApprovals (无条件重新拉取), **不**调 syncApprovals.
    //   syncApprovals 有 `taskId === lastTaskId → return` 的 early-return,
    //   轮询走它等于**每次都在第一行返回** ⇒ 轮询彻底失效
    //   (bug #approval-card-never-polls, 2026-11-02 浏览器实测).
    await loadApprovals()
  }, 5000)
}
function stopPolling() {
  if (pollTimer.value !== null) {
    window.clearInterval(pollTimer.value)
    pollTimer.value = null
  }
}

// 有待审批 ⇒ 停止轮询 (已拿到, 无需再观察).
//
// ★ 2026-11-02 修正: 审批被处理完 (pending 数归零) 后**要恢复轮询**.
//
//	原因: 一个 Recipe 可能有**多个**人工确认点 (如 r-patrol 的 s3 确认后,
//	后续步骤还可能再挂起一次). 若审批一出现就把轮询永久停掉,
//	第二个审批点就再也看不见了 ⇒ "人在回路"只对第一个断点有效.
//
//	⇒ 状态机: pending>0 ⇒ 停 (省请求); pending==0 ⇒ 恢复 (防漏).
//
//	★ 为什么不在"decided"时也停:
//	  任务可能还有后续确认点, 停了就会漏.
const isMounted = ref(true)
watch(
  () => approvals.value.filter(a => a.status === 'pending').length,
  (n) => {
    if (n > 0) {
      stopPolling()
    } else if (isMounted.value) {
      // 已处理完 ⇒ 恢复观察 (可能是下一个确认点).
      startPolling()
    }
  },
)

// ──────────────────── 自动滚动到审批卡片 ────────────────────
//
// ★ 为什么需要 (bug #approval-button-unreachable, 2026-11-02 浏览器实测):
//
//	审批按钮渲染在**消息流**里, 而消息流是一个独立的滚动容器
//	(.chat-view__scroll, overflow-y:auto). 聊天区高度有限,
//	最后一条消息的底部常被**输入框 (composer)** 遮挡.
//
//	实测: 点击 "确认通过" 时浏览器报
//	  "Click target intercepted by non-interactive text element:
//	   <div class=cb__res-row> (📹 东门A · 东门 ×)"
//	⇒ 摄像头 chip 行正好压住按钮 ⇒ **人点不到审批按钮**.
//
//	⇒ 修复: 一旦发现有待审批项, 把审批区域滚动到可视区中央.
//
//	★ 为什么用 scrollIntoView 而不是改 z-index:
//	  遮挡的根因是**布局重叠**(输入框是 flow 里的大块元素,
//	  消息流的底部被它吃掉), 不是层叠顺序问题.
//	  改 z-index 只会让输入框"盖住"或"被盖住", 不改变元素位置
//	  ⇒ 点击依然落在错误元素上.
//
//	★ 为什么用 block:'center' 而不是 'nearest':
//	  'nearest' 在元素已部分可见时可能**不滚动**, 用户仍然点不全.
const cardRef = ref<HTMLElement | null>(null)
const approvalEl = ref<HTMLElement | null>(null)

function scrollToApproval() {
  const el = approvalEl.value
  if (!el || typeof el.scrollIntoView !== 'function') return
  try {
    el.scrollIntoView({ block: 'center', behavior: 'smooth' })
  } catch {
    // 老浏览器不支持 behavior 选项 ⇒ 退回默认.
    el.scrollIntoView({ block: 'center' })
  }
}

// 新审批出现 ⇒ 滚过去 (这是"人在回路"能否落地的关键).
watch(
  () => approvals.value.filter(a => a.status === 'pending').length,
  (n, old) => {
    if (n > 0 && old === 0) {
      // 等 DOM 更新后再滚.
      nextTick(() => scrollToApproval())
    }
  },
)

onMounted(() => {
  isMounted.value = true
  startPolling()
})
onUnmounted(() => {
  // ★ 卸载后禁止再启动轮询 (否则 unmounted 后 setInterval 复活 ⇒ 内存泄漏).
  isMounted.value = false
  stopPolling()
})
</script>

<template>
  <div class="goal-card">
    <!-- Header -->
    <div class="goal-card__header">
      <h3 class="goal-card__title">🎯 目标执行</h3>
      <Tag :type="statusMeta.type" size="small">{{ statusMeta.label }}</Tag>
    </div>

    <p v-if="statusMeta.hint" class="goal-card__hint">{{ statusMeta.hint }}</p>

    <!-- 目标 id / 置信度 -->
    <div class="goal-card__meta">
      <span v-if="goalId" class="goal-card__chip">目标 {{ goalId }}</span>
      <span v-if="confidence !== undefined" class="goal-card__chip">
        置信度 {{ formatConfidence(confidence) }}
      </span>
      <span v-if="taskId" class="goal-card__chip goal-card__chip--task">任务 {{ taskId }}</span>
    </div>

    <!-- 匹配到的流程 -->
    <div v-if="recipe" class="goal-card__section">
      <div class="goal-card__section-title">已匹配流程</div>
      <div class="goal-card__recipe">
        <span class="goal-card__recipe-name">{{ recipe.name }}</span>
        <Tag v-if="recipe.version" type="default" size="small">v{{ recipe.version }}</Tag>
      </div>
      <p v-if="recipe.summary" class="goal-card__recipe-summary">{{ recipe.summary }}</p>
    </div>

    <!-- 缺失输入 -->
    <div v-if="missing.length > 0" class="goal-card__section">
      <div class="goal-card__section-title">需要补充</div>
      <div class="goal-card__tags">
        <Tag v-for="(m, i) in missing" :key="i" type="warning" size="small">{{ m }}</Tag>
      </div>
    </div>

    <!-- SOP 操作流程 -->
    <div v-if="sop && Array.isArray(sop.steps) && sop.steps.length > 0" class="goal-card__section">
      <div class="goal-card__section-title">操作流程</div>

      <p v-if="sop.summary" class="goal-card__sop-summary">{{ sop.summary }}</p>

      <ol class="goal-card__sop">
        <li v-for="(st, i) in sop.steps" :key="i" class="goal-card__sop-item">
          <div class="goal-card__sop-head">
            <span class="goal-card__sop-no">{{ st.no ?? i + 1 }}</span>
            <span class="goal-card__sop-title">{{ st.title }}</span>
            <Tag v-if="st.owner_role" type="info" size="small">{{ roleLabel(st.owner_role) }}</Tag>
            <span v-if="st.duration_s" class="goal-card__sop-dur">{{ st.duration_s }}s</span>
          </div>
          <p v-if="st.detail" class="goal-card__sop-detail">{{ st.detail }}</p>
          <p v-if="st.talk_track" class="goal-card__sop-talk">💬 {{ st.talk_track }}</p>
        </li>
      </ol>

      <div v-if="Array.isArray(sop.prereq) && sop.prereq.length > 0" class="goal-card__prereq">
        <span class="goal-card__prereq-label">前置条件</span>
        <Tag v-for="(p, i) in sop.prereq" :key="i" type="default" size="small">{{ p }}</Tag>
      </div>

      <div v-if="Array.isArray(sop.checklist) && sop.checklist.length > 0" class="goal-card__prereq">
        <span class="goal-card__prereq-label">收尾检查</span>
        <Tag v-for="(c, i) in sop.checklist" :key="i" type="success" size="small">{{ c }}</Tag>
      </div>

      <p v-if="sop.escalation" class="goal-card__escalation">⚠️ 升级条件：{{ sop.escalation }}</p>
    </div>

    <!-- HITL 审批 (人在回路) -->
    <div v-if="taskId" ref="approvalEl" class="goal-card__section goal-card__section--approval">
      <div class="goal-card__section-title">人工确认</div>

      <div v-if="loadingApprovals" class="goal-card__approval-empty">检查审批中…</div>

      <div v-else-if="approvals.length === 0" class="goal-card__approval-empty">
        暂无待审批项 (任务执行中需要确认时会出现在这里)
      </div>

      <div v-else class="goal-card__approvals">
        <div
          v-for="appr in approvals"
          :key="appr.id"
          class="goal-card__approval"
          :class="{ 'goal-card__approval--done': appr.status !== 'pending' }"
        >
          <div class="goal-card__approval-head">
            <span class="goal-card__approval-prompt">{{ appr.prompt || '需要人工确认' }}</span>
            <Tag
              :type="appr.status === 'approved' ? 'success' : appr.status === 'rejected' ? 'danger' : 'warning'"
              size="small"
            >
              {{
                appr.status === 'approved'
                  ? '已通过'
                  : appr.status === 'rejected'
                    ? '已拒绝'
                    : '待确认'
              }}
            </Tag>
          </div>

          <div v-if="appr.status === 'pending'" class="goal-card__approval-actions">
            <button
              class="goal-card__btn goal-card__btn--approve"
              :disabled="deciding === appr.id"
              @click="decide(appr, 'approve')"
            >
              {{ deciding === appr.id ? '提交中…' : '✓ 确认通过' }}
            </button>
            <button
              class="goal-card__btn goal-card__btn--reject"
              :disabled="deciding === appr.id"
              @click="decide(appr, 'reject')"
            >
              ✕ 拒绝
            </button>
          </div>

          <div v-else class="goal-card__approval-done">
            已于 {{ new Date(appr.decided_at * 1000).toLocaleString('zh-CN') }} 处理
          </div>
        </div>
      </div>

      <p v-if="decideError" class="goal-card__error">{{ decideError }}</p>
    </div>

    <!-- 候选流程 -->
    <div v-if="alternatives.length > 0" class="goal-card__section">
      <div class="goal-card__section-title">其他候选</div>
      <div class="goal-card__alts">
        <div v-for="(alt, i) in alternatives" :key="i" class="goal-card__alt">
          <span class="goal-card__alt-name">{{ alt.recipe_name }}</span>
          <span class="goal-card__alt-score">{{ formatConfidence(alt.score) }}</span>
          <span v-if="alt.reason" class="goal-card__alt-reason">{{ alt.reason }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.goal-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.goal-card__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 10px 14px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}

.goal-card__title {
  font-size: 0.92rem;
  font-weight: 600;
  color: var(--text-primary);
  margin: 0;
}

.goal-card__hint {
  margin: 0;
  padding: 8px 14px 0;
  font-size: 0.78rem;
  color: var(--text-muted);
}

.goal-card__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  padding: 8px 14px 0;
}

.goal-card__chip {
  font-size: 0.72rem;
  color: var(--text-muted);
  background: var(--bg-primary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  padding: 2px 7px;
}

.goal-card__chip--task {
  color: var(--primary-500);
  border-color: var(--primary-500);
}

.goal-card__section {
  padding: 10px 14px 0;
}

.goal-card__section--approval {
  padding-bottom: 12px;
}

.goal-card__section-title {
  font-size: 0.76rem;
  font-weight: 600;
  color: var(--text-muted);
  text-transform: uppercase;
  letter-spacing: 0.04em;
  margin-bottom: 6px;
}

.goal-card__recipe {
  display: flex;
  align-items: center;
  gap: 8px;
}

.goal-card__recipe-name {
  font-size: 0.9rem;
  font-weight: 600;
  color: var(--text-primary);
}

.goal-card__recipe-summary {
  margin: 4px 0 0;
  font-size: 0.8rem;
  color: var(--text-secondary);
  line-height: 1.5;
}

.goal-card__tags {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.goal-card__sop {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.goal-card__sop-item {
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  padding: 9px 11px;
}

.goal-card__sop-head {
  display: flex;
  align-items: center;
  gap: 8px;
}

.goal-card__sop-no {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  background: var(--primary-500);
  color: #fff;
  font-size: 0.7rem;
  font-weight: 700;
  flex-shrink: 0;
}

.goal-card__sop-title {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary);
  flex: 1;
}

.goal-card__sop-detail {
  margin: 5px 0 0;
  font-size: 0.78rem;
  color: var(--text-secondary);
  line-height: 1.5;
}

.goal-card__sop-talk {
  margin: 4px 0 0;
  font-size: 0.76rem;
  color: var(--text-muted);
}

.goal-card__sop-summary {
  margin: 0 0 8px;
  font-size: 0.8rem;
  color: var(--text-secondary);
  line-height: 1.5;
}

.goal-card__sop-dur {
  font-size: 0.72rem;
  color: var(--text-muted);
  flex-shrink: 0;
}

.goal-card__escalation {
  margin: 8px 0 0;
  font-size: 0.76rem;
  color: var(--warning-500);
}

.goal-card__prereq {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  margin-top: 8px;
}

.goal-card__prereq-label {
  font-size: 0.74rem;
  color: var(--text-muted);
}

.goal-card__approval-empty {
  font-size: 0.78rem;
  color: var(--text-muted);
}

.goal-card__approvals {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.goal-card__approval {
  background: var(--bg-secondary);
  border: 1px solid var(--primary-500);
  border-radius: var(--radius-md);
  padding: 10px 12px;
}

.goal-card__approval--done {
  border-color: var(--border-subtle);
  opacity: 0.85;
}

.goal-card__approval-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
}

.goal-card__approval-prompt {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary);
}

.goal-card__approval-actions {
  display: flex;
  gap: 8px;
  margin-top: 9px;
}

.goal-card__btn {
  flex: 1;
  padding: 6px 12px;
  font-size: 0.8rem;
  font-weight: 600;
  border-radius: var(--radius-sm);
  border: 1px solid transparent;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.goal-card__btn:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.goal-card__btn--approve {
  background: var(--primary-500);
  color: #fff;
}

.goal-card__btn--approve:hover:not(:disabled) {
  filter: brightness(1.1);
}

.goal-card__btn--reject {
  background: transparent;
  color: var(--text-secondary);
  border-color: var(--border-subtle);
}

.goal-card__btn--reject:hover:not(:disabled) {
  border-color: var(--danger-500);
  color: var(--danger-500);
}

.goal-card__approval-done {
  margin-top: 6px;
  font-size: 0.74rem;
  color: var(--text-muted);
}

.goal-card__error {
  margin: 8px 0 0;
  font-size: 0.76rem;
  color: var(--danger-500);
}

.goal-card__alts {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.goal-card__alt {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.78rem;
  color: var(--text-secondary);
}

.goal-card__alt-name {
  font-weight: 600;
  color: var(--text-primary);
}

.goal-card__alt-score {
  color: var(--primary-500);
  font-weight: 600;
}

.goal-card__alt-reason {
  color: var(--text-muted);
}
</style>
