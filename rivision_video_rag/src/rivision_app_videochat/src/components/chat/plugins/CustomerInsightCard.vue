<script setup lang="ts">
import { computed, ref } from 'vue'
import Tag from '@/components/ui/Tag.vue'
import Button from '@/components/ui/Button.vue'

// Types
interface CustomerProfile {
  customer_id: string
  name: string
  age: number
  gender: string
  segment: string
  segment_label: string
  preferences: string[]
  total_spent: number
  visit_count: number
  last_visit: string
  tags: string[]
  purchase_count: number
  recent_purchases?: Array<{
    product_name: string
    amount: number
    timestamp: string
  }>
}

interface HeatmapData {
  camera_id: string
  hotspots: Array<{
    x: number
    y: number
    intensity: number
    label: string
  }>
  time_distribution?: Array<{
    hour: number
    count: number
  }>
}

interface Props {
  profile?: CustomerProfile
  heatmap?: HeatmapData
  recommendations?: Array<{
    product_id: string
    name: string
    category: string
    price: number
    image_url: string
    score: number
    reasons: string[]
  }>
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const emit = defineEmits<{
  (e: 'recommend', productId: string): void
  (e: 'viewProfile', customerId: string): void
}>()

// Segment colors
const segmentConfig: Record<string, { color: string; bg: string; icon: string }> = {
  'VIP': { color: 'gold', bg: 'rgba(255, 193, 7, 0.15)', icon: '👑' },
  'Regular': { color: 'info', bg: 'rgba(59, 130, 246, 0.15)', icon: '⭐' },
  'New': { color: 'success', bg: 'rgba(16, 185, 129, 0.15)', icon: '🆕' },
  'Passive': { color: 'default', bg: 'rgba(156, 163, 175, 0.15)', icon: '💤' },
}

const segment = computed(() => props.profile?.segment || 'New')
const segmentStyle = computed(() => segmentConfig[segment.value] || segmentConfig['New'])

const genderLabel = computed(() => {
  const labels: Record<string, string> = {
    male: '男',
    female: '女',
    other: '其他'
  }
  return labels[props.profile?.gender || ''] || '未知'
})

const formattedSpent = computed(() => {
  if (!props.profile?.total_spent) return '¥0'
  return `¥${props.profile.total_spent.toLocaleString()}`
})

const showHeatmap = computed(() => !!props.heatmap)
const showRecommendations = computed(() => !!props.recommendations && props.recommendations.length > 0)

// Heatmap canvas ref
const heatmapCanvas = ref<HTMLCanvasElement | null>(null)

const drawHeatmap = () => {
  if (!heatmapCanvas.value || !props.heatmap) return
  
  const canvas = heatmapCanvas.value
  const ctx = canvas.getContext('2d')
  if (!ctx) return
  
  // Clear canvas
  ctx.clearRect(0, 0, canvas.width, canvas.height)
  
  // Draw gradient background
  const gradient = ctx.createLinearGradient(0, 0, canvas.width, canvas.height)
  gradient.addColorStop(0, '#f3f4f6')
  gradient.addColorStop(1, '#e5e7eb')
  ctx.fillStyle = gradient
  ctx.fillRect(0, 0, canvas.width, canvas.height)
  
  // Draw hotspots
  props.heatmap.hotspots.forEach(hotspot => {
    const x = hotspot.x * canvas.width
    const y = hotspot.y * canvas.height
    const radius = 40 + hotspot.intensity * 30
    
    const hotspotGradient = ctx.createRadialGradient(x, y, 0, x, y, radius)
    hotspotGradient.addColorStop(0, `rgba(239, 68, 68, ${hotspot.intensity * 0.6})`)
    hotspotGradient.addColorStop(0.5, `rgba(239, 68, 68, ${hotspot.intensity * 0.3})`)
    hotspotGradient.addColorStop(1, 'rgba(239, 68, 68, 0)')
    
    ctx.fillStyle = hotspotGradient
    ctx.beginPath()
    ctx.arc(x, y, radius, 0, Math.PI * 2)
    ctx.fill()
    
    // Draw label
    ctx.fillStyle = '#374151'
    ctx.font = '10px sans-serif'
    ctx.textAlign = 'center'
    ctx.fillText(hotspot.label, x, y + radius + 12)
  })
}

const handleRecommend = (productId: string) => emit('recommend', productId)
const handleViewProfile = () => {
  if (props.profile?.customer_id) {
    emit('viewProfile', props.profile.customer_id)
  }
}

// Draw heatmap when component mounts or heatmap changes
import { watch, onMounted } from 'vue'

watch(() => props.heatmap, () => {
  setTimeout(drawHeatmap, 100)
}, { immediate: true })

onMounted(() => {
  setTimeout(drawHeatmap, 100)
})
</script>

<template>
  <div class="customer-insight-card" :class="{ 'customer-insight-card--compact': compact }">
    <!-- Profile Section -->
    <div v-if="profile" class="card-section profile-section">
      <div class="section-header">
        <div class="customer-info">
          <h3 class="customer-name">{{ profile.name || '访客' }}</h3>
          <Tag :type="segmentStyle.color as any" size="small">
            {{ segmentStyle.icon }} {{ profile.segment_label }}
          </Tag>
        </div>
        <div class="customer-meta">
          <span v-if="profile.age" class="meta-item">{{ profile.age }}岁</span>
          <span class="meta-item">{{ genderLabel }}</span>
        </div>
      </div>

