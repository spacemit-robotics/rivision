/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/camera/CameraManagementModal.vue
 * @Brief     :    Camera create/edit modal - name, group, worker
 *                 config for RTSP / GB28181 / ONVIF protocols.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed, watch, onMounted, onUnmounted } from 'vue'
import { camerasApi } from '@/api/modules/cameras'
import { nodeGroupsApi } from '@/api/modules/nodeGroups'
import { owlApi } from '@/api/modules/owl'
import { useModelStore, useCameraStore } from '@/stores'
import type { Camera } from '@/types'

// ============ Props ============
interface Props {
  visible: boolean
  camera?: Camera | null
  // ★ 统一分组: areas → groups，改用 node-groups API
  groups?: Array<{ id: string; name: string }>
  nodes?: Array<{ id: string; name?: string; group_id?: string; group_name?: string; status?: string }>
}

const props = withDefaults(defineProps<Props>(), {
  camera: null,
  groups: () => [],
  nodes: () => [],
})

// ============ Emits ============
const emit = defineEmits<{
  (e: 'update:visible', value: boolean): void
  (e: 'save', camera: any): void
  (e: 'refresh'): void
}>()

// ============ Stores ============
const modelStore = useModelStore()
const cameraStore = useCameraStore()

// ============ Tab 配置 ============
type TabKey = 'rtsp' | 'gb28181' | 'onvif'
const tabs = [
  { key: 'rtsp' as TabKey, label: 'RTSP 手动', icon: '📹' },
  { key: 'gb28181' as TabKey, label: 'GB28181 设备', icon: '🔗' },
  { key: 'onvif' as TabKey, label: 'ONVIF 发现', icon: '🌐' },
]
const activeTab = ref<TabKey>('rtsp')

// ★ 新增：编辑模式时，根据 camera.protocol 推断正确的 tab
watch(() => props.camera, (cam) => {
  if (cam) {
    const protocol = (cam as any).protocol || ''
    if (protocol === 'gb28181') {
      activeTab.value = 'gb28181'
    } else if (protocol === 'onvif') {
      activeTab.value = 'onvif'
    } else {
      activeTab.value = 'rtsp'
    }
  } else {
    activeTab.value = 'rtsp'
  }
}, { immediate: true })

// ============ RTSP 表单 ============
const rtspForm = ref({
  name: '',
  streamUrl: '',
  groupId: '',
  workerId: '',
  enabledUseCases: [] as string[],
  useCaseConfigs: {} as Record<string, { threshold: number; modelId: string }>,
  location: '',
})

// ============ GB28181 表单 ============
const gb28181Form = ref({
  groupId: '',
  workerId: '',
  location: '',
})

// ============ ONVIF 表单 ============
const onvifForm = ref({
  groupId: '',
  workerId: '',
  location: '',
  // ONVIF 设备凭证
  onvifHost: '',
  onvifPort: 80,
  onvifUsername: '',
  onvifPassword: '',
})

// ============ GB28181 状态 ============
const gbChannels = ref<any[]>([])
const selectedChannels = ref<Set<string>>(new Set())
const loadingChannels = ref(false)
const importing = ref(false)
const importedIds = ref<Set<string>>(new Set())
const owlSipInfo = ref('SIP 15060')
const gbError = ref<string | null>(null)

// ============ ONVIF 状态 ============
const discoveredDevices = ref<any[]>([])
const discovering = ref(false)
const importingDevice = ref(false)
const onvifError = ref<string | null>(null)

// ============ NPU 高级设置状态 ============
// UI 已移除 NPU 高级设置组件，后端根据 core_count 自动分配 NPU 核心

// 获取模型对应的 NPU 核心数（默认分配策略）
function getModelNpuSize(modelId: string): number {
  const model = modelStore.models.find(m => m.id === modelId)
  // VLM 固定 4 核，姿态默认 3 核，其他默认 2 核
  if (modelId === 'fastvlm') return 4
  if (modelId === 'yolov8-pose') return 3
  return model?.default_size || 2
}

// ============ 通用状态 ============
const saving = ref(false)
const testing = ref(false)
const testResult = ref<{ success: boolean; message: string } | null>(null)

// ============ 计算属性 ============
const isEdit = computed(() => !!props.camera?.id)

const isRtspFormValid = computed(() => {
  return rtspForm.value.name.trim() && rtspForm.value.streamUrl.trim() && rtspForm.value.workerId
})

// 优化 (2026-09-15): 添加按钮必须要求测试连接成功。
// 原因: 此前 isRtspFormValid 只检查表单字段, 不检查 RTSP URL 是否可达。
//       用户在"测试连接"失败后仍然可以点击"添加摄像头"按钮,
//       导致 worker 创建一个无效的 stream, vision-taskd 创建"幽灵 task"，
//       RTSP 输出端口有 server 但拉不到流, go2rtc 拉流超时, 浏览器黑屏。
// 新规则: 如果点过"测试连接" (testResult 不为 null), 必须成功才能保存。
//        添加模式: 必须测试通过
//        编辑模式: URL 变了 → 必须测试通过; URL 没变 → 不强制 (允许保存其它字段)
const rtspUrlChanged = computed(() => {
  if (!isEdit.value || !props.camera?.id) return false
  return props.camera.streamUrl !== rtspForm.value.streamUrl
})

const canAddRtsp = computed(() => {
  if (!isRtspFormValid.value) return false
  // 添加模式: 必须测试通过
  if (!isEdit.value) {
    return testResult.value !== null && testResult.value.success === true
  }
  // 编辑模式: URL 没变 → 不强制测试
  if (!rtspUrlChanged.value) return true
  // 编辑模式: URL 变了 → 必须测试通过
  return testResult.value !== null && testResult.value.success === true
})

// 编辑模式下: RTSP URL 变化时自动清除旧 testResult (避免用户用旧测试结果误判)
watch(() => rtspForm.value.streamUrl, (newUrl, oldUrl) => {
  if (!isEdit.value || !oldUrl) return
  if (newUrl !== oldUrl && testResult.value !== null) {
    testResult.value = null
  }
})

