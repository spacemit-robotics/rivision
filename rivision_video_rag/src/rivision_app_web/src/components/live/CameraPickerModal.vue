<script setup lang="ts">
/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/live/CameraPickerModal.vue
 * @Brief     :    Modal picker used by LiveView to fill a grid slot.
 *                 Excludes already-pinned cameras so the same camera
 *                 can't appear in two slots simultaneously.
 *------------------------------------------------------------------------------
 */
/**
 * CameraPickerModal - 摄像头选择器弹窗
 * 
 * 用于在 grid slot 中选择摄像头。
 * 支持搜索、分组过滤、状态过滤。
 */
import { ref, computed } from 'vue'
import type { Camera } from '@/types'

// ============ Props ============
interface Props {
  visible: boolean  // v-model 双向绑定
  cameras: Camera[]
  groups: Array<{ id: string; name: string }>
  excludeCameraIds?: string[]  // 排除的摄像头（已在其他 slot 中的）
}

const props = withDefaults(defineProps<Props>(), {
  excludeCameraIds: () => [],
})

const emit = defineEmits<{
  (e: 'update:visible', value: boolean): void
  (e: 'select', cameraId: string): void
}>()

// ============ 状态 ============
const searchQuery = ref('')
const filterGroup = ref('')
const filterStatus = ref('')

// ============ 计算属性 ============
const filteredCameras = computed(() => {
  return props.cameras.filter(cam => {
    // 排除已在其他 slot 的摄像头
    if (props.excludeCameraIds.includes(cam.id)) return false

    // 搜索过滤
    if (searchQuery.value && !cam.name.toLowerCase().includes(searchQuery.value.toLowerCase())) {
      return false
    }

    // 分组过滤
    if (filterGroup.value && cam.groupId !== filterGroup.value) {
      return false
    }

    // 状态过滤
    if (filterStatus.value) {
      if (filterStatus.value === 'online' && cam.status !== 'online') return false
      if (filterStatus.value === 'offline' && cam.status !== 'offline') return false
    }

    return true
  })
})

// ============ 方法 ============
function handleSelect(cameraId: string) {
  emit('select', cameraId)
  emit('update:visible', false)
}

function handleClose() {
  emit('update:visible', false)
}

function getGroupName(groupId?: string): string {
  if (!groupId) return '-'
  const group = props.groups.find(g => g.id === groupId)
  return group?.name || '-'
}

function getStatusClass(status?: string): string {
  if (status === 'online') return 'online'
  if (status === 'offline') return 'offline'
  return 'offline'
}
</script>

<template>
  <Teleport to="body">
    <div v-if="visible" class="modal-overlay" @click.self="handleClose">
      <div class="picker-modal">
        <!-- 头部 -->
        <div class="modal-header">
          <h3>选择摄像头</h3>
          <button class="close-btn" @click="handleClose">✕</button>
        </div>

        <!-- 提示：当前已选数量 -->
        <div v-if="props.excludeCameraIds.length > 0" class="picker-hint">
          <span class="hint-icon">ℹ️</span>
          <span>
            已有 <strong>{{ props.excludeCameraIds.length }}</strong> 个摄像头在画面中（不可重复选择），
            当前显示 <strong>{{ filteredCameras.length }}</strong> 个可选
          </span>
        </div>

        <!-- 搜索和过滤工具栏 -->
        <div class="picker-toolbar">
          <div class="search-box">
            <span class="search-icon">🔍</span>
            <input
              v-model="searchQuery"
              type="text"
              placeholder="搜索摄像头名称..."
              class="search-input"
            />
          </div>
          <select v-model="filterGroup" class="filter-select">
            <option value="">全部区域</option>
            <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
          </select>
          <select v-model="filterStatus" class="filter-select">
            <option value="">全部状态</option>
            <option value="online">在线</option>
            <option value="offline">离线</option>
          </select>
        </div>

        <!-- 摄像头列表 -->
        <div class="picker-body">
          <div v-if="filteredCameras.length === 0" class="picker-empty">
            <span v-if="cameras.length === 0">暂无摄像头，请先添加摄像头</span>
            <span v-else-if="props.excludeCameraIds.length === cameras.length">
              所有摄像头都已在画面中
            </span>
            <span v-else>没有匹配的摄像头</span>
          </div>
          <div
            v-for="cam in filteredCameras"
            :key="cam.id"
            class="camera-item"
            @click="handleSelect(cam.id)"
          >
            <div class="camera-info">
              <div class="camera-name">
                <span class="status-dot" :class="getStatusClass(cam.status)"></span>
                {{ cam.name }}
              </div>
              <div class="camera-meta">
                <span class="meta-tag">{{ getGroupName(cam.groupId) }}</span>
                <span class="meta-tag" :class="getStatusClass(cam.status)">
                  {{ cam.status === 'online' ? '在线' : '离线' }}
                </span>
              </div>
            </div>
            <div class="camera-action">
              <span class="select-icon">➕</span>
            </div>
          </div>
        </div>

        <!-- 统计 -->
        <div class="picker-footer">
          <span>
            共 {{ filteredCameras.length }} 个可选
            <span v-if="props.excludeCameraIds.length > 0" class="footer-excluded">
              · 已占用 {{ props.excludeCameraIds.length }} 个
            </span>
          </span>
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
$success: #22c55e;
$error: #ef4444;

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

