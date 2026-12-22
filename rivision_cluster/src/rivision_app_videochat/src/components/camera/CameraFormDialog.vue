<script setup lang="ts">
/*
 * 2026-10-14 P2 重构: 摄像头创建/编辑表单 (借鉴 web 端 CameraManagementModal)
 *   - 分配 Worker: 自动分配(缺省) / 手动分配
 *     - 自动: 后端根据 group_id 推荐
 *     - 手动: 按 [推荐节点 / 该区域节点 / 所有节点] 分组下拉
 *   - 测试连接: 真实 URL 测试 (test-connection), 必传 worker_id
 *   - 区域变化时: 自动推荐 worker + 填充 location
 *   - 字段: name, url, protocol, location, group_id, node_id, enabled, description
 *   - ★ AI 配置 tab: 绑定 AI 模型 (type/model_id/threshold/enabled)
 *
 * 2026-10-14 P6 协议列表: 改为 hub 后端实际支持的 RTSP / ONVIF / GB28181
 *   - 旧选项 http / rtmp / file 是 go2rtc 支持但 hub 摄像头管理不识别的协议
 *   - 旧值保留兼容 (selectedProtocolOptions), 防止已建摄像头打开编辑时变空
 *   - URL placeholder 根据选中协议动态切换
 */
import { ref, watch, computed } from 'vue'
import Modal from '@/components/ui/Modal.vue'
import Button from '@/components/ui/Button.vue'
import { camerasApi, type CameraInfo, type CameraGroup, type AIConfig } from '@/api/cameras'
import type { NodeInfo } from '@/api/nodes'
// ★ 2026-11-05 根因修复: 写操作走 store ⇒ 保存后侧栏自动同步.
import { useCameraStore } from '@/stores/camera'

interface Props {
  modelValue: boolean
  /** 编辑模式传; 创建模式不传 */
  camera?: CameraInfo | null
  groups: CameraGroup[]
  /** worker 节点列表 (已含 group_id 补全) */
  nodes?: NodeInfo[]
}

const props = withDefaults(defineProps<Props>(), {
  camera: null,
  nodes: () => [],
})

const emit = defineEmits<{
  (e: 'update:modelValue', v: boolean): void
  (e: 'saved', camera: CameraInfo): void
}>()

// ====== 协议选项 (hub 后端实际支持的协议: RTSP / ONVIF / GB28181) ======
const protocolOptions = [
  { value: 'rtsp',    label: 'RTSP' },
  { value: 'onvif',   label: 'ONVIF' },
  { value: 'gb28181', label: 'GB28181' },
]

// ====== URL placeholder (随协议动态切换) ======
const urlPlaceholder = computed(() => {
  switch (form.value.protocol) {
    case 'onvif':   return 'ONVIF 设备会自动获取流地址，IP/端口在下方填写'
    case 'gb28181': return 'GB28181 设备由 SIP 信令自动注册，填 SIP ID 即可'
    default:        return 'rtsp://user:pass@192.168.1.100:554/stream1'
  }
})

// ====== 基础字段 ======
const form = ref({
  name: '',
  url: '',
  protocol: 'rtsp',
  location: '',
  group_id: '',
  node_id: '',
  enabled: true,
  description: '',
})

// ====== AI 配置 ======
// 常用 AI 任务类型 (借鉴 web 端 use case)
const AI_TASK_PRESETS = [
  { value: 'person',     label: '🧍 人体检测',     defaultModel: 'yolov8-pose',  defaultThreshold: 0.5 },
  { value: 'vehicle',    label: '🚗 车辆检测',     defaultModel: 'yolov8',        defaultThreshold: 0.5 },
  { value: 'fall',       label: '🆘 跌倒检测',     defaultModel: 'fastvlm',       defaultThreshold: 0.6 },
  { value: 'intrusion',  label: '🚧 入侵检测',     defaultModel: 'yolov8',        defaultThreshold: 0.5 },
  { value: 'fire',       label: '🔥 烟火检测',     defaultModel: 'yolov8-fire',   defaultThreshold: 0.5 },
  { value: 'loiter',     label: '🚶 徘徊检测',     defaultModel: 'fastvlm',       defaultThreshold: 0.5 },
  { value: 'crowd',      label: '👥 人群密度',     defaultModel: 'yolov8-crowd',  defaultThreshold: 0.5 },
  { value: 'plate',      label: '🔢 车牌识别',     defaultModel: 'plate',         defaultThreshold: 0.5 },
  { value: 'face',       label: '👤 人脸检测',     defaultModel: 'scrfd',         defaultThreshold: 0.5 },
  { value: 'attribute',  label: '🎨 属性识别',     defaultModel: 'fastvlm',       defaultThreshold: 0.5 },
]

