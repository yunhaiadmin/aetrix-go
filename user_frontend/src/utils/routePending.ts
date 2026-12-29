/**
 * 路由导航等待反馈（2026-12-29 晚「点海报 / 点底栏没反应」排查）：
 *
 * 事故形态（生产只读日志实证）：iPhone PWA 在移动网络卡住的那段窗口里点海报
 * 或底栏页签，目标页全是懒加载路由 chunk，动态 import 请求一直挂起——URL 没
 * 变、旧页还在、界面上没有任何等待反馈，看起来就是「点了没反应」；网络一恢复，
 * 先前挂起的几个 chunk 请求同一秒到达并 200，点击又正常了。不是转场锁死、不是
 * 遮罩拦截、也不是 JS 异常（点按事件照样进了 click 处理器）。
 *
 * 本模块只补「等待反馈」这一层，不改导航本身、不渲染骨架 / 转圈屏（用户
 * 2026-11-18 口径「两个都删」，SSR/首屏守卫仍钉着）：
 *   - 导航挂起超过 pendingDelayMs（默认 150ms）才显示顶部 3px 细进度条，快导航
 *     不闪一下；
 *   - 挂起超过 stuckDelayMs（默认 8s）仍未落定，显示「网络较慢，仍在加载…」
 *     小胶囊 +「重试」：直达目标路径的整页跳转，脱离这次挂死的动态 import；
 *   - 导航成功 / 失败 / 报错 / 被新导航顶掉时收掉提示（只认当前这次导航的 to，
 *     vue-router 被取消的旧导航随后触发的 afterEach(failure) 不会误清新导航）。
 */
import { reactive, readonly } from 'vue'
import type { Router } from 'vue-router'

/** 导航挂起多久后出现顶部细进度条（低于此值不闪） */
export const NAV_PENDING_DELAY_MS = 150
/** 导航挂起多久后升级为「网络较慢」提示 + 重试 */
export const NAV_STUCK_DELAY_MS = 8000

export interface RoutePendingSnapshot {
  /** 导航挂起已超过 NAV_PENDING_DELAY_MS（顶部细进度条可见） */
  slow: boolean
  /** 导航挂起已超过 NAV_STUCK_DELAY_MS（慢网提示胶囊可见） */
  stuck: boolean
  /** 正在前往的目标 fullPath（重试用） */
  targetFullPath: string
}

const state = reactive<RoutePendingSnapshot>({
  slow: false,
  stuck: false,
  targetFullPath: '',
})

const snapshot = readonly(state)

/** App.vue 只读消费：导航等待快照（响应式、只读） */
export function useRoutePending(): Readonly<RoutePendingSnapshot> {
  return snapshot
}

export interface RoutePendingOptions {
  pendingDelayMs?: number
  stuckDelayMs?: number
}

/**
 * 慢网提示胶囊的「重试」：绕过挂起的动态 import，直接整页加载目标路径
 * （服务端对前端路由回 index.html；在线恢复后一次到底）。
 */
export function retryPendingNavigation(): void {
  const target = state.targetFullPath
  if (!target) return
  window.location.assign(target)
}

/**
 * 接线 router：beforeEach 开始计时，afterEach / onError 结束计时。
 * 必须在其它 beforeEach 之前注册（装在 createRouter 之后立刻调用），这样
 * 计时覆盖住守卫与懒加载路由组件解析的整段等待。
 */
export function installRoutePending(router: Router, opts?: RoutePendingOptions): void {
  const pendingDelayMs = opts?.pendingDelayMs ?? NAV_PENDING_DELAY_MS
  const stuckDelayMs = opts?.stuckDelayMs ?? NAV_STUCK_DELAY_MS

  let pendingTo: unknown = null
  let slowTimer: ReturnType<typeof setTimeout> | undefined
  let stuckTimer: ReturnType<typeof setTimeout> | undefined

  function clearTimers(): void {
    if (slowTimer !== undefined) {
      clearTimeout(slowTimer)
      slowTimer = undefined
    }
    if (stuckTimer !== undefined) {
      clearTimeout(stuckTimer)
      stuckTimer = undefined
    }
  }

  function begin(to: { fullPath: string }): void {
    clearTimers()
    pendingTo = to
    state.slow = false
    state.stuck = false
    state.targetFullPath = to.fullPath
    slowTimer = setTimeout(() => {
      if (pendingTo !== to) return
      state.slow = true
    }, pendingDelayMs)
    stuckTimer = setTimeout(() => {
      if (pendingTo !== to) return
      state.slow = true
      state.stuck = true
    }, stuckDelayMs)
  }

  function settle(to: unknown): void {
    if (pendingTo === null || to !== pendingTo) return
    pendingTo = null
    clearTimers()
    state.slow = false
    state.stuck = false
    state.targetFullPath = ''
  }

  router.beforeEach((to) => {
    begin(to)
  })
  router.afterEach((to) => {
    settle(to)
  })
  router.onError((_err, to) => {
    settle(to)
  })
}
