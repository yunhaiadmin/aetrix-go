import { onBeforeUnmount, onMounted } from 'vue'

/**
 * J / K 行键盘流（2026-12-16 · 高频列表页统一交互）
 *
 * 用户 / 订单 / 订阅 / 卡密 / 邀请 / 优惠券 这些「左列表 + 右详情」的页面共用同一套手：
 *   - J 下一行、K 上一行（第一次按键从第 0 行开始；K 从最后一行开始）
 *   - 选中即把那一行交给页面（页面自己决定是切面板还是开抽屉）
 *   - Esc 交回页面（一般是清掉选中 / 收起就地表单）
 *
 * 三条纪律（沿用用户页 / 工单页的既有口径，避免各页各写一套）：
 *   1. 带 ⌘ / Ctrl / Alt 的组合键不拦（别抢浏览器与命令面板的快捷键）；
 *   2. 指针在 input / textarea / contenteditable 里打字时不抢键；
 *   3. 确认框、消息框、弹窗开着时把键位让给弹层（它们自己的 Enter / Esc 要先到）。
 *
 * 页面只需给三个回调，挂载与卸载由组合式函数自己管：
 *
 *   useRowKeys({
 *     count: () => rows.value.length,
 *     pick: (i) => selectRow(rows.value[i]),
 *     cancel: () => (selected.value = null),
 *   })
 */
export function useRowKeys(options: {
  /** 当前可切的条数（翻页后自动跟着变） */
  count: () => number
  /** 第 i 行被选中 */
  pick: (index: number) => void
  /** Esc：清掉选中 */
  cancel?: () => void
  /** 当前高亮下标（可选，传 ref 就按它续着切） */
  activeIndex?: { value: number }
  /** 当前选中行下标（鼠标点选后 J/K 从它续切；-1 = 未选中） */
  currentIndex?: () => number
}) {
  const { count, pick, cancel, activeIndex, currentIndex } = options
  // 不传 activeIndex 时自己记：否则每次 J 都从 -1 算、永远跳回第一行
  let internal = -1

  function isTypingTarget(target: EventTarget | null): boolean {
    const el = target as HTMLElement | null
    if (!el || !el.tagName) return false
    return el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable
  }

  function move(step: number) {
    const total = count()
    if (!total) return
    const synced = currentIndex ? currentIndex() : -1
    const current = synced >= 0 ? synced : (activeIndex ? activeIndex.value : internal)
    const next = current < 0 || current >= total
      ? (step > 0 ? 0 : total - 1)
      : (current + step + total) % total
    internal = next
    if (activeIndex) activeIndex.value = next
    pick(next)
  }

  function onKey(e: KeyboardEvent) {
    if (e.metaKey || e.ctrlKey || e.altKey) return
    // 只认可见弹层：el-dialog 关闭后节点常驻 DOM，只查存在会让 J/K 永久失效
    if (document.querySelector('.el-overlay:not([style*="display: none"]) .el-dialog, .el-overlay-message-box:not([style*="display: none"]), .bx-panel-mask')) return
    // Esc 在输入框里也要能收表单（页头承诺）；J/K 打字时不抢
    if (e.key === 'Escape') { cancel?.(); return }
    if (isTypingTarget(e.target)) return
    const k = e.key.toLowerCase()
    if (k === 'j') {
      e.preventDefault()
      move(1)
    } else if (k === 'k') {
      e.preventDefault()
      move(-1)
    }
  }

  onMounted(() => window.addEventListener('keydown', onKey))
  onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
}
