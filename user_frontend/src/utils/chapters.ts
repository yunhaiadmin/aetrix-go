/**
 * 章节分段（播放进度条按节点分段，2026-12-14 网页播放器四项细节）。
 *
 * 数据口径：Emby 的 `MediaSource.Chapters`（后端 readapi 的
 * `chaptersForItem` 下发）——条目探测出的 ffprobe 章节 `{ Name,
 * StartPositionTicks, MarkerType: 'Chapter' }`，另有片头/片尾标记
 * `MarkerType: 'IntroStart' | 'IntroEnd' | 'Credits'`（片头片尾来自
 * media_segments，不是内容章节）。进度条分段只吃 `Chapter`：片头片尾
 * 是「跳过」语义，不是章节名，混进来会把片头当一章、把片尾起点当一章。
 *
 * 不许编数据：没有 chapters_json（多数影片没打章节）或后端没下发时
 * 返回空数组，调用方（WebPlayerView）据此保持平滑进度条、不渲染刻度、
 * 不弹空提示——优雅降级是契约，不是兜底文案。
 *
 * 运行：cd user_frontend && node tests/chapters.test.mjs
 */

/** Emby 章节 DTO（后端 chaptersForItem 的原样字段，宽容读） */
export interface ChapterMarkerLike {
  Name?: string | null
  StartPositionTicks?: number | null
  MarkerType?: string | null
}

/** 进度条分段：一段 = 一个章节起点到下一章节起点（末章到片尾） */
export interface ChapterSegment {
  /** 1-based 序号（第几章），提示条显示用 */
  index: number
  /** 章节名（后端给了就用，没给回落「第 N 章」，不编内容） */
  title: string
  /** 起点（秒，向下取整到整秒：进度条像素精度远小于 1 秒） */
  startSeconds: number
}

const TICKS_PER_SECOND = 10_000_000

/**
 * MediaSource.Chapters → 排好序、去重、去掉越界点的章节分段。
 * - 只收 MarkerType 为空或 'Chapter' 的节点（片头/片尾标记不是章节）；
 * - StartPositionTicks 非数字/负数丢弃；
 * - 同一秒重复起点只留一条（后端可能同时给 chapter 段与同名标记）；
 * - 起点 ≥ 时长（给了时长时）丢弃——片尾后的脏点会让刻度贴到右边缘；
 * - 无帖子时返回 []（调用方走平滑进度条）。
 */
export function chapterSegments(
  markers: readonly ChapterMarkerLike[] | null | undefined,
  durationSeconds = 0,
): ChapterSegment[] {
  if (!Array.isArray(markers) || markers.length === 0) return []
  const dur = Number.isFinite(durationSeconds) && durationSeconds > 0 ? durationSeconds : 0
  const seen = new Set<number>()
  const rows: Array<{ title: string; startSeconds: number }> = []
  for (const m of markers) {
    if (!m) continue
    const type = (m.MarkerType || '').trim()
    if (type && type !== 'Chapter') continue
    const ticks = Number(m.StartPositionTicks)
    if (!Number.isFinite(ticks) || ticks < 0) continue
    const start = Math.floor(ticks / TICKS_PER_SECOND)
    if (dur > 0 && start >= dur) continue
    if (seen.has(start)) continue
    seen.add(start)
    rows.push({ title: (m.Name || '').trim(), startSeconds: start })
  }
  rows.sort((a, b) => a.startSeconds - b.startSeconds)
  return rows.map((r, i) => ({
    index: i + 1,
    title: r.title || `第 ${i + 1} 章`,
    startSeconds: r.startSeconds,
  }))
}

/** 某时刻落在哪一章（最后一个起点 ≤ 时刻的分段）；早于首章起点返回 null。 */
export function chapterAt(
  segments: readonly ChapterSegment[] | null | undefined,
  seconds: number,
): ChapterSegment | null {
  if (!Array.isArray(segments) || segments.length === 0) return null
  if (!Number.isFinite(seconds) || seconds < 0) return null
  let hit: ChapterSegment | null = null
  for (const s of segments) {
    if (s.startSeconds <= seconds) hit = s
    else break
  }
  return hit
}

/** 刻度位置（百分比字面量，0–100 保留三位小数）：首章起点 0 不画刻度。 */
export function chapterTickOffsets(
  segments: readonly ChapterSegment[] | null | undefined,
  durationSeconds: number,
): Array<{ left: string; index: number; title: string }> {
  if (!Array.isArray(segments) || segments.length === 0) return []
  const dur = Number(durationSeconds)
  if (!Number.isFinite(dur) || dur <= 0) return []
  return segments
    .filter((s) => s.startSeconds > 0 && s.startSeconds < dur)
    .map((s) => ({
      left: `${((s.startSeconds / dur) * 100).toFixed(3)}%`,
      index: s.index,
      title: s.title,
    }))
}
