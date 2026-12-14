/**
 * Markdown 渲染 composable
 *
 * 两种用法:
 *   1. const { rendered, error } = useMarkdown(refContent)
 *      - refContent: Ref<string>
 *      - rendered 跟随 ref 自动重算 (适合 ReportViewer 等)
 *
 *   2. const { render } = useMarkdown()
 *      - render(text) 一次性渲染
 *      - 适合 ChatMessage 等"自己控 streaming"场景
 *
 * 策略:
 *  - 单例 MarkdownIt 实例 (性能: 避免每条消息 new)
 *  - 链接强制 target=_blank rel=noopener
 *  - 不启用 HTML pass-through (markdown-it 默认禁止, XSS 安全)
 */
import MarkdownIt from 'markdown-it'
import { ref, computed, watch, type Ref, type ComputedRef } from 'vue'

let _md: MarkdownIt | null = null

function getMd(): MarkdownIt {
  if (_md) return _md
  _md = new MarkdownIt({
    html: false,        // 禁止 raw HTML (XSS 防护)
    xhtmlOut: false,
    breaks: true,       // 换行变 <br> (LLM 回复常用单换行)
    linkify: true,      // 自动识别 URL
    typographer: false, // 关闭智能引号 (LLM 中文场景不需要)
  })

  // 链接加 target=_blank rel=noopener
  const defaultLinkOpen = _md.renderer.rules.link_open ||
    ((tokens, idx, options, _env, self) => self.renderToken(tokens, idx, options))
  _md.renderer.rules.link_open = (tokens, idx, options, env, self) => {
    const token = tokens[idx]
    token.attrSet('target', '_blank')
    token.attrSet('rel', 'noopener noreferrer')
    return defaultLinkOpen(tokens, idx, options, env, self)
  }

  return _md
}

function escapeHtml(s: string): string {
  return s
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

function doRender(text: string): string {
  if (!text) return ''
  // ★ P0 FIX: 修剪 LLM streaming 末尾多余的换行, 避免 markdown-it 渲染出空 <p>
  // - LLM 在流式结束时常多发 \n / \n\n, markdown-it 会把每个空行解析为 <p></p>
  // - 仅修末尾 (不破坏内部段落), 同时也修首尾空白
  const cleaned = text.replace(/\r\n/g, '\n').replace(/[\t ]+$/gm, '').replace(/\n+$/, '')
  try {
    let html = getMd().render(cleaned)
    // 防御性清理: 移除 markdown-it 仍可能产生的尾部空 <p></p> 标签链
    html = html.replace(/(<p>\s*<\/p>\s*)+$/, '').replace(/\n+$/, '')
    return html
  } catch (e) {
    console.error('[markdown] render failed:', e)
    // 降级: 转义后保留换行
    return `<p>${escapeHtml(text).replace(/\n/g, '<br>')}</p>`
  }
}

// ============ ref-based 用法 ============
export function useMarkdownWithRef(content: Ref<string>): {
  rendered: ComputedRef<string>
  error: Ref<Error | null>
} {
  const error = ref<Error | null>(null)
  const rendered = computed(() => {
    try {
      return doRender(content.value)
    } catch (e) {
      error.value = e instanceof Error ? e : new Error(String(e))
      return ''
    }
  })
  // 监听: content 变, error 复位
  watch(() => content.value, () => {
    if (error.value) error.value = null
  })
  return { rendered, error }
}

// ============ 一次性用法 ============
export function useMarkdown(): {
  render: (text: string) => string
} {
  return { render: doRender }
}

// 兼容旧调用: useMarkdown(content) 走 ref-based
// (用 overload 让 ChatMessage 和 ReportViewer 都能用)
// 但 TS 不支持函数 overload, 所以这里用别名:
export const useMarkdownRef = useMarkdownWithRef
