/**
 * 揉纸动效（Paper Crumple）纯逻辑层（2026-12-31）
 *
 * 两个状态机共用同一套时长/缓动/时钟注入，不依赖 Vue / DOM，测试可直接用假时钟驱动：
 *
 *  1) createPaperCrumpleController —— 海报卡长按彩蛋
 *     - 按住 250ms 才激活（未加载 / 无图 / prefers-reduced-motion 直接跳过）；
 *     - 按住期间或揉纸过程中，指针移动 > 9px 判定为滑动/拖拽，立刻取消并从当前进度展开；
 *     - 以 0.87s（870ms）从 0 揉拢至 1，到顶后保持纸团态；
 *     - 松手从当前进度 p_current 反向展开，时长 max(180ms, p_current × 1010ms)，
 *       绝不先揉到底再展开、绝不跳帧；完全回到 0 后 visible=false（宿主卸载覆盖层）；
 *     - 一旦激活过揉纸，松手后抑制紧随其后的那一次 click（防误跳详情）；
 *       < 250ms 松手不抑制，短按跳转原样放行。
 *
 *  2) createCrumpleRemovalController —— 收藏页「取消收藏」揉成纸团收走
 *     - 揉拢动画（默认 760ms）与取消收藏请求并发；
 *     - 请求成功：等揉拢完成（若还在揉）→ 末尾轻柔淡出（默认 170ms）→ onRemoved；
 *       若动画先到顶则停在纸团态（holding）等请求落定；
 *     - 请求失败（或后端仍说已收藏）：从当前进度反向展开回 0（1.01s 规则按进度比例），
 *       onRestored，卡片原地保留、绝不假删。
 *
 * 视觉折面几何（PAPER_CRUMPLE_FACETS）也放在这里，PaperCrumpleOverlay.vue 直接消费：
 * 7 块大块折面（4 四边形 + 3 三角）由内部 P/Q 两个折点铺满 2:3 海报，零缝隙；
 * 纸团目标网格与它拓扑同构（同一套顶点/邻接关系），逐顶点插值全程相连、中途不裂口。
 */

/* ========================================================================== */
/* 常量                                                                        */
/* ========================================================================== */

/** 长按多久才激活揉纸（ms） */
export const CRUMPLE_HOLD_MS = 250
/** 揉成纸团时长（ms）——0.87s */
export const CRUMPLE_DURATION_MS = 870
/** 松手/取消后完全恢复原图的时长上限（ms）——1.01s */
export const UNFOLD_DURATION_MS = 1010
/** 展开最短时长（ms）：刚激活就松手时也有一小段看得见的展开 */
export const UNFOLD_MIN_MS = 180
/** 指针移动超过该距离（px，切比雪夫距离）判定为滑动/拖拽，取消长按 */
export const CRUMPLE_MOVE_CANCEL_PX = 9
/** 揉纸激活后松手时，click 抑制的有效窗口（ms）：click 紧随 pointerup，过期即失效防误伤后续操作 */
export const CRUMPLE_CLICK_SUPPRESS_MS = 500
/** 收藏页取消收藏：揉成纸团收走的揉拢时长（ms），比彩蛋 0.87s 略利落 */
export const CRUMPLE_AWAY_MS = 760
/** 取消收藏成功后的末尾轻柔淡出（ms） */
export const CRUMPLE_AWAY_FADE_MS = 170

/* ========================================================================== */
/* 小工具                                                                      */
/* ========================================================================== */

export function clamp01(v: number): number {
  if (!(v > 0)) return 0
  if (v > 1) return 1
  return v
}

/** 揉拢缓动：起手有分量、纸被压垮后收住（0→1） */
export function easeInOutCubic(t: number): number {
  const x = clamp01(t)
  return x < 0.5 ? 4 * x * x * x : 1 - Math.pow(-2 * x + 2, 3) / 2
}

/** 展开缓动：松手瞬间立刻有动作、最后轻轻落回原图（0→1） */
export function easeOutCubic(t: number): number {
  const x = clamp01(t)
  return 1 - Math.pow(1 - x, 3)
}

/** 松手展开时长：按当前进度占比折算到 1.01s 规则内，并保底 180ms */
export function unfoldDurationFor(progress: number, fullMs: number = UNFOLD_DURATION_MS): number {
  return Math.max(UNFOLD_MIN_MS, clamp01(progress) * fullMs)
}