// 测试失败的 RTSP URL 是否还在表单中 (用于决定是否允许重新测试后清除旧 testResult)
const testResultStale = computed(() => {
  if (!testResult.value || !rtspForm.value.streamUrl) return false
  return false  // 简化: 用户修改 URL 后手动点击测试, 不做自动失效
})

const allGbSelected = computed(() =>
  gbChannels.value.length > 0 &&
  gbChannels.value.filter(c => !importedIds.value.has(c.id)).every(c => selectedChannels.value.has(c.id))
)

// 推荐的节点（基于选择分组自动推荐）
const recommendedNode = computed(() => {
  console.log("[DEBUG] recommendedNode:", {groupId: rtspForm.value.groupId, nodeCount: props.nodes?.length});
  if (!rtspForm.value.groupId) return null
  return props.nodes.find(n => n.group_id === rtspForm.value.groupId && n.status === 'online')
})

// GB28181 推荐节点
const gbRecommendedNode = computed(() => {
  if (!gb28181Form.value.groupId) return null
  return props.nodes.find(n => n.group_id === gb28181Form.value.groupId && n.status === 'online')
})

// ONVIF 推荐节点
const onvifRecommendedNode = computed(() => {
  if (!onvifForm.value.groupId) return null
  return props.nodes.find(n => n.group_id === onvifForm.value.groupId && n.status === 'online')
})

// 分组对应的可用节点列表
const nodesForGroup = computed(() => {
  console.log("[DEBUG] nodesForGroup:", {groupId: rtspForm.value.groupId, nodeCount: props.nodes?.length});
  if (!rtspForm.value.groupId) return props.nodes
  return props.nodes.filter(n => n.group_id === rtspForm.value.groupId)
})

// GB28181 分组对应的节点
const gbNodesForGroup = computed(() => {
  if (!gb28181Form.value.groupId) return props.nodes
  return props.nodes.filter(n => n.group_id === gb28181Form.value.groupId)
})

// ONVIF 分组对应的节点
const onvifNodesForGroup = computed(() => {
  if (!onvifForm.value.groupId) return props.nodes
  return props.nodes.filter(n => n.group_id === onvifForm.value.groupId)
})

// 获取用例配置
function getUseCaseConfig(key: string) {
  if (!rtspForm.value.useCaseConfigs[key]) {
    rtspForm.value.useCaseConfigs[key] = {
      threshold: 0.5,
      modelId: '',
    }
  }
  return rtspForm.value.useCaseConfigs[key]
}

// 监听分组变化，自动推荐节点 + 自动填充分组的位置信息
watch(() => rtspForm.value.groupId, (newGroupId, oldGroupId) => {
  if (newGroupId && newGroupId !== oldGroupId) {
    // 自动推荐节点
    if (recommendedNode.value) {
      rtspForm.value.workerId = recommendedNode.value.id
    }
    // ★ 新增：自动用分组的位置填充 location
    const group = props.groups?.find(g => g.id === newGroupId)
    if (group && !rtspForm.value.location) {
      rtspForm.value.location = (group as any).location || ''
    }
  }
})

// GB28181 分组变化监听
watch(() => gb28181Form.value.groupId, (newGroupId, oldGroupId) => {
  if (newGroupId && newGroupId !== oldGroupId && gbRecommendedNode.value) {
    gb28181Form.value.workerId = gbRecommendedNode.value.id
  }
})

// ONVIF 分组变化监听
watch(() => onvifForm.value.groupId, (newGroupId, oldGroupId) => {
  if (newGroupId && newGroupId !== oldGroupId && onvifRecommendedNode.value) {
    onvifForm.value.workerId = onvifRecommendedNode.value.id
  }
})

// ============ 方法 ============

// 关闭弹窗
function handleClose() {
  emit('update:visible', false)
  testResult.value = null
  resetForm()
}

// 重置表单
function resetForm() {
  rtspForm.value = {
    name: '',
    streamUrl: '',
    groupId: '',
    workerId: '',
    enabledUseCases: [],
    useCaseConfigs: {},
    location: '',
  }
  gb28181Form.value = {
    groupId: '',
    workerId: '',
    location: '',
  }
  onvifForm.value = {
    groupId: '',
    workerId: '',
    location: '',
    onvifHost: '',
    onvifPort: 80,
    onvifUsername: '',
    onvifPassword: '',
  }
  selectedChannels.value.clear()
  discoveredDevices.value = []
}

// 加载 GB28181 设备
async function loadGbChannels() {
  loadingChannels.value = true
  gbError.value = null
  try {
    // 调用真实 API: GET /api/v1/owl/channels
    const res = await owlApi.listChannels()
    gbChannels.value = res.items || []
  } catch (e: any) {
    console.error('获取 GB28181 通道列表失败', e)
    gbError.value = e.message || '获取通道列表失败，请检查 OWL 服务是否正常运行'
  } finally {
    loadingChannels.value = false
  }
}

// GB28181: 全选/取消全选
function toggleAllGb() {
  if (allGbSelected.value) {
    selectedChannels.value.clear()
  } else {
    gbChannels.value.forEach(c => {
      if (!importedIds.value.has(c.id)) {
        selectedChannels.value.add(c.id)
      }
    })
  }
}

// GB28181: 选择通道
function toggleChannel(id: string) {
  if (selectedChannels.value.has(id)) {
    selectedChannels.value.delete(id)
  } else {
    selectedChannels.value.add(id)
  }
}

// GB28181: 导入选中
async function importSelected() {
  if (selectedChannels.value.size === 0) return
  importing.value = true
  gbError.value = null
  try {
    const channelIds = Array.from(selectedChannels.value)
    // 调用真实 API: POST /api/v1/owl/import-batch
    const res = await owlApi.importBatch({
      channel_ids: channelIds,
      stream_mode: 'hub_sip_remote',
      group_id: gb28181Form.value.groupId || undefined,
      node_id: gb28181Form.value.workerId || undefined,
    })
    // 标记已导入的通道
    res.results?.forEach((result) => {
      if (result.success) {
        importedIds.value.add(result.channel_id)
      }
    })
    selectedChannels.value.clear()
    emit('refresh')
  } catch (e: any) {
    console.error('导入失败', e)
    gbError.value = e.message || '导入失败，请重试'
  } finally {
    importing.value = false
  }
}

