/**
 * 帧同步（同步自适应刷新率 P1，2026-12-12 用户亲令）。
 *
 * 网页没有改面板刷新率的 API（screen.refreshRate 未实现），本模块
 * 不改 Hz，做三件能做的事：
 * 1. 测显示刷新率（rAF 采样中位间隔、吸附已知档位）——只测一次、
 *    不常驻循环，常驻 rAF 会钉住面板高刷、发热；
 * 2. 判内容帧率与刷新率的整除关系（不整除＝帧重复图案不均＝顿挫）；
 * 3. 微调速匹配因子：内容帧率接近整除时微调 playbackRate 对齐
 *    （23.976→24.000 配 120Hz，0.1% 听不出），差距大不调。
 *
 * 原生/MSE 路径的帧重复由浏览器合成器做，本模块只提供判定与
 * requestVideoFrameCallback 呈现节奏跟踪（回调跟视频帧走、
 * 不钉高刷），供进度同步与诊断层使用。wasm 软解呈现调度是 P2。
 */

/** 已知显示刷新率档位（Hz） */
export const KNOWN_REFRESH_RATES = [24, 25, 30, 48, 50, 60, 90, 100, 120, 144, 165, 240]

function median(values: number[]): number | null {
  if (!values.length) return null
  const sorted = [...values].sort((a, b) => a - b)
  const mid = Math.floor(sorted.length / 2)
  return sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2
}

/** 把实测 Hz 吸附到已知档位：相对误差 ≤3% 才吸附，否则原样返回（保留一位小数） */
export function snapRefreshRate(hz: number): number {
  if (!Number.isFinite(hz) || hz <= 0) return hz
  let best = hz
  let bestErr = Infinity
  for (const known of KNOWN_REFRESH_RATES) {
    const err = Math.abs(hz - known) / known
    if (err < bestErr) {
      bestErr = err
      best = known
    }
  }
  return bestErr <= 0.03 ? best : Math.round(hz * 10) / 10
}

/** 由 rAF 间隔样本（毫秒）估刷新率：中位间隔取倒数再吸附；样本不足回 null */
export function estimateRefreshRate(intervalsMs: number[]): number | null {
  const usable = intervalsMs.filter((v) => Number.isFinite(v) && v > 0 && v < 100)
  if (usable.length < 8) return null
  const med = median(usable)
  if (!med) return null
  return snapRefreshRate(1000 / med)
}

/**
 * 一次性测显示刷新率：采样 N 个 rAF 间隔后停（非常驻）。
 * iOS Safari 的 rAF 被钳在 60Hz，ProMotion 设备测到的 60 是下限、
 * 不是面板真值——调用方按平台标注。无 rAF/超时回 null。
 */
export function measureDisplayRefreshRate(samples = 30, timeoutMs = 2000): Promise<number | null> {
  return new Promise((resolve) => {
    if (typeof requestAnimationFrame !== 'function') {
      resolve(null)
      return
    }
    const intervals: number[] = []
    let last: number | null = null
    let done = false
    const finish = () => {
      if (done) return
      done = true
      resolve(estimateRefreshRate(intervals))
    }
    const timer = setTimeout(finish, timeoutMs)
    const tick = (t: number) => {
      if (done) return
      if (last !== null) intervals.push(t - last)
      last = t
      if (intervals.length >= samples) {
        clearTimeout(timer)
        finish()
        return
      }
      requestAnimationFrame(tick)
    }
    requestAnimationFrame(tick)
  })
}

export type DivisibilityVerdict = '整除' | '接近整除' | '不整除' | '未知'

export interface Divisibility {
  /** 刷新率 / 内容帧率 */
  ratio: number
  /** 最接近的整数倍 */
  multiple: number
  /** 与整数倍的相对偏差（0.001 = 0.1%） */
  error: number
  verdict: DivisibilityVerdict
}

