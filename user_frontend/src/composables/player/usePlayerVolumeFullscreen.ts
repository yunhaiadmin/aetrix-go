/**
 * 网页播放器 · 音量 / 静音 / 全屏（四项细节 #4，桌面键鼠入口）（F2 自 WebPlayerView.vue 拆出）。
 *
 * 只碰 <video> 的 muted/volume 与整页全屏 API（rootEl）：
 *  - 音量/静音：原生 <video> 的镜像（volumechange 回写），自绘音量条用
 *    displayVolume / displayVolumePct / volBubbleLeft；软解模式音频走 Web
 *    Audio、没有静音入口，统一给「用系统音量」提示，不留假钮；
 *  - 全屏/横屏（2026-12-14 用户定的口径：对齐友站，全站不做任何 CSS 90°
 *    旋转，彻底没有坐标系错位）：已在浏览器全屏 → 退出并解除方向锁；支持
 *    标准 Fullscreen API → 播放器整页全屏再尽力锁横屏；没有或被拒（iPhone
 *    Safari 常态）→ <video>.webkitEnterFullscreen()；软解 canvas 只给轻提示。
 *
 * 仍然由调用方绑定 fullscreenchange / orientationchange 监听（onFullscreenChange
 * / onOrientationChange 在此返回），以便与页面其它生命周期监听放在一起。
 */
import { computed, nextTick, ref, type Ref } from 'vue'

export interface PlayerVolumeFullscreenDeps {
  videoEl: Ref<HTMLVideoElement | null>
  /** 播放器根节点（.wp-root）：全屏 API 的目标——整页（含控制层与字幕叠层）进全屏 */
  rootEl: Ref<HTMLElement | null>
  /** 软解播放器是否在场（软解无原生静音入口） */
  softActive: Ref<boolean>
  showToast: (text: string) => void
  /** 播放器控制层「亮出并续 3.5 秒」 */
  pokeControls: () => void
  /** 重算舞台/控制条几何（全屏切换、方向变化后必须重算） */
  measureLayout: () => void
}

