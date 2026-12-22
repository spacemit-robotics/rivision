<!--
 *------------------------------------------------------------------------------
 * CameraPanelSidebar.vue — 侧边栏摄像头范围选择器
 *
 * 设计目标:
 *   - 替代底部输入框的 CameraSelector (用户反馈: 不应在输入框)
 *   - 放在 AppLayout sidebar, 与"智能体"组视觉对称
 *   - 三态: 折叠 / 半展开(已选 pills) / 完全展开(搜索+分组)
 *   - 复用 chatStore.currentCameraIds (全局状态)
 *   - 数据: 与 ChatView 共用 /api/v1/cameras
 *
 * 区别于原 CameraSelector:
 *   - 头部样式与 sidebar 现有 group 一致 (app-sidebar__group-header)
 *   - 主体紧凑, 默认收起
 *   - 不再处理 @mention 触发 (sidebar 是配置层, 不是输入层)
 *------------------------------------------------------------------------------
-->
<script setup lang="ts">
import { ref, onMounted, onActivated, computed, watch } from 'vue'
import { type CameraInfo } from '@/api'
import { useChatStore } from '@/stores/chat'
import { useCameraStore } from '@/stores/camera'

// ============== Props ==============
interface Props {
  /** 是否禁用 (例如: 流式中) */
  disabled?: boolean
}
withDefaults(defineProps<Props>(), { disabled: false })

// ============== Stores ==============
const chatStore = useChatStore()
// ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
//   侧栏不再持有自己的 cameras 副本, 改读 cameraStore.
//   ⇒ 管理页新增摄像头后 store 重载 → 侧栏自动出现新摄像头, **无需刷新页面**.
//   ⇒ 同时跨标签页/跨机器也能收敛 (store 由 WS 推送触发 reload).
const cameraStore = useCameraStore()

// ============== 状态 ==============
const filterText = ref('')

/** 三态: collapsed (默认) | half (已选 pills) | full (搜索+列表) */
const expandState = ref<'collapsed' | 'half' | 'full'>('collapsed')

/**
 * ★ 2026-10-14: 摄像头状态变化检测
 *   - 上线 (was offline, now online)  → flash-on (绿)
 *   - 下线 (was online, now offline)  → flash-off (红)
 *   - 1.5s 后自动 remove (一次性脉冲)
 */
type FlashKind = 'on' | 'off'
const flashingIds = ref<Map<string, FlashKind>>(new Map())
const headerPulse = ref(false)  // 头部 badge 数字变化时脉冲

/** 记录上一次状态, 用于检测变化 */
const prevStatusByCamID = new Map<string, string>()

// ============== 计算: 数据关联 ==============
// ★ 2026-11-05: group_name / worker_name / worker_status 的补全已下沉到
//   cameraStore.enrichedCameras (computed, 声明式依赖, 无时序陷阱).
//   这里直接复用 store 的映射表, 保证与其它视图口径一致.
const groupNameByID = computed(() => cameraStore.groupNameByID)
const nodeNameByID = computed(() => cameraStore.nodeNameByID)
const nodeStatusByID = computed(() => cameraStore.nodeStatusByID)

interface CameraGroup_ {
  key: string
  label: string
  labelHint: string
  cameras: CameraInfo[]
  hasOnline: boolean
  allOffline: boolean
  onlineCount: number
  /** ★ 方案 B (2026-10-21): 业务位置名 (仅当该组由 cam.location 构成时存在).
   *  非空 = 该组是一个"位置", 可以在组标题上做整组复选. */
  locationName?: string
}

const groupedCameras = computed<CameraGroup_[]>(() => {
  const buckets: Record<string, CameraInfo[]> = {}
  for (const cam of cameras.value) {
    const groupKey = getGroupKey(cam)
    if (!buckets[groupKey]) buckets[groupKey] = []
    buckets[groupKey].push(cam)
  }
  const result: CameraGroup_[] = []
  for (const [key, cams] of Object.entries(buckets)) {
    const label = getGroupLabel(key)
    const onlineCount = cams.filter(c => c.status === 'online').length
    result.push({
      key, label,
      labelHint: `${cams.length} 个${onlineCount > 0 ? ` · ${onlineCount} 在线` : ''}`,
      cameras: cams,
      hasOnline: onlineCount > 0,
      allOffline: cams.length > 0 && onlineCount === 0,
      onlineCount,
      // ★ 方案 B (2026-10-21): 只有 location 分组才是"位置", 才能整组选中.
      //   group_id / node_id 分组是物理概念, 语义不同, 不参与位置选择.
      locationName: key.startsWith('loc:') ? key.slice(4) : undefined,
    })
  }
  result.sort((a, b) => {
    if (a.key === '__unconfigured__') return 1
    if (b.key === '__unconfigured__') return -1
    return a.label.localeCompare(b.label, 'zh-CN')
  })
  return result
})

