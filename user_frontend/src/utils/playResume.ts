// 播放器断点续播（2026-12-11 灰屏回播放前一案）：jetsam/刷新杀掉
// 页面后，服务端进度 15 秒才报一次，本地记录（5 秒节流＋pagehide
// 补记）更新；挂载时若记录新鲜（同条目、同版本、24 小时内），续播
// 点取本地与服务端更新者。不自动起播——无手势起播会丢音频手势
// （iOS 静音开关层：手势内建的上下文才是 running），用户点播放后
// 从续播点继续。播完/点“重启”清记录；切集/回详情不清除（下次进
// 同集还要续播）。
// 运行：cd user_frontend && node tests/playResume.test.mjs

export const PLAY_RESUME_KEY = 'aetrix:play-resume'
/** 续播记录有效期（毫秒）：超过即过期，不许拿昨天的点续播 */
export const PLAY_RESUME_MAX_AGE_MS = 24 * 60 * 60 * 1000
/** timeupdate 节流（毫秒）：播着时最多 5 秒写一次 */
export const PLAY_RESUME_SAVE_INTERVAL_MS = 5000
/** 5 秒内的位置不记：刚起播的点没有续播意义 */
export const PLAY_RESUME_MIN_SECONDS = 5

export interface PlayResumeRecord {
  /** 条目 id（route.params.id） */
  itemId: string
  /** 版本 ms（route.query.ms；无则空串） */
  ms: string
  positionSeconds: number
  /** 存入时刻（毫秒时间戳） */
  at: number
}

export interface PlayResumeStore {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

function defaultStore(): PlayResumeStore | null {
  try {
    return (globalThis as { localStorage?: PlayResumeStore }).localStorage ?? null
  } catch {
    return null
  }
}

/** 读记录：坏 JSON、缺字段、位置非法一律回 null，不抛错。 */
export function readPlayResume(
  store: PlayResumeStore | null = defaultStore(),
): PlayResumeRecord | null {
  if (!store) return null
  try {
    const raw = store.getItem(PLAY_RESUME_KEY)
    if (!raw) return null
    const data = JSON.parse(raw) as Partial<PlayResumeRecord>
    if (typeof data.itemId !== 'string' || !data.itemId) return null
    if (
      typeof data.positionSeconds !== 'number' ||
      !Number.isFinite(data.positionSeconds) ||
      data.positionSeconds <= 0
    )
      return null
    if (typeof data.at !== 'number' || !Number.isFinite(data.at)) return null
    return {
      itemId: data.itemId,
      ms: typeof data.ms === 'string' ? data.ms : '',
      positionSeconds: data.positionSeconds,
      at: data.at,
    }
  } catch {
    return null
  }
}

/** 存记录：位置不足 5 秒、无存储、写失败一律回 false，不抛错。 */
export function savePlayResume(
  record: PlayResumeRecord,
  store: PlayResumeStore | null = defaultStore(),
): boolean {
  if (!store) return false
  if (!record.itemId || !(record.positionSeconds >= PLAY_RESUME_MIN_SECONDS)) return false
  try {
    store.setItem(PLAY_RESUME_KEY, JSON.stringify(record))
    return true
  } catch {
    return false
  }
}

/** 清记录：播完/点“重启”时调；存储异常也不抛错。 */
export function clearPlayResume(store: PlayResumeStore | null = defaultStore()): void {
  try {
    store?.removeItem(PLAY_RESUME_KEY)
  } catch {
    /* 忽略 */
  }
}

/** 记录是否新鲜可用：同条目、同版本、位置有效、24 小时内（未来时间戳不算新鲜）。 */
export function isFreshPlayResume(
  rec: PlayResumeRecord | null,
  itemId: string,
  ms: string,
  now: number = Date.now(),
): boolean {
  if (!rec) return false
  if (rec.itemId !== itemId || rec.ms !== ms) return false
  if (!(rec.positionSeconds > 0)) return false
  const age = now - rec.at
  return age >= 0 && age <= PLAY_RESUME_MAX_AGE_MS
}
