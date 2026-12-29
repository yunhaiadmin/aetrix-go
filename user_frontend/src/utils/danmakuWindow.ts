/**
 * 网页播放器弹幕时间窗拉取口径（纯函数，不触 DOM/网络）。
 *
 * 背景（2026-12-30 用户报「弹幕也没有出现」）：后端外部弹幕源
 * 有界等待 1.2 秒，匹配+取弹幕实测约 4 秒，首窗（0–180s）回空
 * 并标 external_pending；旧前端首窗永不重试、要等播放到 120 秒
 * 才拉下一窗，前两分钟无弹幕且首窗弹幕永久丢失。
 *
 * 口径：
 * - 按 180 秒窗拉取，窗完成（含确认无弹幕）才记 done；
 * - external_pending 的窗短间隔重试同一窗，有上限，不无限打；
 * - 播放头所在窗与下一窗（提前 60 秒）按需确保已拉，seek 到
 *   未拉区域直接拉目标窗，不逐窗追赶；
 * - 合并新弹幕后冒出下标按 lastTick 重定位，补拉早期窗插入
 *   不错位、不重播已过点弹幕。
 */

export const DANMAKU_CHUNK_SECONDS = 180
/** external_pending 重试间隔：后端后台填充实测 4 秒级，2 秒一试 */
export const DANMAKU_PENDING_RETRY_MS = 2000
/** 同一窗 pending 重试上限（约 40 秒），超了放弃本窗不打扰播放 */
export const DANMAKU_PENDING_MAX_RETRIES = 20
/** 下一窗提前量：播放头距窗尾不足此秒数就预拉下一窗 */
export const DANMAKU_PREFETCH_AHEAD_SECONDS = 60

/** 时间点所在窗的起始秒 */
export function danmakuWindowStart(t: number): number {
  if (!Number.isFinite(t) || t <= 0) return 0
  return Math.floor(t / DANMAKU_CHUNK_SECONDS) * DANMAKU_CHUNK_SECONDS
}

/**
 * 当前播放头需要确保已拉的窗起始秒（升序）：所在窗必拉；
 * 距窗尾不足提前量时连下一窗一起。duration>0 时不拉超出
 * 片长一窗以上的窗。
 */
export function danmakuWindowsNeeded(t: number, duration: number): number[] {
  const cur = danmakuWindowStart(t)
  const out = [cur]
  if (t > cur + DANMAKU_CHUNK_SECONDS - DANMAKU_PREFETCH_AHEAD_SECONDS) {
    const next = cur + DANMAKU_CHUNK_SECONDS
    if (!(duration > 0) || next <= duration + DANMAKU_CHUNK_SECONDS) {
      out.push(next)
    }
  }
  return out
}

/** pending 窗是否还值得重试（attempt 为已重试次数） */
export function danmakuPendingShouldRetry(attempt: number): boolean {
  return attempt < DANMAKU_PENDING_MAX_RETRIES
}

export interface DanmakuSpawnEntry {
  position_seconds: number
}

/**
 * 合并/跳转后冒出下标重定位：第一个 position+offset > lastTick
 * 的条目。已过点（<= lastTick）的补拉条目不重播；lastTick 与
 * 当前播放头之间刚补到的条目下一 tick 正常冒出。
 */
export function danmakuSpawnIndexAfter(
  pool: DanmakuSpawnEntry[],
  lastTick: number,
  offsetSeconds: number,
): number {
  const idx = pool.findIndex((i) => i.position_seconds + offsetSeconds > lastTick)
  return idx < 0 ? pool.length : idx
}