function getGroupKey(cam: CameraInfo): string {
  if (cam.location && cam.location.trim()) return 'loc:' + cam.location.trim()
  if (cam.group_id) {
    const gn = groupNameByID.value.get(cam.group_id)
    if (gn) return 'grp:' + gn
    return 'grp:' + cam.group_id
  }
  if (cam.node_id) {
    const wn = nodeNameByID.value.get(cam.node_id)
    if (wn) return 'wrk:' + wn
    return 'wrk:' + cam.node_id
  }
  return '__unconfigured__'
}
function getGroupLabel(key: string): string {
  if (key.startsWith('loc:')) return '📍 ' + key.slice(4)
  if (key.startsWith('grp:')) return '🏢 ' + key.slice(4)
  if (key.startsWith('wrk:')) return '💻 ' + key.slice(4)
  return '⚠️ 未配置位置'
}

const filteredGroups = computed(() => {
  if (!filterText.value.trim()) return groupedCameras.value
  const q = filterText.value.trim().toLowerCase()
  const result: CameraGroup_[] = []
  for (const group of groupedCameras.value) {
    const filtered = group.cameras.filter(c =>
      c.name.toLowerCase().includes(q) ||
      (c.location && c.location.toLowerCase().includes(q)) ||
      (c.description && c.description.toLowerCase().includes(q))
    )
    if (filtered.length > 0) {
      result.push({ ...group, cameras: filtered })
    }
  }
  return result
})

// ============== 计算: 选中状态 (从 store) ==============
const selectedIds = computed(() => chatStore.currentCameraIds)
const selectedCount = computed(() => selectedIds.value.length)
// ★ 2026-11-05: 摄像头列表改读 cameraStore.enrichedCameras (单一真相源).
const cameras = computed(() => cameraStore.enrichedCameras)
const totalCameras = computed(() => cameras.value.length)

/** ★ 方案 B (2026-10-21): 选中的位置列表 */
const selectedLocations = computed(() => chatStore.currentLocations)

const selectedCameras = computed(() => {
  return selectedIds.value
    .map(id => cameras.value.find(c => c.id === id))
    .filter(Boolean) as CameraInfo[]
})

/**
 * ★ 方案 B (2026-10-21): 位置组三态计算
 *
 * 位置选中状态有三种 (与 checkbox 的 indeterminate 语义一致):
 *   - 未选: 该位置下 0 个摄像头被单独选中, 且该位置本身不在 selectedLocations
 *   - 全选: 该位置下所有摄像头都被单独选中 (或该位置本身在 selectedLocations)
 *   - 部分: 介于两者之间
 *
 * 注意: 位置本身的选中 (selectedLocations) 与位置下摄像头的单独选中
 *       (currentCameraIds) 是 **两套独立状态**, 可以并存:
 *         - 选了位置 "前区" → 该位置下 5 个摄像头全部纳入查询范围
 *         - 又单独勾了 "东门A" → 它在 currentCameraIds 里
 *       两者在 Hub 端取并集.
 */
function locationSelectedCount(group: CameraGroup_): number {
  return group.cameras.filter(c => selectedIds.value.includes(c.id)).length
}
function isLocationFullySelected(group: CameraGroup_): boolean {
  if (group.cameras.length === 0) return false
  // 位置本身被选中 = 整组纳入范围
  if (group.locationName && selectedLocations.value.includes(group.locationName)) {
    return true
  }
  return locationSelectedCount(group) === group.cameras.length
}
function isLocationPartiallySelected(group: CameraGroup_): boolean {
  if (isLocationFullySelected(group)) return false
  return locationSelectedCount(group) > 0
}

// ============== 数据加载 ==============
/**
 * ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
 *
 *   原实现有三个结构性问题:
 *     1) 侧栏持有**自己的一份** cameras 副本, 与 CameraManageView 互不相通
 *        ⇒ 管理页新增摄像头后侧栏永远看不到, 必须刷新页面.
 *     2) 赋值顺序错误: cameras.value 在 groups.value / nodes.value **之前**赋值,
 *        此时 groupNameByID / nodeStatusByID 还是空 Map
 *        ⇒ group_name / worker_name / worker_status 全部 undefined.
 *     3) 没有任何刷新入口: 只有 onMounted 拉一次, 摄像头状态变化也不更新.
 *
 *   修法: 数据源收敛到 cameraStore (单一真相源).
 *     - store.reload() 由三处触发: 本组件 mount / WS 推送 / 管理页写操作
 *     - 补全逻辑在 store 的 computed 里, 声明式依赖, 无时序陷阱
 */