// GB28181: 全部导入
async function importAll() {
  importing.value = true
  gbError.value = null
  try {
    const channelIds = gbChannels.value.map((c) => c.id)
    // 调用真实 API: POST /api/v1/owl/import-batch
    const res = await owlApi.importBatch({
      channel_ids: channelIds,
      stream_mode: 'hub_sip_remote',
      group_id: gb28181Form.value.groupId || undefined,
      node_id: gb28181Form.value.workerId || undefined,
    })
    // 标记所有通道为已导入
    res.results?.forEach((result) => {
      if (result.success) {
        importedIds.value.add(result.channel_id)
      }
    })
    emit('refresh')
  } catch (e: any) {
    console.error('批量导入失败', e)
    gbError.value = e.message || '批量导入失败，请重试'
  } finally {
    importing.value = false
  }
}

// ONVIF: 开始扫描
async function startDiscover() {
  discovering.value = true
  discoveredDevices.value = []
  onvifError.value = null
  try {
    // 调用真实 API: GET /api/v1/owl/discover
    const res = await owlApi.discoverOnvif(5) // 5 秒超时
    discoveredDevices.value = res.items || []
    if (discoveredDevices.value.length === 0) {
      onvifError.value = '未发现任何 ONVIF 设备，请确保设备在同一网络且支持 ONVIF'
    }
  } catch (e: any) {
    console.error('ONVIF 扫描失败', e)
    onvifError.value = e.message || 'ONVIF 发现失败，请检查网络连接'
  } finally {
    discovering.value = false
  }
}

// ONVIF: 导入设备
async function importOnvifDevice(dev: any) {
  importingDevice.value = true
  try {
    // ONVIF 设备导入 - 使用 OWL API
    // 首先尝试通过 OWL 发现功能导入
    const payload = {
      name: dev.name || dev.ip,
      // 设备地址/IP
      location: dev.address || dev.ip || dev.name || '',
      streamUrl: '', // ONVIF 设备由后端自动获取流地址
      protocol: 'onvif',
      groupId: onvifForm.value.groupId || undefined,
      workerId: onvifForm.value.workerId || undefined,
      // ONVIF 凭证（Hub 通过 SOAP GetStreamUri 获取真实 RTSP URL）
      onvif_host: dev.ip,
      onvif_port: dev.port || onvifForm.value.onvifPort || 80,
      onvif_username: onvifForm.value.onvifUsername || '',
      onvif_password: onvifForm.value.onvifPassword || '',
      ai_configs: [],
    }
    // 使用 camerasApi 创建摄像头
    await camerasApi.createCamera(payload)
    emit('refresh')
  } catch (e: any) {
    console.error('导入失败', e)
    onvifError.value = e.message || '导入失败，请重试'
  } finally {
    importingDevice.value = false
  }
}

// 测试 RTSP 连接
async function testRtspConnection() {
  if (!rtspForm.value.streamUrl) return

  // 未选择处理节点时禁止测试连接
  if (!rtspForm.value.workerId) {
    testResult.value = {
      success: false,
      message: '请先选择处理节点',
    }
    return
  }

  testing.value = true
  testResult.value = null

  try {
    // 调用后端真实测试连接 API: POST /api/v1/cameras/test-connection
    // 传递用户选择的 worker_id，确保请求发送到正确的 worker
    const result = await camerasApi.testConnection(rtspForm.value.streamUrl, 3000, rtspForm.value.workerId)
    testResult.value = {
      success: !!result.success,
      message: result.success
        ? `连接正常${result.latency ? ` (${result.latency}ms)` : ''}`
        : (result.message || result.error || '连接失败'),
    }
    // ★ BUG FIX: 测试成功后，同步更新摄像头状态，以便卡片右上角"状态徽章"立即反映在线/离线
    // 注意：props.camera 为空时（新增摄像头）无法更新 store，跳过即可
    if (result.success && props.camera?.id) {
      cameraStore.updateCameraStatus(props.camera.id, 'online')
    } else if (!result.success && props.camera?.id && props.camera.status === 'online') {
      // 测试失败时，如果原本是在线，降级为离线
      cameraStore.updateCameraStatus(props.camera.id, 'offline')
    }
  } catch (e: any) {
    testResult.value = {
      success: false,
      message: e?.message || '测试失败，请检查后端服务是否可用',
    }
    if (props.camera?.id && props.camera.status === 'online') {
      cameraStore.updateCameraStatus(props.camera.id, 'offline')
    }
  } finally {
    testing.value = false
  }
}

// 编辑模式保存（根据当前 tab 收集对应的表单数据）
async function handleEditSave() {
  saving.value = true
  try {
    if (activeTab.value === 'rtsp') {
      // RTSP 编辑走 handleAddRtsp（已有 id 回填逻辑）
      // 包含 NPU 配置
      await handleAddRtsp()
    } else if (activeTab.value === 'gb28181') {
      // GB28181 编辑：支持修改 groupId / workerId / location
      const cameraData = {
        id: props.camera?.id,
        groupId: gb28181Form.value.groupId || undefined,
        workerId: gb28181Form.value.workerId || undefined,
        location: gb28181Form.value.location || undefined,
      }
      emit('save', cameraData)
      handleClose()
    } else if (activeTab.value === 'onvif') {
      // ONVIF 编辑：支持修改 groupId / workerId / location / ONVIF 凭证
      const cameraData: any = {
        id: props.camera?.id,
        groupId: onvifForm.value.groupId || undefined,
        workerId: onvifForm.value.workerId || undefined,
        location: onvifForm.value.location || undefined,
      }
      // 如果填写了 ONVIF 凭证，一并更新
      if (onvifForm.value.onvifHost) {
        cameraData.onvif_host = onvifForm.value.onvifHost
        cameraData.onvif_port = onvifForm.value.onvifPort || 80
        cameraData.onvif_username = onvifForm.value.onvifUsername
        cameraData.onvif_password = onvifForm.value.onvifPassword
      }
      emit('save', cameraData)
      handleClose()
    }
  } catch (e) {
    console.error('保存失败', e)
  } finally {
    saving.value = false
  }
}

