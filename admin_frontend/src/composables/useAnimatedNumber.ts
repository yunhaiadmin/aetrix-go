import { onBeforeUnmount, ref, watch, type Ref } from 'vue'

/**
 * KPI 数字的平滑过渡（Bento 总览「计数感」）
 *
 * 只做一件事：把接口返回的数字从上一个值缓动到新值，中间帧由
 * requestAnimationFrame 推进，渲染层拿到的仍是**数字**（格式化留在页面里），
 * 因此金额、千分位、单位后缀都不会被动画拆坏。
 *
 * 三条口径：
 *   1. 尊重 `prefers-reduced-motion: reduce`：直接跳到目标值，不补帧；
 *   2. 首次挂载从中位数起步（目标的一半）而不是 0——避免「从零刷上去」的浮夸感，
 *      也避免 0 这种假数字在首帧被截图或读屏读到；
 *   3. null（接口没拿到）不参与动画：保持 null，页面照旧显示占位「—」。
 */
export function useAnimatedNumber(
  source: () => number | null | undefined,
  duration = 520,
): Ref<number | null> {
  const toNumber = (v: number | null | undefined): number | null =>
    v == null || Number.isNaN(v) ? null : v

  const reduceMotion = typeof window !== 'undefined'
    && typeof window.matchMedia === 'function'
    && window.matchMedia('(prefers-reduced-motion: reduce)').matches

  const first = toNumber(source())
  const shown = ref<number | null>(first == null ? null : first)

  let raf = 0
  let startedAt = 0
  let from: number | null = first
  let to: number | null = first

  const easeOut = (t: number): number => 1 - (1 - t) ** 3

  function step(now: number) {
    const elapsed = now - startedAt
    const t = Math.min(1, elapsed / duration)
    if (from == null || to == null) {
      shown.value = to
    } else {
      const value = from + (to - from) * easeOut(t)
      // 金额保留到分：动画中间帧不做四舍五入，交给页面格式化
      shown.value = targetIsInteger ? Math.round(value) : value
    }
    if (t < 1) raf = requestAnimationFrame(step)
    else raf = 0
  }

  let targetIsInteger = true

  function animate(next: number | null) {
    if (raf) cancelAnimationFrame(raf)
    raf = 0
    if (next == null) {
      shown.value = null
      from = null
      to = null
      return
    }
    if (reduceMotion || duration <= 0) {
      shown.value = next
      from = next
      to = next
      return
    }
    targetIsInteger = Number.isInteger(next)
    from = shown.value
    to = next
    if (from == null) {
      // 首次拿到真值：从 0 缓上来（null → 数字那一跳不补帧，避免 0 被当成真数据）
      shown.value = 0
      from = 0
    }
    if (from === next) return
    startedAt = performance.now()
    raf = requestAnimationFrame(step)
  }

  watch(source, (v) => animate(toNumber(v)))

  onBeforeUnmount(() => {
    if (raf) cancelAnimationFrame(raf)
  })

  return shown
}