async function loadData(force = false) {
  await cameraStore.load(force)
}

// ★ 2026-11-05: 移除旧的 watch(groups) 手工补全逻辑.
//   补全已下沉到 cameraStore.enrichedCameras (computed), 声明式, 不会漏.

/**
 * ★ 2026-10-14: 摄像头状态变化检测
 *   检测每个摄像头 status 变化, 对受影响项添加 flash class, 1.5s 后移除
 *   头部 badge 数字 (在线数/总数) 变化时也做一次脉冲
 */
watch(cameras, (newCams) => {
  let prevOnlineCount = 0
  let currOnlineCount = 0
  let statusChanged = false

  for (const cam of newCams) {
    const prev = prevStatusByCamID.get(cam.id)
    const curr = cam.status || 'unknown'

    // 计数 (用于头部脉冲)
    if (curr === 'online') currOnlineCount++
    if (prev === 'online') prevOnlineCount++

    if (prev !== undefined && prev !== curr) {
      // 状态变化
      statusChanged = true
      const kind: FlashKind = curr === 'online' ? 'on' : 'off'
      flashingIds.value.set(cam.id, kind)
      // 1.5s 后移除 flash
      setTimeout(() => {
        flashingIds.value.delete(cam.id)
        // 触发响应式 (Map 不自动)
        flashingIds.value = new Map(flashingIds.value)
      }, 1500)
    }
    // 更新记录
    prevStatusByCamID.set(cam.id, curr)
  }

  // 头部脉冲: 在线数变化时 (避免每次轮询都闪)
  if (statusChanged && prevOnlineCount !== currOnlineCount && prevStatusByCamID.size > 0) {
    headerPulse.value = true
    setTimeout(() => { headerPulse.value = false }, 800)
  }

  // 触发 Map 响应式
  if (statusChanged) {
    flashingIds.value = new Map(flashingIds.value)
  }
}, { deep: true })

onMounted(() => { loadData() })

/**
 * ★ 2026-11-05: 组件重新激活时也刷新.
 *   AppLayout 的 router-view 带 keep-alive, 从 /settings 切回 /chat 时
 *   ChatView 会重新激活 (onActivated) 但 CameraPanelSidebar **不会**重新 mount
 *   ⇒ 若用户在设置页新增了摄像头, 切回来时侧栏仍是旧数据.
 */
onActivated(() => { loadData(true) })

// ============== 操作 ==============
/**
 * 切换单个摄像头的选中状态.
 *
 * ★ 方案 B (2026-10-21): 处理与"位置整组选中"的交互.
 *
 * 问题场景: 用户勾选了位置 "前区" (→ currentLocations = ["前区"], 该位置下 5 个摄像头
 * 全部在范围内), 然后手动取消勾选其中一个 "前台2".
 *   - 如果什么都不做: "前台2" 仍在范围内 (因为位置被选中), UI 上却显示未勾选 → 状态不一致
 *   - 正确做法: 把位置降级为"部分选中" —— 从 currentLocations 移除 "前区",
 *     同时把该位置下其余摄像头显式写入 currentCameraIds, 保持有效范围不变.
 */
function toggleCamera(camId: string) {
  const cam = cameras.value.find(c => c.id === camId)
  const set = new Set(selectedIds.value)
  const isChecked = set.has(camId)

  // 该摄像头所属的位置 (若存在)
  const camLocation = cam?.location?.trim() || ''

  // 情况 1: 位置当前是"整组选中", 用户手动改了其中一个 → 降级为部分选中
  if (camLocation && selectedLocations.value.includes(camLocation)) {
    const locCameras = cameras.value.filter(c => (c.location || '').trim() === camLocation)
    // 移除位置标记
    const locs = new Set(selectedLocations.value)
    locs.delete(camLocation)
    chatStore.setLocations(Array.from(locs))
    // 把该位置下所有摄像头显式写入 (保持有效范围), 再按用户操作增删
    for (const c of locCameras) set.add(c.id)
    if (isChecked) set.delete(camId)
    else set.add(camId)
    chatStore.setCameraIds(Array.from(set))
    return
  }

  // 情况 2: 常规单选切换
  if (isChecked) set.delete(camId)
  else set.add(camId)
  chatStore.setCameraIds(Array.from(set))
}
function toggleGroup(group: CameraGroup_) {
  // ★ 方案 B (2026-10-21): 位置组走 toggleLocation (维护位置级语义)
  if (group.locationName) {
    toggleLocation(group)
    return
  }
  const set = new Set(selectedIds.value)
  const groupIds = group.cameras.map(c => c.id)
  const allSelected = groupIds.every(id => set.has(id))
  if (allSelected) {
    for (const id of groupIds) set.delete(id)
  } else {
    for (const id of groupIds) set.add(id)
  }
  chatStore.setCameraIds(Array.from(set))
}
function clearSelection() {
  chatStore.setCameraIds([])
  // ★ 方案 B (2026-10-21): 清空范围时也要清掉位置选择
  chatStore.setLocations([])
}
function selectAll() { chatStore.setCameraIds(cameras.value.map(c => c.id)) }

