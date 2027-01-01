/**
 * 起播预热命中标记（2027-01-01）：详情页打开时调后端
 * POST /emby/Items/{id}/PlaybackPrewarm，accepted 后把目标集
 * 与下一集 GUID + 时刻记进 sessionStorage；网页播放器 attempt
 * 开始时按 itemId 查标记，命中（未过 TTL）随量测上报
 * prewarmHit，后端 web_player_attempts 按命中/未命中拆首帧
 * p50/p95 对照。
 *
 * 口径：
 *   - TTL 与后端去重窗口同为 120s（回包 ttl_sec 下发，本地以
 *     它为准，缺省 120）：过期标记不算命中（解析/探测缓存
 *     虽更长，但量测对照只认详情停留期内的预热，口径保守）；
 *   - 最多留 4 条标记（目标集+下一集+切集余量），过期自动清；
 *   - sessionStorage 不可用（隐私模式/SSR/node 测试）时静默
 *     回未命中，绝不抛异常挡播放。
 */

export const PLAYBACK_PREWARM_STORAGE_KEY = 'aetrix:playback-prewarm'
export const PLAYBACK_PREWARM_DEFAULT_TTL_SEC = 120
const MAX_MARKS = 4

export interface PlaybackPrewarmMark {
  /** 预热目标集 GUID（后端 target_id / next_id） */
  itemId: string
  /** 标记时刻（epoch ms） */
  at: number
  /** 有效期秒（后端 ttl_sec） */
  ttlSec: number
}

function storage(): Storage | null {
  try {
    return typeof sessionStorage !== 'undefined' ? sessionStorage : null
  } catch {
    return null
  }
}

function readMarks(): PlaybackPrewarmMark[] {
  try {
    const raw = storage()?.getItem(PLAYBACK_PREWARM_STORAGE_KEY)
    if (!raw) return []
    const parsed = JSON.parse(raw) as unknown
    const list = Array.isArray(parsed) ? parsed : [parsed]
    return list.filter(
      (m): m is PlaybackPrewarmMark =>
        !!m && typeof m === 'object' && typeof (m as PlaybackPrewarmMark).itemId === 'string',
    )
  } catch {
    return []
  }
}

/** 记一次预热命中（accepted 时对目标集/下一集各调一次）。 */
export function markPlaybackPrewarm(itemId: string, ttlSec?: number | null): void {
  if (!itemId) return
  const ttl =
    typeof ttlSec === 'number' && Number.isFinite(ttlSec) && ttlSec > 0
      ? ttlSec
      : PLAYBACK_PREWARM_DEFAULT_TTL_SEC
  try {
    const now = Date.now()
    const marks = readMarks().filter(
      (m) => m.itemId !== itemId && isPrewarmHit(m, m.itemId, now),
    )
    marks.push({ itemId, at: now, ttlSec: ttl })
    storage()?.setItem(
      PLAYBACK_PREWARM_STORAGE_KEY,
      JSON.stringify(marks.slice(-MAX_MARKS)),
    )
  } catch {
    /* 标记失败只影响量测分组，不挡任何事 */
  }
}

/** 纯判定：标记是否命中该条目且未过期（node 可直测）。 */
export function isPrewarmHit(
  mark: PlaybackPrewarmMark | null | undefined,
  itemId: string,
  now: number,
): boolean {
  if (!mark || !itemId || mark.itemId !== itemId) return false
  if (!Number.isFinite(mark.at) || !Number.isFinite(mark.ttlSec) || mark.ttlSec <= 0) return false
  return now - mark.at >= 0 && now - mark.at <= mark.ttlSec * 1000
}

/** 查当前条目是否预热命中（attempt 开始时调用）。 */
export function checkPlaybackPrewarmHit(itemId: string): boolean {
  const now = Date.now()
  return readMarks().some((m) => isPrewarmHit(m, itemId, now))
}
