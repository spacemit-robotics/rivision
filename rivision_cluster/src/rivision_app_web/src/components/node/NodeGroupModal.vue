<script setup lang="ts">
/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/node/NodeGroupModal.vue
 * @Brief     :    CRUD modal for node groups - create / edit / delete,
 *                 assign nodes to a group. Used inside NodesView.
 *------------------------------------------------------------------------------
 */
/**
 * 节点分组管理模态框
 *
 * 功能:
 * - 创建新分组
 * - 编辑现有分组
 * - 删除分组（确认对话框）
 * - 分配节点到分组
 */

import { ref, computed, watch } from 'vue'
import { useNodeGroupStore } from '@/stores/nodeGroup'
import { useNodeStore } from '@/stores/node'
import { GROUP_ICONS, GROUP_COLORS, type NodeGroup, type NodeGroupForm } from '@/api/modules/nodeGroups'

// Props & Emits
const props = defineProps<{
  visible: boolean
  mode: 'create' | 'edit' | 'delete' | 'assign'
  group?: NodeGroup | null
}>()

const emit = defineEmits<{
  (e: 'update:visible', value: boolean): void
  (e: 'success'): void
}>()

// Stores
const nodeGroupStore = useNodeGroupStore()
const nodeStore = useNodeStore()

// ============================================
// 状态
// ============================================

const form = ref<NodeGroupForm>({
  name: '',
  description: '',
  icon: '📍',
  color: 'default',
  location: '',
  order: 0,
})

const selectedNodeIds = ref<string[]>([])
const confirmDeleteName = ref('')
const submitting = ref(false)
const errorMessage = ref('')

// ============================================
// 计算属性
// ============================================

const isVisible = computed({
  get: () => props.visible,
  set: (val) => emit('update:visible', val),
})

const modalTitle = computed(() => {
  switch (props.mode) {
    case 'create': return '创建分组'
    case 'edit': return '编辑分组'
    case 'delete': return '删除分组'
    case 'assign': return '分配节点'
    default: return '分组管理'
  }
})

const isDeleteMode = computed(() => props.mode === 'delete')
const isAssignMode = computed(() => props.mode === 'assign')
const isEditMode = computed(() => props.mode === 'edit')

const availableNodes = computed(() => nodeStore.nodes)

const selectedNodes = computed(() =>
  availableNodes.value.filter(n => selectedNodeIds.value.includes(n.id))
)

const canSubmit = computed(() => {
  if (submitting.value) return false

  if (isDeleteMode.value) {
    return confirmDeleteName.value === props.group?.name
  }

  if (isAssignMode.value) {
    return selectedNodeIds.value.length > 0
  }

  return form.value.name.trim().length > 0
})

// ============================================
// 监听
// ============================================

watch(() => props.visible, async (visible) => {
  if (visible) {
    errorMessage.value = ''
    confirmDeleteName.value = ''

    if (props.mode === 'edit' && props.group) {
      form.value = {
        name: props.group.name,
        description: props.group.description || '',
        icon: props.group.icon || '📍',
        color: props.group.color || 'default',
        location: props.group.location || '',
        order: props.group.order || 0,
      }
      // 获取当前分组下的节点
      await loadGroupNodes()
    } else if (props.mode === 'assign' && props.group) {
      await loadGroupNodes()
    } else if (props.mode === 'create') {
      resetForm()
    }
  }
})

// ============================================
// 方法
// ============================================

function resetForm() {
  form.value = {
    name: '',
    description: '',
    icon: '📍',
    color: 'default',
    location: '',
    order: 0,
  }
}

async function loadGroupNodes() {
  // TODO: 从后端获取该分组下的节点列表
  // 暂时使用所有节点，用户可以取消选择
  selectedNodeIds.value = []
}

function selectIcon(icon: string) {
  form.value.icon = icon
}

function selectColor(color: string) {
  form.value.color = color
}