export interface CrumpleClock {
  now(): number
  setTimeout(fn: () => void, ms: number): number
  clearTimeout(id: number): void
  requestFrame(fn: (t: number) => void): number
  cancelFrame(id: number): void
}

/** 浏览器默认时钟（测试注入假时钟） */
export function browserCrumpleClock(): CrumpleClock {
  return {
    now: () => (typeof performance !== 'undefined' && typeof performance.now === 'function' ? performance.now() : Date.now()),
    setTimeout: (fn, ms) => globalThis.setTimeout(fn, ms) as unknown as number,
    clearTimeout: (id) => globalThis.clearTimeout(id),
    requestFrame: (fn) => globalThis.requestAnimationFrame(fn),
    cancelFrame: (id) => globalThis.cancelAnimationFrame(id),
  }
}

/** 系统是否开启「减弱动态效果」 */
export function prefersReducedMotion(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return false
  try {
    return window.matchMedia('(prefers-reduced-motion: reduce)').matches
  } catch {
    return false
  }
}

/* ========================================================================== */
/* 1) 海报卡长按揉纸彩蛋状态机                                                 */
/* ========================================================================== */

export type CrumplePhase = 'idle' | 'pending' | 'active' | 'unfolding'

export interface PaperCrumpleSnapshot {
  phase: CrumplePhase
  /** 0 = 原图，1 = 揉成纸团 */
  progress: number
  /** 是否挂载覆盖层（active / unfolding 期间为 true；idle/pending 为 false，列表零额外 DOM） */
  visible: boolean
}

export interface PaperCrumplePointer {
  pointerId: number
  clientX: number
  clientY: number
  /** pointerdown 的 button：鼠标只认左键（0）；触摸事件恒为 0 */
  button?: number
  /** 多指触摸只有主指针生效 */
  isPrimary?: boolean
}

export interface PaperCrumpleOptions {
  /** 当前是否允许触发（图片已加载成功且 src 有效） */
  canTrigger: () => boolean
  /** 减弱动效：直接跳过揉纸（短按跳转原样） */
  reducedMotion?: () => boolean
  /** 状态/进度变化回调（每帧 progress 变化都会回调） */
  onChange?: (snap: PaperCrumpleSnapshot) => void
  clock?: CrumpleClock
  holdMs?: number
  crumpleMs?: number
  unfoldMs?: number
  moveCancelPx?: number
  clickSuppressMs?: number
}

export interface PaperCrumpleController {
  pointerDown(p: PaperCrumplePointer): void
  pointerMove(p: PaperCrumplePointer): void
  pointerUp(p: { pointerId: number }): void
  pointerCancel(p: { pointerId: number }): void
  /** 窗口失焦等被动中止：等同 pointercancel */
  cancel(): void
  /** 长按等待/揉纸/展开期间应拦住系统右键/长按菜单 */
  isBusy(): boolean
  /** 若本次 click 是揉纸彩蛋松手后的那一次，消费抑制窗口并返回 true */
  consumeClickSuppression(): boolean
  readonly snapshot: PaperCrumpleSnapshot
  dispose(): void
}

type AnimKind = 'crumple' | 'unfold'