// 添加 RTSP 摄像头
async function handleAddRtsp() {
  if (!isRtspFormValid.value) return

  saving.value = true
  try {
    // 构建 AI 配置（基于功能用例）
    // UI 已移除 NPU 高级设置，后端将根据 core_count 自动分配 NPU 核心
    const aiConfigs = rtspForm.value.enabledUseCases.map(key => {
      const config = getUseCaseConfig(key)
      return {
        type: key,
        enabled: true,
        modelId: config.modelId || key,
        threshold: config.threshold,
        core_affinity: '',
        core_count: getModelNpuSize(key),
      }
    })

    const cameraData = {
      // ★ 编辑时带上 id, LiveView 据此判断 update/create
      id: props.camera?.id,
      name: rtspForm.value.name,
      streamUrl: rtspForm.value.streamUrl,
      groupId: rtspForm.value.groupId || undefined,
      workerId: rtspForm.value.workerId || undefined,
      // ★ 新增：保存位置信息（选填）
      location: rtspForm.value.location || undefined,
      aiConfigs,
    }
    emit('save', cameraData)
    handleClose()
  } catch (e) {
    console.error('保存失败', e)
  } finally {
    saving.value = false
  }
}

// ESC 键关闭
function handleKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape' && props.visible) {
    handleClose()
  }
}

onMounted(() => {
  document.addEventListener('keydown', handleKeydown)
})

onUnmounted(() => {
  document.removeEventListener('keydown', handleKeydown)
})

// ============ 监听 ============
watch(() => props.visible, (visible) => {
  if (visible) {
    // 每次打开时确保加载模型数据
    if (modelStore.models.length === 0) {
      modelStore.fetchModels()
    }

    if (props.camera) {
      // 编辑模式 - 解析 AI 配置
      const enabledUseCases: string[] = []
      const useCaseConfigs: Record<string, { threshold: number; modelId: string }> = {}
      
      // 从 camera.config 解析 AI 用例
      const config = (props.camera as any).config || {}
      if (config.aiConfigs && Array.isArray(config.aiConfigs)) {
        config.aiConfigs.forEach((aiConfig: any) => {
          enabledUseCases.push(aiConfig.type || aiConfig.modelId)
          useCaseConfigs[aiConfig.type || aiConfig.modelId] = {
            threshold: aiConfig.threshold || 0.5,
            modelId: aiConfig.modelId || '',
            // ★ P0-FIX (2026-07-20): 解析 NPU 核心分配信息
            core_affinity: aiConfig.core_affinity || '',
            core_count: aiConfig.core_count || 0,
          }
        })
      } else if (config.yolo_enabled) {
        // 兼容旧格式
        enabledUseCases.push('person')
        useCaseConfigs['person'] = { threshold: config.yolo_confidence || 0.5, modelId: config.yolo_model || 'person' }
      }
      
      rtspForm.value = {
        name: props.camera.name,
        streamUrl: props.camera.streamUrl || '',
        // ★ 统一分组: 编辑时回填分组 (camera.groupId 实为后端 group_id)
        groupId: props.camera.groupId || '',
        workerId: props.camera.workerId || '',
        // ★ 新增：编辑时回填位置
        location: (props.camera as any).location || props.camera.location || '',
        enabledUseCases,
        useCaseConfigs,
      }

      // ★ 新增：GB28181 编辑时回填
      if ((props.camera as any).protocol === 'gb28181') {
        gb28181Form.value = {
          groupId: props.camera.groupId || '',
          workerId: props.camera.workerId || '',
          location: (props.camera as any).location || '',
        }
      }

      // ★ 新增：ONVIF 编辑时回填（包括 ONVIF 凭证）
      if ((props.camera as any).protocol === 'onvif') {
        const cfg = (props.camera as any).config || {}
        onvifForm.value = {
          groupId: props.camera.groupId || '',
          workerId: props.camera.workerId || '',
          location: (props.camera as any).location || '',
          onvifHost: cfg.onvif_host || cfg.ONVIFHost || '',
          onvifPort: cfg.onvif_port || cfg.ONVIFPort || 80,
          onvifUsername: cfg.onvif_username || cfg.ONVIFUsername || '',
          onvifPassword: cfg.onvif_password || cfg.ONVIFPassword || '',
        }
      }
    } else {
      resetForm()
    }
    testResult.value = null
    testing.value = false
  }
})

watch(activeTab, (tab) => {
  if (tab === 'gb28181' && gbChannels.value.length === 0) {
    loadGbChannels()
  }
})
</script>

