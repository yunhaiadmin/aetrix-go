/**
 * 网页播放器音频转码兜底（2026-12-08 用户亲点“开”）：服务端只转
 * 音频（EAC3/DTS/TrueHD/AC3 → AAC 立体声）、画面原样复制，重封装
 * 成 HLS 供浏览器原生硬解。
 *
 * 本文件是前端的纯决策逻辑（可 node 直测，不摸 DOM）：
 * - 转码源识别：MediaSource Id 以 :audio_transcode 结尾；
 * - 选用条件：直放源只坏音频（画面能解）、转码源探测为 supported、
 *   且浏览器能原生播 HLS（Safari 行，Chrome 不行）。任一不满足
 *   返回 null，调用方走原有软解路，不改变现有行为。
 */

import type { DecodeVerdict } from './decodeSupport'

export const AUDIO_TRANSCODE_SUFFIX = ':audio_transcode'

export interface AudioTranscodeSourceLike {
  Id: string
  DirectStreamUrl?: string
  MediaStreams?: Array<{ Index: number; Type: string; Codec?: string }>
}

export function isAudioTranscodeSource(
  s: { Id?: string } | null | undefined,
): boolean {
  return !!s?.Id?.endsWith(AUDIO_TRANSCODE_SUFFIX)
}

export function isHlsUrl(url?: string | null): boolean {
  return /\.m3u8($|\?)/i.test(url || '')
}

/** 浏览器能否原生播 HLS（Safari 行，Chrome 不行）。 */
export function canPlayHlsNatively(
  v: { canPlayType: (mime: string) => string } | null | undefined,
): boolean {
  if (!v) return false
  try {
    return !!v.canPlayType('application/vnd.apple.mpegurl')
  } catch {
    return false
  }
}

/**
 * 在已探测的源清单里找音频转码兜底（直放源只坏音频时调用）。
 * 全部满足才返回：转码源在场、其探测结论为 supported、浏览器能
 * 原生播 HLS。任一不满足返回 null。
 */
export function findAudioTranscodeAlt<T extends AudioTranscodeSourceLike>(
  sources: T[] | undefined | null,
  verdicts: Map<string, DecodeVerdict> | undefined | null,
  canPlayHls: boolean,
): T | null {
  if (!canPlayHls || !sources?.length) return null
  const alt = sources.find((s) => isAudioTranscodeSource(s))
  if (!alt) return null
  if (verdicts?.get(alt.Id)?.status !== 'supported') return null
  return alt
}
