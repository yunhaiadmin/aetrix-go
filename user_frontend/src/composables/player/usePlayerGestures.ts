/**
 * 网页播放器 · 手机端原生手势状态机（App 质感线 3，2026-12-29）。
 *
 * 纯状态机 + 依赖注入：不直接碰 DOM / 组件生命周期，全部副作用（seek /
 * 播放暂停 / 倍速 / 音量 / 控制层显隐 / toast）经 PlayerGestureDeps 回传，
 * 页面只把根节点的 pointer 事件转进来、把返回的响应式 HUD / 蒙层 / 涟漪
 * 绑进模板。零新依赖，方便单测，也压住播放器懒加载包的体积。
 *
 * 手势口径：
 *  - 只接触摸 / 触控笔（pointerType === 'mouse' 放行，桌面仍走原点击路径）；
 *  - 起点落在交互控件（控制条 / 顶栏 / 弹层 / 锁钮 / 错误卡 / 按钮 /
 *    输入框 / 链接）上的事件放行，不抢按钮；
 *  - 起点 clientX < 28px 忽略（iOS 左边缘系统返回手势优先）；
 *  - 只追踪首个 pointer：第二指按下立即中止当前手势并回滚音量 / 亮度 / 倍速；
 *  - 移动超过 12px 才锁方向（横向预览 seek；纵向左半屏亮度、右半屏音量），
 *    阈值内算 tap；
 *  - 单击延迟 260ms 执行（等双击窗口）：双击左 1/3 后退 10s、右 1/3 前进
 *    10s、中间 1/3 播放/暂停，配轻量涟漪反馈；
 *  - 长按 500ms：临时 2× 倍速（松手 / 中止恢复），显示轻 HUD；
 *  - 控制层 locked 时全部手势忽略（解锁钮在过滤名单里照常可点）；
 *    wtGuestLocked（一起看成员）时忽略 seek / 播放暂停 / 长按倍速，
 *    单击切控制层与音量亮度（个人操作）照常。
 */
import { computed, ref, type ComputedRef, type Ref } from 'vue'

export const GESTURE_TAP_DELAY_MS = 260
export const GESTURE_LONG_PRESS_MS = 500
export const GESTURE_MOVE_THRESHOLD_PX = 12
export const GESTURE_EDGE_GUARD_PX = 28
export const GESTURE_DOUBLE_TAP_SEEK_SECONDS = 10
export const GESTURE_HORIZONTAL_SECONDS_PER_PX = 0.25
export const GESTURE_VERTICAL_RANGE_PX = 220
/** 竖滑量程下限：横屏矮视口不再低到难拖 */
export const GESTURE_VERTICAL_RANGE_MIN_PX = 140
/** 竖滑量程：视口高度的一半，夹在 [140, 220]（844×390 横屏约 195px，竖屏 844 高取满 220px） */
export function gestureVerticalRangePx(viewportHeight: number): number {
  const h =
    Number.isFinite(viewportHeight) && viewportHeight > 0
      ? viewportHeight
      : GESTURE_VERTICAL_RANGE_PX * 2
  return Math.max(
    GESTURE_VERTICAL_RANGE_MIN_PX,
    Math.min(GESTURE_VERTICAL_RANGE_PX, Math.round(h * 0.5)),
  )
}
export const GESTURE_MAX_DIM_OPACITY = 0.7
export const GESTURE_RIPPLE_MS = 620

export const GESTURE_IGNORE_SELECTOR =
  '.wp-bar, .wp-top, .wp-sheet-root, .wp-lock, .wp-notice, .wp-audio-blocked, button, input, a'

export type GestureHudKind = 'seek' | 'brightness' | 'volume' | 'speed'

export interface GestureHud {
  kind: GestureHudKind
  label: string
  main: string
  sub: string
  /** 0–1 进度条比例；null 时不渲染条 */
  fill: number | null
}

export type GestureRippleKind = 'back' | 'forward' | 'play' | 'pause'