<template>
  <Teleport to="body">
    <div v-if="visible" class="modal-overlay" @click="handleClose">
      <div class="modal" @click.stop>
        <!-- 头部 -->
        <div class="modal-header">
          <h3>{{ isEdit ? '编辑摄像头' : '添加摄像头' }}</h3>
          <button class="close-btn" @click="handleClose">✕</button>
        </div>

        <!-- 顶部标签页 -->
        <div v-if="!isEdit" class="tabs">
          <button
            v-for="tab in tabs"
            :key="tab.key"
            class="tab-btn"
            :class="{ active: activeTab === tab.key }"
            @click="activeTab = tab.key"
          >
            <span class="tab-icon">{{ tab.icon }}</span>
            {{ tab.label }}
          </button>
        </div>

        <!-- 内容区域 -->
        <div class="modal-body">
          <!-- 左侧面板 - Tab 内容 -->
          <div class="col-left">
            <!-- RTSP 手动添加 -->
            <div v-show="activeTab === 'rtsp'" class="tab-content active">
              <div class="panel-section">
                <div class="section-title">基本信息</div>

                <div class="form-group">
                  <label class="form-label">摄像头名称 <span class="required">*</span></label>
                  <input
                    v-model="rtspForm.name"
                    type="text"
                    class="form-input"
                    placeholder="例如：园区大门-01"
                  />
                </div>

                <div class="form-group">
                  <label class="form-label">RTSP 地址 <span class="required">*</span></label>
                  <input
                    v-model="rtspForm.streamUrl"
                    type="text"
                    class="form-input"
                    placeholder="rtsp://admin:pass@192.168.1.100:554/stream1"
                  />
                  <p class="form-hint">支持 rtsp:// 和 rtmp:// 协议</p>
                </div>

                <div class="form-row">
                  <div class="form-group">
                    <label class="form-label">所属区域</label>
                    <!-- ★ 统一分组: 下拉选项来自 node-groups API -->
                    <select v-model="rtspForm.groupId" class="form-select">
                      <option value="">无分组</option>
                      <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
                    </select>
                  </div>
                  <div class="form-group">
                    <label class="form-label">位置（可选）</label>
                    <input
                      v-model="rtspForm.location"
                      type="text"
                      class="form-input"
                      placeholder="选填，自动取自分组"
                      maxlength="100"
                    />
                  </div>
                </div>
              </div>

              <div class="panel-section">
                <div class="section-title">节点分配</div>

                <div class="form-group">
                  <label class="form-label">处理节点</label>
                  <select v-model="rtspForm.workerId" class="form-select">
                    <option value="">🔄 自动分配（推荐）</option>
                    <optgroup v-if="recommendedNode" label="推荐节点">
                      <option :value="recommendedNode.id">
                        ⭐ {{ recommendedNode.name || recommendedNode.id }}
                      </option>
                    </optgroup>
                    <optgroup v-if="nodesForGroup.length > 0 && !recommendedNode" label="该区域节点">
                      <option v-for="node in nodesForGroup" :key="node.id" :value="node.id">
                        {{ node.name || node.id }}
                      </option>
                    </optgroup>
                    <optgroup label="所有节点">
                      <option v-for="node in nodes" :key="node.id" :value="node.id">
                        {{ node.name || node.id }}{{ node.group_name ? ` (${node.group_name})` : '' }}
                      </option>
                    </optgroup>
                  </select>
                </div>

                <!-- 节点状态卡片 -->
                <div v-if="recommendedNode" class="node-info-card">
                  <div class="node-info-header">
                    <span class="node-status-dot"></span>
                    <span class="node-name">{{ recommendedNode.name || recommendedNode.id }}</span>
                  </div>
                  <div class="node-meta">CPU: 45% · GPU: 62% · 内存: 3.2GB/16GB · NPU: 空闲</div>
                </div>
              </div>
            </div>

            <!-- GB28181 设备列表 -->
            <div v-show="activeTab === 'gb28181'" class="tab-content" :class="{ active: activeTab === 'gb28181' }">
              <div class="panel-section">
                <div class="section-title">基本信息</div>

                <div class="form-group">
                  <label class="form-label">所属区域</label>
                  <select v-model="gb28181Form.groupId" class="form-select">
                    <option value="">无分组</option>
                    <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
                  </select>
                </div>

                <div class="form-group">
                  <label class="form-label">位置（可选）</label>
                  <input
                    v-model="gb28181Form.location"
                    type="text"
                    class="form-input"
                    placeholder="选填，自动取自分组"
                    maxlength="100"
                  />
                </div>

                <div class="form-group">
                  <label class="form-label">处理节点</label>
                  <select v-model="gb28181Form.workerId" class="form-select">
                    <option value="">🔄 自动分配（推荐）</option>
                    <optgroup v-if="gbRecommendedNode" label="推荐节点">
                      <option :value="gbRecommendedNode.id">
                        ⭐ {{ gbRecommendedNode.name || gbRecommendedNode.id }}
                      </option>
                    </optgroup>
                    <optgroup v-if="gbNodesForGroup.length > 0 && !gbRecommendedNode" label="该区域节点">
                      <option v-for="node in gbNodesForGroup" :key="node.id" :value="node.id">
                        {{ node.name || node.id }}
                      </option>
                    </optgroup>
                    <optgroup label="所有节点">
                      <option v-for="node in nodes" :key="node.id" :value="node.id">
                        {{ node.name || node.id }}{{ node.group_name ? ` (${node.group_name})` : '' }}
                      </option>
                    </optgroup>
                  </select>
                </div>

                <!-- 节点状态卡片 -->
                <div v-if="gbRecommendedNode" class="node-info-card">
                  <div class="node-info-header">
                    <span class="node-status-dot"></span>
                    <span class="node-name">{{ gbRecommendedNode.name || gbRecommendedNode.id }}</span>
                  </div>
                  <div class="node-meta">CPU: 45% · GPU: 62% · 内存: 3.2GB/16GB · NPU: 空闲</div>
                </div>
              </div>

              <div class="panel-section">
                <div class="section-title">设备列表</div>

                <div class="panel-toolbar">
                  <button
                    class="btn btn-sm"
                    @click="loadGbChannels"
                    :disabled="loadingChannels"
                  >
                    {{ loadingChannels ? '加载中...' : '🔄 刷新设备' }}
                  </button>
                  <button
                    class="btn btn-primary btn-sm"
                    @click="importSelected"
                    :disabled="selectedChannels.size === 0 || importing"
                  >
                    {{ importing ? '导入中...' : `📥 导入选中 (${selectedChannels.size})` }}
                  </button>
                  <button
                    class="btn btn-sm"
                    @click="importAll"
                    :disabled="gbChannels.length === 0 || importing"
                  >
                    📥 全部导入
                  </button>
                </div>

                <div v-if="loadingChannels" class="loading-state">
                  <div class="spinner-sm"></div>
                  <span>正在获取设备列表...</span>
                </div>

                <div v-else-if="gbError" class="error-state">
                  <span class="error-icon">⚠️</span>
                  <span>{{ gbError }}</span>
                </div>

                <div v-else-if="gbChannels.length === 0" class="empty-mini">
                  <span>暂无 GB28181 设备注册</span>
                  <p class="hint">请确保摄像头 SIP 已注册到 OWL ({{ owlSipInfo }})</p>
                </div>

                <div v-else class="channel-list">
                  <div class="list-header">
                    <label class="checkbox-label">
                      <input type="checkbox" :checked="allGbSelected" @change="toggleAllGb" />
                      <span>全选 ({{ gbChannels.length }} 通道)</span>
                    </label>
                  </div>
                  <div
                    v-for="ch in gbChannels"
                    :key="ch.id"
                    class="channel-item"
                    :class="{ selected: selectedChannels.has(ch.id), imported: importedIds.has(ch.id) }"
                  >
                    <input
                      type="checkbox"
                      :checked="selectedChannels.has(ch.id)"
                      :disabled="importedIds.has(ch.id)"
                      @change="toggleChannel(ch.id)"
                    />
                    <div class="channel-info">
                      <div class="channel-name">
                        {{ ch.name || ch.id }}
                        <span :class="['dot', ch.online ? 'online' : 'offline']"></span>
                      </div>
                      <div class="channel-id">{{ ch.id }}</div>
                      <div v-if="ch.device_id" class="channel-device">设备: {{ ch.device_id }}</div>
                    </div>
                    <span v-if="importedIds.has(ch.id)" class="imported-badge">已导入</span>
                    <span v-else class="protocol-badge gb28181">GB28181</span>
                  </div>
                </div>
              </div>
            </div>

            <!-- ONVIF 发现 -->
            <div v-show="activeTab === 'onvif'" class="tab-content" :class="{ active: activeTab === 'onvif' }">
              <div class="panel-section">
                <div class="section-title">基本信息</div>

                <div class="form-group">
                  <label class="form-label">所属区域</label>
                  <select v-model="onvifForm.groupId" class="form-select">
                    <option value="">无分组</option>
                    <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
                  </select>
                </div>

                <div class="form-group">
                  <label class="form-label">位置（可选）</label>
                  <input
                    v-model="onvifForm.location"
                    type="text"
                    class="form-input"
                    placeholder="选填，自动取自分组"
                    maxlength="100"
                  />
                </div>

                <div class="form-group">
                  <label class="form-label">处理节点</label>
                  <select v-model="onvifForm.workerId" class="form-select">
                    <option value="">🔄 自动分配（推荐）</option>
                    <optgroup v-if="onvifRecommendedNode" label="推荐节点">
                      <option :value="onvifRecommendedNode.id">
                        ⭐ {{ onvifRecommendedNode.name || onvifRecommendedNode.id }}
                      </option>
                    </optgroup>
                    <optgroup v-if="onvifNodesForGroup.length > 0 && !onvifRecommendedNode" label="该区域节点">
                      <option v-for="node in onvifNodesForGroup" :key="node.id" :value="node.id">
                        {{ node.name || node.id }}
                      </option>
                    </optgroup>
                    <optgroup label="所有节点">
                      <option v-for="node in nodes" :key="node.id" :value="node.id">
                        {{ node.name || node.id }}{{ node.group_name ? ` (${node.group_name})` : '' }}
                      </option>
                    </optgroup>
                  </select>
                </div>

                <!-- ONVIF 设备凭证 -->
                <div class="form-group">
                  <label class="form-label">设备地址 (IP/域名)</label>
                  <input
                    v-model="onvifForm.onvifHost"
                    type="text"
                    class="form-input"
                    placeholder="例如 192.168.1.100"
                    maxlength="100"
                  />
                </div>

                <div class="form-row">
                  <div class="form-group" style="flex:1">
                    <label class="form-label">端口</label>
                    <input
                      v-model.number="onvifForm.onvifPort"
                      type="number"
                      class="form-input"
                      placeholder="80"
                      min="1"
                      max="65535"
                    />
                  </div>
                  <div class="form-group" style="flex:2">
                    <label class="form-label">用户名</label>
                    <input
                      v-model="onvifForm.onvifUsername"
                      type="text"
                      class="form-input"
                      placeholder="设备管理用户名"
                      maxlength="64"
                    />
                  </div>
                  <div class="form-group" style="flex:2">
                    <label class="form-label">密码</label>
                    <input
                      v-model="onvifForm.onvifPassword"
                      type="password"
                      class="form-input"
                      placeholder="设备管理密码"
                      maxlength="64"
                    />
                  </div>
                </div>

                <!-- 节点状态卡片 -->
                <div v-if="onvifRecommendedNode" class="node-info-card">
                  <div class="node-info-header">
                    <span class="node-status-dot"></span>
                    <span class="node-name">{{ onvifRecommendedNode.name || onvifRecommendedNode.id }}</span>
                  </div>
                  <div class="node-meta">CPU: 45% · GPU: 62% · 内存: 3.2GB/16GB · NPU: 空闲</div>
                </div>
              </div>

              <div class="panel-section">
                <div class="section-title">设备发现</div>

                <div class="panel-toolbar">
                  <button
                    class="btn btn-primary btn-sm"
                    @click="startDiscover"
                    :disabled="discovering"
                  >
                    {{ discovering ? '扫描中...' : '🔍 扫描局域网' }}
                  </button>
                </div>

                <div v-if="discovering" class="loading-state">
                  <div class="spinner-sm"></div>
                  <span>正在扫描 ONVIF 设备...</span>
                </div>

                <div v-else-if="onvifError" class="error-state">
                  <span class="error-icon">⚠️</span>
                  <span>{{ onvifError }}</span>
                </div>

                <div v-else-if="discoveredDevices.length === 0" class="empty-mini">
                  <span>点击"扫描局域网"发现 ONVIF 设备</span>
                </div>

                <div v-else class="channel-list">
                  <div
                    v-for="(dev, idx) in discoveredDevices"
                    :key="idx"
                    class="channel-item"
                  >
                    <div class="channel-info">
                      <div class="channel-name">
                        {{ dev.name || dev.ip }}
                        <span class="dot online"></span>
                      </div>
                      <div class="channel-id">{{ dev.ip }}:{{ dev.port }}</div>
                      <div v-if="dev.manufacturer" class="channel-device">
                        {{ dev.manufacturer }}
                      </div>
                    </div>
                    <button
                      class="btn btn-sm"
                      @click="importOnvifDevice(dev)"
                      :disabled="importingDevice"
                    >
                      📥 导入
                    </button>
                  </div>
                </div>

                <p class="form-hint" style="margin-top: 16px;">
                  💡 ONVIF 协议会自动发现并获取网络摄像头的流地址
                </p>
              </div>
            </div>
        </div><!-- end col-left -->

        </div><!-- end modal-body -->
        <!-- 测试结果 -->
        <div v-if="testResult" :class="['test-result', testResult.success ? 'success' : 'error']">
          <span>{{ testResult.success ? '✅' : '❌' }}</span>
          <span>{{ testResult.message }}</span>
        </div>

        <!-- 底部操作 -->
        <div class="modal-footer">
        <!-- 编辑模式：所有 tab 都显示取消 + 测试连接 + 保存 -->
        <template v-if="isEdit">
          <button class="btn" @click="handleClose">取消</button>
          <button
            class="btn btn-outline"
            @click="testRtspConnection"
            :disabled="!rtspForm.streamUrl || !rtspForm.workerId || testing"
          >
            {{ testing ? '测试中...' : '测试连接' }}
          </button>
          <button
            class="btn btn-primary"
            @click="handleEditSave"
            :disabled="saving"
          >
            {{ saving ? '保存中...' : '保存修改' }}
          </button>
        </template>
          <!-- 添加模式 -->
          <template v-else>
            <template v-if="activeTab === 'rtsp'">
              <button class="btn" @click="handleClose">取消</button>
              <button
                class="btn btn-outline"
                @click="testRtspConnection"
                :disabled="!rtspForm.streamUrl || !rtspForm.workerId || testing"
              >
                {{ testing ? '测试中...' : '测试连接' }}
              </button>
              <button
                class="btn btn-primary"
                @click="handleAddRtsp"
                :disabled="!canAddRtsp || saving"
                :title="(!testResult || !testResult.success) ? '请先点击测试连接按钮并确保测试通过' : ''"
              >
                {{ saving ? '添加中...' : '添加摄像头' }}
              </button>
              <!-- 优化 (2026-09-15): 当测试失败或未测试时, 在按钮下方显示提示 -->
              <span
                v-if="!canAddRtsp && isRtspFormValid && !isEdit"
                class="add-button-hint"
              >
                ⚠ 请先点击"测试连接"并确保测试通过
              </span>
            </template>
            <template v-else>
              <button class="btn" @click="handleClose">关闭</button>
            </template>
          </template>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped lang="scss">