export function usePlayerVolumeFullscreen(deps: PlayerVolumeFullscreenDeps) {
  const { videoEl, rootEl, softActive, showToast, pokeControls, measureLayout } = deps

  /** 静音状态（原生 <video> 的 muted 镜像，volumechange 回写） */
  const muted = ref(false)
  /** 当前音量 0–1（原生 <video>.volume 镜像，自绘音量条用；软解模式恒无操作） */
  const volume = ref(1)
  /** 音量条是否按住拖动（线 C：加厚轨道＋放大圆点） */
  const volDragging = ref(false)
  /** 显示口径：静音时条与数值归 0（取消静音后恢复原音量） */
  const displayVolume = computed(() => (muted.value ? 0 : volume.value))
  const displayVolumePct = computed(() => Math.round(displayVolume.value * 100))
  /* 百分比气泡跟随手位：音量条轨道固定 58px（66 − 左右各 4）；
     气泡悬在条顶上方、两端越出轨道也无遮挡，所以不夹边，圆心与滑块对齐 */
  const volBubbleLeft = computed(
    () => `${((displayVolumePct.value / 100) * 58).toFixed(1)}px`,
  )

  function syncVolumeFromVideo(): void {
    const v = videoEl.value
    if (!v) return
    if (Number.isFinite(v.volume)) volume.value = v.volume
    muted.value = v.muted
  }
  function onVolGrab(): void {
    if (softActive.value) return
    volDragging.value = true
    pokeControls()
  }
  function onVolRelease(): void {
    volDragging.value = false
  }
  /** 音量条拖动（线 C）：直接写 <video>.volume，拖动到 >0 自动取消静音 */
  function onVolumeInput(e: Event): void {
    if (softActive.value) return
    const v = videoEl.value
    if (!v) return
    const pct = Math.min(100, Math.max(0, Number((e.target as HTMLInputElement).value) || 0))
    volume.value = pct / 100
    v.volume = volume.value
    if (pct > 0 && v.muted) {
      v.muted = false
      muted.value = false
    }
    pokeControls()
  }

  /** 手势音量（竖滑右半屏）：直接写 <video>.volume 并同步镜像，>0 自动取消静音；
   *  软解模式音频走 Web Audio，这里不动作（调用方在软解时只弹系统音量提示） */
  function setVolume(next: number): void {
    if (softActive.value) return
    const v = videoEl.value
    if (!v || !Number.isFinite(next)) return
    const clamped = Math.min(1, Math.max(0, next))
    v.volume = clamped
    volume.value = clamped
    if (clamped > 0 && v.muted) {
      v.muted = false
      muted.value = false
    }
  }

  /** 播放器整页是否处于全屏（fullscreenchange 回写） */
  const isFullscreen = ref(false)
  /** 当前是否处于全屏（浏览器整页全屏） */
  const immersive = computed(() => isFullscreen.value)
  const fullscreenLabel = computed(() => (isCoarsePointer() ? '横屏' : '全屏'))

  function isCoarsePointer(): boolean {
    try {
      return window.matchMedia('(pointer: coarse)').matches
    } catch {
      return false
    }
  }

  /** 原生横屏锁定：桌面/安卓 Chrome 支持；iOS Safari 抛错或没有 API */
  interface OrientationApi {
    lock?: (orientation: string) => Promise<void>
    unlock?: () => void
  }
  function orientationApi(): OrientationApi | null {
    const so = (screen as unknown as { orientation?: OrientationApi }).orientation
    return so ?? null
  }
  async function tryLockLandscape(): Promise<boolean> {
    const so = orientationApi()
    if (typeof so?.lock !== 'function') return false
    try {
      await so.lock('landscape')
      return true
    } catch {
      return false
    }
  }
  function unlockOrientation(): void {
    try {
      orientationApi()?.unlock?.()
    } catch {
      /* 浏览器不支持解除锁定：忽略 */
    }
  }

  function onVolumeChange(e: Event): void {
    const v = e.target as HTMLVideoElement | null
    muted.value = !!v?.muted
    if (v && Number.isFinite(v.volume)) volume.value = v.volume
  }

  /** 静音（M / 静音钮）：软解音频走 Web Audio，没有静音入口——
   * 明说用系统音量，不留“按了没反应”的假钮 */
  function toggleMute(): void {
    if (softActive.value) {
      showToast('软解模式请用系统音量')
      return
    }
    const v = videoEl.value
    if (!v) return
    v.muted = !v.muted
    muted.value = v.muted
    showToast(v.muted ? '已静音' : '已取消静音')
    pokeControls()
  }

  /** 音量微调（↑/↓，每下 5%） */
  function nudgeVolume(delta: number): void {
    if (softActive.value) {
      showToast('软解模式请用系统音量')
      return
    }
    const v = videoEl.value
    if (!v) return
    v.volume = Math.min(1, Math.max(0, Math.round((v.volume + delta) * 100) / 100))
    if (v.volume > 0 && v.muted) {
      v.muted = false
      muted.value = false
    }
    showToast(`音量 ${Math.round(v.volume * 100)}%`)
    pokeControls()
  }

  /**
   * 全屏 / 横屏（2026-12-14 用户定的口径：对齐友站，全站不做任何 CSS
   * 90° 旋转，彻底没有坐标系错位）：
   * 1) 已在浏览器全屏 → 退出并解除方向锁；
   * 2) 支持标准 Fullscreen API（桌面、安卓 Chrome、iPadOS、部分
   *    内置浏览器）→ 播放器整页全屏，再试 screen.orientation.lock
   *    ('landscape') 锁横屏，锁不住静默忽略（用户自己横拿手机即可）；
   * 3) 没有该 API 或被浏览器拒绝（iPhone Safari 的常态）→ 用
   *    <video>.webkitEnterFullscreen() 拉起 iOS 原生全屏播放器（系统
   *    自带横屏）；软解（canvas）路径没有可进原生的 video，只给
   *    轻提示让用户横拿手机。
   * 全程不做 CSS 旋转：旋转会把 env(safe-area-inset-*) 与弹层坐标系
   * 一起拧 90°，灵动岛/底部指示条对应的边全错位（2026-12-14 真机
   * 录屏实证：退出胶囊被切、弹层压成窄条）。
   */
  async function toggleFullscreen(): Promise<void> {
    const el = rootEl.value as
      | (HTMLElement & { requestFullscreen?: () => Promise<void> })
      | null
    if (!el) return
    if (document.fullscreenElement) {
      try {
        await document.exitFullscreen()
      } catch {
        /* 退出失败：浏览器自己会处理 Esc */
      }
      unlockOrientation()
      return
    }
    // 先是标准全屏（桌面/安卓/大屏）：整页全屏 + 尽力锁横屏
    if (typeof el.requestFullscreen === 'function') {
      let entered = false
      try {
        await el.requestFullscreen()
        entered = true
      } catch {
        // 浏览器拒绝（权限/手势/策略）：往下走 iOS 原生全屏兜底
      }
      if (entered) {
        const locked = await tryLockLandscape()
        void nextTick(measureLayout)
        if (!locked && isCoarsePointer()) showToast('横拿手机就能横屏观看')
        return
      }
    }
    // iOS Safari 常态：没有整页全屏 API → 原生 video 全屏播放器（系统
    // 界面自带横屏与安全区，不会与本站控制层打架）
    if (enterNativeVideoFullscreen()) return
    showToast(
      softActive.value ? '横拿手机就能横屏观看' : '这个浏览器不支持网页全屏，可用系统全屏手势',
    )
  }

  /** iOS 原生全屏播放器入口：只有真实 <video> 画面能进（软解 canvas
   * 路径没有 video）；返回是否已拉起 */
  function enterNativeVideoFullscreen(): boolean {
    if (softActive.value) return false
    const v = videoEl.value as
      | (HTMLVideoElement & { webkitEnterFullscreen?: () => void })
      | null
    if (!v || typeof v.webkitEnterFullscreen !== 'function') return false
    try {
      v.webkitEnterFullscreen()
      return true
    } catch {
      return false
    }
  }

  function onFullscreenChange(): void {
    isFullscreen.value = !!document.fullscreenElement
    if (!isFullscreen.value) unlockOrientation()
    void nextTick(measureLayout)
  }

  /** 屏幕方向变了（用户自己把手机横过来/竖回去）：只重量一次舞台与
   * 控制条几何，不自动全屏、不做任何旋转 */
  function onOrientationChange(): void {
    window.setTimeout(measureLayout, 120)
  }

  return {
    muted,
    volume,
    volDragging,
    displayVolume,
    displayVolumePct,
    volBubbleLeft,
    isFullscreen,
    immersive,
    fullscreenLabel,
    syncVolumeFromVideo,
    onVolGrab,
    onVolRelease,
    onVolumeInput,
    setVolume,
    onVolumeChange,
    toggleMute,
    nudgeVolume,
    toggleFullscreen,
    onFullscreenChange,
    onOrientationChange,
  }
}