export interface GestureRipple {
  key: number
  kind: GestureRippleKind
  text: string
  /** 相对根节点的百分比坐标 */
  left: string
  top: string
}

/** 结构化 pointer 事件：PointerEvent 天然兼容，单测直接传普通对象 */
export interface GesturePointerLike {
  pointerId?: number
  pointerType?: string
  clientX: number
  clientY: number
  target?: EventTarget | null
  currentTarget?: EventTarget | null
}

export interface PlayerGestureDeps {
  /** 播放中才响应手势（phase === 'playing'） */
  isActive: () => boolean
  /** 控制层已锁定：全部手势忽略 */
  isLocked: () => boolean
  /** 一起看成员（非房主）：seek / 播放暂停 / 长按倍速忽略 */
  isGuestLocked: () => boolean
  isPaused: () => boolean
  getViewport: () => { width: number; height: number }
  getCurrentTime: () => number
  getDuration: () => number
  isSoft: () => boolean
  /** iOS <video>.volume 只读：音量手势只提示「请用侧边音量键」 */
  isIOS: () => boolean
  getRate: () => number
  /** 应用临时倍速：倍率数字（2 = 2×），null = 恢复基础倍速 */
  applyTempRate: (multiplier: number | null) => void
  getVolume: () => number
  setVolume: (v: number) => void
  /** 横滑松手 / 双击快进退共用的统一 seek */
  seekTo: (targetSeconds: number) => void
  togglePlay: () => void
  /** 单击（延迟双击窗后）切换控制层显隐 */
  toggleControls: () => void
  showToast: (text: string) => void
  isInteractiveTarget?: (target: EventTarget | null) => boolean
}

export function defaultGestureInteractiveTarget(target: EventTarget | null): boolean {
  const el = target as (Element & { closest?: (s: string) => Element | null }) | null
  if (!el || typeof el.closest !== 'function') return false
  try {
    return el.closest(GESTURE_IGNORE_SELECTOR) !== null
  } catch {
    return false
  }
}

function clamp(v: number, lo: number, hi: number): number {
  return Math.min(hi, Math.max(lo, v))
}

function fmtClock(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) sec = 0
  const s = Math.floor(sec % 60)
  const m = Math.floor((sec / 60) % 60)
  const h = Math.floor(sec / 3600)
  const mm = h > 0 ? String(m).padStart(2, '0') : String(m)
  const ss = String(s).padStart(2, '0')
  return h > 0 ? `${h}:${mm}:${ss}` : `${mm}:${ss}`
}

type GestureMode = 'idle' | 'pending' | 'horizontal' | 'vertical' | 'longpress'