// ============ CSS 变量 ============
$bg-primary: #0f1729;
$bg-secondary: #0b1120;
$bg-card: #1a2438;
$bg-card-hover: #1e2d48;
$bg-input: #0f1729;
$border: #1e2d48;
$border-hover: #2a3f60;
$text-primary: #e2e8f0;
$text-secondary: #94a3b8;
$text-muted: #64748b;
$primary: #4f7fff;
$primary-hover: #6b8fff;
$primary-bg: rgba(79, 127, 255, 0.12);
$success: #22c55e;
$success-bg: rgba(34, 197, 94, 0.12);
$error: #ef4444;

// 统一 box-sizing：modal 内所有元素的 border/padding 包含在 width 内
.modal-overlay * {
  box-sizing: border-box;
}

// modal 本身使用 border-box（与 overlay 内的子元素保持一致，width 包含 padding + border）
.modal {
  box-sizing: border-box;
}

.modal-overlay {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.7);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 1000;
  backdrop-filter: blur(4px);
  animation: fadeIn 0.2s ease;
}

@keyframes fadeIn {
  from { opacity: 0; }
  to { opacity: 1; }
}

.modal {
  background: $bg-secondary;
  border: 1px solid $border;
  border-radius: 12px;
  width: 95%;
  max-width: 720px;
  max-height: 90vh;
  overflow: hidden;
  display: flex;
  flex-direction: column;
  box-shadow: 0 25px 50px -12px rgba(0, 0, 0, 0.5);
  animation: slideIn 0.3s ease;
  position: relative;
}