export function createPaperCrumpleController(opts: PaperCrumpleOptions): PaperCrumpleController {
  const clock = opts.clock ?? browserCrumpleClock()
  const holdMs = opts.holdMs ?? CRUMPLE_HOLD_MS
  const crumpleMs = opts.crumpleMs ?? CRUMPLE_DURATION_MS
  const unfoldMs = opts.unfoldMs ?? UNFOLD_DURATION_MS
  const moveCancelPx = opts.moveCancelPx ?? CRUMPLE_MOVE_CANCEL_PX
  const clickSuppressMs = opts.clickSuppressMs ?? CRUMPLE_CLICK_SUPPRESS_MS

  let phase: CrumplePhase = 'idle'
  let progress = 0
  let disposed = false
  let pointerId: number | null = null
  let startX = 0
  let startY = 0
  let holdTimer: number | null = null
  let rafId: number | null = null
  let animKind: AnimKind | null = null
  let animStart = 0
  let animFrom = 0
  let animTo = 0
  let animDur = 1
  let suppressUntil = 0

  const snap = (): PaperCrumpleSnapshot => ({
    phase,
    progress,
    visible: phase === 'active' || phase === 'unfolding',
  })

  const emit = () => {
    if (!disposed) opts.onChange?.(snap())
  }

  const stopAnim = () => {
    if (rafId !== null) {
      clock.cancelFrame(rafId)
      rafId = null
    }
    animKind = null
  }

  const clearHold = () => {
    if (holdTimer !== null) {
      clock.clearTimeout(holdTimer)
      holdTimer = null
    }
  }

  const stepFrame = () => {
    rafId = null
    if (disposed || !animKind) return
    const elapsed = clock.now() - animStart
    const raw = clamp01(elapsed / animDur)
    const eased = animKind === 'crumple' ? easeInOutCubic(raw) : easeOutCubic(raw)
    progress = animFrom + (animTo - animFrom) * eased
    if (raw >= 1) {
      const kind = animKind
      progress = animTo
      animKind = null
      if (kind === 'unfold') {
        progress = 0
        phase = 'idle'
        pointerId = null
      }
      emit()
      return
    }
    emit()
    rafId = clock.requestFrame(stepFrame)
  }

  const startAnim = (kind: AnimKind, from: number, to: number, dur: number) => {
    stopAnim()
    animKind = kind
    animStart = clock.now()
    animFrom = from
    animTo = to
    animDur = Math.max(1, dur)
    rafId = clock.requestFrame(stepFrame)
  }

  const beginUnfold = () => {
    if (progress <= 0.0001) {
      stopAnim()
      progress = 0
      phase = 'idle'
      pointerId = null
      emit()
      return
    }
    phase = 'unfolding'
    emit()
    startAnim('unfold', progress, 0, unfoldDurationFor(progress, unfoldMs))
  }

  const abortPending = () => {
    clearHold()
    phase = 'idle'
    pointerId = null
    progress = 0
    emit()
  }

  const movedBeyond = (p: { clientX: number; clientY: number }): boolean => {
    const dx = Math.abs(p.clientX - startX)
    const dy = Math.abs(p.clientY - startY)
    return Math.max(dx, dy) > moveCancelPx
  }

  const controller: PaperCrumpleController = {
    pointerDown(p) {
      if (disposed) return
      if (p.isPrimary === false) return
      if (p.button !== undefined && p.button !== 0) return
      if (phase !== 'idle') return
      // 新的按下清掉上一次残留的抑制窗口
      suppressUntil = 0
      if (!opts.canTrigger()) return
      if (opts.reducedMotion?.()) return
      pointerId = p.pointerId
      startX = p.clientX
      startY = p.clientY
      phase = 'pending'
      progress = 0
      emit()
      holdTimer = clock.setTimeout(() => {
        holdTimer = null
        if (disposed || phase !== 'pending') return
        if (!opts.canTrigger()) {
          abortPending()
          return
        }
        phase = 'active'
        progress = 0
        emit()
        startAnim('crumple', 0, 1, crumpleMs)
      }, holdMs)
    },

    pointerMove(p) {
      if (disposed || p.pointerId !== pointerId) return
      if (phase === 'pending') {
        if (movedBeyond(p)) abortPending()
        return
      }
      if (phase === 'active') {
        // 揉纸过程中滑开：判定为滑动/拖拽，立刻从当前进度展开（并压住随后可能落下的 click）
        if (movedBeyond(p)) {
          suppressUntil = clock.now() + clickSuppressMs
          beginUnfold()
        }
      }
    },

    pointerUp(p) {
      if (disposed || p.pointerId !== pointerId) return
      if (phase === 'pending') {
        // 250ms 前松手：不触发、不抑制 click，短按跳转原样放行
        abortPending()
        return
      }
      if (phase === 'active') {
        suppressUntil = clock.now() + clickSuppressMs
        beginUnfold()
      }
    },

    pointerCancel(p) {
      if (disposed || p.pointerId !== pointerId) return
      if (phase === 'pending') {
        abortPending()
        return
      }
      if (phase === 'active') beginUnfold()
    },

    cancel() {
      if (disposed) return
      if (phase === 'pending') {
        abortPending()
        return
      }
      if (phase === 'active') beginUnfold()
    },

    isBusy() {
      return phase !== 'idle'
    },

    consumeClickSuppression() {
      if (phase === 'pending' || phase === 'active') return false
      const until = suppressUntil
      suppressUntil = 0
      return until !== 0 && clock.now() <= until
    },

    get snapshot() {
      return snap()
    },

    dispose() {
      if (disposed) return
      disposed = true
      clearHold()
      stopAnim()
      phase = 'idle'
      progress = 0
      pointerId = null
      suppressUntil = 0
    },
  }

  return controller
}