/** 判整除关系：偏差 ≤0.05% 整除、≤0.5% 接近整除（微调速可对齐）、其余不整除 */
export function judgeDivisibility(displayHz: number, contentFps: number): Divisibility {
  if (!(displayHz > 0) || !(contentFps > 0)) {
    return { ratio: 0, multiple: 0, error: 0, verdict: '未知' }
  }
  const ratio = displayHz / contentFps
  const multiple = Math.max(1, Math.round(ratio))
  const error = Math.abs(ratio - multiple) / multiple
  const verdict: DivisibilityVerdict =
    error <= 0.0005 ? '整除' : error <= 0.005 ? '接近整除' : '不整除'
  return { ratio, multiple, error, verdict }
}

/**
 * 微调速因子：把内容帧率调到 displayHz/multiple 所需的速率倍率。
 * 仅当 |因子-1| 在 (0.02%, 0.5%] 时返回因子（太小没必要、太大听得出），
 * 其余回 null（不调）。例：23.976fps@120Hz → 24/23.976 ≈ 1.0010。
 */
export function microRateFactor(displayHz: number, contentFps: number): number | null {
  const { multiple, verdict } = judgeDivisibility(displayHz, contentFps)
  if (verdict !== '接近整除' || multiple < 1) return null
  const factor = displayHz / multiple / contentFps
  if (Math.abs(factor - 1) <= 0.0002 || Math.abs(factor - 1) > 0.005) return null
  return factor
}

/** requestVideoFrameCallback 的帧元数据（TS lib 未收录，自行声明） */
export interface VideoFrameMetadata {
  mediaTime: number
  expectedDisplayTime: number
  presentedFrames: number
  width?: number
  height?: number
}

type RVFCVideo = HTMLVideoElement & {
  requestVideoFrameCallback?: (
    cb: (now: number, metadata: VideoFrameMetadata) => void,
  ) => number
  cancelVideoFrameCallback?: (handle: number) => void
}

export function supportsRVFC(video: HTMLVideoElement | null): boolean {
  return !!video && typeof (video as RVFCVideo).requestVideoFrameCallback === 'function'
}

/**
 * 呈现节奏跟踪：喂 rVFC 元数据，算内容帧率（mediaTime 差分中位）
 * 与实际呈现间隔（expectedDisplayTime 差分中位，校准刷新率检测）。
 * 只保留最近 120 个差分样本，seek/暂停造成的大跳变自动剔除。
 */
export class FrameSyncTracker {
  private lastMediaTime: number | null = null
  private lastDisplayTime: number | null = null
  private mediaDiffs: number[] = []
  private displayDiffs: number[] = []
  presentedFrames = 0

  reset(): void {
    this.lastMediaTime = null
    this.lastDisplayTime = null
    this.mediaDiffs = []
    this.displayDiffs = []
    this.presentedFrames = 0
  }

  feed(meta: VideoFrameMetadata): void {
    this.presentedFrames = meta.presentedFrames
    if (this.lastMediaTime !== null) {
      const d = meta.mediaTime - this.lastMediaTime
      // 一帧的媒体时长：5–120fps 对应 0.008–0.2s，之外是 seek/暂停跳变
      if (d > 0.008 && d < 0.2) pushCapped(this.mediaDiffs, d)
    }
    if (this.lastDisplayTime !== null) {
      const d = meta.expectedDisplayTime - this.lastDisplayTime
      if (d > 1 && d < 100) pushCapped(this.displayDiffs, d)
    }
    this.lastMediaTime = meta.mediaTime
    this.lastDisplayTime = meta.expectedDisplayTime
  }

  /** 实测内容帧率（样本 ≥12 才给数），吸附到常见帧率的 0.1% 内 */
  measuredContentFps(): number | null {
    if (this.mediaDiffs.length < 12) return null
    const med = median(this.mediaDiffs)
    if (!med) return null
    const fps = 1 / med
    const common = [23.976, 24, 25, 29.97, 30, 48, 50, 59.94, 60]
    for (const c of common) {
      if (Math.abs(fps - c) / c <= 0.001) return c
    }
    return Math.round(fps * 1000) / 1000
  }

  /** 实际呈现间隔中位（毫秒）：呈现节奏校准值，样本 ≥12 才给数 */
  presentationIntervalMs(): number | null {
    if (this.displayDiffs.length < 12) return null
    return median(this.displayDiffs)
  }
}

function pushCapped(arr: number[], v: number): void {
  arr.push(v)
  if (arr.length > 120) arr.shift()
}