/**
 * ★ 方案 B (2026-10-21): 切换位置的选中状态 (整组)
 *
 * 语义: 选中一个位置 = 该位置下的所有摄像头都纳入查询范围.
 * 动作:
 *   - 当前已全选 → 取消该位置 (同时把该位置下被单独勾选的摄像头也移除)
 *   - 否则 → 选中该位置 (加入 currentLocations)
 *
 * 为什么不自动把摄像头 ID 写进 currentCameraIds:
 *   那样会让 "选了 3 个位置 = 20 个 camera_ids" 污染 store, 且用户无法
 *   表达 "我选了前区, 但后端应该按位置查而不是按 20 个 ID 查".
 *   位置语义保持独立, 由 Hub 端展开.
 */
function toggleLocation(group: CameraGroup_) {
  if (!group.locationName) return
  const loc = group.locationName
  const current = new Set(chatStore.currentLocations)

  if (current.has(loc)) {
    // 已选 → 取消: 移除位置, 并清掉该位置下被单独勾选的摄像头
    current.delete(loc)
    chatStore.setLocations(Array.from(current))

    const ids = new Set(selectedIds.value)
    for (const cam of group.cameras) ids.delete(cam.id)
    chatStore.setCameraIds(Array.from(ids))
  } else {
    // 未选 → 选中整组
    current.add(loc)
    chatStore.setLocations(Array.from(current))
  }
}

/**
 * ★ 方案 B (2026-10-21): 移除单个位置选择 (从折叠态的 location pill 点击)
 *
 * 与 toggleLocation 的区别: 这里只移除位置标记, **不动** currentCameraIds.
 * 因为用户可能还单独勾了该位置下的某几个摄像头, 那些是独立的显式选择.
 */
function removeLocation(loc: string) {
  const locs = new Set(chatStore.currentLocations)
  locs.delete(loc)
  chatStore.setLocations(Array.from(locs))
}

function isGroupAllSelected(group: CameraGroup_): boolean {
  return group.cameras.length > 0 &&
    group.cameras.every(c => selectedIds.value.includes(c.id))
}
function isGroupPartialSelected(group: CameraGroup_): boolean {
  return !isGroupAllSelected(group) &&
    group.cameras.some(c => selectedIds.value.includes(c.id))
}
function groupSelectedCount(group: CameraGroup_): number {
  return group.cameras.filter(c => selectedIds.value.includes(c.id)).length
}
function statusIcon(cam: CameraInfo): string {
  if (!cam.enabled) return '🚫'
  if (cam.status === 'online') return '🟢'
  if (cam.status === 'offline') return '🔴'
  return '⚪'
}
function isCameraOffline(cam: CameraInfo): boolean {
  return cam.status === 'offline' || !cam.enabled
}

/** 点击头部: collapsed → half → full → collapsed 循环 */
function toggleExpand() {
  if (expandState.value === 'collapsed') {
    expandState.value = selectedCount.value > 0 ? 'half' : 'full'
  } else if (expandState.value === 'half') {
    expandState.value = 'full'
  } else {
    expandState.value = 'collapsed'
  }
}

function refresh() { loadData(true) }

defineExpose({ refresh })
</script>