/* ========================================================================== */
/* 2) 收藏页「取消收藏」揉成纸团收走状态机                                       */
/* ========================================================================== */

export type CrumpleRemovalPhase = 'idle' | 'removing' | 'holding' | 'fading' | 'restoring' | 'removed' | 'restored'

export interface CrumpleRemovalSnapshot {
  phase: CrumpleRemovalPhase
  /** 0 = 原图，1 = 揉成纸团 */
  progress: number
  /** 末尾淡出：1 → 0（仅 fading 阶段变化） */
  opacity: number
}

export interface CrumpleRemovalOptions {
  clock?: CrumpleClock
  /** 揉拢时长（ms），默认 CRUMPLE_AWAY_MS */
  durationMs?: number
  /** 成功后的末尾淡出时长（ms），默认 CRUMPLE_AWAY_FADE_MS */
  fadeMs?: number
  /** 失败回展的 1.01s 基准时长（ms），按当前进度折算 */
  unfoldMs?: number
  onChange?: (snap: CrumpleRemovalSnapshot) => void
  /** 请求成功且收走动画全部结束（淡出完）时回调：宿主此时才移除卡片 */
  onRemoved?: () => void
  /** 请求失败、已从当前进度完整展开回原图时回调 */
  onRestored?: () => void
}

export interface CrumpleRemovalController {
  /** 开始揉拢（与请求并发调用） */
  start(): void
  /** 取消收藏请求成功（后端已确认不再收藏） */
  succeed(): void
  /** 取消收藏失败（或后端仍为已收藏）：反向展开还原 */
  fail(): void
  readonly snapshot: CrumpleRemovalSnapshot
  dispose(): void
}

type RemovalAnim = 'crumple' | 'fade' | 'restore'

export function createCrumpleRemovalController(opts: CrumpleRemovalOptions = {}): CrumpleRemovalController {
  const clock = opts.clock ?? browserCrumpleClock()
  const durationMs = opts.durationMs ?? CRUMPLE_AWAY_MS
  const fadeMs = opts.fadeMs ?? CRUMPLE_AWAY_FADE_MS
  const unfoldMs = opts.unfoldMs ?? UNFOLD_DURATION_MS

  let phase: CrumpleRemovalPhase = 'idle'
  let progress = 0
  let opacity = 1
  let outcome: 'success' | 'failure' | null = null
  let disposed = false
  let rafId: number | null = null
  let anim: RemovalAnim | null = null
  let animStart = 0
  let animFrom = 0
  let animTo = 0
  let animDur = 1

  const snap = (): CrumpleRemovalSnapshot => ({ phase, progress, opacity })

  const emit = () => {
    if (!disposed) opts.onChange?.(snap())
  }

  const stopAnim = () => {
    if (rafId !== null) {
      clock.cancelFrame(rafId)
      rafId = null
    }
    anim = null
  }

  const startAnim = (kind: RemovalAnim, from: number, to: number, dur: number) => {
    stopAnim()
    anim = kind
    animStart = clock.now()
    animFrom = from
    animTo = to
    animDur = Math.max(1, dur)
    rafId = clock.requestFrame(stepFrame)
  }

  const beginFade = () => {
    if (outcome !== 'success') return
    phase = 'fading'
    emit()
    startAnim('fade', opacity, 0, fadeMs)
  }

  const beginRestore = () => {
    stopAnim()
    phase = 'restoring'
    emit()
    if (progress <= 0.0001) {
      progress = 0
      opacity = 1
      finishRestore()
      return
    }
    startAnim('restore', progress, 0, unfoldDurationFor(progress, unfoldMs))
  }

  const finishRestore = () => {
    stopAnim()
    progress = 0
    opacity = 1
    phase = 'restored'
    emit()
    if (!disposed) opts.onRestored?.()
  }

  function stepFrame() {
    rafId = null
    if (disposed || !anim) return
    const elapsed = clock.now() - animStart
    const raw = clamp01(elapsed / animDur)
    const kind = anim
    if (kind === 'crumple') {
      progress = animFrom + (animTo - animFrom) * easeInOutCubic(raw)
      if (raw >= 1) {
        progress = 1
        anim = null
        if (outcome === 'success') {
          beginFade()
          return
        }
        if (outcome === 'failure') {
          beginRestore()
          return
        }
        // 动画先到顶、请求还没落定：停在纸团态等请求
        phase = 'holding'
        emit()
        return
      }
    } else if (kind === 'fade') {
      opacity = animFrom + (animTo - animFrom) * raw
      if (raw >= 1) {
        opacity = 0
        anim = null
        phase = 'removed'
        emit()
        if (!disposed) opts.onRemoved?.()
        return
      }
    } else if (kind === 'restore') {
      progress = animFrom + (animTo - animFrom) * easeOutCubic(raw)
      if (raw >= 1) {
        progress = 0
        anim = null
        finishRestore()
        return
      }
    }
    emit()
    rafId = clock.requestFrame(stepFrame)
  }

  return {
    start() {
      if (disposed || phase !== 'idle') return
      progress = 0
      opacity = 1
      outcome = null
      phase = 'removing'
      emit()
      startAnim('crumple', 0, 1, durationMs)
    },

    succeed() {
      if (disposed || outcome) return
      if (phase === 'idle' || phase === 'removed' || phase === 'restored') return
      outcome = 'success'
      if (phase === 'holding') beginFade()
      // removing 中：揉到顶（stepFrame raw>=1）再转 fade；restoring 中不会出现（outcome 早已是 failure）
    },

    fail() {
      if (disposed || outcome) return
      if (phase === 'idle' || phase === 'removed' || phase === 'restored') return
      outcome = 'failure'
      if (phase === 'removing' || phase === 'holding') beginRestore()
    },

    get snapshot() {
      return snap()
    },

    dispose() {
      if (disposed) return
      disposed = true
      stopAnim()
      phase = 'idle'
    },
  }
}