export function usePlayerGestures(deps: PlayerGestureDeps) {
  const isInteractive = deps.isInteractiveTarget ?? defaultGestureInteractiveTarget

  /** 模拟亮度压暗蒙层透明度 0–0.7（跟手生效，手势结束后保持） */
  const dimLevel = ref(0)
  const dimOpacity = computed(() => dimLevel.value)
  const hud: Ref<GestureHud | null> = ref(null)
  const ripple: Ref<GestureRipple | null> = ref(null)

  let mode: GestureMode = 'idle'
  let pointerId: number | null = null
  let startX = 0
  let startY = 0
  let startAt = 0
  let peakMove = 0
  let downIds = new Set<number>()

  let longPressTimer: ReturnType<typeof setTimeout> | null = null
  let tapTimer: ReturnType<typeof setTimeout> | null = null
  let rippleTimer: ReturnType<typeof setTimeout> | null = null
  let doublePending = false
  let speedActive = false
  let horizontalBlocked = false
  let verticalSide: 'left' | 'right' = 'left'
  let verticalBlocked = false
  let verticalRange = GESTURE_VERTICAL_RANGE_PX
  let startVolume = 1
  let startDim = 0
  let startSeekTime = 0
  let seekTarget = 0
  let lastGestureUpAt = 0
  let rippleSeq = 0

  function clearLongPressTimer(): void {
    if (longPressTimer !== null) {
      clearTimeout(longPressTimer)
      longPressTimer = null
    }
  }
  function clearTapTimer(): void {
    if (tapTimer !== null) {
      clearTimeout(tapTimer)
      tapTimer = null
    }
  }
  function stopSpeed(): void {
    if (!speedActive) return
    speedActive = false
    deps.applyTempRate(null)
    if (hud.value?.kind === 'speed') hud.value = null
  }

  function brightnessPct(dim: number): number {
    return clamp(100 * (1 - dim / GESTURE_MAX_DIM_OPACITY), 0, 100)
  }
  function showBrightnessHud(pct: number): void {
    hud.value = {
      kind: 'brightness',
      label: '亮度',
      main: `${Math.round(pct)}%`,
      sub: '',
      fill: pct / 100,
    }
  }
  function showVolumeHud(vol: number): void {
    hud.value = {
      kind: 'volume',
      label: '音量',
      main: `${Math.round(vol * 100)}%`,
      sub: '',
      fill: vol,
    }
  }

  function updateSeekHud(dxPx: number): void {
    const delta = Math.round(dxPx * GESTURE_HORIZONTAL_SECONDS_PER_PX)
    const dur = deps.getDuration()
    const max = dur > 0 ? dur : Number.POSITIVE_INFINITY
    const target = clamp(startSeekTime + delta, 0, max)
    seekTarget = target
    const effective = Math.round(target - startSeekTime)
    const sign = effective > 0 ? '+' : effective < 0 ? '-' : ''
    hud.value = {
      kind: 'seek',
      label: '',
      main: fmtClock(target),
      sub: effective === 0 ? '0 秒' : `${sign}${Math.abs(effective)} 秒`,
      fill: dur > 0 ? clamp(target / dur, 0, 1) : null,
    }
  }

  function updateVertical(dyPx: number): void {
    if (verticalSide === 'left') {
      const pct = clamp(
        brightnessPct(startDim) - (dyPx / verticalRange) * 100,
        0,
        100,
      )
      dimLevel.value = ((100 - pct) / 100) * GESTURE_MAX_DIM_OPACITY
      showBrightnessHud(pct)
      return
    }
    const vol = clamp(startVolume - dyPx / verticalRange, 0, 1)
    deps.setVolume(vol)
    showVolumeHud(vol)
  }

  function lockDirection(dx: number, dy: number): void {
    clearLongPressTimer()
    doublePending = false
    if (Math.abs(dx) >= Math.abs(dy)) {
      mode = 'horizontal'
      horizontalBlocked = deps.isGuestLocked()
      if (horizontalBlocked) return
      startSeekTime = deps.getCurrentTime()
      seekTarget = startSeekTime
      updateSeekHud(0)
      return
    }
    mode = 'vertical'
    const vp = deps.getViewport()
    const width = vp.width > 0 ? vp.width : 1
    verticalSide = startX < width / 2 ? 'left' : 'right'
    verticalBlocked = false
    verticalRange = gestureVerticalRangePx(vp.height)
    if (verticalSide === 'left') {
      startDim = dimLevel.value
      showBrightnessHud(brightnessPct(startDim))
      return
    }
    if (deps.isSoft()) {
      verticalBlocked = true
      deps.showToast('软解模式请用系统音量')
      return
    }
    if (deps.isIOS()) {
      verticalBlocked = true
      deps.showToast('请用侧边音量键')
      return
    }
    startVolume = clamp(deps.getVolume(), 0, 1)
    showVolumeHud(startVolume)
  }

  function showRipple(
    kind: GestureRippleKind,
    text: string,
    e: GesturePointerLike,
  ): void {
    const vp = deps.getViewport()
    const w = vp.width > 0 ? vp.width : 1
    const h = vp.height > 0 ? vp.height : 1
    const leftPct = clamp((e.clientX / w) * 100, 6, 94)
    const topPct = clamp((e.clientY / h) * 100, 14, 88)
    rippleSeq += 1
    ripple.value = {
      key: rippleSeq,
      kind,
      text,
      left: `${leftPct.toFixed(1)}%`,
      top: `${topPct.toFixed(1)}%`,
    }
    if (rippleTimer !== null) clearTimeout(rippleTimer)
    rippleTimer = setTimeout(() => {
      rippleTimer = null
      ripple.value = null
    }, GESTURE_RIPPLE_MS)
  }

  function fireLongPress(): void {
    longPressTimer = null
    if (mode !== 'pending' || pointerId === null) return
    // 不管能不能加速，这次按压都不再当单击 / 双击处理
    mode = 'longpress'
    doublePending = false
    if (
      !deps.isActive() ||
      deps.isLocked() ||
      deps.isGuestLocked() ||
      deps.isPaused()
    ) {
      return
    }
    speedActive = true
    deps.applyTempRate(2)
    hud.value = {
      kind: 'speed',
      label: '倍速',
      main: '2×',
      sub: '松手恢复原速',
      fill: null,
    }
  }

  /** 中止当前手势：回滚长按倍速与竖滑已改的音量 / 亮度（第二指按下、pointercancel、卸载） */
  function abortGesture(restore: boolean): void {
    clearLongPressTimer()
    if (speedActive) {
      speedActive = false
      deps.applyTempRate(null)
    }
    if (restore && mode === 'vertical') {
      if (verticalSide === 'left') dimLevel.value = startDim
      else if (!verticalBlocked) deps.setVolume(startVolume)
    }
    mode = 'idle'
    pointerId = null
    doublePending = false
    hud.value = null
  }

  function onPointerDown(e: GesturePointerLike): void {
    if (e.pointerType === 'mouse') return
    const pid = e.pointerId ?? 0
    if (downIds.has(pid)) return
    downIds.add(pid)
    if (downIds.size > 1) {
      // 多指：第二指按下立即中止当前手势，回滚未提交的临时状态
      abortGesture(true)
      clearTapTimer()
      doublePending = false
      return
    }
    if (!deps.isActive() || deps.isLocked()) {
      pointerId = null
      return
    }
    if (e.clientX < GESTURE_EDGE_GUARD_PX) {
      pointerId = null
      return
    }
    if (isInteractive(e.target ?? null)) {
      pointerId = null
      return
    }
    pointerId = pid
    startX = e.clientX
    startY = e.clientY
    startAt = Date.now()
    peakMove = 0
    mode = 'pending'
    if (tapTimer !== null) {
      // 双击窗内的第二下：先扣住单击显隐，等这次抬手定性
      clearTapTimer()
      doublePending = true
    }
    try {
      const el = e.currentTarget as (Element & { setPointerCapture?: (id: number) => void }) | null
      el?.setPointerCapture?.(pid)
    } catch {
      /* 合成事件 / 老浏览器没有指针捕获：忽略 */
    }
    longPressTimer = setTimeout(fireLongPress, GESTURE_LONG_PRESS_MS)
  }

  function onPointerMove(e: GesturePointerLike): void {
    if (e.pointerType === 'mouse') return
    const pid = e.pointerId ?? 0
    if (pointerId === null || pid !== pointerId) return
    if (mode === 'idle' || mode === 'longpress') return
    const dx = e.clientX - startX
    const dy = e.clientY - startY
    if (mode === 'pending') {
      const dist = Math.max(Math.abs(dx), Math.abs(dy))
      if (dist < GESTURE_MOVE_THRESHOLD_PX) return
      peakMove = dist
      lockDirection(dx, dy)
    }
    if (mode === 'horizontal') {
      if (!horizontalBlocked) updateSeekHud(dx)
      return
    }
    if (mode === 'vertical' && !verticalBlocked) updateVertical(dy)
  }

  function handleTap(e: GesturePointerLike): void {
    if (doublePending) {
      doublePending = false
      triggerDoubleTap(e)
      return
    }
    // 单击延迟 260ms：等一等看是不是双击的第一下，没等到再切控制层显隐
    tapTimer = setTimeout(() => {
      tapTimer = null
      if (!deps.isActive() || deps.isLocked()) return
      deps.toggleControls()
    }, GESTURE_TAP_DELAY_MS)
  }

  function triggerDoubleTap(e: GesturePointerLike): void {
    if (!deps.isActive() || deps.isLocked()) return
    const vp = deps.getViewport()
    const w = vp.width > 0 ? vp.width : 1
    const zone = e.clientX < w / 3 ? 'back' : e.clientX > (w * 2) / 3 ? 'forward' : 'middle'
    if (zone === 'middle') {
      if (deps.isGuestLocked()) return
      const wasPaused = deps.isPaused()
      deps.togglePlay()
      showRipple(wasPaused ? 'play' : 'pause', wasPaused ? '播放' : '暂停', e)
      return
    }
    if (deps.isGuestLocked()) return
    const dur = deps.getDuration()
    const cur = deps.getCurrentTime()
    const max = dur > 0 ? dur : Number.POSITIVE_INFINITY
    const delta = zone === 'back' ? -GESTURE_DOUBLE_TAP_SEEK_SECONDS : GESTURE_DOUBLE_TAP_SEEK_SECONDS
    const target = clamp(cur + delta, 0, max)
    if (Math.abs(target - cur) >= 0.25) deps.seekTo(target)
    showRipple(zone, zone === 'back' ? '-10 秒' : '+10 秒', e)
  }

  function onPointerUp(e: GesturePointerLike): void {
    const pid = e.pointerId ?? 0
    downIds.delete(pid)
    if (pointerId === null || pid !== pointerId) return
    clearLongPressTimer()
    try {
      const el = e.currentTarget as (Element & { releasePointerCapture?: (id: number) => void }) | null
      el?.releasePointerCapture?.(pid)
    } catch {
      /* 未捕获时忽略 */
    }
    const finished = mode
    pointerId = null
    mode = 'idle'
    lastGestureUpAt = Date.now()
    if (finished === 'longpress') {
      stopSpeed()
      return
    }
    if (finished === 'pending') {
      // 只把没超过方向锁阈值的短按算 tap
      if (peakMove >= GESTURE_MOVE_THRESHOLD_PX || Date.now() - startAt > GESTURE_LONG_PRESS_MS) {
        return
      }
      handleTap(e)
      return
    }
    if (finished === 'horizontal') {
      hud.value = null
      if (!horizontalBlocked && Math.abs(seekTarget - startSeekTime) >= 0.5) {
        deps.seekTo(seekTarget)
      }
      return
    }
    if (finished === 'vertical') hud.value = null
  }

  function onPointerCancel(e: GesturePointerLike): void {
    const pid = e.pointerId ?? 0
    downIds.delete(pid)
    if (pointerId !== null && pid === pointerId) {
      lastGestureUpAt = Date.now()
      abortGesture(true)
    }
  }

  /** 触摸手势刚处理完的短窗内，忽略浏览器补发的画布 / video click（避免二次切控制层） */
  function suppressClick(): boolean {
    return lastGestureUpAt > 0 && Date.now() - lastGestureUpAt < 600
  }

  function dispose(): void {
    clearLongPressTimer()
    clearTapTimer()
    if (rippleTimer !== null) {
      clearTimeout(rippleTimer)
      rippleTimer = null
    }
    if (speedActive) {
      speedActive = false
      deps.applyTempRate(null)
    }
    mode = 'idle'
    pointerId = null
    downIds.clear()
    doublePending = false
    hud.value = null
    ripple.value = null
  }

  return {
    dimOpacity: dimOpacity as ComputedRef<number>,
    hud,
    ripple,
    onPointerDown,
    onPointerMove,
    onPointerUp,
    onPointerCancel,
    suppressClick,
    isInteractive,
    dispose,
  }
}
