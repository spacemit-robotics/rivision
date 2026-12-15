<script setup lang="ts">
import { computed, ref } from 'vue'
import Tag from '@/components/ui/Tag.vue'
import Button from '@/components/ui/Button.vue'

// Types
type SalesStage = 'greeting' | 'discovery' | 'presentation' | 'handling_objection' | 'closing' | 'follow_up'

interface SalesCoachData {
  stage: SalesStage
  stage_name: string
  data: {
    tips?: string[]
    scripts?: string[]
    questions?: Array<{ question: string; purpose: string }>
    objections?: Array<{ objection: string; responses: string[]; technique: string }>
    techniques?: Array<{ name: string; description: string; script: string; suitable_for: string }>
    warnings?: string[]
    templates?: string[]
    features_to_highlight?: string[]
    general_tips?: string[]
    signs_of_readiness?: string[]
    follow_up_schedule?: Record<string, number>
    [key: string]: any
  }
}

interface Props {
  data: SalesCoachData
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const emit = defineEmits<{
  (e: 'nextStage'): void
  (e: 'prevStage'): void
  (e: 'selectStage', stage: SalesStage): void
}>()

// Stage definitions
const stages: { key: SalesStage; label: string; icon: string }[] = [
  { key: 'greeting', label: '迎宾', icon: '👋' },
  { key: 'discovery', label: '需求发现', icon: '🔍' },
  { key: 'presentation', label: '产品展示', icon: '✨' },
  { key: 'handling_objection', label: '处理异议', icon: '💪' },
  { key: 'closing', label: '成交', icon: '🤝' },
  { key: 'follow_up', label: '跟进', icon: '📱' },
]

const stageIndex = computed(() => stages.findIndex(s => s.key === props.data.stage))
const currentStage = computed(() => stages[stageIndex.value])
const isFirstStage = computed(() => stageIndex.value === 0)
const isLastStage = computed(() => stageIndex.value === stages.length - 1)

const progress = computed(() => {
  return Math.round(((stageIndex.value + 1) / stages.length) * 100)
})

// Expanded sections
const expandedSections = ref<Record<string, boolean>>({
  tips: true,
  scripts: true,
  questions: true,
})

const toggleSection = (key: string) => {
  expandedSections.value[key] = !expandedSections.value[key]
}

// Navigation
const goToNextStage = () => emit('nextStage')
const goToPrevStage = () => emit('prevStage')
const selectStage = (stage: SalesStage) => emit('selectStage', stage)

// Stage icons
const stageIcon = computed(() => currentStage.value?.icon || '📋')

// Format scripts for display
const formatScript = (script: string) => {
  return script.replace(/"/g, '"').replace(/"/g, '"')
}
</script>

<template>
  <div class="sales-coach-card" :class="{ 'sales-coach-card--compact': compact }">
    <!-- Header with Stage Progress -->
    <div class="card-header">
      <div class="stage-indicator">
        <span class="stage-icon">{{ stageIcon }}</span>
        <div class="stage-info">
          <span class="stage-name">{{ data.stage_name }}</span>
          <span class="stage-progress">第 {{ stageIndex + 1 }} / {{ stages.length }} 步</span>
        </div>
      </div>
      <div class="progress-bar">
        <div class="progress-fill" :style="{ width: `${progress}%` }"></div>
      </div>
    </div>

    <!-- Stage Navigation -->
    <div v-if="!compact" class="stage-nav">
      <button 
        v-for="stage in stages" 
        :key="stage.key"
        class="stage-nav-item"
        :class="{ active: stage.key === data.stage, completed: stages.findIndex(s => s.key === stage.key) < stageIndex }"
        @click="selectStage(stage.key)"
      >
        <span class="nav-icon">{{ stage.icon }}</span>
        <span class="nav-label">{{ stage.label }}</span>
      </button>
    </div>

    <!-- Content -->
    <div class="card-content">
      <!-- Tips Section -->
      <div v-if="data.data.tips?.length" class="content-section">
        <div class="section-header" @click="toggleSection('tips')">
          <span class="section-title">💡 技巧要点</span>
          <span class="section-toggle">{{ expandedSections.tips ? '收起' : '展开' }}</span>
        </div>
        <div v-if="expandedSections.tips" class="section-content">
          <ul class="tips-list">
            <li v-for="(tip, idx) in data.data.tips" :key="idx" class="tip-item">
              {{ tip }}
            </li>
          </ul>
        </div>
      </div>

      <!-- Scripts Section -->
      <div v-if="data.data.scripts?.length" class="content-section">
        <div class="section-header" @click="toggleSection('scripts')">
          <span class="section-title">💬 推荐话术</span>
          <span class="section-toggle">{{ expandedSections.scripts ? '收起' : '展开' }}</span>
        </div>
        <div v-if="expandedSections.scripts" class="section-content">
          <div class="scripts-list">
            <div v-for="(script, idx) in data.data.scripts" :key="idx" class="script-item">
              <div class="script-text">{{ formatScript(script) }}</div>
            </div>
          </div>
        </div>
      </div>

      <!-- Questions Section (Discovery Stage) -->
      <div v-if="data.data.questions?.length" class="content-section">
        <div class="section-header" @click="toggleSection('questions')">
          <span class="section-title">❓ 关键问题</span>
          <span class="section-toggle">{{ expandedSections.questions ? '收起' : '展开' }}</span>
        </div>
        <div v-if="expandedSections.questions" class="section-content">
          <div class="questions-list">
            <div v-for="(q, idx) in data.data.questions" :key="idx" class="question-item">
              <div class="question-text">{{ idx + 1 }}. {{ q.question }}</div>
              <div class="question-purpose">目的: {{ q.purpose }}</div>
            </div>
          </div>
        </div>
      </div>

      <!-- Objections Section (Handling Objection Stage) -->
      <div v-if="data.data.objections?.length" class="content-section">
        <div class="section-header">
          <span class="section-title">❓ 常见异议</span>
        </div>
        <div class="section-content">
          <div class="objections-list">
            <div v-for="(obj, idx) in data.data.objections" :key="idx" class="objection-item">
              <div class="objection-header">
                <Tag type="warning" size="small">"{{ obj.objection }}"</Tag>
                <span class="objection-technique">{{ obj.technique }}</span>
              </div>
              <div class="objection-responses">
                <div v-for="(response, ridx) in obj.responses" :key="ridx" class="response-item">
                  → {{ response }}
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Techniques Section (Closing Stage) -->
      <div v-if="data.data.techniques?.length" class="content-section">
        <div class="section-header">
          <span class="section-title">🎯 成交技巧</span>
        </div>
        <div class="section-content">
          <div class="techniques-list">
            <div v-for="(tech, idx) in data.data.techniques" :key="idx" class="technique-item">
              <div class="technique-header">
                <span class="technique-name">{{ tech.name }}</span>
                <Tag type="info" size="small">{{ tech.suitable_for }}</Tag>
              </div>
              <div class="technique-desc">{{ tech.description }}</div>
              <div class="technique-script">{{ formatScript(tech.script) }}</div>
            </div>
          </div>
        </div>
      </div>

      <!-- Signs of Readiness (Closing Stage) -->
      <div v-if="data.data.signs_of_readiness?.length" class="content-section">
        <div class="section-header">
          <span class="section-title">👀 成交信号</span>
        </div>
        <div class="section-content">
          <div class="signs-list">
            <Tag v-for="(sign, idx) in data.data.signs_of_readiness" :key="idx" type="success" size="small">
              {{ sign }}
            </Tag>
          </div>
        </div>
      </div>

      <!-- General Tips (Objection Handling) -->
      <div v-if="data.data.general_tips?.length" class="content-section">
        <div class="section-header">
          <span class="section-title">⚠️ 处理原则</span>
        </div>
        <div class="section-content">
          <ul class="tips-list warning">
            <li v-for="(tip, idx) in data.data.general_tips" :key="idx" class="tip-item">
              {{ tip }}
            </li>
          </ul>
        </div>
      </div>

      <!-- Warnings Section -->
      <div v-if="data.data.warnings?.length" class="content-section">
        <div class="section-header">
          <span class="section-title">⚠️ 注意事项</span>
        </div>
        <div class="section-content">
          <ul class="tips-list warning">
            <li v-for="(warning, idx) in data.data.warnings" :key="idx" class="tip-item">
              {{ warning }}
            </li>
          </ul>
        </div>
      </div>

      <!-- Templates (Follow-up Stage) -->
      <div v-if="data.data.templates?.length" class="content-section">
        <div class="section-header">
          <span class="section-title">📝 话术模板</span>
        </div>
        <div class="section-content">
          <div class="templates-list">
            <div v-for="(template, idx) in data.data.templates" :key="idx" class="template-item">
              <div class="template-text">{{ formatScript(template) }}</div>
            </div>
          </div>
        </div>
      </div>

      <!-- Features to Highlight (Presentation Stage) -->
      <div v-if="data.data.features_to_highlight?.length" class="content-section">
        <div class="section-header">
          <span class="section-title">⭐ 核心卖点</span>
        </div>
        <div class="section-content">
          <div class="features-list">
            <div v-for="(feature, idx) in data.data.features_to_highlight" :key="idx" class="feature-item">
              <span class="feature-icon">✓</span>
              {{ feature }}
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- Navigation Footer -->
    <div v-if="!compact" class="card-footer">
      <Button 
        variant="ghost" 
        size="small"
        :disabled="isFirstStage"
        @click="goToPrevStage"
      >
        ← 上一步
      </Button>
      <div class="stage-dots">
        <span 
          v-for="(stage, idx) in stages" 
          :key="stage.key"
          class="stage-dot"
          :class="{ active: idx === stageIndex, completed: idx < stageIndex }"
          @click="selectStage(stage.key)"
        ></span>
      </div>
      <Button 
        variant="primary" 
        size="small"
        :disabled="isLastStage"
        @click="goToNextStage"
      >
        下一步 →
      </Button>
    </div>
  </div>
</template>

<style scoped>
.sales-coach-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.sales-coach-card--compact {
  font-size: 0.9rem;
}

/* Header */
.card-header {
  padding: 16px;
  background: linear-gradient(135deg, var(--primary) 0%, var(--primary-dark) 100%);
  color: white;
}

.stage-indicator {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}

.stage-icon {
  font-size: 2rem;
}

.stage-info {
  display: flex;
  flex-direction: column;
}

.stage-name {
  font-size: 1.2rem;
  font-weight: 600;
}

.stage-progress {
  font-size: 0.8rem;
  opacity: 0.9;
}

.progress-bar {
  height: 4px;
  background: rgba(255, 255, 255, 0.3);
  border-radius: 2px;
  overflow: hidden;
}

.progress-fill {
  height: 100%;
  background: white;
  border-radius: 2px;
  transition: width 0.3s ease;
}

/* Stage Navigation */
.stage-nav {
  display: flex;
  padding: 8px;
  gap: 4px;
  background: var(--bg-secondary);
  overflow-x: auto;
}

.stage-nav-item {
  flex: 1;
  min-width: 60px;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 4px;
  padding: 8px 4px;
  background: transparent;
  border: none;
  border-radius: var(--radius-md);
  cursor: pointer;
  transition: all 0.2s;
}

.stage-nav-item:hover {
  background: var(--bg-primary);
}

.stage-nav-item.active {
  background: var(--primary);
  color: white;
}

.stage-nav-item.completed {
  color: var(--success);
}

.nav-icon {
  font-size: 1.2rem;
}

.nav-label {
  font-size: 0.65rem;
  white-space: nowrap;
}

/* Content */
.card-content {
  padding: 16px;
}

.content-section {
  margin-bottom: 16px;
}

.content-section:last-child {
  margin-bottom: 0;
}

.section-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 8px 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  cursor: pointer;
  margin-bottom: 8px;
}

.section-title {
  font-weight: 600;
  color: var(--text-primary);
}

.section-toggle {
  font-size: 0.75rem;
  color: var(--text-muted);
}

.section-content {
  padding: 8px 0;
}

/* Tips List */
.tips-list {
  list-style: none;
  padding: 0;
  margin: 0;
}

.tip-item {
  position: relative;
  padding: 8px 12px;
  margin-bottom: 6px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
  font-size: 0.9rem;
  color: var(--text-primary);
}

.tip-item::before {
  content: '•';
  color: var(--primary);
  font-weight: bold;
  margin-right: 8px;
}

.tips-list.warning .tip-item::before {
  color: var(--warning);
}

/* Scripts */
.scripts-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.script-item {
  padding: 12px;
  background: linear-gradient(135deg, rgba(59, 130, 246, 0.1) 0%, rgba(59, 130, 246, 0.05) 100%);
  border-left: 3px solid var(--primary);
  border-radius: var(--radius-sm);
}

.script-text {
  font-size: 0.9rem;
  color: var(--text-primary);
  line-height: 1.5;
}

/* Questions */
.questions-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.question-item {
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.question-text {
  font-weight: 500;
  color: var(--text-primary);
  margin-bottom: 4px;
}

.question-purpose {
  font-size: 0.8rem;
  color: var(--text-muted);
}

/* Objections */
.objections-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.objection-item {
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  border-left: 3px solid var(--warning);
}

.objection-header {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
  flex-wrap: wrap;
}

.objection-technique {
  font-size: 0.75rem;
  color: var(--text-muted);
}

.objection-responses {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.response-item {
  font-size: 0.85rem;
  color: var(--text-secondary);
  padding-left: 8px;
}

/* Techniques */
.techniques-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.technique-item {
  padding: 12px;
  background: linear-gradient(135deg, rgba(16, 185, 129, 0.1) 0%, rgba(16, 185, 129, 0.05) 100%);
  border-radius: var(--radius-md);
  border-left: 3px solid var(--success);
}

.technique-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 8px;
}

.technique-name {
  font-weight: 600;
  color: var(--text-primary);
}

.technique-desc {
  font-size: 0.85rem;
  color: var(--text-secondary);
  margin-bottom: 8px;
}

.technique-script {
  font-size: 0.9rem;
  color: var(--primary);
  font-style: italic;
}

/* Signs */
.signs-list {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

/* Features */
.features-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.feature-item {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
  font-size: 0.9rem;
}

.feature-icon {
  color: var(--success);
  font-weight: bold;
}

/* Templates */
.templates-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.template-item {
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.template-text {
  font-size: 0.85rem;
  color: var(--text-primary);
  line-height: 1.5;
}

/* Footer */
.card-footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 16px;
  background: var(--bg-secondary);
  border-top: 1px solid var(--border-subtle);
}

.stage-dots {
  display: flex;
  gap: 6px;
}

.stage-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--border-default);
  cursor: pointer;
  transition: all 0.2s;
}

.stage-dot:hover {
  background: var(--primary);
}

.stage-dot.active {
  background: var(--primary);
  transform: scale(1.3);
}

.stage-dot.completed {
  background: var(--success);
}
</style>
