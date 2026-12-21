import type { MySubscription } from '@/api'

/**
 * 从订阅列表里挑出「最近一条已过期」记录（2026-12-21，照友站概览「已到期」态）：
 * - 已有生效中订阅时恒返回 null，生效中/临期/未开通口径不受影响；
 * - 候选口径：status === 'expired' 或 days_left <= 0；
 * - 按 end_date 降序取最新一条（非法日期不抢位）。
 */
export function pickExpiredSubscription(
  subs: MySubscription[],
  hasActive: boolean,
): MySubscription | null {
  if (hasActive) return null
  let latest: MySubscription | null = null
  let latestTs = -Infinity
  for (const s of subs) {
    if (s.status !== 'expired' && s.days_left > 0) continue
    const ts = new Date(s.end_date).getTime()
    const isNewer =
      latest === null ||
      (Number.isFinite(ts) && (!Number.isFinite(latestTs) || ts > latestTs))
    if (isNewer) {
      latest = s
      latestTs = ts
    }
  }
  return latest
}
