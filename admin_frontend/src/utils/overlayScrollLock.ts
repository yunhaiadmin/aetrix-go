/**
 * 管理端浮层滚动锁（BxPanel / BxDeck 共用）
 *
 * 管理端的滚动容器不是 body：壳是 100dvh 的 .bx-app，真正滚的是 .bx-body
 * （带右列的页面是 .bx-body--deck，手机端同样由它滚）。只给 body 加
 * overflow:hidden 锁不住列表——滚动手势会从抽屉下面穿透过去。
 *
 * 这里锁住 .bx-body（手机端 / 普通页桌面端都生效）并记住 scrollTop，
 * 关闭时原样还原，列表就停在用户点开抽屉前的位置。
 * 允许多个浮层嵌套：计数归零才真正解锁。
 */
let activeLocks = 0
let scroller: HTMLElement | null = null
let savedTop = 0
let savedWindowX = 0
let savedWindowY = 0

export function lockAdminScroll(): () => void {
  if (activeLocks === 0) {
    scroller = document.querySelector<HTMLElement>('.bx-body')
    savedTop = scroller?.scrollTop ?? 0
    savedWindowX = window.scrollX
    savedWindowY = window.scrollY
    scroller?.classList.add('bx-sheet-locked')
    document.body.classList.add('bx-sheet-locked')
  }
  activeLocks++
  let released = false
  return () => {
    if (released) return
    released = true
    activeLocks = Math.max(0, activeLocks - 1)
    if (activeLocks === 0) {
      scroller?.classList.remove('bx-sheet-locked')
      document.body.classList.remove('bx-sheet-locked')
      if (scroller) scroller.scrollTop = savedTop
      window.scrollTo(savedWindowX, savedWindowY)
      scroller = null
    }
  }
}