function toggleNodeSelection(nodeId: string) {
  const index = selectedNodeIds.value.indexOf(nodeId)
  if (index >= 0) {
    selectedNodeIds.value.splice(index, 1)
  } else {
    selectedNodeIds.value.push(nodeId)
  }
}

function isNodeSelected(nodeId: string) {
  return selectedNodeIds.value.includes(nodeId)
}

async function handleSubmit() {
  if (!canSubmit.value) return

  submitting.value = true
  errorMessage.value = ''

  try {
    if (props.mode === 'create') {
      await nodeGroupStore.createGroup(form.value)
    } else if (props.mode === 'edit' && props.group) {
      await nodeGroupStore.updateGroup(props.group.id, form.value)
    } else if (props.mode === 'delete' && props.group) {
      await nodeGroupStore.deleteGroup(props.group.id)
    } else if (props.mode === 'assign' && props.group) {
      await nodeGroupStore.assignNodesToGroup(props.group.id, selectedNodeIds.value)
    }

    emit('success')
    close()
  } catch (e) {
    errorMessage.value = (e as Error).message || '操作失败'
  } finally {
    submitting.value = false
  }
}

function close() {
  isVisible.value = false
}
</script>

<template>
  <Teleport to="body">
    <div v-if="isVisible" class="modal-overlay" @click.self="close">
      <div class="modal-content" :class="[`mode-${mode}`]">
        <!-- Header -->
        <div class="modal-header">
          <h3 class="modal-title">{{ modalTitle }}</h3>
          <button class="modal-close" @click="close">&times;</button>
        </div>

        <!-- Body -->
        <div class="modal-body">
          <!-- Error Message -->
          <div v-if="errorMessage" class="error-message">
            {{ errorMessage }}
          </div>

          <!-- Create/Edit Form -->
          <template v-if="mode === 'create' || mode === 'edit'">
            <!-- Name -->
            <div class="form-group">
              <label class="form-label required">分组名称</label>
              <input
                v-model="form.name"
                type="text"
                class="form-input"
                placeholder="请输入分组名称"
                :disabled="isEditMode && form.name === '默认区域'"
              />
            </div>

            <!-- Description -->
            <div class="form-group">
              <label class="form-label">分组描述</label>
              <textarea
                v-model="form.description"
                class="form-textarea"
                placeholder="请输入分组描述（可选）"
                rows="2"
              ></textarea>
            </div>

            <!-- Location -->
            <div class="form-group">
              <label class="form-label">位置信息</label>
              <input
                v-model="form.location"
                type="text"
                class="form-input"
                placeholder="例如：北京亦庄"
              />
            </div>

            <!-- Icon -->
            <div class="form-group">
              <label class="form-label">图标</label>
              <div class="icon-grid">
                <button
                  v-for="icon in GROUP_ICONS"
                  :key="icon"
                  class="icon-btn"
                  :class="{ active: form.icon === icon }"
                  @click="selectIcon(icon)"
                >
                  {{ icon }}
                </button>
              </div>
            </div>

            <!-- Color -->
            <div class="form-group">
              <label class="form-label">颜色</label>
              <div class="color-grid">
                <button
                  v-for="color in GROUP_COLORS"
                  :key="color.value"
                  class="color-btn"
                  :class="{ active: form.color === color.value }"
                  :style="{ backgroundColor: color.color }"
                  :title="color.label"
                  @click="selectColor(color.value)"
                ></button>
              </div>
            </div>
          </template>

          <!-- Delete Confirmation -->
          <template v-if="mode === 'delete'">
            <div class="delete-warning">
              <div class="warning-icon">⚠️</div>
              <p>确定要删除分组 "<strong>{{ group?.name }}</strong>" 吗？</p>
              <p class="warning-text">该分组下的所有节点将被移动到"默认区域"。</p>
            </div>

            <div class="form-group">
              <label class="form-label required">请输入分组名称以确认</label>
              <input
                v-model="confirmDeleteName"
                type="text"
                class="form-input"
                :placeholder="group?.name"
              />
            </div>
          </template>

          <!-- Assign Nodes -->
          <template v-if="mode === 'assign'">
            <p class="assign-hint">选择要分配到 "<strong>{{ group?.name }}</strong>" 分组的节点：</p>

            <div v-if="availableNodes.length === 0" class="empty-state">
              暂无可用节点
            </div>

            <div v-else class="node-list">
              <label
                v-for="node in availableNodes"
                :key="node.id"
                class="node-item"
                :class="{ selected: isNodeSelected(node.id) }"
              >
                <input
                  type="checkbox"
                  :checked="isNodeSelected(node.id)"
                  @change="toggleNodeSelection(node.id)"
                />
                <div class="node-info">
                  <div class="node-name">{{ node.name }}</div>
                  <div class="node-meta">{{ node.ip }} · {{ node.type }}</div>
                </div>
                <span
                  class="node-status"
                  :class="node.status"
                >
                  {{ node.status === 'online' ? '在线' : '离线' }}
                </span>
              </label>
            </div>

            <div class="selected-count">
              已选择 {{ selectedNodeIds.length }} 个节点
            </div>
          </template>
        </div>

        <!-- Footer -->
        <div class="modal-footer">
          <button class="btn btn-secondary" @click="close">取消</button>
          <button
            class="btn"
            :class="isDeleteMode ? 'btn-danger' : 'btn-primary'"
            :disabled="!canSubmit"
            @click="handleSubmit"
          >
            <span v-if="submitting" class="spinner"></span>
            {{ isDeleteMode ? '确认删除' : isAssignMode ? '确认分配' : '保存' }}
          </button>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped lang="scss">
