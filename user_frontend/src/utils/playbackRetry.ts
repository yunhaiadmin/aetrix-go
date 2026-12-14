/**
 * 取流瞬态错误判定与退避（2026-12-14 播放稳定化，纯计算）。
 *
 * 背景：`PlaybackInfo` 是起播链路上唯一一次「必答」的请求，一次电梯/
 * 地铁里的断网抖动、网关 502、上游 5xx 都会把它变成一句「取播放地址
 * 失败」，而用户其实只是网差两秒。这类错误值得自动重试；4xx（门禁、
 * 无权限、条目不存在）重试多少次都一样，必须立刻把话说清楚。
 *
 * 口径：没有 HTTP 响应（断网/超时/CORS 层失败）或 5xx / 408 / 429 算
 * 瞬态，其余一律不重试。
 */

/** 最多再重试几次（首发之外） */
export const PLAYBACK_INFO_MAX_RETRIES = 2

/** 退避序列（毫秒）：400 → 800，抖一下就好，不拖慢真故障的报错 */
export const PLAYBACK_RETRY_DELAYS_MS = [400, 800] as const

export function playbackRetryDelayMs(attempt: number): number {
  const list = PLAYBACK_RETRY_DELAYS_MS
  return list[Math.min(Math.max(0, attempt), list.length - 1)]
}

interface AxiosLikeError {
  response?: { status?: number } | null
  code?: string
  message?: string
}

/** 是否值得重试：无响应（断网/超时）或 5xx / 408 / 429 */
export function isTransientPlaybackError(error: unknown): boolean {
  if (!error) return false
  const err = error as AxiosLikeError
  const status = err.response?.status
  if (status === undefined || status === null) {
    // 没有响应：网络层失败（断网、DNS、超时、被拦）——重试有意义；
    // 取消（CanceledError）不算故障，别拿它重试
    return !/canceled|cancelled|abort/i.test(String(err.message || ''))
  }
  return status >= 500 || status === 408 || status === 429
}