      <div class="stats-grid">
        <div class="stat-item">
          <div class="stat-value">{{ formattedSpent }}</div>
          <div class="stat-label">累计消费</div>
        </div>
        <div class="stat-item">
          <div class="stat-value">{{ profile.visit_count }}</div>
          <div class="stat-label">到店次数</div>
        </div>
        <div class="stat-item">
          <div class="stat-value">{{ profile.purchase_count }}</div>
          <div class="stat-label">购买次数</div>
        </div>
      </div>

      <!-- Preferences -->
      <div v-if="profile.preferences?.length" class="preferences">
        <div class="preferences-title">偏好</div>
        <div class="preferences-list">
          <Tag v-for="pref in profile.preferences" :key="pref" type="default" size="small">
            {{ pref }}
          </Tag>
        </div>
      </div>

      <!-- Tags -->
      <div v-if="profile.tags?.length" class="tags">
        <Tag v-for="tag in profile.tags" :key="tag" type="info" size="small">
          {{ tag }}
        </Tag>
      </div>

      <!-- Recent Purchases -->
      <div v-if="profile.recent_purchases?.length && !compact" class="recent-purchases">
        <div class="section-title">最近购买</div>
        <div class="purchase-list">
          <div v-for="purchase in profile.recent_purchases" :key="purchase.product_name" class="purchase-item">
            <span class="purchase-name">{{ purchase.product_name }}</span>
            <span class="purchase-amount">¥{{ purchase.amount.toLocaleString() }}</span>
          </div>
        </div>
      </div>

      <!-- Actions -->
      <div v-if="!compact" class="card-actions">
        <Button variant="primary" size="small" @click="handleViewProfile">
          查看详情
        </Button>
      </div>
    </div>

    <!-- Heatmap Section -->
    <div v-if="showHeatmap && !compact" class="card-section heatmap-section">
      <div class="section-header">
        <span class="section-title">📊 关注热力图</span>
        <span class="camera-id">{{ heatmap?.camera_id }}</span>
      </div>
      <div class="heatmap-container">
        <canvas ref="heatmapCanvas" width="300" height="200" class="heatmap-canvas"></canvas>
      </div>
      <div v-if="heatmap?.time_distribution?.length" class="time-distribution">
        <div class="distribution-title">时段分布</div>
        <div class="distribution-chart">
          <div 
            v-for="item in heatmap.time_distribution" 
            :key="item.hour" 
            class="distribution-bar"
            :style="{ height: `${Math.min(item.count / 40 * 100, 100)}%` }"
          >
            <span class="bar-value">{{ item.count }}</span>
            <span class="bar-label">{{ item.hour }}时</span>
          </div>
        </div>
      </div>
    </div>

    <!-- Recommendations Section -->
    <div v-if="showRecommendations" class="card-section recommendations-section">
      <div class="section-header">
        <span class="section-title">🛍️ 产品推荐</span>
        <span class="recommend-count">{{ recommendations?.length }}件</span>
      </div>
      <div class="recommendation-list">
        <div 
          v-for="product in recommendations" 
          :key="product.product_id" 
          class="recommendation-item"
        >
          <div class="product-image">
            <img v-if="product.image_url" :src="product.image_url" :alt="product.name" />
            <span v-else class="placeholder">📱</span>
          </div>
          <div class="product-info">
            <div class="product-name">{{ product.name }}</div>
            <div class="product-category">{{ product.category }}</div>
            <div class="product-price">¥{{ product.price.toLocaleString() }}</div>
            <div v-if="product.reasons?.length" class="product-reasons">
              <span v-for="reason in product.reasons.slice(0, 1)" :key="reason" class="reason">
                💡 {{ reason }}
              </span>
            </div>
          </div>
          <div class="match-score">
            <div class="score-value">{{ Math.round(product.score * 100) }}%</div>
            <div class="score-label">匹配度</div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.customer-insight-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.card-section {
  padding: 16px;
  border-bottom: 1px solid var(--border-subtle);
}

.card-section:last-child {
  border-bottom: none;
}

/* Profile Section */
.profile-section .section-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  margin-bottom: 16px;
}