.modal-overlay {
  position: fixed;
  top: 0;
  left: 0;
  right: 0;
  bottom: 0;
  background: rgba(0, 0, 0, 0.7);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 1000;
  animation: fadeIn 0.2s ease;
}

@keyframes fadeIn {
  from { opacity: 0; }
  to { opacity: 1; }
}

.modal-content {
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-lg);
  width: 90%;
  max-width: 500px;
  max-height: 80vh;
  overflow: hidden;
  display: flex;
  flex-direction: column;
  animation: slideUp 0.3s ease;

  &.mode-delete {
    max-width: 400px;
  }

  &.mode-assign {
    max-width: 600px;
  }
}

@keyframes slideUp {
  from {
    opacity: 0;
    transform: translateY(20px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}

.modal-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 20px 24px;
  border-bottom: 1px solid var(--border-subtle);

  .modal-title {
    font-size: 1.1rem;
    font-weight: 600;
    margin: 0;
  }

  .modal-close {
    background: none;
    border: none;
    color: var(--text-muted);
    font-size: 1.5rem;
    cursor: pointer;
    padding: 0;
    line-height: 1;

    &:hover {
      color: var(--text-primary);
    }
  }
}

.modal-body {
  padding: 24px;
  overflow-y: auto;
  flex: 1;
}

.modal-footer {
  display: flex;
  justify-content: flex-end;
  gap: 12px;
  padding: 16px 24px;
  border-top: 1px solid var(--border-subtle);
}

.error-message {
  background: rgba(239, 68, 68, 0.1);
  border: 1px solid var(--error);
  border-radius: var(--radius-md);
  padding: 12px;
  margin-bottom: 16px;
  color: var(--error);
  font-size: 0.9rem;
}

.form-group {
  margin-bottom: 16px;

  &:last-child {
    margin-bottom: 0;
  }
}

.form-label {
  display: block;
  font-size: 0.9rem;
  font-weight: 500;
  color: var(--text-secondary);
  margin-bottom: 8px;

  &.required::after {
    content: ' *';
    color: var(--error);
  }
}

.form-input,
.form-textarea {
  width: 100%;
  padding: 10px 14px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  color: var(--text-primary);
  font-size: 0.9rem;
  font-family: inherit;
  transition: all 0.2s;

  &::placeholder {
    color: var(--text-muted);
  }

  &:focus {
    outline: none;
    border-color: var(--primary-500);
    box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.15);
  }

  &:disabled {
    opacity: 0.6;
    cursor: not-allowed;
  }
}