/* ========================================================================== */
/* 3) 折面几何（PaperCrumpleOverlay.vue 消费）                                  */
/* ========================================================================== */

export interface PaperCrumpleFacet {
  id: string
  /** 原图多边形顶点（% of 海报宽/高，0..100），顺时针 */
  points: [number, number][]
  /** p=1 时纸团上的目标多边形顶点（% of 海报宽/高），与 points 一一对应（顶点数相同） */
  targetPoints: [number, number][]
  /** 原图质心（% of 宽/高） */
  cx: number
  cy: number
  /** 纸团目标质心（% of 宽/高） */
  tcx: number
  tcy: number
  /** p=1 时叠加的小幅朝中心位移（%，额外收拢的动势；主体收拢由顶点插值完成） */
  tx: number
  ty: number
  /** p=1 时绕纸团中心 (ax, ay, 0) 轴翻折的角度（deg，带符号决定正反折） */
  ang: number
  ax: number
  ay: number
  /** p=1 时 z 轴错位（px，配合 stage 的 perspective） */
  tz: number
  /** 明暗：>0 迎光面叠高光，<0 背光面压暗；绝对值越大越强 */
  shade: number
  /** 明暗渐变角度（deg） */
  shadeAngle: number
  /** 原图多边形 clip-path 字符串（p=0 时与真图无缝重合） */
  clipPath: string
}

/** 纸团中心（% of 海报宽/高；略低于正中，像被揉落在海报下半部） */
export const CRUMPLE_BALL_CENTER: [number, number] = [50, 56]
/** 纸团半径：横向 25% 海报宽；纵向按 2:3 海报换算成等物理圆（≈16.6% 海报高） */
const BALL_RX = 25
const BALL_RY = 16.6
/** 折面 3D 翻折的共同原点（纸团中心，% of 海报宽/高） */
export const CRUMPLE_FACET_ORIGIN = '50% 56%'
/** 折面共有的一层整体微倾（deg）：纸团整体略侧向光源，又不让折面交界错位裂开 */
export const CRUMPLE_SHARED_TILT_DEG = 6

/* --------------------------------------------------------------------------
 * 网格拓扑：原图 7 块大折面与纸团 7 块拼片共用同一套顶点与邻接关系
 *
 *   - 外圈 9 个折点 R0..R8（顺时针：上边 → 右上角 → 右边×2 → 右下角 → 下边 → 左下角 → 左边 → 左上角）
 *   - 内部 2 个折点 P（偏左）/ Q（偏右），7 块面（4 四边形 + 3 三角）共享同一组顶点：
 *     qa 右上 / qb 右 / qd 右下 / te1 下 / te2 左下 / tf 左 / qg 左上
 *
 * 每个原图顶点在任意进度 p 都只对应唯一的纸团落点 → 相邻折面共享的折痕逐顶点插值时
 * 始终连在一起（只是整体收拢并被拧成纸团），中途任何 p 都不会在上缘折面之间撕出 V 型口。
 * 之前原图（从单点 O 散开的扇面）与纸团（两个内部顶点 + 打乱映射）拓扑不同构：O 被撕成
 * 7 个不同落点，p≈0.45 就在两块上缘折面之间裂开。修法是让两套网格同构，而不是压小幅度。
 * -------------------------------------------------------------------------- */

