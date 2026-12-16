/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/search/CameraSelector.vue
 * @Brief     :    Camera scoping widget - single / multi / all. Mirrors
 *                 the filter into the searchStore so the underlying query
 *                 reflects the scope.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed, onMounted, watch } from 'vue'
import { useCameraStore, useSearchStore } from '@/stores'
import type { Camera } from '@/types'

const cameraStore = useCameraStore()
const searchStore = useSearchStore()

// 视频源选择模式
type SourceMode = 'all' | 'single' | 'multiple'
const sourceMode = ref<SourceMode>('single')
const selectedCameraIds = ref<string[]>([])
const selectAllState = ref(false)

const cameraCount = computed(() => cameraStore.cameras.length)

// 快速选择区域
const quickAreas = [
  { name: '仓库', icon: '🏭', areas: ['仓库', '仓储'] },
  { name: '停车场', icon: '🅿️', areas: ['停车场', '停车'] },
  { name: '大厅', icon: '🏢', areas: ['大厅', '办公区', '前台'] },
  { name: '全部', icon: '🏠', areas: [] },
]

// 按区域分组
const camerasByArea = computed(() => {
  const grouped: Record<string, Camera[]> = {}
  cameraStore.cameras.forEach((camera) => {
    const area = camera.groupId || '未分组'
    if (!grouped[area]) {
      grouped[area] = []
    }
    grouped[area].push(camera)
  })
  return grouped
})

onMounted(async () => {
  await cameraStore.fetchCameras()
  // 初始化选中第一个摄像头
  if (cameraStore.cameras.length > 0 && selectedCameraIds.value.length === 0) {
    selectedCameraIds.value = [cameraStore.cameras[0].id]
    searchStore.setCameras(selectedCameraIds.value)
  }
})

// 监听模式变化
watch(sourceMode, (mode) => {
  if (mode === 'all') {
    selectedCameraIds.value = []
    searchStore.setCameras([])
  } else if (mode === 'single') {
    // 单选模式，只保留第一个
    if (selectedCameraIds.value.length > 1) {
      selectedCameraIds.value = [selectedCameraIds.value[0]]
      searchStore.setCameras(selectedCameraIds.value)
    }
  }
})

// 切换摄像头选中状态
const toggleCamera = (cameraId: string) => {
  const index = selectedCameraIds.value.indexOf(cameraId)

  if (sourceMode.value === 'single') {
    selectedCameraIds.value = [cameraId]
  } else {
    if (index === -1) {
      selectedCameraIds.value.push(cameraId)
    } else {
      selectedCameraIds.value.splice(index, 1)
    }
  }

  // 同步到 store
  searchStore.setCameras(sourceMode.value === 'all' ? [] : selectedCameraIds.value)

  // 更新全选状态
  selectAllState.value = selectedCameraIds.value.length === cameraCount.value
}

// 全选/取消全选
const toggleSelectAll = () => {
  if (selectAllState.value) {
    selectedCameraIds.value = []
    selectAllState.value = false
  } else {
    selectedCameraIds.value = cameraStore.cameras.map((c) => c.id)
    selectAllState.value = true
  }
  searchStore.setCameras(selectedCameraIds.value)
}

// 按区域快速选择
const selectByArea = (areas: string[]) => {
  if (areas.length === 0) {
    // 全选
    selectAllState.value = true
    selectedCameraIds.value = cameraStore.cameras.map((c) => c.id)
  } else {
    // 按区域筛选
    selectedCameraIds.value = cameraStore.cameras
      .filter((c) => areas.some((area) => c.groupId?.includes(area)))
      .map((c) => c.id)
    selectAllState.value = selectedCameraIds.value.length === cameraCount.value
  }
  searchStore.setCameras(selectedCameraIds.value)
}

// 移除选中的摄像头
const removeCamera = (cameraId: string) => {
  const index = selectedCameraIds.value.indexOf(cameraId)
  if (index !== -1) {
    selectedCameraIds.value.splice(index, 1)
    searchStore.setCameras(selectedCameraIds.value)
    selectAllState.value = selectedCameraIds.value.length === cameraCount.value
  }
}

// 获取选中摄像头的名称
const selectedCameraNames = computed(() => {
  return cameraStore.cameras
    .filter((c) => selectedCameraIds.value.includes(c.id))
    .map((c) => c.name)
})
</script>