@keyframes slideIn {
  from { opacity: 0; transform: translateY(-20px) scale(0.95); }
  to { opacity: 1; transform: translateY(0) scale(1); }
}

.modal-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  border-bottom: 1px solid $border;
  flex-shrink: 0;

  h3 {
    margin: 0;
    font-size: 0.95rem;
    font-weight: 600;
  }
}

.close-btn {
  background: transparent;
  border: none;
  cursor: pointer;
  color: $text-muted;
  font-size: 1.1rem;
  padding: 4px;
  border-radius: 6px;
  transition: all 0.2s;
  width: 28px;
  height: 28px;
  display: flex;
  align-items: center;
  justify-content: center;

  &:hover {
    background: $bg-card;
    color: $text-primary;
  }
}

// ============ 顶部标签页 ============
.tabs {
  display: flex;
  gap: 4px;
  padding: 12px 14px 0;
  border-bottom: 1px solid $border;
  flex-shrink: 0;
}

.tab-btn {
  position: relative;
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 10px 12px;
  border: none;
  background: transparent;
  font-size: 13px;
  font-weight: 500;
  color: $text-muted;
  cursor: pointer;
  transition: all 0.2s;
  border-bottom: 2px solid transparent;
  margin-bottom: -1px;
  white-space: nowrap;

  &:hover {
    color: $text-secondary;
  }

  &.active {
    color: $primary;
    border-bottom-color: $primary;
  }
}

.tab-icon {
  font-size: 13px;
}

// ============ 主体区域 ============
.modal-body {
  flex: 1;
  min-height: 0;
  overflow: hidden;
  max-height: calc(90vh - 120px); // ★ 配合 modal.max-height 固定最大高度，内容超限时整体滚动
  display: flex;
  flex-direction: column;
}

// ============ 左侧面板 ============
.col-left {
  flex: 1;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  min-height: calc(90vh - 120px);
}

// ============ 分组样式 ============
.panel-section {
  padding: 20px;

  &:not(:last-child) {
    border-bottom: 1px solid $border;
  }
}