.customer-info {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.customer-name {
  font-size: 1.1rem;
  font-weight: 600;
  color: var(--text-primary);
  margin: 0;
}

.customer-meta {
  display: flex;
  gap: 12px;
  color: var(--text-secondary);
  font-size: 0.85rem;
}

.meta-item {
  padding: 2px 8px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
}

/* Stats Grid */
.stats-grid {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 12px;
  margin-bottom: 16px;
}

.stat-item {
  text-align: center;
  padding: 12px 8px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.stat-value {
  font-size: 1.1rem;
  font-weight: 600;
  color: var(--text-primary);
}

.stat-label {
  font-size: 0.75rem;
  color: var(--text-muted);
  margin-top: 4px;
}

/* Preferences */
.preferences {
  margin-bottom: 12px;
}

.preferences-title {
  font-size: 0.8rem;
  color: var(--text-secondary);
  margin-bottom: 8px;
}

.preferences-list {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

/* Tags */
.tags {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 12px;
}

/* Recent Purchases */
.recent-purchases {
  margin-bottom: 12px;
}

.purchase-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.purchase-item {
  display: flex;
  justify-content: space-between;
  padding: 8px 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
  font-size: 0.85rem;
}

.purchase-name {
  color: var(--text-primary);
}

.purchase-amount {
  color: var(--primary);
  font-weight: 500;
}

/* Actions */
.card-actions {
  display: flex;
  gap: 8px;
  margin-top: 16px;
}

/* Heatmap Section */
.heatmap-section .section-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 12px;
}

.camera-id {
  font-size: 0.8rem;
  color: var(--text-muted);
  padding: 2px 8px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
}

.heatmap-container {
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  overflow: hidden;
  margin-bottom: 12px;
}

.heatmap-canvas {
  width: 100%;
  height: auto;
  display: block;
}

.time-distribution {
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.distribution-title {
  font-size: 0.8rem;
  color: var(--text-secondary);
  margin-bottom: 8px;
}

.distribution-chart {
  display: flex;
  justify-content: space-around;
  align-items: flex-end;
  height: 60px;
  gap: 4px;
}

.distribution-bar {
  display: flex;
  flex-direction: column;
  align-items: center;
  width: 24px;
  background: var(--primary);
  border-radius: 4px 4px 0 0;
  min-height: 4px;
  opacity: 0.7;
}

.bar-value {
  font-size: 0.65rem;
  color: var(--text-primary);
  margin-top: 2px;
}

.bar-label {
  font-size: 0.6rem;
  color: var(--text-muted);
  writing-mode: vertical-rl;
  text-orientation: mixed;
}

/* Recommendations Section */
.recommendations-section .section-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 12px;
}

.recommend-count {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.recommendation-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.recommendation-item {
  display: flex;
  gap: 12px;
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.product-image {
  width: 60px;
  height: 60px;
  background: var(--bg-primary);
  border-radius: var(--radius-sm);
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
}

.product-image img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.product-image .placeholder {
  font-size: 1.5rem;
}

.product-info {
  flex: 1;
  min-width: 0;
}

.product-name {
  font-weight: 500;
  color: var(--text-primary);
  margin-bottom: 2px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.product-category {
  font-size: 0.75rem;
  color: var(--text-muted);
  margin-bottom: 4px;
}

.product-price {
  font-size: 0.9rem;
  color: var(--primary);
  font-weight: 500;
}

.product-reasons {
  margin-top: 4px;
}

.reason {
  font-size: 0.7rem;
  color: var(--text-secondary);
}

.match-score {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  min-width: 48px;
}

.score-value {
  font-size: 1rem;
  font-weight: 600;
  color: var(--success);
}

.score-label {
  font-size: 0.65rem;
  color: var(--text-muted);
}

/* Compact Mode */
.customer-insight-card--compact .card-section {
  padding: 12px;
}

.customer-insight-card--compact .stats-grid {
  gap: 8px;
}

.customer-insight-card--compact .stat-item {
  padding: 8px 4px;
}
</style>
