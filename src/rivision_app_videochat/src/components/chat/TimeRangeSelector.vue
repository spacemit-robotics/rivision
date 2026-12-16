<!--
  TimeRangeSelector.vue
  =====================
  ★ FIX (2026-10-21): 前端时间范围选择器
  - 让用户在下一次聊天前快速选定时间窗口
  - 选项: 今天 / 昨天 / 本周 / 最近1小时 / 最近24小时 / 自定义
  - v-model: ChatStore.currentTimeRange (start: Unix sec, end: Unix sec)
  - 默认值: 本会话不传 time_range, 让后端 IntentParser 自然语言解析
  - 行为:
      1. 用户选择预设范围 → 自动计算 start/end → 写入 store
      2. 用户选 "不限" → store.currentTimeRange = null (后端 NLP 解析)
      3. 用户选 "自定义" → 弹 DatePicker (input type=datetime-local)
-->
<script setup lang="ts">
import { ref, computed } from 'vue'

const props = defineProps<{ modelValue: { start: number; end: number } | null }>()
const emit = defineEmits<{
  'update:modelValue': [{ start: number; end: number } | null]
}>()

const showCustomPicker = ref(false)
const customStart = ref<string>('')
const customEnd = ref<string>('')

const currentPreset = ref<'none' | 'today' | 'yesterday' | 'week' | 'hour1' | 'hour24' | 'custom'>('none')

const descriptions = computed(() => {
  if (!props.modelValue) return '不限时间（依赖后端自然语言解析）'
  const { start, end } = props.modelValue
  const s = new Date(start * 1000).toLocaleString('zh-CN', { hour12: false })
  const e = new Date(end * 1000).toLocaleString('zh-CN', { hour12: false })
  const durationMin = Math.round((end - start) / 60)
  return `${s} → ${e} (${durationMin >= 60 ? Math.round(durationMin / 60) + '小时' : durationMin + '分钟'})`
})

function startOfDay(d: Date): Date {
  const x = new Date(d)
  x.setHours(0, 0, 0, 0)
  return x
}

function applyPreset(kind: typeof currentPreset.value) {
  currentPreset.value = kind
  const now = new Date()
  let sMs: number, eMs: number

  switch (kind) {
    case 'none':
      emit('update:modelValue', null)
      return
    case 'today': {
      const s = startOfDay(now)
      sMs = s.getTime()
      eMs = now.getTime()
      break
    }
    case 'yesterday': {
      const y = new Date(now)
      y.setDate(y.getDate() - 1)
      const s = startOfDay(y)
      const e = new Date(s)
      e.setHours(23, 59, 59, 0)
      sMs = s.getTime()
      eMs = e.getTime()
      break
    }
    case 'week': {
      sMs = new Date(now.getTime() - 7 * 24 * 60 * 60 * 1000).getTime()
      eMs = now.getTime()
      break
    }
    case 'hour1': {
      sMs = new Date(now.getTime() - 1 * 60 * 60 * 1000).getTime()
      eMs = now.getTime()
      break
    }
    case 'hour24': {
      sMs = new Date(now.getTime() - 24 * 60 * 60 * 1000).getTime()
      eMs = now.getTime()
      break
    }
    case 'custom':
      showCustomPicker.value = true
      return
    default:
      return
  }

  emit('update:modelValue', {
    start: Math.floor(sMs / 1000),
    end: Math.floor(eMs / 1000),
  })
}

function applyCustom() {
  if (!customStart.value || !customEnd.value) return
  const s = new Date(customStart.value)
  const e = new Date(customEnd.value)
  if (Number.isNaN(s.getTime()) || Number.isNaN(e.getTime())) return
  if (e.getTime() < s.getTime()) {
    alert('结束时间不能早于开始时间')
    return
  }
  emit('update:modelValue', {
    start: Math.floor(s.getTime() / 1000),
    end: Math.floor(e.getTime() / 1000),
  })
  currentPreset.value = 'custom'
  showCustomPicker.value = false
}
</script>

<template>
  <div class="time-range-selector">
    <div class="time-range-selector__row">
      <label>时间范围:</label>
      <div class="time-range-selector__presets">
        <button type="button" :class="{ active: currentPreset === 'none' }" @click="applyPreset('none')">不限</button>
        <button type="button" :class="{ active: currentPreset === 'hour1' }" @click="applyPreset('hour1')">最近1小时</button>
        <button type="button" :class="{ active: currentPreset === 'hour24' }" @click="applyPreset('hour24')">最近24小时</button>
        <button type="button" :class="{ active: currentPreset === 'today' }" @click="applyPreset('today')">今天</button>
        <button type="button" :class="{ active: currentPreset === 'yesterday' }" @click="applyPreset('yesterday')">昨天</button>
        <button type="button" :class="{ active: currentPreset === 'week' }" @click="applyPreset('week')">本周</button>
        <button type="button" :class="{ active: currentPreset === 'custom' }" @click="applyPreset('custom')">自定义</button>
      </div>
    </div>

    <div class="time-range-selector__description">{{ descriptions }}</div>

    <div v-if="showCustomPicker" class="time-range-selector__custom">
      <label>
        起始:
        <input type="datetime-local" v-model="customStart" />
      </label>
      <label>
        结束:
        <input type="datetime-local" v-model="customEnd" />
      </label>
      <button type="button" class="time-range-selector__apply" @click="applyCustom">确认</button>
      <button type="button" class="time-range-selector__cancel" @click="showCustomPicker = false">取消</button>
    </div>
  </div>
</template>

<style scoped lang="scss">
.time-range-selector {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 6px 10px;
  background: var(--bg-card, #1a1a1a);
  border: 1px solid var(--border-subtle, #333);
  border-radius: 4px;
  font-size: 0.8rem;
}

.time-range-selector__row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.time-range-selector__presets {
  display: flex;
  gap: 4px;
  flex-wrap: wrap;

  button {
    padding: 3px 8px;
    background: transparent;
    border: 1px solid var(--border-subtle, #444);
    border-radius: 3px;
    color: var(--text-secondary, #aaa);
    cursor: pointer;
    font-size: 0.75rem;
    transition: all 0.15s ease;

    &:hover {
      background: var(--bg-hover, #2a2a2a);
    }

    &.active {
      background: var(--primary-600, #2563eb);
      border-color: var(--primary-600, #2563eb);
      color: white;
    }
  }
}

.time-range-selector__description {
  color: var(--text-secondary, #888);
  font-size: 0.7rem;
}

.time-range-selector__custom {
  display: flex;
  gap: 8px;
  align-items: center;
  flex-wrap: wrap;

  label {
    display: flex;
    align-items: center;
    gap: 4px;
    font-size: 0.75rem;
  }

  input {
    padding: 3px 6px;
    background: var(--bg-input, #0d0d0d);
    border: 1px solid var(--border-subtle, #444);
    border-radius: 3px;
    color: var(--text-primary, #eee);
    font-size: 0.75rem;
  }

  button {
    padding: 3px 10px;
    border: none;
    border-radius: 3px;
    font-size: 0.75rem;
    cursor: pointer;

    &.time-range-selector__apply {
      background: var(--primary-600, #2563eb);
      color: white;
    }

    &.time-range-selector__cancel {
      background: transparent;
      border: 1px solid var(--border-subtle, #444);
      color: var(--text-secondary, #aaa);
    }
  }
}
</style>