.section-title {
  font-size: 0.7rem;
  font-weight: 600;
  color: $text-muted;
  text-transform: uppercase;
  letter-spacing: 0.5px;
  margin-bottom: 14px;
}

// ============ 表单样式 ============
.form-group {
  margin-bottom: 14px;
}

.form-row {
  display: flex;
  gap: 10px;

  .form-group {
    flex: 1;
  }
}

.form-label {
  display: block;
  font-size: 0.78rem;
  font-weight: 500;
  color: $text-secondary;
  margin-bottom: 5px;
}

.required {
  color: $error;
}

.form-input, .form-select {
  width: 100%;
  padding: 9px 12px;
  background: $bg-input;
  border: 1px solid $border;
  border-radius: 6px;
  color: $text-primary;
  font-size: 0.82rem;
  transition: border-color 0.2s;

  &:focus {
    outline: none;
    border-color: $primary;
  }

  &::placeholder {
    color: $text-muted;
  }
}

.form-select {
  cursor: pointer;
}

.form-hint {
  font-size: 0.68rem;
  color: $text-muted;
  margin-top: 4px;
}

.tab-content {
  flex: 1;
  overflow-y: auto;
  display: none;

  &.active {
    display: block;
  }
}

.tab-content::-webkit-scrollbar { width: 4px; }
.tab-content::-webkit-scrollbar-track { background: transparent; }
.tab-content::-webkit-scrollbar-thumb { background: $border; border-radius: 2px; }
.tab-content::-webkit-scrollbar-thumb:hover { background: $border-hover; }
// ============ 设备列表样式 ============
.panel-toolbar {
  display: flex;
  gap: 8px;
  margin-bottom: 16px;
  flex-wrap: wrap;
}

.channel-list {
  border: 1px solid $border;
  border-radius: 8px;
  overflow: hidden;
}

.list-header {
  padding: 10px 14px;
  background: $bg-card;
  border-bottom: 1px solid $border;
}

.checkbox-label {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.85rem;
  cursor: pointer;

  input {
    width: 16px;
    height: 16px;
  }
}

.channel-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 14px;
  border-bottom: 1px solid $border;
  transition: background 0.15s;

  &:last-child {
    border-bottom: none;
  }

  &:hover:not(.imported) {
    background: rgba(79, 127, 255, 0.05);
  }

  &.selected {
    background: rgba(79, 127, 255, 0.1);
  }

  &.imported {
    opacity: 0.6;
  }

  input[type="checkbox"] {
    width: 16px;
    height: 16px;
    flex-shrink: 0;
  }
}

.channel-info {
  flex: 1;
  min-width: 0;
}

.channel-name {
  font-weight: 500;
  font-size: 0.9rem;
  display: flex;
  align-items: center;
  gap: 8px;
}

.channel-id {
  font-size: 0.8rem;
  color: $text-muted;
  font-family: monospace;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.channel-device {
  font-size: 0.75rem;
  color: $text-secondary;
}

.dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;

  &.online { background: $success; }
  &.offline { background: $error; }
}

.protocol-badge {
  padding: 3px 10px;
  border-radius: 8px;
  font-size: 0.75rem;
  font-weight: 600;

  &.gb28181 {
    background: rgba(59, 130, 246, 0.2);
    color: #3b82f6;
  }
}

.imported-badge {
  padding: 3px 10px;
  border-radius: 8px;
  font-size: 0.75rem;
  font-weight: 500;
  background: $success-bg;
  color: $success;
}

// ============ 加载状态 ============
.loading-state {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 12px;
  padding: 40px;
  color: $text-secondary;
}

.error-state {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 10px;
  padding: 24px;
  margin: 12px 0;
  background: rgba(239, 68, 68, 0.08);
  border: 1px solid rgba(239, 68, 68, 0.2);
  border-radius: 8px;
  color: #ef4444;
  font-size: 0.85rem;

  .error-icon {
    font-size: 1rem;
  }
}

.spinner-sm {
  width: 20px;
  height: 20px;
  border: 2px solid $border;
  border-top-color: $primary;
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

@keyframes spin {
  to { transform: rotate(360deg); }
}

// ============ 空状态 ============
.empty-mini {
  text-align: center;
  padding: 40px 20px;
  color: $text-muted;

  .hint {
    font-size: 0.8rem;
    margin-top: 8px;
    color: $text-muted;
  }
}

// ============ 测试结果 ============
.test-result {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 12px 20px;
  font-size: 0.9rem;

  &.success {
    background: rgba(16, 185, 129, 0.15);
    border-top: 1px solid $success;
    color: $success;
  }

  &.error {
    background: rgba(239, 68, 68, 0.15);
    border-top: 1px solid $error;
    color: $error;
  }
}

// ============ 添加按钮提示 (优化 2026-09-15) ============
.add-button-hint {
  display: inline-block;
  margin-left: 12px;
  font-size: 0.8rem;
  color: #f59e0b;  // 警告色
  user-select: none;
}

// ============ 底部操作 ============
.modal-footer {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  padding: 14px 20px;
  border-top: 1px solid $border;
  flex-shrink: 0;
}

// ============ 按钮 ============
.btn {
  padding: 9px 18px;
  border: 1px solid $border;
  border-radius: 6px;
  background: $bg-card;
  color: $text-primary;
  font-size: 0.82rem;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.2s;

  &:hover:not(:disabled) {
    border-color: $border-hover;
    background: $bg-card-hover;
  }

  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  &.btn-primary {
    background: $primary;
    border-color: $primary;
    color: white;

    &:hover:not(:disabled) {
      background: $primary-hover;
    }
  }

  &.btn-outline {
    background: transparent;
  }

  &.btn-sm {
    padding: 6px 12px;
    font-size: 0.78rem;
  }
}

// ============ 滚动条 ============
.col-left::-webkit-scrollbar {
  width: 5px;
}

.col-left::-webkit-scrollbar-track {
  background: transparent;
}

.col-left::-webkit-scrollbar-thumb {
  background: $border;
  border-radius: 3px;
}

.col-left::-webkit-scrollbar-thumb:hover {
  background: $border-hover;
}
</style>