<template>
  <div class="camera-selector">
    <!-- 头部 -->
    <div class="selector-header">
      <div class="selector-title">
        <span class="title-icon">📹</span>
        <span>视频源选择</span>
      </div>
      <div class="selector-count">
        共 <span class="count-value">{{ cameraCount }}</span> 个摄像头
      </div>
    </div>

    <!-- 选择模式 -->
    <div class="source-options">
      <label
        class="source-option"
        :class="{ selected: sourceMode === 'single' }"
        @click="sourceMode = 'single'"
      >
        <input type="radio" v-model="sourceMode" value="single" />
        <span class="radio-circle" />
        <span class="option-label">单个摄像头</span>
      </label>

      <label
        class="source-option"
        :class="{ selected: sourceMode === 'multiple' }"
        @click="sourceMode = 'multiple'"
      >
        <input type="radio" v-model="sourceMode" value="multiple" />
        <span class="radio-circle" />
        <span class="option-label">多个摄像头</span>
      </label>

      <label
        class="source-option"
        :class="{ selected: sourceMode === 'all' }"
        @click="sourceMode = 'all'"
      >
        <input type="radio" v-model="sourceMode" value="all" />
        <span class="radio-circle" />
        <span class="option-label">所有摄像头</span>
        <span class="option-badge" v-if="sourceMode !== 'all'">({{ cameraCount }}个)</span>
      </label>
    </div>

    <!-- 已选摄像头标签 -->
    <div class="selected-cameras" v-if="sourceMode !== 'all'">
      <div class="selected-header">
        <span class="selected-label">已选摄像头：</span>
        <span class="selected-count">{{ selectedCameraIds.length }} 个</span>
      </div>
      <div class="camera-tags">
        <span
          v-for="camera in cameraStore.cameras"
          :key="camera.id"
          class="camera-tag"
          :class="{
            selected: selectedCameraIds.includes(camera.id),
            offline: camera.status !== 'online',
          }"
          @click="toggleCamera(camera.id)"
        >
          <span class="camera-status" :class="camera.status" />
          <span class="camera-name">{{ camera.name }}</span>
          <span
            class="remove-icon"
            v-if="selectedCameraIds.includes(camera.id)"
            @click.stop="removeCamera(camera.id)"
          >
            ×
          </span>
        </span>
      </div>
    </div>

    <!-- 全选提示 -->
    <div class="all-selected-hint" v-if="sourceMode === 'all'">
      <span class="hint-icon">✓</span>
      <span>已选中所有摄像头，系统将在全部 {{ cameraCount }} 个摄像头中搜索</span>
    </div>

    <!-- 快速选择 -->
    <div class="quick-select">
      <span class="quick-label">快速选择：</span>
      <button
        v-for="area in quickAreas"
        :key="area.name"
        class="quick-btn"
        :class="{ active: area.name === '全部' && selectAllState }"
        @click="selectByArea(area.areas)"
      >
        <span>{{ area.icon }}</span>
        <span>{{ area.name }}</span>
      </button>
    </div>
  </div>
</template>

<style scoped lang="scss">
.camera-selector {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  padding: 20px;
  margin-bottom: 20px;
}

.selector-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 16px;
}

.selector-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-primary);

  .title-icon {
    font-size: 1rem;
  }
}

.selector-count {
  font-size: 0.85rem;
  color: var(--text-secondary);

  .count-value {
    color: var(--gold-400);
    font-weight: 600;
    font-family: var(--font-mono);
  }
}

.source-options {
  display: flex;
  gap: 12px;
  margin-bottom: 16px;
}

.source-option {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 16px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  font-size: 0.9rem;
  color: var(--text-secondary);
  cursor: pointer;
  transition: all 0.15s ease;

  input {
    display: none;
  }

  &:hover {
    border-color: var(--primary-500);
    color: var(--text-primary);
  }

  &.selected {
    border-color: var(--primary-500);
    background: rgba(99, 102, 241, 0.1);
    color: var(--primary-300);

    .radio-circle {
      border-color: var(--primary-500);

      &::after {
        opacity: 1;
      }
    }
  }
}

.radio-circle {
  width: 18px;
  height: 18px;
  border: 2px solid var(--border-default);
  border-radius: 50%;
  position: relative;
  transition: all 0.15s ease;

  &::after {
    content: '';
    position: absolute;
    top: 3px;
    left: 3px;
    width: 8px;
    height: 8px;
    background: var(--primary-500);
    border-radius: 50%;
    opacity: 0;
    transition: opacity 0.15s ease;
  }
}

.option-label {
  font-weight: 500;
}

.option-badge {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.selected-cameras {
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  padding: 12px;
  margin-bottom: 16px;
}

.selected-header {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 10px;
  font-size: 0.85rem;
}

.selected-label {
  color: var(--text-secondary);
}

.selected-count {
  color: var(--primary-400);
  font-weight: 600;
}

.camera-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.camera-tag {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 6px 12px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  font-size: 0.8rem;
  color: var(--text-secondary);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    border-color: var(--primary-500);
  }

  &.selected {
    background: var(--primary-600);
    border-color: var(--primary-600);
    color: white;

    .camera-status {
      background: var(--success);
    }
  }

  &.offline {
    opacity: 0.5;
    cursor: not-allowed;
  }
}

.camera-status {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--text-muted);

  &.online {
    background: var(--success);
  }

  &.offline {
    background: var(--error);
  }

  &.error {
    background: var(--warning);
  }
}

.camera-name {
  max-width: 120px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.remove-icon {
  width: 16px;
  height: 16px;
  border-radius: 50%;
  background: rgba(255, 255, 255, 0.2);
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 0.9rem;
  cursor: pointer;
  opacity: 0.7;
  transition: all 0.15s ease;

  &:hover {
    opacity: 1;
    background: rgba(239, 68, 68, 0.5);
  }
}

.all-selected-hint {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 12px 16px;
  background: rgba(16, 185, 129, 0.1);
  border: 1px solid rgba(16, 185, 129, 0.3);
  border-radius: var(--radius-md);
  margin-bottom: 16px;
  font-size: 0.9rem;
  color: var(--success);
}

.hint-icon {
  width: 24px;
  height: 24px;
  border-radius: 50%;
  background: var(--success);
  color: white;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 0.8rem;
  font-weight: bold;
}

.quick-select {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}

.quick-label {
  font-size: 0.85rem;
  color: var(--text-muted);
}

.quick-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 8px 14px;
  background: transparent;
  border: 1px dashed var(--border-default);
  border-radius: var(--radius-md);
  font-size: 0.8rem;
  color: var(--text-muted);
  cursor: pointer;
  transition: all 0.15s ease;

  &:hover {
    border-color: var(--primary-500);
    border-style: solid;
    color: var(--primary-400);
    background: rgba(99, 102, 241, 0.05);
  }

  &.active {
    background: var(--primary-600);
    border-color: var(--primary-600);
    border-style: solid;
    color: white;
  }
}
</style>