type MeshVertex = number | 'P' | 'Q'

/** 7 块折面的顶点次序（顺时针；四边形 4 点、三角形 3 点）。原图与纸团共用这张表 */
const MESH_FACES: MeshVertex[][] = [
  [0, 1, 'Q', 'P'], // qa 右上（四边形）
  [1, 2, 3, 'Q'], // qb 右（四边形）
  [3, 4, 'P', 'Q'], // qd 右下（四边形）
  [4, 5, 'P'], // te1 下（三角）
  [5, 6, 'P'], // te2 左下（三角）
  [6, 7, 'P'], // tf 左（三角）
  [7, 8, 0, 'P'], // qg 左上（四边形）
]

/** 原图外圈 9 个折点（贴 2:3 海报边界，顺时针） */
const ORIGINAL_RIM: [number, number][] = [
  [52, 0], // R0 上边
  [100, 0], // R1 右上角
  [100, 32], // R2 右边
  [100, 67], // R3 右边
  [100, 100], // R4 右下角
  [56, 100], // R5 下边
  [0, 100], // R6 左下角
  [0, 64], // R7 左边
  [0, 0], // R8 左上角
]
/** 原图内部两个折点（略偏，避免机械对称） */
const ORIGINAL_P: [number, number] = [41, 55]
const ORIGINAL_Q: [number, number] = [63, 38]
const originalVertex = (v: MeshVertex): [number, number] =>
  v === 'P' ? ORIGINAL_P : v === 'Q' ? ORIGINAL_Q : ORIGINAL_RIM[v]
/** 原图 7 块大折面顶点（面积和 = 100×100%，无缝铺满海报） */
const FACET_POINTS: [number, number][][] = MESH_FACES.map((face) => face.map((v) => originalVertex(v)))

/** 每块折面的 3D 翻折 / z 错位 / 明暗参数（手调表，确定性，无随机数） */
const FACET_MOTION: Array<{ ang: number; ax: number; ay: number; tz: number; shade: number; shadeAngle: number }> = [
  // 右上：被压向中心并朝内翻折（迎光）
  { ang: 2.5, ax: 0.72, ay: -0.69, tz: 3, shade: 0.8, shadeAngle: 135 },
  // 右：翻卷成团，背面压暗
  { ang: -2, ax: 0.85, ay: 0.52, tz: -2.5, shade: -0.9, shadeAngle: 200 },
  // 右下：向中心压、翻出折边亮面
  { ang: 3, ax: 0.62, ay: 0.78, tz: 4, shade: 0.7, shadeAngle: 160 },
  // 左下：背光折面压暗
  { ang: -2.5, ax: -0.7, ay: -0.71, tz: -2.5, shade: -0.8, shadeAngle: 30 },
  // 左（下）：三角向内折
  { ang: 2, ax: -0.55, ay: 0.83, tz: 3, shade: -0.9, shadeAngle: 345 },
  // 左（中）：迎光面
  { ang: -2, ax: -0.8, ay: 0.6, tz: -4, shade: 0.78, shadeAngle: 10 },
  // 左上角：最大折面，翻出亮面
  { ang: 2.5, ax: 0.66, ay: -0.75, tz: 2, shade: 0.95, shadeAngle: 60 },
]

/**
 * 纸团目标网格：9 个带抖动的外轮廓折点围成不规则球状轮廓 + 内部 P / Q 两个顶点，
 * 7 块拼片（4 四边形 + 3 三角）的顶点次序与 MESH_FACES 完全一致：
 *   外轮廓边全部被覆盖、内部每条棱恰好被两块拼片共用 → 拼成完整纸团，不留空洞。
 * 坐标均为 % of 海报宽/高（中心 CRUMPLE_BALL_CENTER，横向半径 BALL_RX，纵向 BALL_RY）。
 */
