/*
 * cameras.ts — 摄像头单一真相源 (Single Source of Truth)
 *
 * ★ 为什么需要这个 store (2026-11-05, bug #camera-list-stale-in-sidebar):
 *
 *   根因: 此前摄像头列表在**两个互不相干的组件实例**里各存一份:
 *     - CameraPanelSidebar.vue  → 本地 ref `cameras`, 仅 onMounted 拉一次
 *     - CameraManageView.vue    → 本地 ref `cameras`, 保存后自己 load()
 *
 *   两份副本之间**没有任何通知机制** ⇒ 在管理页新增摄像头后,
 *   管理页立即可见, 侧栏永远看不到 ⇒ 用户必须 F5 刷新页面.
 *
 *   本质: 这是"同一份领域数据存在多份本地副本"的经典问题.
 *   事件总线只能解决单标签页内的同步, 解决不了:
 *     - 另一台机器/另一个浏览器看同一台 Hub (摄像头是**集群共享资源**)
 *     - 摄像头状态本身在实时变化 (Worker 心跳/流断开 → status 变更)
 *   ⇒ 必须把状态收敛到 store, 并让 store 成为**唯一**的写入口.
 *
 * ★ 设计要点:
 *   1) 所有视图只读本 store, 不再各自持有 cameras 副本
 *   2) 所有写操作 (create/update/delete) 走本 store, 写完自动重载
 *   3) 后端 WS 推送 (camera_list / camera_status) 触发 store.reload()
 *      ⇒ 跨标签页、跨机器、跨用户都能实时收敛
 */

import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import {
  camerasApi,
  type CameraInfo,
  type CameraGroup,
} from '@/api/cameras'
import { loadNodesWithGroups, type NodeInfo } from '@/api/nodes'

