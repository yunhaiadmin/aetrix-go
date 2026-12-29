/**
 * L1 remux 回落诊断（H1）：把 remux 起播失败 / 播放中失败 / 播放停滞看门狗判死
 * 收敛成一条可展示、可上报的结构化摘要（纯函数，入参全显式，node 可直接单测）：
 *   - 错误阶段 stage：start（起播）/ mid（播放中）/ stall（停滞看门狗）
 *   - 耗时 elapsedMs：本次 remux 尝试开始 → 回落的毫秒数
 *   - 已拉取状态 fetched：<video> 缓冲区间、就绪态、网络态、当前位置/时长
 *   - UA 概要 ua：navigator.userAgent → 系统 · 浏览器主版本 · 设备形态（不带 UA 原文）
 *
 * 仅前端可观测（console.warn + 诊断区文本 + data-remux-fail 属性）；仓库里没有
 * 通用客户端事件/日志上报接口，服务端落库需另开后端接口，不在这里擅自新增。
 * 2026-12-30（P1-4）复核：后端仍无播放错误/客户端日志接收口；/emby/Sessions/Playing*
 * 只消费标准 Emby 字段，未知字段不落库——仍只走结构化 console.warn。
 * 结构化字段含 itemId / mediaSourceId（条目与媒体源 id，不含 URL/token）、reason、elapsedMs。
 */
import {
  formatTimeRanges,
  networkStateLabel,
  readyStateLabel,
  type TimeRangesLike,
} from './videoDiag.ts'
import { parseUserAgent } from './userAgent.ts'

export type RemuxFailStage = 'start' | 'mid' | 'stall'

export interface RemuxFailVideoState {
  buffered?: TimeRangesLike | null
  readyState?: number
  networkState?: number
  currentTime?: number
  duration?: number
}

export interface RemuxFailInput {
  stage: RemuxFailStage
  reason: string
  elapsedMs: number
  /** 条目 id（不是 URL/token；可为空，空则不上报字段） */
  itemId?: string | null
  /** 媒体源 id（EmbyMediaSource.Id，可为空） */
  mediaSourceId?: string | null
  video?: RemuxFailVideoState | null
  userAgent?: string | null
}

export interface RemuxFailSummary {
  stage: RemuxFailStage
  reason: string
  elapsedMs: number
  fetched: string
  ua: string
  /** 一行精简结构化摘要（console.warn 第一参 / 测试直接断言） */
  text: string
  /** 结构化字段（console.warn 第二参） */
  data: {
    stage: RemuxFailStage
    reason: string
    elapsedMs: number
    itemId?: string
    mediaSourceId?: string
    fetched: string
    ua: string
  }
}

const STAGE_LABEL: Record<RemuxFailStage, string> = {
  start: '起播失败',
  mid: '播放中失败',
  stall: '播放停滞',
}

/** 阶段人话标签（诊断区文本 / 摘要共用）。 */
export function remuxStageLabel(stage: RemuxFailStage): string {
  return STAGE_LABEL[stage] || STAGE_LABEL.mid
}

/** UA 概要：系统 · 浏览器 主版本 · 设备形态（不给 UA 原文）。 */
export function remuxUaSummary(ua: string | null | undefined): string {
  const raw = ua ? String(ua) : ''
  if (!raw.trim()) return '未知 UA'
  const p = parseUserAgent(raw)
  const m = /(?:Version|Chrome|Firefox|Edg)\/([\d.]+)/.exec(raw)
  const ver = m ? m[1].split('.')[0] : ''
  return `${p.os} · ${p.browser}${ver ? ` ${ver}` : ''} · ${p.kind}`
}

function formatElapsed(ms: number): string {
  const v = Number.isFinite(ms) ? Math.max(0, ms) : 0
  return v >= 1000 ? `${(v / 1000).toFixed(1)}s` : `${Math.round(v)}ms`
}

/** 「已拉取状态」：缓冲区间 · 就绪态 · 网络态 · 播放位置/时长（取不到写 —）。 */
export function formatRemuxFetchedState(
  video: RemuxFailVideoState | null | undefined,
): string {
  const v = video || {}
  const buffered = formatTimeRanges(v.buffered as TimeRangesLike)
  const ready = typeof v.readyState === 'number' ? readyStateLabel(v.readyState) : '—'
  const network = typeof v.networkState === 'number' ? networkStateLabel(v.networkState) : '—'
  const pos = Number.isFinite(v.currentTime) ? `${Number(v.currentTime).toFixed(1)}s` : '—'
  const dur =
    Number.isFinite(v.duration) && Number(v.duration) > 0
      ? `${Number(v.duration).toFixed(1)}s`
      : '—'
  return `缓冲 ${buffered} · 就绪 ${ready} · 网络 ${network} · 位置 ${pos}/${dur}`
}

/** 精简结构化摘要：text 给 console.warn 首参，data 给第二参（字段固定、可检索）。 */
export function summarizeRemuxFailure(input: RemuxFailInput): RemuxFailSummary {
  const stageLabel = remuxStageLabel(input.stage)
  const elapsedMs = Number.isFinite(input.elapsedMs)
    ? Math.max(0, Math.round(input.elapsedMs))
    : 0
  const reason = (input.reason || '未知原因').trim()
  const itemId = (input.itemId || '').trim()
  const mediaSourceId = (input.mediaSourceId || '').trim()
  const fetched = formatRemuxFetchedState(input.video)
  const ua = remuxUaSummary(input.userAgent)
  const data: RemuxFailSummary['data'] = { stage: input.stage, reason, elapsedMs, fetched, ua }
  if (itemId) data.itemId = itemId
  if (mediaSourceId) data.mediaSourceId = mediaSourceId
  const ids = `${itemId ? ` · item ${itemId}` : ''}${mediaSourceId ? ` · 源 ${mediaSourceId}` : ''}`
  const text = `remux ${stageLabel}：${reason} · 耗时 ${formatElapsed(elapsedMs)}${ids} · 已拉取 {${fetched}} · UA ${ua}`
  return { ...data, text, data }
}

/** 诊断区一行：`remux 播放中失败：<原因>`。 */
export function remuxFailDiagLine(reason: string, stage: RemuxFailStage = 'start'): string {
  return `remux ${remuxStageLabel(stage)}：${(reason || '未知原因').trim()}`
}