const BALL_RIM_JITTER = [1.03, 0.96, 1.05, 0.94, 1.0, 1.06, 0.97, 0.93, 1.02]
/** 纸团目标整体放大一点点：相邻拼片轻微叠压，拼缝不露白 */
const BALL_OVERLAP = 1.0
/** 每块纸团拼片再各自向外胀一点（按质心放大）：拼片之间处处轻微叠压，3D 翻折的亚像素缝不会露白 */
const BALL_FACET_INFLATE = 1.12
const BALL_RIM: [number, number][] = (() => {
  // 9 个外轮廓节点按顺时针均布（-90° 起）
  return BALL_RIM_JITTER.map((r, i) => {
    const a = (-90 + (360 * i) / BALL_RIM_JITTER.length) * (Math.PI / 180)
    const px = CRUMPLE_BALL_CENTER[0] + BALL_RX * r * Math.cos(a)
    const py = CRUMPLE_BALL_CENTER[1] + BALL_RY * r * Math.sin(a)
    return [
      CRUMPLE_BALL_CENTER[0] + (px - CRUMPLE_BALL_CENTER[0]) * BALL_OVERLAP,
      CRUMPLE_BALL_CENTER[1] + (py - CRUMPLE_BALL_CENTER[1]) * BALL_OVERLAP,
    ]
  })
})()
/** 纸团内部两个折点（相对纸团中心的位置与原图 P/Q 类似，但被揉歪、挤紧） */
const P_HUB: [number, number] = [43.6, 52.6]
const Q_HUB: [number, number] = [58.4, 58.2]
const ballVertex = (v: MeshVertex): [number, number] =>
  v === 'P' ? P_HUB : v === 'Q' ? Q_HUB : BALL_RIM[v]

/** 折面顶点在纸团上的锚点（未外胀）：与 MESH_FACES 的顶点下标一一对应 */
export function paperCrumpleTargetAnchor(facetIndex: number, vertexIndex: number): [number, number] {
  const [x, y] = ballVertex(MESH_FACES[facetIndex][vertexIndex])
  return [x, y]
}

function polygonCentroid(points: [number, number][]): [number, number] {
  let area = 0
  let cx = 0
  let cy = 0
  for (let i = 0; i < points.length; i += 1) {
    const [x0, y0] = points[i]
    const [x1, y1] = points[(i + 1) % points.length]
    const cross = x0 * y1 - x1 * y0
    area += cross
    cx += (x0 + x1) * cross
    cy += (y0 + y1) * cross
  }
  if (Math.abs(area) < 1e-6) return [CRUMPLE_BALL_CENTER[0], CRUMPLE_BALL_CENTER[1]]
  const f = 1 / (3 * area)
  return [cx * f, cy * f]
}

function inflatePolygon(pts: [number, number][], factor: number): [number, number][] {
  const [cx, cy] = polygonCentroid(pts)
  return pts.map(([x, y]) => [cx + (x - cx) * factor, cy + (y - cy) * factor])
}

/** 每块折面的纸团拼片：与 FACET_POINTS 逐顶点对应，再按质心外胀制造叠压 */
const TARGET_POINTS: [number, number][][] = FACET_POINTS.map((pts, fi) =>
  inflatePolygon(
    pts.map((_, vi) => paperCrumpleTargetAnchor(fi, vi)),
    BALL_FACET_INFLATE,
  ),
)

export const PAPER_CRUMPLE_FACETS: PaperCrumpleFacet[] = FACET_POINTS.map((points, i) => {
  const [cx, cy] = polygonCentroid(points)
  const targetPoints = TARGET_POINTS[i]
  const [tcx, tcy] = polygonCentroid(targetPoints)
  const m = FACET_MOTION[i]
  const clipPath = `polygon(${points.map(([x, y]) => `${x.toFixed(2)}% ${y.toFixed(2)}%`).join(', ')})`
  return {
    id: `f${i + 1}`,
    points,
    targetPoints,
    cx,
    cy,
    tcx,
    tcy,
    // 额外的一点点朝中心位移（主体收拢由顶点插值完成；幅度压得很小，避免相邻拼片错位露缝，拼片外胀 12% 的叠压余量能盖住）
    tx: (tcx - cx) * 0.015,
    ty: (tcy - cy) * 0.015,
    ang: m.ang,
    ax: m.ax,
    ay: m.ay,
    tz: m.tz,
    shade: m.shade,
    shadeAngle: m.shadeAngle,
    clipPath,
  }
})

