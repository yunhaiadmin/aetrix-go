/**
 * useInView —— 真 · 按需加载的视口可见判定（2026-12-29）。
 *
 * 背景：WebKit 对原生 <img loading="lazy"> 的提前量约 3 屏，片库首页一屏能
 * 发出 130+ 张图片请求（10 MB+）；滚回顶部又重拉。原生 lazy 挡不住，所以
 * 这里用 IntersectionObserver 把「到没到视口附近」变成显式的响应式布尔：
 * 只有接近视口（默认纵向 200px、横向 180px 提前量）才由组件真正挂载 src，
 * 离屏保持 blurhash / 底色占位，不发任何图片请求。
 *
 * - 同一套 rootMargin + threshold 共用一只 IntersectionObserver（首页上百张卡
 *   也只建 1 个观察者），卡片卸载或已进入视口即 unobserve，池空即 disconnect。
 * - 默认 once=true：进入视口一次后就不再观察、也不卸载 src（来回滚动不闪）。
 * - 不支持 IntersectionObserver（老浏览器 / 非浏览器环境）时安全降级：
 *   inView 直接为 true，组件按旧行为立即挂 src。
 */
import { getCurrentScope, onScopeDispose, ref, watch, type Ref } from 'vue'

export interface UseInViewOptions {
  /** 视口外扩提前量（CSS margin 语法，四边：纵向上下 / 横向左右） */
  rootMargin?: string
  threshold?: number
  /** 进入视口一次后停止观察（默认 true） */
  once?: boolean
}

/** 默认提前量：纵向 200px（提前一行左右），横向 180px（横滑行快到视口才挂图） */
export const IN_VIEW_ROOT_MARGIN = '200px 180px'

type InViewHandler = (visible: boolean) => void

interface InViewPool {
  observer: IntersectionObserver
  handlers: Map<Element, InViewHandler>
}

const pools = new Map<string, InViewPool>()

function poolKey(rootMargin: string, threshold: number): string {
  return `${rootMargin}|${threshold}`
}

function acquirePool(rootMargin: string, threshold: number): InViewPool {
  const key = poolKey(rootMargin, threshold)
  let pool = pools.get(key)
  if (!pool) {
    const handlers = new Map<Element, InViewHandler>()
    const observer = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) {
          const handler = handlers.get(entry.target)
          if (handler) handler(entry.isIntersecting || entry.intersectionRatio > 0)
        }
      },
      { rootMargin, threshold },
    )
    pool = { observer, handlers }
    pools.set(key, pool)
  }
  return pool
}

function releaseFromPool(key: string, el: Element): void {
  const pool = pools.get(key)
  if (!pool) return
  pool.handlers.delete(el)
  pool.observer.unobserve(el)
  if (pool.handlers.size === 0) {
    pool.observer.disconnect()
    pools.delete(key)
  }
}

/**
 * 观察 target（模板 ref）是否接近视口；返回响应式 inView。
 * target 是动态 ref（如 v-for 里的元素、条件渲染）也能跟随挂载 / 卸载。
 */
export function useInView(target: Ref<Element | null | undefined>, options: UseInViewOptions = {}) {
  const { rootMargin = IN_VIEW_ROOT_MARGIN, threshold = 0, once = true } = options
  const inView = ref(false)
  const supported = typeof IntersectionObserver !== 'undefined'
  // 无 IntersectionObserver：安全降级，立即视为可见（等价旧行为）
  if (!supported) inView.value = true

  const key = poolKey(rootMargin, threshold)
  let observed: Element | null = null

  function detach() {
    if (!observed) return
    releaseFromPool(key, observed)
    observed = null
  }

  function attach(el: Element | null | undefined) {
    if (!supported || inView.value || !el || el === observed) return
    detach()
    const pool = acquirePool(rootMargin, threshold)
    pool.handlers.set(el, (visible) => {
      if (visible) {
        inView.value = true
        if (once) detach()
      } else if (!once) {
        inView.value = false
      }
    })
    pool.observer.observe(el)
    observed = el
  }

  const stopWatch = watch(
    target,
    (el) => {
      attach(el)
    },
    { immediate: true, flush: 'post' },
  )

  // 组件卸载（或 effectScope 停止）时退订，不留观察者
  if (getCurrentScope()) {
    onScopeDispose(() => {
      stopWatch()
      detach()
    })
  }

  return inView
}
