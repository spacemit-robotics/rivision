<script setup lang="ts">
/**
 * ReportViewer - 报告查看器
 *
 * ★ P0 FIX (2026-10-16, bug #report-content-not-rendered):
 *   Three bugs in the original implementation, all rooted in the
 *   prop-name mismatch between PluginRenderer and this component.
 *
 *   Bug #1: PluginRenderer passes `:plugin="props.plugin"` to handlers,
 *           but this component declared `props.report`. Result: every
 *           access to `props.report` returned undefined and the viewer
 *           always showed the empty state, regardless of backend data.
 *
 *   Bug #2: The backend `NewDataEvent("report", data)` wraps the data
 *           as `{type: "report", data: {content, format, ...}}`.
 *           But the report handler read `report.content` directly. So
 *           even with the prop fixed, `report.content` was still inside
 *           `report.data.content` and the body would still be empty.
 *
 *   Bug #3: MD / PDF / print buttons only `emit('download', ...)` and
 *           `emit('print')` — but no parent listens to these events on
 *           this component. Result: the buttons did literally nothing
 *           when clicked. window.print() would print the full chat page
 *           because the body div was empty (see Bug #1).
 *
 *   Fix:
 *     - Accept `plugin` (consistent with VideoCard, SummaryCard).
 *     - Unwrap `plugin.data` (or fall back to `plugin` if flat).
 *     - Implement download/print directly using the markdown content
 *       (no parent listener required).
 *     - Sanitize time_start/time_end (backend sometimes sends
 *       1e16 from a buggy LLM-driven path).
 */
import { ref, computed, onMounted, watch } from 'vue'
import { useMarkdownRef } from '@/composables/useMarkdown'
import Button from '@/components/ui/Button.vue'
import Empty from '@/components/ui/Empty.vue'

interface Props {
  /** 报告 plugin 数据. 后端发的是 {type, data: {content, format, ...}}. */
  plugin?: any
  compact?: boolean
  isLastConv?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
  isLastConv: false,
})

// ★ Unwrap: 后端用 NewDataEvent("report", data) 包成 {type, data}, 我们要把 data 解出来.
//   Fallback: 万一以后后端改成平铺, 也能直接用 plugin.content.
const report = computed<any>(() => {
  if (!props.plugin) return null
  if (props.plugin.data && typeof props.plugin.data === 'object') {
    return {
      type: props.plugin.type,
      content: props.plugin.data.content,
      format: props.plugin.data.format,
      report_type: props.plugin.data.report_type,
      time_start: props.plugin.data.time_start,
      time_end: props.plugin.data.time_end,
    }
  }
  return props.plugin
})

const reportContent = ref('')

// Use markdown composable (ref-based)
const { rendered: markdownHtml, error: renderError } = useMarkdownRef(reportContent)

// Format info
const formatLabel = computed(() => {
  const labels: Record<string, string> = {
    markdown: 'Markdown',
    html: 'HTML',
    pdf: 'PDF',
  }
  return labels[report.value?.format || 'markdown'] || 'Markdown'
})

// ★ P0 FIX: 防御 time_start/time_end 异常值 (后端 LLM-driven path 可能给 1e16 之类大数).
function safeTime(t: any): number {
  const n = Number(t)
  if (!isFinite(n) || n <= 0 || n > 4_102_444_800) {
    // 4_102_444_800 = year 2100. 超过即视为异常.
    return 0
  }
  return n
}

const timeRangeDisplay = computed(() => {
  if (!report.value) return ''
  const start = safeTime(report.value.time_start)
  const end = safeTime(report.value.time_end)
  if (!start && !end) return ''

  const formatDate = (t: number) => {
    if (!t) return '?'
    return new Date(t * 1000).toLocaleString('zh-CN', {
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
    })
  }

  return `${formatDate(start)} - ${formatDate(end)}`
})

const reportTitle = computed(() => {
  if (!report.value) return '报告'
  const typeMap: Record<string, string> = {
    daily: '日报',
    weekly: '周报',
    monthly: '月报',
    custom: '自定义报告',
  }
  const type = typeMap[report.value.report_type] || '报告'
  const t = safeTime(report.value.time_end || report.value.time_start)
  const dateStr = t
    ? new Date(t * 1000).toLocaleDateString('zh-CN')
    : new Date().toLocaleDateString('zh-CN')
  return `${type} - ${dateStr}`
})