<template>
  <div class="app-sidebar__group camera-panel" :class="{ 'camera-panel--expanded': expandState !== 'collapsed' }">
    <!-- ===== 头部: 与智能体组完全对称, 标题 + 🔍 搜索 + ⇅ 展开按钮横排 ===== -->
    <div
      class="app-sidebar__group-header"
      :class="{ 'camera-panel__header--pulse': headerPulse }"
    >
      <span class="app-sidebar__group-title">
        📹 摄像头 ({{ totalCameras }})
        <!-- ★ 方案 B (2026-10-21): 选中范围摘要 (摄像头数 + 位置数) -->
        <span
          v-if="selectedCount > 0 || selectedLocations.length > 0"
          class="camera-panel__scope-badge"
        >{{ selectedCount }} 路<span v-if="selectedLocations.length > 0"> · {{ selectedLocations.length }} 位置</span></span>
      </span>
      <div class="app-sidebar__group-tools">
        <!-- 🔍 搜索按钮 (toggle 展开) -->
        <button
          class="app-sidebar__group-tool"
          :title="expandState !== 'collapsed' ? '收起' : '搜索摄像头'"
          @click.stop="toggleExpand"
        >🔍</button>
        <!-- ⇅ 展开/收起按钮 (与智能体同款) -->
        <button
          class="app-sidebar__group-tool"
          :title="expandState === 'full' ? '收起' : '展开'"
          @click.stop="toggleExpand"
        >⇅</button>
      </div>
    </div>

    <!-- ★ 2026-10-14 P4: 搜索框 - 始终显示在 header 下方 (与智能体一致布局) -->
    <div v-if="expandState === 'full' && totalCameras > 0" class="camera-panel__search">
      <span class="camera-panel__search-icon">🔍</span>
      <input
        v-model="filterText"
        class="camera-panel__search-input"
        placeholder="搜索摄像头..."
      />
    </div>

    <!-- ===== 折叠态 (collapsed): 已选位置 + 已选摄像头用智能体同款样式 ===== -->
    <div
      v-if="expandState === 'collapsed' && (selectedCount > 0 || selectedLocations.length > 0)"
      class="camera-panel__pills"
    >
      <!-- ★ 方案 B (2026-10-21): 已选位置 (排在摄像头前面, 因为位置是更粗的粒度) -->
      <div
        v-for="loc in selectedLocations"
        :key="'loc-' + loc"
        class="app-sidebar__agent-item camera-panel__pill-item camera-panel__pill-item--location"
        :title="`📍 ${loc} — 点击取消该位置`"
        @click="removeLocation(loc)"
      >
        <span class="app-sidebar__agent-icon">📍</span>
        <span class="app-sidebar__agent-name">{{ loc }}</span>
        <span class="camera-panel__pill-check">✓</span>
      </div>

      <div
        v-for="cam in selectedCameras.slice(0, 8)"
        :key="cam.id"
        class="app-sidebar__agent-item camera-panel__pill-item"
        :class="{
          'camera-panel__pill-item--offline': isCameraOffline(cam),
        }"
        @click="toggleCamera(cam.id)"
        :title="`${cam.name} — 点击取消选择`"
      >
        <span class="app-sidebar__agent-icon">{{ statusIcon(cam) }}</span>
        <span class="app-sidebar__agent-name">{{ cam.name }}</span>
        <span class="camera-panel__pill-check">✓</span>
      </div>
      <div
        v-if="selectedCameras.length > 8"
        class="camera-panel__pill-more"
      >+{{ selectedCameras.length - 8 }} 更多</div>
      <div v-if="selectedCameras.length > 0 && selectedCameras.every(c => isCameraOffline(c))" class="camera-panel__warn">
        ⚠️ 全部离线
      </div>
    </div>

    <!-- ===== 主体 (half/full): 加载/错误/空 + 展开态分组列表 ===== -->
    <div v-if="expandState !== 'collapsed'" class="camera-panel__body">
      <!-- 加载中 -->
      <div v-if="cameraStore.loading" class="camera-panel__state">
        <span class="spinner"></span>
        <span>加载中...</span>
      </div>

      <!-- 错误 -->
      <div v-else-if="cameraStore.error" class="camera-panel__state camera-panel__state--error">
        <span>⚠️ {{ cameraStore.error }}</span>
        <button class="app-sidebar__group-tool" @click="refresh">🔄</button>
      </div>

      <!-- 空状态 -->
      <div v-else-if="totalCameras === 0" class="camera-panel__state">
        <span>暂无摄像头</span>
      </div>

      <!-- ===== 展开态 (full): 分组列表 (智能体同款) ===== -->
      <div v-else-if="expandState === 'full' && totalCameras > 0" class="camera-panel__groups">

        <!-- 无匹配 -->
        <div v-if="filteredGroups.length === 0" class="camera-panel__state">
          <span>无匹配 "{{ filterText }}"</span>
        </div>

        <!-- 分组列表 -->
        <template v-for="group in filteredGroups" :key="group.key">
          <!--
            ★ 方案 B (2026-10-21): 分类标题
            - 位置分组 (group.locationName 存在): 标题前加可点击的三态复选框
              (未选 / 部分 / 全选), 点击整组选中或取消该"位置"
            - 非位置分组 (group_id / node_id 兜底): 只做纯标题, 不可整组选
              (物理概念 ≠ 业务位置, 语义不同)
          -->
          <div
            class="app-sidebar__agent-category"
            :class="{ 'camera-panel__category--location': !!group.locationName }"
          >
            <!-- 位置三态复选框 -->
            <span
              v-if="group.locationName"
              class="camera-panel__loc-check"
              :class="{
                'camera-panel__loc-check--full': isLocationFullySelected(group),
                'camera-panel__loc-check--partial': isLocationPartiallySelected(group),
              }"
              :title="isLocationFullySelected(group) ? '取消该位置' : '选中该位置'"
              @click.stop="toggleLocation(group)"
            >{{ isLocationFullySelected(group) ? '☑' : (isLocationPartiallySelected(group) ? '◪' : '☐') }}</span>

            <span>{{ group.label }}</span>

            <!-- ★ 部分选中时显示 "已选 x/y" -->
            <span
              v-if="group.locationName && isLocationPartiallySelected(group)"
              class="camera-panel__group-count-badge"
            >{{ locationSelectedCount(group) }}/{{ group.cameras.length }}</span>
            <span v-else class="camera-panel__group-count-badge">{{ group.cameras.length }}</span>
          </div>

          <!-- 摄像头项 (复用 .app-sidebar__agent-item) -->
          <div
            v-for="cam in group.cameras"
            :key="cam.id"
            class="app-sidebar__agent-item"
            :class="{
              'camera-panel__item--selected': selectedIds.includes(cam.id),
              'camera-panel__item--offline': isCameraOffline(cam),
              'camera-panel__item--flash-on': flashingIds.get(cam.id) === 'on',
              'camera-panel__item--flash-off': flashingIds.get(cam.id) === 'off',
            }"
            @click="toggleCamera(cam.id)"
            :title="`${cam.name}${isCameraOffline(cam) ? ' (离线)' : ''}`"
          >
            <!-- checkbox 指示 -->
            <span class="camera-panel__check">
              <span v-if="selectedIds.includes(cam.id)">☑</span>
              <span v-else>☐</span>
            </span>
            <!-- status icon -->
            <span class="app-sidebar__agent-icon">{{ statusIcon(cam) }}</span>
            <!-- 名称 -->
            <span class="app-sidebar__agent-name">{{ cam.name }}</span>
            <!-- 离线 tag -->
            <span v-if="isCameraOffline(cam)" class="camera-panel__offline-tag">离线</span>
          </div>
        </template>

        <!-- 底部操作 -->
        <div class="camera-panel__footer-tools">
          <!-- ★ 方案 B (2026-10-21): 清空范围时同时清位置 -->
          <button
            v-if="selectedCount > 0 || selectedLocations.length > 0"
            class="camera-panel__tool-btn"
            @click.stop="clearSelection"
          >✕ 清空选择 ({{ selectedCount }} 路<span v-if="selectedLocations.length > 0"> · {{ selectedLocations.length }} 位置</span>)</button>
          <button
            v-else-if="totalCameras > 0"
            class="camera-panel__tool-btn"
            @click.stop="selectAll"
          >☑ 全选</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* ============================================================
   CameraPanelSidebar — 与智能体组完全对称的视觉风格
   复用 .app-sidebar__agent-item 等 class, 补充摄像头特有样式
   ============================================================ */