.picker-modal {
  width: 560px;
  max-width: 90vw;
  max-height: 80vh;
  background: $bg-secondary;
  border-radius: 12px;
  border: 1px solid $border;
  display: flex;
  flex-direction: column;
  animation: slideUp 0.2s ease;
  overflow: hidden;
}

@keyframes slideUp {
  from { transform: translateY(20px); opacity: 0; }
  to { transform: translateY(0); opacity: 1; }
}

.modal-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px 20px;
  border-bottom: 1px solid $border;

  h3 {
    margin: 0;
    font-size: 1rem;
    font-weight: 600;
    color: $text-primary;
  }

  .close-btn {
    background: none;
    border: none;
    color: $text-muted;
    font-size: 1.2rem;
    cursor: pointer;
    padding: 4px;
    border-radius: 4px;

    &:hover {
      background: $bg-card;
      color: $text-primary;
    }
  }
}

.picker-hint {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 20px;
  background: rgba(79, 127, 255, 0.1);
  border-bottom: 1px solid rgba(79, 127, 255, 0.2);
  font-size: 0.8rem;
  color: $text-secondary;

  .hint-icon {
    font-size: 0.9rem;
  }

  strong {
    color: $primary;
    font-weight: 600;
  }
}

.picker-toolbar {
  display: flex;
  gap: 10px;
  padding: 12px 20px;
  border-bottom: 1px solid $border;
  background: $bg-primary;
}

.search-box {
  flex: 1;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 7px 12px;
  background: $bg-card;
  border: 1px solid $border;
  border-radius: 6px;

  .search-icon {
    font-size: 0.8rem;
    opacity: 0.6;
  }

  .search-input {
    flex: 1;
    background: transparent;
    border: none;
    color: $text-primary;
    font-size: 0.85rem;
    outline: none;

    &::placeholder {
      color: $text-muted;
    }
  }
}

.filter-select {
  padding: 7px 12px;
  background: $bg-card;
  border: 1px solid $border;
  border-radius: 6px;
  color: $text-primary;
  font-size: 0.8rem;
  cursor: pointer;
  outline: none;

  &:hover {
    border-color: $border-hover;
  }

  option {
    background: $bg-card;
  }
}

.picker-body {
  flex: 1;
  overflow-y: auto;
  padding: 8px;

  &::-webkit-scrollbar {
    width: 6px;
  }

  &::-webkit-scrollbar-track {
    background: transparent;
  }

  &::-webkit-scrollbar-thumb {
    background: $border;
    border-radius: 3px;

    &:hover {
      background: $border-hover;
    }
  }
}

.picker-empty {
  display: flex;
  align-items: center;
  justify-content: center;
  height: 200px;
  color: $text-muted;
  font-size: 0.9rem;
}

.camera-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 12px 16px;
  background: $bg-card;
  border-radius: 8px;
  margin-bottom: 6px;
  cursor: pointer;
  transition: all 0.15s ease;
  border: 1px solid transparent;

  &:hover {
    background: $bg-card-hover;
    border-color: $primary;

    .select-icon {
      opacity: 1;
      transform: scale(1);
    }
  }
}

.camera-info {
  flex: 1;
  min-width: 0;
}

.camera-name {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.9rem;
  font-weight: 500;
  color: $text-primary;
  margin-bottom: 6px;

  .status-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    flex-shrink: 0;

    &.online { background: $success; }
    &.offline { background: $error; }
  }
}

.camera-meta {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;

  .meta-tag {
    font-size: 0.72rem;
    padding: 2px 8px;
    background: $bg-primary;
    border-radius: 4px;
    color: $text-muted;

    &.online { color: $success; }
    &.offline { color: $error; }
  }
}

.camera-action {
  .select-icon {
    font-size: 1.2rem;
    opacity: 0;
    transform: scale(0.8);
    transition: all 0.15s ease;
    color: $primary;
  }
}

.picker-footer {
  padding: 12px 20px;
  border-top: 1px solid $border;
  font-size: 0.8rem;
  color: $text-muted;
  text-align: center;

  .footer-excluded {
    color: $text-muted;
    opacity: 0.8;
  }
}
</style>
