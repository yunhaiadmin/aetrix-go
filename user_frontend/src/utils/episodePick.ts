/**
 * 剧集容器 → 具体某一集（2026-12-14 起播空源事故的兜底，纯计算）。
 *
 * 事故现场（14:29 生产日志实证）：用户从首页点进《认识的哥哥》（条目
 * `5c2fa78a7dee04c128e95b63eb3cbc18`，PostgreSQL 里 `item_type =
 * series`）直接落到 `/play/{剧集ID}`；`WebPlayerView.loadItem` 拿到的是
 * Series 容器，没有 `file_path`，`POST /emby/Items/{id}/PlaybackInfo`
 * 只回 54 字节的 `{"MediaSources":[]}`，前端报「服务器没有下发可播放
 * 的地址」。
 *
 * 这里只做「选哪一集」的纯逻辑，网络与路由都在调用方：
 * 1) 续看集：有断点（>minResumeSeconds）且未看完的 **第一集**——按季/
 *    集号升序扫，跳过的集只是没断点、不算终点；
 * 2) 第一个未看集（没有断点也播它：新剧从头开始）；
 * 3) 全看完了就回到第一集。
 */

/** 起播口径的条目最小字段（Emby Item 的子集） */
export interface EpisodeLike {
  Id: string
  ParentIndexNumber?: number | null
  IndexNumber?: number | null
  UserData?: {
    PlaybackPositionTicks?: number | null
    Played?: boolean | null
  } | null
}

/** 断点算数的下限（秒）：与 utils/playResume 的 PLAY_RESUME_MIN_SECONDS 同口径 */
export const EPISODE_RESUME_MIN_SECONDS = 5

const TICKS_PER_SECOND = 10_000_000

/** 季/集号排序：季缺省按 1、集缺省按 0，稳定序不影响同号顺序 */
export function sortEpisodes<T extends EpisodeLike>(episodes: readonly T[]): T[] {
  return [...episodes].sort((a, b) => {
    const sa = a.ParentIndexNumber ?? 1
    const sb = b.ParentIndexNumber ?? 1
    if (sa !== sb) return sa - sb
    const ea = a.IndexNumber ?? 0
    const eb = b.IndexNumber ?? 0
    return ea - eb
  })
}

function resumeSecondsOf(ep: EpisodeLike): number {
  const ticks = ep.UserData?.PlaybackPositionTicks ?? 0
  if (!Number.isFinite(ticks) || ticks <= 0) return 0
  return ticks / TICKS_PER_SECOND
}

/**
 * 从剧集/季的集列表里挑一集起播。
 * 空列表返回 null（调用方给「这个剧还没有可见的集」之类的人话）。
 */
export function pickEpisodeForPlayback<T extends EpisodeLike>(
  episodes: readonly T[] | null | undefined,
  minResumeSeconds: number = EPISODE_RESUME_MIN_SECONDS,
): T | null {
  const list = sortEpisodes((episodes || []).filter((ep) => !!ep?.Id))
  if (!list.length) return null
  // ① 续看集：有断点、且没看完（Played 的集断点不算续看）
  for (const ep of list) {
    if (ep.UserData?.Played) continue
    if (resumeSecondsOf(ep) > minResumeSeconds) return ep
  }
  // ② 第一个未看集（新剧从头开始）
  for (const ep of list) {
    if (!ep.UserData?.Played) return ep
  }
  // ③ 全看完了：回第一集重看
  return list[0]
}