/* ★ 2026-10-14 P3: 摄像头组 header — 复刻 AppLayout 的 .app-sidebar__group-header 布局
   根因: AppLayout.vue 的 scoped CSS 不跨组件边界, 所以这里的 header 需要自己声明 flex 样式 */
.camera-panel > .app-sidebar__group-header {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 8px 4px;
}
.camera-panel > .app-sidebar__group-header > .app-sidebar__group-title {
  font-size: 11px;
  color: var(--v18-text-muted);
  font-weight: 600;
  letter-spacing: 0.04em;
  flex: 1;
}
.camera-panel > .app-sidebar__group-header > .app-sidebar__group-tools {
  display: flex;
  gap: 2px;
}
/* ★ 2026-10-14 P5: 工具按钮 (🔍 搜索 / ⇅ 展开) — 必须在此组件 scoped 中重新声明
   根因: AppLayout.vue 的 .app-sidebar__group-tool 在它的 [data-v-e3850868] scoped 下,
   而 CameraPanelSidebar root 的 [data-v-6a335df4] 不匹配, 导致 button 拿不到
   22×22 尺寸/12px 字号, 回退到全局 button 重置 + 继承 15px 字体 → 图标比智能体组更大更松散
   解决: 这里用 .camera-panel > 选择器限定, 加上自己的 scoped hash, 完全对称
*/
.camera-panel > .app-sidebar__group-header > .app-sidebar__group-tools > .app-sidebar__group-tool {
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
  font-size: 12px;          /* 关键: 12px, 否则继承 body 15px */
  line-height: 1;           /* 关键: 否则 emoji 居中偏移 */
  padding: 0;               /* 关键: 否则默认 button padding 撑大 */
  transition: background 0.15s, color 0.15s;
}
.camera-panel > .app-sidebar__group-header > .app-sidebar__group-tools > .app-sidebar__group-tool:hover {
  background: var(--v18-bg-muted);
  color: var(--v18-text-primary);
}

