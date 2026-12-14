/**
 * 站内弹幕排版（2026-12-14 弹幕防糊脸）：纯计算，不碰 DOM。
 *
 * 起因（真机录屏实证）：横屏/伪横屏视口里画面只有 300–390px 高，
 * 原来固定「画面高度 5%、最少 13px」算出 19–20px 的大字，行高只
 * 1.5 倍，半屏档又占整个上半幅，四行大字直接糊在人物脸上；同一条
 * 轨道只要两条弹幕时间挨得近（1–2 秒）就会叠字——轨道分配只做了
 * 取模轮转，没有任何水平防重叠。
 *
 * 这里收口三件事：
 * 1) 字号随可用舞台高度分档缩放：矮画面（<450px）压到 13–15px，
 *    高的画面才按 5% 放大，最多 28px；
 * 2) 半屏档只占画面上方 42%（不再是 50%），底部再留字幕带；
 * 3) 同轨水平间隔：按「文本宽度＋安全间距」和弹幕飞行速度算出一条
 *    轨道什么时候才允许下一条进入（laneHeadwaySeconds）。
 */

export type DanmakuArea = 'third' | 'half' | 'full'
export type DanmakuSize = 'small' | 'medium' | 'large'

/** 各档占画面高度的比例（半屏收到 42%：中间留给人物，不糊脸） */
export const DM_AREA_FRACTIONS: Record<DanmakuArea, number> = {
  third: 0.34,
  half: 0.42,
  full: 1,
}

/** 全屏档底部字幕带保留比例（弹幕不进入） */
export const DM_BOTTOM_SAFE = 0.24

/** 字号档位系数 */
export const DM_SIZE_FACTORS: Record<DanmakuSize, number> = {
  small: 0.85,
  medium: 1,
  large: 1.2,
}

/** 矮画面（手机横屏、竖屏 letterbox）阈值：低于它按 3.5% 算字号 */
export const DM_SHORT_STAGE_PX = 450

export interface DanmakuMetrics {
  /** 字号（px） */
  fontPx: number
  /** 轨道行高（px） */
  laneH: number
  /** 可用的轨道条数 */
  lanes: number
  /** 弹幕区高度（px，含顶部预留） */
  areaPx: number
  /** 区域顶部（px） */
  top: number
}

/**
 * 弹幕排版核心：字号 → 行高 → 轨道数。
 * topInset 由调用方给（顶栏带、画面是否顶到视口顶），这里只做算术。
 */
export function danmakuMetrics(
  stageHeight: number,
  area: DanmakuArea,
  size: DanmakuSize,
  topInset: number,
): DanmakuMetrics {
  const stageH = Number.isFinite(stageHeight) && stageHeight > 0 ? stageHeight : 480
  const safe = area === 'full' ? stageH * DM_BOTTOM_SAFE : 0
  const areaPx = Math.min(stageH * (DM_AREA_FRACTIONS[area] ?? DM_AREA_FRACTIONS.half), stageH - safe)
  const base =
    stageH < DM_SHORT_STAGE_PX
      ? Math.min(15, Math.max(13, stageH * 0.035))
      : Math.min(28, stageH * 0.05)
  const fontPx = Math.max(
    13,
    Math.min(28, Math.round(base * DM_SIZE_FACTORS[size])),
  )
  // 行高 1.55 倍：大字不贴脸、上下两行之间留白（真机录屏里 1.5 倍
  // 在 390px 高的画面里两行几乎连在一起）
  const laneH = Math.max(20, Math.round(fontPx * 1.55))
  const top = Math.max(0, Math.round(topInset))
  const lanes = Math.max(2, Math.min(14, Math.floor((areaPx - top) / laneH)))
  return { fontPx, laneH, lanes, areaPx: Math.round(areaPx), top }
}

/**
 * 估算一条弹幕的文本宽度（px）：CJK/全角按 1em，拉丁字母与数字按
 * 0.55em，空格按 0.3em。只用于同轨防重叠的间隔计算，不追求逐字精确。
 */
export function estimateTextWidthPx(text: string, fontPx: number): number {
  let em = 0
  for (const ch of text) {
    const code = ch.codePointAt(0) ?? 0
    if (ch === ' ') em += 0.3
    else if (code < 0x2e80) em += 0.55
    else em += 1
  }
  return Math.max(fontPx, Math.round(em * fontPx))
}

/**
 * 同一个轨道上，上一条弹幕发出后要等多久才允许下一条进入（秒）。
 *
 * 弹幕从 left:100% 飘到 left:0 再 translateX(-100%)，全程走过
 * 「容器宽 + 文本宽」，用时 durationSec；速度 v = (W + textW) / duration。
 * 上一条的尾巴完全进入画面需要 textW / v 秒，再加一段安全间距
 * gapPx / v，就是本轨道的最短头距。
 */
export function laneHeadwaySeconds(
  textWidthPx: number,
  containerWidthPx: number,
  durationSec: number,
  gapPx = 24,
): number {
  const w = Math.max(1, containerWidthPx)
  const textW = Math.max(1, textWidthPx)
  const dur = durationSec > 0 ? durationSec : 10
  const speed = (w + textW) / dur
  if (!Number.isFinite(speed) || speed <= 0) return dur
  return (textW + Math.max(0, gapPx)) / speed
}

/**
 * 选轨道：按候选顺序找第一条已经空出来的轨道；都还在占用就返回 -1
 * （这条弹幕丢弃——宁少不糊，密度档本身也允许丢）。
 *
 * @param busyUntil 每条轨道「下一条最早可进入」的时刻（秒，同一时钟）
 * @param now 当前时刻（秒，与 busyUntil 同源）
 * @param order 轨道尝试顺序（调用方做轮转，避免总是压第一条）
 */
export function pickLane(
  busyUntil: readonly number[],
  now: number,
  order: readonly number[],
): number {
  for (const lane of order) {
    if (lane < 0 || lane >= busyUntil.length) continue
    if ((busyUntil[lane] ?? 0) <= now) return lane
  }
  return -1
}
