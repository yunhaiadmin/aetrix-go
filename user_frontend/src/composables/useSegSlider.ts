import { nextTick, onBeforeUnmount, onMounted, ref, watch, type Ref } from 'vue'

export interface SegSliderGeometry {
  x: Ref<number>
  y: Ref<number>
  width: Ref<number>
  height: Ref<number>
  ready: Ref<boolean>
  measure: () => void
}

/**
 * 分段控件滑动指示器几何（微动效线 B，2026-12-27）。
 *
 * 量当前选中项在轨道内的位置与尺寸，供独立滑块以 transform + width/height
 * 驱动（合成层动画，不改页面布局、不引发 CLS）。只做测量与监听：
 * ResizeObserver（轨道或字号变化）、字体就绪、选中项变化、窗口 resize。
 *
 * activeKey 变化时等 DOM class 落定（flush: 'post' + nextTick）再量一次，
 * 字体粗细变化导致宽度微调也能补上。
 */
export function useSegSlider(
  trackRef: Ref<HTMLElement | null>,
  activeKey: () => string | number | null | undefined,
  selector = '[aria-selected="true"],[aria-pressed="true"]',
): SegSliderGeometry {
  const x = ref(0)
  const y = ref(0)
  const width = ref(0)
  const height = ref(0)
  const ready = ref(false)
  let ro: ResizeObserver | null = null
  let observed: HTMLElement | null = null
  let raf = 0
  let settleTimer = 0

  function measureNow(): void {
    const track = trackRef.value
    if (!track) {
      ready.value = false
      return
    }
    const active = track.querySelector<HTMLElement>(selector)
    if (!active) {
      ready.value = false
      return
    }
    const trackRect = track.getBoundingClientRect()
    const activeRect = active.getBoundingClientRect()
    if (activeRect.width <= 0 || activeRect.height <= 0) {
      ready.value = false
      return
    }
    // 绝对定位子元素以轨道 padding box 为包含块：扣掉边框与滚动偏移
    x.value = activeRect.left - trackRect.left - track.clientLeft + track.scrollLeft
    y.value = activeRect.top - trackRect.top - track.clientTop + track.scrollTop
    width.value = activeRect.width
    height.value = activeRect.height
    ready.value = true
  }

  function measure(): void {
    cancelAnimationFrame(raf)
    raf = requestAnimationFrame(measureNow)
  }

  function bind(el: HTMLElement | null): void {
    if (observed === el) return
    if (observed && ro) ro.unobserve(observed)
    observed = el
    if (el && ro) ro.observe(el)
  }

  onMounted(() => {
    ro = new ResizeObserver(measure)
    bind(trackRef.value)
    measure()
    if (document.fonts?.ready) void document.fonts.ready.then(measure).catch(() => {})
    window.addEventListener('resize', measure)
  })

  watch(
    trackRef,
    (el) => {
      bind(el)
      measure()
    },
    { flush: 'post' },
  )

  watch(
    activeKey,
    () => {
      void nextTick(measure)
      window.clearTimeout(settleTimer)
      settleTimer = window.setTimeout(measure, 80)
    },
    { flush: 'post' },
  )

  onBeforeUnmount(() => {
    cancelAnimationFrame(raf)
    window.clearTimeout(settleTimer)
    window.removeEventListener('resize', measure)
    ro?.disconnect()
    ro = null
    observed = null
  })

  return { x, y, width, height, ready, measure }
}