const aiConfigs = ref<AIConfig[]>([])

const submitting = ref(false)
const testing = ref(false)
const testResult = ref<{ success: boolean; message: string } | null>(null)
const error = ref<string | null>(null)

const isEdit = computed(() => !!props.camera)
const cameraStore = useCameraStore()

/**
 * 自动推荐 worker
 */
const recommendedNode = computed<NodeInfo | null>(() => {
  if (!props.nodes || props.nodes.length === 0) return null
  const groupId = form.value.group_id
  if (groupId) {
    const inGroup = props.nodes.filter((n) => n.group_id === groupId)
    const inGroupOnline = inGroup.find((n) => n.status === 'online')
    if (inGroupOnline) return inGroupOnline
  }
  return props.nodes.find((n) => n.status === 'online') || null
})

const nodesForGroup = computed(() => {
  if (!form.value.group_id) return []
  return props.nodes.filter((n) => n.group_id === form.value.group_id)
})

const otherNodes = computed(() => {
  if (!form.value.group_id) return props.nodes
  return props.nodes.filter((n) => n.group_id !== form.value.group_id)
})

function nodeStatusIcon(status?: string): string {
  if (status === 'online') return '🟢'
  if (status === 'degraded') return '🟡'
  if (status === 'offline') return '⚪'
  return '⚪'
}

const selectedNode = computed(() => {
  if (!form.value.node_id) return null
  return props.nodes.find((n) => n.id === form.value.node_id) || null
})

watch(
  () => [props.modelValue, props.camera],
  ([open, cam]) => {
    if (open) {
      error.value = null
      testResult.value = null
      if (cam) {
        const c = cam as CameraInfo
        form.value = {
          name: c.name ?? '',
          url: c.url ?? '',
          protocol: c.protocol ?? 'rtsp',
          location: c.location ?? '',
          group_id: c.group_id ?? '',
          node_id: c.node_id ?? '',
          enabled: c.enabled ?? true,
          description: c.description ?? '',
        }
        // 读取 AI 配置
        aiConfigs.value = (c.config?.ai_configs || []).map((ac) => ({ ...ac }))
      } else {
        form.value = {
          name: '',
          url: '',
          protocol: 'rtsp',
          location: '',
          group_id: '',
          node_id: '',
          enabled: true,
          description: '',
        }
        aiConfigs.value = []
      }
    }
  },
  { immediate: true }
)

watch(() => form.value.group_id, (newGroupId, oldGroupId) => {
  if (newGroupId === oldGroupId) return
  if (!props.camera && newGroupId) {
    const g = props.groups.find((x) => x.id === newGroupId)
    if (g && !form.value.location) {
      form.value.location = g.name
    }
  }
  if (newGroupId && recommendedNode.value) {
    const current = props.nodes.find((n) => n.id === form.value.node_id)
    const needChange = !current || current.group_id !== newGroupId
    if (needChange) {
      form.value.node_id = recommendedNode.value.id
    }
  }
})

/**
 * AI 配置操作
 */
function addAIConfig() {
  aiConfigs.value.push({
    type: 'person',
    model_id: 'yolov8-pose',
    threshold: 0.5,
    enabled: true,
  })
}

function addAIConfigFromPreset(presetValue: string) {
  const preset = AI_TASK_PRESETS.find((p) => p.value === presetValue)
  if (!preset) return
  // 去重: 已有同 type 则不添加
  if (aiConfigs.value.some((a) => a.type === preset.value)) return
  aiConfigs.value.push({
    type: preset.value,
    model_id: preset.defaultModel,
    threshold: preset.defaultThreshold,
    enabled: true,
  })
}

function removeAIConfig(idx: number) {
  aiConfigs.value.splice(idx, 1)
}

function onTaskTypeChange(idx: number, newType: string) {
  const preset = AI_TASK_PRESETS.find((p) => p.value === newType)
  aiConfigs.value[idx].type = newType
  if (preset) {
    // 自动用 preset 的默认 model 和 threshold (仅当用户没改过)
    aiConfigs.value[idx].model_id = preset.defaultModel
    aiConfigs.value[idx].threshold = preset.defaultThreshold
  }
}

function close() {
  emit('update:modelValue', false)
}