/**
 * 折面在进度 p 的 clip-path：每个顶点从原图位置线性插值到纸团目标位置（同顶点数）。
 * p=0 即原图多边形（与真图无缝重合）；p=1 是纸团上的拼片；中途是折痕向中心收拢的过渡。
 */
export function facetClipPath(f: PaperCrumpleFacet, p: number): string {
  const k = clamp01(p)
  const parts = f.points.map(([x, y], i) => {
    const [tx, ty] = f.targetPoints[i]
    return `${(x + (tx - x) * k).toFixed(2)}% ${(y + (ty - y) * k).toFixed(2)}%`
  })
  return `polygon(${parts.join(', ')})`
}

/**
 * 折面在进度 p 的 3D 变换：小幅朝中心 translate3d + 绕纸团中心 rotate3d 翻折 + 不规则 z 错位。
 * 旋转原点统一在纸团中心（见 CRUMPLE_FACET_ORIGIN）→ 同一折面两侧一前一后，翻开时像真的折痕。
 */
export function facetTransform(f: PaperCrumpleFacet, p: number): string {
  const k = clamp01(p)
  const tx = (f.tx * k).toFixed(3)
  const ty = (f.ty * k).toFixed(3)
  const tz = (f.tz * k).toFixed(3)
  const tilt = (f.ang * k).toFixed(3)
  const shared = (CRUMPLE_SHARED_TILT_DEG * k).toFixed(3)
  // 先叠一层所有折面共有的整体微倾（折面交界不错位），再叠各自 ±2–3° 的小幅翻折与几 px 的 z 错位：
  // 相邻拼片外胀 12% 的叠压余量盖住这点错位，纸团不会露缝
  return `translate3d(${tx}%, ${ty}%, ${tz}px) rotate3d(0.72, -0.69, 0, ${shared}deg) rotate3d(${f.ax}, ${f.ay}, 0, ${tilt}deg)`
}

/** 某块折面在进度 p 的明暗层样式（迎光面白高光 / 背光面压暗，p=0 完全透明） */
export function facetShadeStyle(f: PaperCrumpleFacet, p: number): { opacity: number; background: string } {
  const k = clamp01(p)
  const s = f.shade
  if (s >= 0) {
    const hi = (0.72 * s).toFixed(3)
    const lo = (0.42 * s).toFixed(3)
    return {
      opacity: Math.min(1, k * 1.05),
      background: `linear-gradient(${f.shadeAngle}deg, rgba(255,255,255,${hi}) 0%, rgba(255,255,255,0) 50%, rgba(0,0,0,${lo}) 100%)`,
    }
  }
  const dark = (0.72 * -s).toFixed(3)
  const mid = (0.28 * -s).toFixed(3)
  const edge = (0.16 * -s).toFixed(3)
  return {
    opacity: Math.min(1, k * 1.05),
    background: `linear-gradient(${f.shadeAngle}deg, rgba(0,0,0,${dark}) 0%, rgba(0,0,0,${mid}) 48%, rgba(255,255,255,${edge}) 100%)`,
  }
}

/** 原图遮罩淡出速度：快速盖掉底下真实海报，避免折面缝隙透出原图重影 */
export function veilOpacityFor(p: number): number {
  return clamp01(clamp01(p) * 1.9)
}

/** 底部淡影：随揉拢收紧变窄，只留一层克制柔和的影 */
export function shadowOpacityFor(p: number): number {
  return clamp01(p) * 0.9
}

export function shadowTransformFor(p: number): string {
  const k = clamp01(p)
  const sx = (1 - 0.1 * k).toFixed(3)
  const sy = (1 - 0.3 * k).toFixed(3)
  return `translateX(-50%) scale(${sx}, ${sy})`
}

/** 覆盖层响应式帧：只含 progress / opacity，PaperCrumpleOverlay.vue 逐帧读取 */
export interface PaperCrumpleFrame {
  /** 0 = 原图（与底下海报无缝重合），1 = 揉成纸团 */
  progress: number
  /** 覆盖层整体不透明度（彩蛋恒 1；取消收藏成功后的末尾淡出 1 → 0） */
  opacity?: number
}

/** 覆盖层根节点透明度（彩蛋恒 1；收藏取消淡出阶段 1→0） */
export function overlayOpacityFor(frame: { opacity?: number }): number {
  return frame.opacity === undefined ? 1 : clamp01(frame.opacity)
}