export const useCameraStore = defineStore('camera', () => {
  // ============== State ==============
  const cameras = ref<CameraInfo[]>([])
  /** 摄像头区域分组 (来自 /api/v1/camera-groups) */
  const groups = ref<CameraGroup[]>([])
  /** Worker 节点列表 (含 group_id 补全) */
  const nodes = ref<NodeInfo[]>([])

  const loading = ref(false)
  const error = ref<string | null>(null)
  /** 是否已成功加载过至少一次 (用于避免重复首屏请求) */
  const loaded = ref(false)
  /**
   * ★ 2026-11-05: 请求序号 —— 用于丢弃过期的并发响应 (见 fetchAll 的说明).
   *   单调递增; 每次 fetchAll 取号, 响应回来时只有号等于当前号的才被采纳.
   */
  let requestSeq = 0

  // ============== Getters ==============

  /** 分组 ID → 分组名 */
  const groupNameByID = computed(() => {
    const m = new Map<string, string>()
    for (const g of groups.value) m.set(g.id, g.name)
    return m
  })

  /** 节点 ID → 节点名 */
  const nodeNameByID = computed(() => {
    const m = new Map<string, string>()
    for (const n of nodes.value) m.set(n.id, n.name || n.id)
    return m
  })

  /** 节点 ID → 节点状态 */
  const nodeStatusByID = computed(() => {
    const m = new Map<string, string>()
    for (const n of nodes.value) m.set(n.id, n.status || 'unknown')
    return m
  })

  /**
   * ★ 补全后的摄像头列表 (附带 group_name / worker_name / worker_status).
   *
   * ★ 2026-11-05 根因修复 — 为什么必须在 computed 里补全, 而不是在赋值时:
   *   原 CameraPanelSidebar.loadData() 的写法是:
   *       cameras.value = (camRes.cameras||[]).map(c => ({ ...c,
   *           group_name: groupNameByID.value.get(c.group_id) ... }))
   *       groups.value = groupRes.groups || []      // ← 在 cameras 之后才赋值
   *   此时 groupNameByID 还是空 Map ⇒ group_name/worker_name/worker_status
   *   **全部 undefined**, 且永远不会自我修正 (除非再手动 load 一次).
   *
   *   改为 computed 后, 依赖关系是**声明式**的:
   *   groups/nodes 一旦到位, 补全结果自动重算 ⇒ 时序不再是正确性的前提.
   */
  const enrichedCameras = computed<CameraInfo[]>(() =>
    cameras.value.map((c) => ({
      ...c,
      group_name: c.group_id
        ? (groupNameByID.value.get(c.group_id) || c.group_id)
        : undefined,
      worker_name: c.node_id
        ? (nodeNameByID.value.get(c.node_id) || c.node_id)
        : undefined,
      worker_status: c.node_id
        ? (nodeStatusByID.value.get(c.node_id) || 'unknown')
        : 'unknown',
    })),
  )

  const cameraCount = computed(() => cameras.value.length)
  const onlineCount = computed(
    () => cameras.value.filter((c) => c.status === 'online').length,
  )

  /** 按 ID 找摄像头 */
  function getById(id: string): CameraInfo | undefined {
    return enrichedCameras.value.find((c) => c.id === id)
  }

  // ============== Actions ==============

  /**
   * 加载摄像头 + 分组 + 节点.
   *
   * @param force 即使已加载过也强制重拉 (WS 推送 / 手动刷新用)
   */
  async function load(force = false): Promise<void> {
    if (loading.value) return
    if (loaded.value && !force) return
    await fetchAll()
  }

  /** 强制重载 (不改变 loaded 标记) */
  async function reload(): Promise<void> {
    await fetchAll()
  }

  /**
   * 真正执行拉取 (load / reload 共用).
   *
   * ★ 2026-11-05: 抽出 fetchAll 是为了让 load/reload 走**同一条**代码路径,
   *   避免两条实现随时间漂移 (之前 load 与 reload 各写了一份几乎相同的代码).
   *
   * ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar, 二次根因):
   *   加请求序号 (requestSeq), 丢弃**过期**的响应.
   *
   *   为什么需要:
   *     reload() 是可以被并发触发的 (WS 推送 / 用户写操作 / 30s 轮询 / 切页).
   *     每次 reload 都发 3 个 HTTP 请求 (cameras / camera-groups / nodes).
   *     若 A 请求后发先至、B 请求先发后至, 则 A 的响应会**覆盖** B 的结果 ——
   *     而 A 反映的是**更早**的时刻 ⇒ 列表被回退到旧状态 ⇒ 看起来"又变回旧的了".
   *
   *   典型触发场景 (真实踩过):
   *     用户新增摄像头 → store.create 触发 reload(#1)
   *     同时 WS 广播到达 → AppLayout 触发 reload(#2)
   *     若 #1 的响应比 #2 晚到, 列表里就**看不到**刚加的摄像头 (被 #1 的旧快照覆盖)
   *     ⇒ 又是"必须刷新页面"!
   *
   *   原理: 单调递增的序号 + "只接受最新序号的响应" ⇒ 后到的旧响应被丢弃.
   *   这与数据库/网络编程里的 "last-write-wins by sequence number" 是同一手法.
   */
  async function fetchAll(): Promise<void> {
    const seq = ++requestSeq
    loading.value = true
    error.value = null
    try {
      const [camRes, groupRes, nodesRes] = await Promise.all([
        camerasApi.getCameras(),
        camerasApi.getCameraGroups(),
        loadNodesWithGroups(false), // 全部 worker (含 offline, 方便看)
      ])
      // ★ 过期响应 ⇒ 直接丢弃, 不污染状态.
      if (seq !== requestSeq) {
        console.debug('[cameraStore] discard stale response', seq, '<', requestSeq)
        return
      }
      cameras.value = camRes.cameras || []
      groups.value = groupRes.groups || []
      nodes.value = nodesRes.nodes || []
      loaded.value = true
    } catch (e: any) {
      // ★ 过期请求的失败也不该覆盖当前错误状态.
      if (seq !== requestSeq) return
      error.value = e?.message || '加载摄像头失败'
      console.error('[cameraStore] fetchAll failed', e)
    } finally {
      // ★ 只有最新请求才负责结束 loading 状态 (过期请求不能提前把 loading 置 false,
      //   否则 UI 会在数据还没到时就显示"加载完成").
      if (seq === requestSeq) {
        loading.value = false
      }
    }
  }

  /** 新增摄像头 → 成功后重载 (所有视图自动收敛)
   *
   * ★★★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar, 二次根因):
   *   重载必须放在 **finally** 里, 不能只在成功路径.
   *
   *   ★ 为什么 (这是"增加摄像头后需要刷新页面"的**前端侧根因**):
   *
   *     旧代码:
   *         const res = await camerasApi.createCamera(payload)
   *         await reload()          // ← 只有不抛异常才会走到
   *         return res.camera
   *
   *     若 createCamera 抛异常 (比如后端返回 502 "视频流下发失败"),
   *     则 reload() **根本不会执行** ⇒ store 里仍是旧列表.
   *
   *     而后端此刻其实**已经把摄像头写进 DB 了** (创建是成功的, 只是流没建起来)
   *     ⇒ GET /cameras 能查到它, 但前端 store 里没有
   *     ⇒ 用户看到"保存失败", 侧栏也没有 ⇒ **必须 F5 才能看到摄像头**
   *
   *   ★ 修法: 用 try/finally, 保证**无论成功失败都重载**:
   *     - 成功 → 重载拿到新摄像头 ✔
   *     - 失败 → 同样重载, 把后端已落库的事实同步到 UI ✔
   *       (前端仍会抛错给调用方弹提示, 但列表已经是最新 ⇒ 不需要刷新页面)
   *
   *   ★ 这与后端的修复是**互补**的, 缺一不可:
   *     - 后端修复: 保证 DB 变更一定会广播 (跨标签页/跨机器也能收敛)
   *     - 前端修复: 保证本端在 HTTP 异常时也重拉 (自己刚写的操作立即可见)
   */
  async function create(payload: {
    name: string
    url: string
    protocol?: string
    location?: string
    group_id?: string
    node_id?: string
    enabled?: boolean
    description?: string
    ai_configs?: any[]
  }): Promise<CameraInfo> {
    try {
      const res = await camerasApi.createCamera(payload)
      return res.camera
    } finally {
      // ★ 无论成败都重载: 后端可能已落库 (创建成功但流下发失败 → 502).
      await reload()
    }
  }

  /** 更新摄像头 → 成功后重载
   * ★ 2026-11-05: 同 create —— finally 重载 (失败也可能已改了 DB).
   */
  async function update(
    id: string,
    payload: Partial<{
      name: string
      url: string
      protocol: string
      location: string
      group_id: string
      node_id: string
      enabled: boolean
      description: string
      ai_configs: any[]
    }>,
  ): Promise<void> {
    try {
      await camerasApi.updateCamera(id, payload)
    } finally {
      await reload()
    }
  }

  /** 删除摄像头 → 成功后重载
   * ★ 2026-11-05: 同 create —— finally 重载.
   *   注: 后端 Delete 即使 worker 通知失败也会返回 200 + warning (DB 已删),
   *   此时前端**必须**移除该摄像头, 否则侧栏留着一条幽灵记录.
   */
  async function remove(id: string): Promise<void> {
    try {
      await camerasApi.deleteCamera(id)
    } finally {
      await reload()
    }
  }

  /**
   * 仅更新单个摄像头的状态 (不重拉全表).
   * 用于 WS camera_status 推送: 状态变化频繁, 全表重拉会打断用户操作.
   *
   * ★ 2026-11-05: 用不可变更新 (map + 展开) 而不是直接改对象属性.
   *   原因: cameras.value 是 ref 里的数组, 其元素是 reactive proxy;
   *   直接 `cam.status = x` 虽然能触发响应式, 但这种"就地改"很容易
   *   在 computed 派生对象 (enrichedCameras) 上被误用而丢失更新.
   *   不可变写法明确表达"替换整个数组", 所有派生 computed 必然重算.
   */
  function applyStatus(cameraId: string, status: string): void {
    const idx = cameras.value.findIndex((c) => c.id === cameraId)
    if (idx === -1) {
      // 未知 ID ⇒ 该摄像头可能是别处新增的, 需要拉一次全表
      void reload()
      return
    }
    if (cameras.value[idx].status === status) return
    const next = cameras.value.slice()
    next[idx] = { ...next[idx], status }
    cameras.value = next
  }

  return {
    // State
    cameras,
    groups,
    nodes,
    loading,
    error,
    loaded,
    // Getters
    enrichedCameras,
    cameraCount,
    onlineCount,
    groupNameByID,
    nodeNameByID,
    nodeStatusByID,
    // Actions
    load,
    reload,
    create,
    update,
    remove,
    applyStatus,
    getById,
  }
})