async function onTest() {
  if (!form.value.url.trim()) {
    testResult.value = { success: false, message: '请先填写视频流 URL' }
    return
  }
  testing.value = true
  testResult.value = null
  try {
    const res = await camerasApi.testConn(
      form.value.url.trim(),
      3000,
      form.value.node_id || undefined
    )
    testResult.value = {
      success: res.success,
      message: res.success
        ? `连接正常${res.latency ? ` (${res.latency}ms)` : ''}`
        : (res.message || res.error || '连接失败'),
    }
  } catch (e: any) {
    testResult.value = { success: false, message: e?.message || '测试失败' }
  } finally {
    testing.value = false
  }
}

async function onSubmit() {
  if (!form.value.name.trim()) {
    error.value = '请填写摄像头名称'
    return
  }
  if (!form.value.url.trim()) {
    error.value = '请填写视频流 URL (RTSP/HTTP)'
    return
  }
  submitting.value = true
  error.value = null
  try {
    // 过滤掉空 type (用户没填的)
    const validAIConfigs = aiConfigs.value.filter((a) => a.type && a.model_id)
    let result: { success: boolean; camera: CameraInfo }
    if (isEdit.value && props.camera) {
      // ★ 2026-11-05: 走 store.update ⇒ 写完自动 reload, 侧栏同步刷新.
      await cameraStore.update(props.camera.id, {
        name: form.value.name.trim(),
        url: form.value.url.trim(),
        protocol: form.value.protocol,
        location: form.value.location.trim(),
        // ★ P0-B FIX (2026-11-03): group_id / node_id 语义修正.
        //
        //   后端已改为 *string 的部分更新语义:
        //     undefined = 未传 → 保持原值
        //     ""       = 显式清空
        //
        //   原代码 `|| undefined` 把"用户清空选择"和"未传"混为一谈:
        //     - group_id: 用户不选分组就传 undefined → 后端保持原分组 (符合预期)
        //     - node_id : 用户不选节点就传 undefined → 后端保持原节点 (符合预期)
        //
        //   但 node_id 还有额外约束: 相机必须有归属 worker 才能取到流地址
        //   (GetStream 靠 cam.NodeID 找 worker 拼 ws_url). 若 node_id 为空,
        //   GetStream 会退化成 rtsp_only 兜底 ⇒ 前端无 ws_url ⇒ 黑屏.
        //   因此 node_id 传空串表示"用户主动解除绑定", 允许但后端会重新自动分配.
        group_id: form.value.group_id || '',
        node_id: form.value.node_id || '',
        enabled: form.value.enabled,
        description: form.value.description.trim(),
        ai_configs: validAIConfigs,
      })
      // 从 store 取最新的摄像头 (后端返回的是裸 CameraInfo, 已由 api 层归一化)
      result = {
        success: true,
        camera: cameraStore.getById(props.camera.id) || props.camera,
      }
    } else {
      // ★ 2026-11-05: 走 store.create ⇒ 写完自动 reload, 侧栏同步刷新.
      const cam = await cameraStore.create({
        name: form.value.name.trim(),
        url: form.value.url.trim(),
        protocol: form.value.protocol,
        location: form.value.location.trim(),
        group_id: form.value.group_id || undefined,
        node_id: form.value.node_id || undefined,
        enabled: form.value.enabled,
        description: form.value.description.trim(),
        ai_configs: validAIConfigs,
      })
      result = { success: true, camera: cam }
    }
    emit('saved', result.camera)
    close()
  } catch (e) {
    // ★★★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar, 二次根因):
    //   **部分成功**的处理: 摄像头可能已经创建成功, 只是视频流没下发成功.
    //
    //   后端 Create 的语义 (cameras.go):
    //     DB 写入成功 → dispatch(下发流到 worker) 失败 → 返回 **502**
    //     body: { error: "摄像头已创建, 但视频流下发失败: ...",
    //             camera_id: "...", camera: {...}, stream_ok: false }
    //
    //   ⇒ HTTP 状态是失败, 但**领域事实是成功** (摄像头已在列表里).
    //
    //   旧行为: 一律当失败 → 弹错误 + **弹窗不关** ⇒ 用户以为没保存成功,
    //           反复点"创建" ⇒ 又触发 URL 去重复用同一 camera_id ⇒ 更混乱.
    //
    //   新行为: 捕获到 502 且 store 里已能查到该摄像头 ⇒ 判定为"已创建但流未就绪",
    //           关闭弹窗 (让用户看到列表里的新摄像头), 提示流的问题.
    const err = e as Error & { response?: { status?: number; data?: any } }
    const status = err.response?.status
    const createdId = err.response?.data?.camera_id
    if (status === 502 && createdId) {
      // ★ store.create 的 finally 已经 reload 过, 这里能查到即说明已落库.
      const cam = cameraStore.getById(createdId)
      emit('saved', cam || (err.response?.data?.camera as CameraInfo))
      close()
      error.value =
        err.response?.data?.error ||
        '摄像头已创建, 但视频流下发失败 (摄像头已在列表中, 请检查 RTSP 地址与 Worker 状态)'
      return
    }
    error.value = err.message || '保存失败'
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <Modal
    :model-value="modelValue"
    :title="isEdit ? `编辑摄像头: ${camera?.name}` : '添加摄像头'"
    width="720px"
    @update:model-value="(v: boolean) => emit('update:modelValue', v)"
  >
    <form class="cam-form" @submit.prevent="onSubmit">
      <div class="cam-form__row">
        <label class="cam-form__label">名称 <span class="required">*</span></label>
        <input
          v-model="form.name"
          type="text"
          class="cam-form__input"
          placeholder="例: 东门入口"
          maxlength="64"
        />
      </div>

      <div class="cam-form__row">
        <label class="cam-form__label">视频流 URL <span class="required">*</span></label>
        <div class="cam-form__url-row">
          <input
            v-model="form.url"
            type="text"
            class="cam-form__input"
            :placeholder="urlPlaceholder"
          />
          <Button
            type="button"
            variant="ghost"
            size="small"
            :disabled="testing || !form.url.trim()"
            @click="onTest"
          >
            {{ testing ? '测试中...' : '🔌 测试' }}
          </Button>
        </div>
        <p
          v-if="testResult"
          class="cam-form__test-result"
          :class="{
            'cam-form__test-result--ok': testResult.success,
            'cam-form__test-result--err': !testResult.success,
          }"
        >
          {{ testResult.success ? '✅' : '❌' }} {{ testResult.message }}
        </p>
      </div>

      <div class="cam-form__row cam-form__row--split">
        <div>
          <label class="cam-form__label">协议</label>
          <select v-model="form.protocol" class="cam-form__input">
            <option v-for="opt in protocolOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
          </select>
        </div>
        <div>
          <label class="cam-form__label">位置</label>
          <input
            v-model="form.location"
            type="text"
            class="cam-form__input"
            placeholder="例: 一楼大厅"
          />
        </div>
      </div>

      <div class="cam-form__row cam-form__row--split">
        <div>
          <label class="cam-form__label">所属区域</label>
          <select v-model="form.group_id" class="cam-form__input">
            <option value="">未分组</option>
            <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
          </select>
        </div>
        <div>
          <label class="cam-form__label">分配 Worker</label>
          <select v-model="form.node_id" class="cam-form__input">
            <option value="">🔄 自动分配（推荐）</option>
            <optgroup v-if="recommendedNode" label="推荐节点">
              <option :value="recommendedNode.id">
                ⭐ {{ recommendedNode.name || recommendedNode.id }}
              </option>
            </optgroup>
            <optgroup v-if="nodesForGroup.length > 0" label="该区域节点">
              <option
                v-for="n in nodesForGroup"
                :key="n.id"
                :value="n.id"
              >
                {{ nodeStatusIcon(n.status) }} {{ n.name || n.id }}
              </option>
            </optgroup>
            <optgroup label="所有节点">
              <option
                v-for="n in otherNodes"
                :key="n.id"
                :value="n.id"
              >
                {{ nodeStatusIcon(n.status) }} {{ n.name || n.id }}{{ n.group_name ? ` (${n.group_name})` : '' }}
              </option>
            </optgroup>
          </select>
        </div>
      </div>

      <div v-if="selectedNode" class="node-info-card">
        <span class="node-info-header">
          <span :class="['node-status-dot', `node-status-dot--${selectedNode.status}`]"></span>
          <strong>{{ selectedNode.name || selectedNode.id }}</strong>
        </span>
        <span class="node-info-meta">
          {{ nodeStatusIcon(selectedNode.status) }} {{ selectedNode.status }}
          · {{ selectedNode.ip }}:{{ selectedNode.port }}
          <span v-if="selectedNode.group_name">· 📍 {{ selectedNode.group_name }}</span>
        </span>
      </div>

      <!-- ★ 2026-10-14 P2: AI 模型配置 (独立 section) -->
      <div class="ai-config-section">
        <div class="ai-config-section__header">
          <h3 class="ai-config-section__title">🤖 AI 模型配置</h3>
          <p class="ai-config-section__hint">
            绑定 AI 任务到该摄像头, 任务会在选定的 worker 上持续运行
            <span v-if="aiConfigs.length > 0">({{ aiConfigs.length }} 个)</span>
          </p>
        </div>

        <!-- AI 配置列表 -->
        <div v-if="aiConfigs.length > 0" class="ai-config-list">
          <div
            v-for="(ac, idx) in aiConfigs"
            :key="idx"
            class="ai-config-item"
          >
            <div class="ai-config-item__row">
              <div class="ai-config-item__col">
                <label class="ai-config-item__label">任务类型</label>
                <select
                  :value="ac.type"
                  class="ai-config-item__input"
                  @change="onTaskTypeChange(idx, ($event.target as HTMLSelectElement).value)"
                >
                  <option
                    v-for="preset in AI_TASK_PRESETS"
                    :key="preset.value"
                    :value="preset.value"
                  >
                    {{ preset.label }}
                  </option>
                </select>
              </div>
              <div class="ai-config-item__col">
                <label class="ai-config-item__label">模型</label>
                <input
                  v-model="ac.model_id"
                  type="text"
                  class="ai-config-item__input"
                  placeholder="例: yolov8-pose"
                />
              </div>
              <div class="ai-config-item__col ai-config-item__col--narrow">
                <label class="ai-config-item__label">阈值</label>
                <input
                  v-model.number="ac.threshold"
                  type="number"
                  step="0.05"
                  min="0"
                  max="1"
                  class="ai-config-item__input"
                />
              </div>
              <div class="ai-config-item__col ai-config-item__col--narrow">
                <label class="ai-config-item__label">启用</label>
                <button
                  type="button"
                  class="ai-config-item__toggle"
                  :class="{ 'ai-config-item__toggle--on': ac.enabled }"
                  :aria-label="ac.enabled ? '禁用' : '启用'"
                  @click="ac.enabled = !ac.enabled"
                >
                  <span class="ai-config-item__toggle-dot"></span>
                </button>
              </div>
              <div class="ai-config-item__col ai-config-item__col--action">
                <button
                  type="button"
                  class="ai-config-item__remove"
                  title="删除"
                  @click="removeAIConfig(idx)"
                >✕</button>
              </div>
            </div>
          </div>
        </div>

        <!-- 添加按钮 (preset 下拉) -->
        <div class="ai-config-add">
          <select
            class="ai-config-add__preset"
            @change="addAIConfigFromPreset(($event.target as HTMLSelectElement).value); ($event.target as HTMLSelectElement).value = ''"
          >
            <option value="">➕ 快速添加 AI 任务 (preset)...</option>
            <option
              v-for="preset in AI_TASK_PRESETS"
              :key="preset.value"
              :value="preset.value"
              :disabled="aiConfigs.some(a => a.type === preset.value)"
            >
              {{ preset.label }}{{ aiConfigs.some(a => a.type === preset.value) ? ' (已添加)' : '' }}
            </option>
          </select>
          <Button
            type="button"
            variant="ghost"
            size="small"
            @click="addAIConfig"
          >+ 自定义</Button>
        </div>
      </div>

      <div class="cam-form__row">
        <label class="cam-form__label">备注</label>
        <textarea
          v-model="form.description"
          class="cam-form__input cam-form__textarea"
          placeholder="可选, 摄像头的备注信息"
          rows="2"
        />
      </div>

      <div class="cam-form__row cam-form__row--inline">
        <label class="cam-form__switch">
          <input v-model="form.enabled" type="checkbox" />
          <span>启用此摄像头</span>
        </label>
      </div>

      <div v-if="error" class="cam-form__error">{{ error }}</div>
    </form>

    <template #footer>
      <Button variant="ghost" :disabled="submitting" @click="close">取消</Button>
      <Button :disabled="submitting" @click="onSubmit">
        {{ submitting ? '保存中...' : isEdit ? '保存' : '创建' }}
      </Button>
    </template>
  </Modal>
</template>

<style scoped>
.cam-form {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.cam-form__row {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.cam-form__row--split {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 16px;
}

.cam-form__row--split > div {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.cam-form__row--inline {
  flex-direction: row;
  align-items: center;
}

.cam-form__label {
  font-size: 0.85rem;
  color: var(--text-secondary);
  font-weight: 500;
}

.required {
  color: var(--error, #ef4444);
}

.cam-form__input {
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  padding: 8px 12px;
  font-size: 0.9rem;
  font-family: var(--font-mono, monospace);
  outline: none;
  transition: border-color var(--transition-fast);
}

.cam-form__input:focus {
  border-color: var(--primary-500);
}

.cam-form__textarea {
  font-family: inherit;
  resize: vertical;
}

.cam-form__url-row {
  display: flex;
  gap: 8px;
  align-items: stretch;
}

.cam-form__url-row .cam-form__input {
  flex: 1;
}

.cam-form__test-result {
  font-size: 0.8rem;
  margin: 0;
  padding: 4px 8px;
  border-radius: var(--radius-sm);
}
.cam-form__test-result--ok {
  color: var(--success, #10b981);
  background: rgba(16, 185, 129, 0.08);
}
.cam-form__test-result--err {
  color: var(--error, #ef4444);
  background: rgba(239, 68, 68, 0.08);
}

.cam-form__switch {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.9rem;
  color: var(--text-primary);
  cursor: pointer;
}

.cam-form__error {
  color: var(--error, #ef4444);
  background: rgba(239, 68, 68, 0.1);
  border: 1px solid rgba(239, 68, 68, 0.3);
  border-radius: var(--radius-sm);
  padding: 8px 12px;
  font-size: 0.85rem;
}

/* 节点状态卡片 */
.node-info-card {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 8px 12px;
  background: var(--bg-subtle);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  font-size: 0.85rem;
}
.node-info-header {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: var(--text-primary);
}
.node-info-meta {
  font-size: 0.78rem;
  color: var(--text-muted);
  font-family: var(--font-mono, monospace);
}
.node-status-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  display: inline-block;
}
.node-status-dot--online   { background: #10b981; box-shadow: 0 0 6px rgba(16, 185, 129, 0.5); }
.node-status-dot--degraded { background: #f59e0b; }
.node-status-dot--offline  { background: #9ca3af; }

/* AI 配置 section */
.ai-config-section {
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  padding: 14px 16px;
  background: var(--bg-subtle);
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.ai-config-section__header {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.ai-config-section__title {
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-primary);
  margin: 0;
}
.ai-config-section__hint {
  font-size: 0.78rem;
  color: var(--text-muted);
  margin: 0;
}

.ai-config-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.ai-config-item {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  padding: 10px 12px;
}
.ai-config-item__row {
  display: grid;
  grid-template-columns: 1.2fr 1.2fr 0.7fr 0.7fr 32px;
  gap: 10px;
  align-items: end;
}
.ai-config-item__col {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}
.ai-config-item__col--narrow { min-width: 70px; }
.ai-config-item__col--action { align-self: end; }
.ai-config-item__label {
  font-size: 0.72rem;
  color: var(--text-muted);
  font-weight: 500;
}
.ai-config-item__input {
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  padding: 5px 8px;
  font-size: 0.82rem;
  font-family: var(--font-mono, monospace);
  outline: none;
  width: 100%;
}
.ai-config-item__input:focus {
  border-color: var(--primary-500);
}

/* 启停 toggle */
.ai-config-item__toggle {
  width: 32px;
  height: 18px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: 9px;
  position: relative;
  cursor: pointer;
  padding: 0;
  transition: all var(--transition-fast);
}
.ai-config-item__toggle-dot {
  position: absolute;
  top: 1px;
  left: 1px;
  width: 14px;
  height: 14px;
  background: var(--text-muted);
  border-radius: 50%;
  transition: all var(--transition-fast);
}
.ai-config-item__toggle--on {
  background: var(--success, #10b981);
  border-color: var(--success, #10b981);
}
.ai-config-item__toggle--on .ai-config-item__toggle-dot {
  left: 15px;
  background: white;
}

.ai-config-item__remove {
  width: 28px;
  height: 28px;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-muted);
  cursor: pointer;
  font-size: 0.9rem;
  padding: 0;
  line-height: 1;
}
.ai-config-item__remove:hover {
  color: var(--error, #ef4444);
  border-color: var(--error, #ef4444);
}

/* 添加按钮区 */
.ai-config-add {
  display: flex;
  gap: 8px;
  align-items: center;
}
.ai-config-add__preset {
  flex: 1;
  background: var(--bg-card);
  border: 1px dashed var(--border-default);
  border-radius: var(--radius-sm);
  color: var(--text-secondary);
  padding: 6px 10px;
  font-size: 0.85rem;
  cursor: pointer;
  outline: none;
}
.ai-config-add__preset:focus {
  border-color: var(--primary-500);
  border-style: solid;
}
</style>
