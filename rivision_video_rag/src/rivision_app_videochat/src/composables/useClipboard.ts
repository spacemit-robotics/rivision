/**
 * 复制到剪贴板 composable
 * 优先 navigator.clipboard, 失败 fallback document.execCommand
 */
export function useClipboard() {
  /**
   * 复制文本到剪贴板
   * @returns 成功 true, 失败 false
   */
  async function copy(text: string): Promise<boolean> {
    if (!text) return false

    // 现代 API
    if (navigator.clipboard && window.isSecureContext) {
      try {
        await navigator.clipboard.writeText(text)
        return true
      } catch (e) {
        console.warn('[clipboard] navigator.clipboard 失败, fallback:', e)
      }
    }

    // Fallback: 隐藏 textarea + execCommand
    try {
      const ta = document.createElement('textarea')
      ta.value = text
      ta.style.position = 'fixed'
      ta.style.left = '-9999px'
      ta.style.opacity = '0'
      document.body.appendChild(ta)
      ta.focus()
      ta.select()
      const ok = document.execCommand('copy')
      document.body.removeChild(ta)
      return ok
    } catch (e) {
      console.error('[clipboard] execCommand 也失败:', e)
      return false
    }
  }

  return { copy }
}