// ★ P0 FIX: MD/PDF/打印 - 直接在组件内实现, 不依赖父级 emit 监听.
const handleDownload = (format: 'md' | 'pdf' | 'html') => {
  const content = reportContent.value
  if (!content) {
    console.warn('[ReportViewer] No content to download')
    return
  }

  if (format === 'md') {
    // 直接下载 markdown 源文件
    const blob = new Blob([content], { type: 'text/markdown;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `${reportTitle.value}.md`
    document.body.appendChild(a)
    a.click()
    document.body.removeChild(a)
    URL.revokeObjectURL(url)
    return
  }

  if (format === 'html') {
    const html = `<!DOCTYPE html><html><head><meta charset="utf-8"><title>${reportTitle.value}</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif;
         max-width: 900px; margin: 40px auto; padding: 20px; line-height: 1.6; color: #333; }
  h1, h2, h3 { color: #222; }
  pre, code { background: #f4f4f4; padding: 2px 6px; border-radius: 3px; }
  table { border-collapse: collapse; width: 100%; }
  th, td { border: 1px solid #ddd; padding: 8px; text-align: left; }
  th { background: #f4f4f4; }
</style>
</head><body>${markdownHtml.value}</body></html>`
    const blob = new Blob([html], { type: 'text/html;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `${reportTitle.value}.html`
    document.body.appendChild(a)
    a.click()
    document.body.removeChild(a)
    URL.revokeObjectURL(url)
    return
  }

  if (format === 'pdf') {
    // ★ 真正的 PDF 导出: 用浏览器原生 window.print() 但只打印报告区
    //   用一个隐藏 iframe 装报告 HTML, 然后调 iframe.contentWindow.print().
    //   这样:
    //     1) 不会打印整个 chat 页面 (用户原问题: 打印是浏览器 shell)
    //     2) 用户可以选择"另存为 PDF" (浏览器原生)
    //     3) 跨浏览器, 零依赖
    const printHtml = `<!DOCTYPE html><html><head><meta charset="utf-8"><title>${reportTitle.value}</title>
<style>
  @page { size: A4; margin: 2cm; }
  body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif;
         max-width: 100%; margin: 0; padding: 0; line-height: 1.6; color: #000; }
  h1 { font-size: 22pt; border-bottom: 2px solid #333; padding-bottom: 8px; }
  h2 { font-size: 16pt; margin-top: 20px; }
  h3 { font-size: 13pt; }
  p { margin: 0 0 10px; }
  pre, code { background: #f4f4f4; padding: 2px 6px; border-radius: 3px; }
  table { border-collapse: collapse; width: 100%; }
  th, td { border: 1px solid #333; padding: 6px; text-align: left; }
  th { background: #eee; }
</style>
</head><body>${markdownHtml.value}</body></html>`

    const iframe = document.createElement('iframe')
    iframe.style.position = 'fixed'
    iframe.style.right = '0'
    iframe.style.bottom = '0'
    iframe.style.width = '0'
    iframe.style.height = '0'
    iframe.style.border = '0'
    document.body.appendChild(iframe)

    const doc = iframe.contentDocument || iframe.contentWindow?.document
    if (!doc) {
      console.error('[ReportViewer] Cannot access iframe document')
      document.body.removeChild(iframe)
      return
    }
    doc.open()
    doc.write(printHtml)
    doc.close()

    // 等图片/样式加载完再打印
    iframe.contentWindow?.focus()
    setTimeout(() => {
      try {
        iframe.contentWindow?.print()
      } catch (e) {
        console.error('[ReportViewer] print failed', e)
      }
      // 1 分钟后清理 (用户有时间选"另存为 PDF")
      setTimeout(() => {
        try { document.body.removeChild(iframe) } catch {}
      }, 60_000)
    }, 300)
  }
}

const handlePrint = () => handleDownload('pdf')

// On mount / update, sync content
function syncContent() {
  if (report.value?.content && reportContent.value !== report.value.content) {
    reportContent.value = report.value.content
  }
}

onMounted(syncContent)
watch(() => report.value?.content, syncContent)
</script>

<template>
  <div class="report-viewer" :class="{ 'report-viewer--compact': compact }">
    <!-- Header -->
    <div class="report-viewer__header">
      <div class="report-viewer__title-section">
        <h3 class="report-viewer__title">{{ reportTitle }}</h3>
        <div class="report-viewer__meta">
          <span v-if="formatLabel" class="report-viewer__format">📄 {{ formatLabel }}</span>
          <span v-if="timeRangeDisplay" class="report-viewer__time-range">
            🕐 {{ timeRangeDisplay }}
          </span>
        </div>
      </div>

      <div v-if="!compact" class="report-viewer__actions">
        <Button variant="ghost" size="small" @click="handleDownload('md')">
          ⬇️ MD
        </Button>
        <Button variant="ghost" size="small" @click="handleDownload('pdf')">
          ⬇️ PDF
        </Button>
        <Button variant="ghost" size="small" @click="handlePrint">
          🖨️ 打印
        </Button>
      </div>
    </div>

    <!-- Content -->
    <div class="report-viewer__content">
      <Empty v-if="!reportContent" height="200px" description="报告内容为空" />

      <div v-else-if="renderError" class="report-viewer__error">
        <p>渲染错误: {{ renderError?.message || String(renderError) }}</p>
      </div>

      <div
        v-else
        class="report-viewer__body"
        v-html="markdownHtml"
      />
    </div>
  </div>
</template>

<style scoped>
.report-viewer {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.report-viewer__header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  padding: 16px 20px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}

.report-viewer__title-section {
  flex: 1;
}

.report-viewer__title {
  font-size: 1.1rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 4px;
}

.report-viewer__meta {
  display: flex;
  gap: 16px;
  font-size: 0.8rem;
  color: var(--text-muted);
  flex-wrap: wrap;
}

.report-viewer__actions {
  display: flex;
  gap: 8px;
  flex-shrink: 0;
}

.report-viewer__content {
  padding: 20px;
  max-height: 500px;
  overflow-y: auto;
}

.report-viewer__error {
  padding: 20px;
  background: rgba(239, 68, 68, 0.1);
  border: 1px solid rgba(239, 68, 68, 0.3);
  border-radius: var(--radius-md);
  color: var(--error);
  font-size: 0.9rem;
}

.report-viewer__body {
  font-size: 0.9rem;
  line-height: 1.7;
  color: var(--text-primary);
}

/* Markdown styles */
.report-viewer__body :deep(h1) {
  font-size: 1.5rem;
  font-weight: 700;
  margin: 0 0 16px;
  padding-bottom: 8px;
  border-bottom: 1px solid var(--border-subtle);
}

.report-viewer__body :deep(h2) {
  font-size: 1.25rem;
  font-weight: 600;
  margin: 24px 0 12px;
}

.report-viewer__body :deep(h3) {
  font-size: 1.1rem;
  font-weight: 600;
  margin: 20px 0 8px;
}

.report-viewer__body :deep(p) {
  margin: 0 0 12px;
}

.report-viewer__body :deep(ul),
.report-viewer__body :deep(ol) {
  margin: 0 0 12px;
  padding-left: 24px;
}

.report-viewer__body :deep(li) {
  margin-bottom: 4px;
}

.report-viewer__body :deep(code) {
  padding: 2px 6px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
  font-size: 0.85em;
  color: var(--primary-300);
}

.report-viewer__body :deep(pre) {
  padding: 16px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  overflow-x: auto;
  margin: 0 0 16px;
}

.report-viewer__body :deep(pre code) {
  padding: 0;
  background: transparent;
}

.report-viewer__body :deep(table) {
  width: 100%;
  border-collapse: collapse;
  margin: 0 0 16px;
}

.report-viewer__body :deep(th),
.report-viewer__body :deep(td) {
  padding: 8px 12px;
  border: 1px solid var(--border-subtle);
  text-align: left;
}

.report-viewer__body :deep(th) {
  background: var(--bg-secondary);
  font-weight: 600;
}

.report-viewer__body :deep(blockquote) {
  margin: 0 0 16px;
  padding: 12px 16px;
  border-left: 4px solid var(--primary-500);
  background: var(--bg-secondary);
  color: var(--text-secondary);
}

.report-viewer__body :deep(a) {
  color: var(--primary-400);
  text-decoration: none;
}

.report-viewer__body :deep(a:hover) {
  text-decoration: underline;
}

.report-viewer__body :deep(hr) {
  border: none;
  border-top: 1px solid var(--border-subtle);
  margin: 24px 0;
}

/* Print styles */
@media print {
  .report-viewer__header {
    background: white !important;
    color: black !important;
  }

  .report-viewer__actions {
    display: none;
  }

  .report-viewer__content {
    max-height: none;
    overflow: visible;
  }
}
</style>