.form-textarea {
  resize: vertical;
  min-height: 60px;
}

.icon-grid {
  display: grid;
  grid-template-columns: repeat(8, 1fr);
  gap: 8px;
}

.icon-btn {
  width: 40px;
  height: 40px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  font-size: 1.2rem;
  cursor: pointer;
  transition: all 0.2s;

  &:hover {
    background: var(--bg-card-hover);
    border-color: var(--primary-500);
  }

  &.active {
    background: var(--primary-500);
    border-color: var(--primary-500);
    color: white;
  }
}

.color-grid {
  display: flex;
  gap: 10px;
  flex-wrap: wrap;
}

.color-btn {
  width: 32px;
  height: 32px;
  border-radius: 50%;
  border: 2px solid transparent;
  cursor: pointer;
  transition: all 0.2s;

  &:hover {
    transform: scale(1.1);
  }

  &.active {
    border-color: white;
    box-shadow: 0 0 0 2px var(--primary-500);
  }
}

.delete-warning {
  text-align: center;
  margin-bottom: 20px;

  .warning-icon {
    font-size: 3rem;
    margin-bottom: 12px;
  }

  p {
    margin: 0 0 8px;
    color: var(--text-primary);
  }

  .warning-text {
    font-size: 0.85rem;
    color: var(--text-muted);
  }
}

.assign-hint {
  margin: 0 0 16px;
  color: var(--text-secondary);
  font-size: 0.9rem;
}

.node-list {
  max-height: 300px;
  overflow-y: auto;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
}

.node-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 16px;
  border-bottom: 1px solid var(--border-subtle);
  cursor: pointer;
  transition: all 0.2s;

  &:last-child {
    border-bottom: none;
  }

  &:hover {
    background: var(--bg-card-hover);
  }

  &.selected {
    background: rgba(99, 102, 241, 0.1);
  }

  input[type="checkbox"] {
    width: 18px;
    height: 18px;
    accent-color: var(--primary-500);
  }

  .node-info {
    flex: 1;
    min-width: 0;
  }

  .node-name {
    font-weight: 500;
    color: var(--text-primary);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .node-meta {
    font-size: 0.8rem;
    color: var(--text-muted);
    margin-top: 2px;
  }

  .node-status {
    font-size: 0.75rem;
    padding: 2px 8px;
    border-radius: 10px;

    &.online {
      background: rgba(34, 197, 94, 0.15);
      color: var(--success);
    }

    &.offline {
      background: rgba(239, 68, 68, 0.15);
      color: var(--error);
    }
  }
}

.selected-count {
  margin-top: 12px;
  text-align: right;
  font-size: 0.85rem;
  color: var(--text-muted);
}

.empty-state {
  text-align: center;
  padding: 40px;
  color: var(--text-muted);
}

.btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  padding: 10px 20px;
  border-radius: var(--radius-md);
  font-size: 0.9rem;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.2s;
  border: none;

  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  &.btn-primary {
    background: linear-gradient(135deg, var(--primary-500), var(--primary-600));
    color: white;

    &:hover:not(:disabled) {
      transform: translateY(-1px);
      box-shadow: 0 4px 12px rgba(99, 102, 241, 0.35);
    }
  }

  &.btn-secondary {
    background: var(--bg-secondary);
    border: 1px solid var(--border-default);
    color: var(--text-secondary);

    &:hover:not(:disabled) {
      border-color: var(--primary-500);
      color: var(--primary-400);
    }
  }

  &.btn-danger {
    background: linear-gradient(135deg, var(--error), #dc2626);
    color: white;

    &:hover:not(:disabled) {
      transform: translateY(-1px);
      box-shadow: 0 4px 12px rgba(239, 68, 68, 0.35);
    }
  }
}

.spinner {
  width: 14px;
  height: 14px;
  border: 2px solid rgba(255, 255, 255, 0.3);
  border-top-color: white;
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

@keyframes spin {
  to { transform: rotate(360deg); }
}
</style>