/* ★ 2026-10-14 P4: 搜索框 - 与智能体完全一致 */
.camera-panel__search {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 4px 8px;
  margin: 4px 0 6px;
  background: var(--v18-bg-card, #fff);
  border: 1px solid var(--v18-border-default, #e5e7eb);
  border-radius: 6px;
}
.camera-panel__search:focus-within {
  border-color: var(--v18-text-primary, #1a1a1a);
}
.camera-panel__search-icon {
  font-size: 11px;
  color: var(--v18-text-muted, #9ca3af);
}
.camera-panel__search-input {
  flex: 1;
  background: none;
  border: none;
  outline: none;
  font-size: 12px;
  color: var(--v18-text-primary, #1f2937);
  padding: 3px 0;
  min-width: 0;
}
.camera-panel__search-input::placeholder {
  color: var(--v18-text-muted, #9ca3af);
}

/* 主体 */
.camera-panel__body {
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 2px 0 0;
}

/* 状态行 (加载/错误/空) */
.camera-panel__state {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 11px;
  color: var(--v18-text-muted, #9ca3af);
  padding: 4px 10px;
}
.camera-panel__state--error { color: #ef4444; }
.spinner {
  width: 10px; height: 10px;
  border: 1.5px solid var(--v18-border-default, #e5e5e5);
  border-top-color: var(--v18-text-primary, #1a1a1a);
  border-radius: 50%;
  animation: spin 0.7s linear infinite;
}
@keyframes spin { to { transform: rotate(360deg); } }

/* ★ 2026-10-14 P4: 已选摄像头列表 (折叠态) — 复用智能体同款样式 */
.camera-panel__pills {
  display: flex;
  flex-direction: column;
  gap: 1px;
  padding: 0 4px;
}
/* 已选摄像头项: 完全复用 .app-sidebar__agent-item */
.camera-panel__pill-item {
  cursor: pointer;
  padding: 5px 10px;
  font-size: 12px;
  color: var(--v18-text-secondary, #6b7280);
  border-radius: 5px;
  display: flex;
  align-items: center;
  gap: 8px;
  position: relative;
  transition: background 0.15s;
  /* 继承 .app-sidebar__agent-item */
}
.camera-panel__pill-item:hover {
  background: var(--v18-bg-muted, #f3f4f6);
  color: var(--v18-text-primary, #1f2937);
}
.camera-panel__pill-item--offline {
  opacity: 0.5;
  cursor: not-allowed;
}
.camera-panel__pill-check {
  font-size: 10px;
  color: var(--primary, #4f7fff);
  margin-left: auto;
  flex-shrink: 0;
}
.camera-panel__pill-more {
  font-size: 10px;
  color: var(--v18-text-muted, #9ca3af);
  padding: 3px 12px;
}
.camera-panel__warn {
  font-size: 9px;
  color: #f59e0b;
  background: rgba(245, 158, 11, 0.12);
  padding: 1px 5px;
  border-radius: 3px;
  margin: 2px 10px;
}

/* ★ 2026-10-14 P4: 分组列表 (展开态) — 智能体同款 */
.camera-panel__groups {
  display: flex;
  flex-direction: column;
  gap: 1px;
  max-height: 360px;
  overflow-y: auto;
  padding: 0 4px;
}

/* 分类标题 (复用 .app-sidebar__agent-category) */
.camera-panel__group-count-badge {
  font-size: 9px;
  font-weight: 600;
  margin-left: 6px;
  color: var(--v18-text-muted, #9ca3af);
  background: var(--v18-bg-muted, #f3f4f6);
  padding: 0 5px;
  border-radius: 3px;
}

/* ★ 摄像头项 checkbox 指示 — 与 status icon 并排 */
.camera-panel__check {
  font-size: 11px;
  flex-shrink: 0;
  width: 14px;
  text-align: center;
  color: var(--v18-text-muted, #9ca3af);
}

/* 已选项: 背景高亮 */
.camera-panel__item--selected .camera-panel__check {
  color: var(--primary, #4f7fff);
}

/* 离线 tag */
.camera-panel__offline-tag {
  font-size: 9px;
  padding: 1px 4px;
  border-radius: 3px;
  background: rgba(239, 68, 68, 0.15);
  color: #ef4444;
  font-weight: 600;
  flex-shrink: 0;
}

/* 底部操作按钮 */
.camera-panel__footer-tools {
  display: flex;
  gap: 4px;
  padding: 6px 10px 4px;
  border-top: 1px solid var(--v18-border-divider, #e5e7eb);
  margin-top: 2px;
}
.camera-panel__tool-btn {
  font-size: 10px;
  color: var(--v18-text-muted, #9ca3af);
  background: transparent;
  border: 1px solid var(--v18-border-default, #e5e7eb);
  border-radius: 4px;
  padding: 2px 8px;
  cursor: pointer;
  transition: all 0.15s;
}
.camera-panel__tool-btn:hover {
  background: var(--v18-bg-muted, #f3f4f6);
  color: var(--v18-text-primary, #1f2937);
}

/* ============================================================
   ★ 方案 B (2026-10-21): 位置选择相关样式
   ============================================================ */

/* 头部 scope badge: "5 路 · 2 位置" */
.camera-panel__scope-badge {
  display: inline-block;
  margin-left: 4px;
  padding: 0 5px;
  font-size: 9px;
  font-weight: 600;
  color: var(--primary, #4f7fff);
  background: rgba(79, 127, 255, 0.12);
  border-radius: 3px;
  vertical-align: middle;
}

/* 已选位置 pill: 用琥珀色区分于摄像头 pill (紫色系) */
.camera-panel__pill-item--location {
  color: #b45309;
  background: rgba(245, 158, 11, 0.10);
}
.camera-panel__pill-item--location .app-sidebar__agent-icon {
  filter: none;
}

/* 位置分组标题: 可点击 (有复选框) */
.camera-panel__category--location {
  cursor: pointer;
}

/* 位置三态复选框 */
.camera-panel__loc-check {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 13px;
  margin-right: 3px;
  font-size: 11px;
  line-height: 1;
  color: var(--v18-text-muted, #9ca3af);
  border-radius: 3px;
  transition: color 0.15s, background 0.15s;
  flex-shrink: 0;
}
.camera-panel__loc-check:hover {
  background: var(--v18-bg-muted, #f3f4f6);
}
.camera-panel__loc-check--full {
  color: var(--primary, #4f7fff);
}
.camera-panel__loc-check--partial {
  color: #b45309;
}

/* ============================================================
   ★ 2026-10-14: 状态变化脉冲动画 (1.5s 一次性)
   摄像头 offline→online: 绿光 pulse
   摄像头 online→offline: 红光 pulse
   ============================================================ */
@keyframes camera-flash-on {
  0%   { background: rgba(34, 197, 94, 0.0);  box-shadow: 0 0 0 0 rgba(34, 197, 94, 0.0); }
  20%  { background: rgba(34, 197, 94, 0.25); box-shadow: 0 0 0 3px rgba(34, 197, 94, 0.15); }
  100% { background: rgba(34, 197, 94, 0.0);  box-shadow: 0 0 0 0 rgba(34, 197, 94, 0.0); }
}
@keyframes camera-flash-off {
  0%   { background: rgba(239, 68, 68, 0.0);  box-shadow: 0 0 0 0 rgba(239, 68, 68, 0.0); }
  20%  { background: rgba(239, 68, 68, 0.25); box-shadow: 0 0 0 3px rgba(239, 68, 68, 0.15); }
  100% { background: rgba(239, 68, 68, 0.0);  box-shadow: 0 0 0 0 rgba(239, 68, 68, 0.0); }
}
.camera-panel__item--flash-on {
  animation: camera-flash-on 1.5s ease-out;
  border-radius: 4px;
}
.camera-panel__item--flash-off {
  animation: camera-flash-off 1.5s ease-out;
  border-radius: 4px;
}

/* 头部 badge 数字变化时的脉冲 */
@keyframes camera-header-pulse {
  0%   { background: rgba(79, 127, 255, 0.0); }
  20%  { background: rgba(79, 127, 255, 0.10); }
  100% { background: rgba(79, 127, 255, 0.0); }
}
.camera-panel__header--pulse {
  animation: camera-header-pulse 0.8s ease-out;
  border-radius: 4px;
}
</style>
