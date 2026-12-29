import type { MySubscription } from '@/api'

/**
 * 订阅到期/生效口径（#3 到期前最后 24 小时误判已到期 + #14 多条 active 排序）：
 *
 * 后端 /api/user/subscriptions 的口径（internal/biz/econ_user_subs.go）：
 * - status：end_date 仍晚于此刻 → 'active'，否则 'expired'；
 * - days_left：floor(剩余秒 / 86400)，最小 0 —— 到期前最后 24 小时
 *   status 仍是 'active'，但 days_left 已经是 0。
 * 所以前端不能拿 `days_left > 0` 当「生效中」门槛：最后 24 小时会被
 * 误判成已到期（概览、我的、团队、顶栏、详情胶囊、活动中心全站同病）。
 * 生效判定只看 status === 'active'，并用可解析的 end_date 兜底防陈旧
 * status 行误判；多条 active 时按 end_date 最新取一条（#14）。
 */

const SHANGHAI_OFFSET_MS = 8 * 60 * 60 * 1000
/** 后端 pyISO 串：上海墙钟 naive（可能带微秒），如 2026-12-30T20:09:00.123456 */
const NAIVE_END_RE = /^(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d+))?)?)?$/
const TZ_SUFFIX_RE = /(?:[zZ]|[+-]\d{2}:?\d{2})$/

/**
 * 订阅 end_date → epoch ms：
 * - 带时区后缀（Z / ±HH:MM）→ 原生 Date.parse；
 * - 无时区（后端 pyISO 上海墙钟）→ 按 Asia/Shanghai 解析，支持小数秒；
 * - 非法/空 → null（fail-closed，不抢位、不误判）。
 */
export function parseSubEndMs(raw: string | null | undefined): number | null {
  if (raw == null) return null
  const s = String(raw).trim()
  if (!s) return null
  if (TZ_SUFFIX_RE.test(s)) {
    const t = Date.parse(s)
    return Number.isFinite(t) ? t : null
  }
  const m = NAIVE_END_RE.exec(s)
  if (!m) return null
  const y = Number(m[1])
  const mo = Number(m[2])
  const d = Number(m[3])
  const h = m[4] != null ? Number(m[4]) : 0
  const mi = m[5] != null ? Number(m[5]) : 0
  const sec = m[6] != null ? Number(m[6]) : 0
  const ms = m[7] != null ? Math.floor(Number(`0.${m[7]}`) * 1000) : 0
  if (mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || sec > 59) return null
  const utcWall = Date.UTC(y, mo - 1, d, h, mi, sec, ms)
  const chk = new Date(utcWall)
  if (
    chk.getUTCFullYear() !== y ||
    chk.getUTCMonth() !== mo - 1 ||
    chk.getUTCDate() !== d ||
    chk.getUTCHours() !== h ||
    chk.getUTCMinutes() !== mi ||
    chk.getUTCSeconds() !== sec
  ) {
    return null
  }
  return utcWall - SHANGHAI_OFFSET_MS
}

export interface ActiveSubLike {
  status?: string | null
  days_left?: number | string | null
  end_date?: string | null
}

/**
 * 是否生效中（#3）：只认 status === 'active'；有可解析 end_date 时再要求
 * end_date 仍晚于 now（兜底陈旧 status 行）。end_date 缺失/非法时信后端
 * status，不因缺字段误判过期。
 * 注意：不要求 days_left > 0 —— 最后 24 小时 days_left === 0 仍生效中。
 */
export function isActiveSubscription(
  sub: ActiveSubLike | null | undefined,
  nowMs: number = Date.now(),
): boolean {
  if (!sub || sub.status !== 'active') return false
  const endMs = parseSubEndMs(sub.end_date)
  if (endMs == null) return true
  return endMs > nowMs
}

/**
 * 挑出生效中订阅（#14）：多条 active 时按 end_date 降序取最新一条
 * （end_date 非法/缺失的排后、不抢位；完全并列时保留列表里靠前的一条）。
 */
export function pickActiveSubscription<T extends ActiveSubLike>(
  subs: T[] | null | undefined,
  nowMs: number = Date.now(),
): T | null {
  if (!Array.isArray(subs)) return null
  let best: T | null = null
  let bestTs = -Infinity
  for (const s of subs) {
    if (!isActiveSubscription(s, nowMs)) continue
    const ts = parseSubEndMs(s.end_date) ?? -Infinity
    if (best === null || ts > bestTs) {
      best = s
      bestTs = ts
    }
  }
  return best
}

/**
 * 单行是否算「已过期候选」（#3）：
 * - status === 'expired' → 是；
 * - status === 'active'：days_left > 0 → 否；days_left <= 0 时再看 end_date，
 *   仍晚于 now（到期前最后 24 小时）→ 否，已过 end_date → 是，end_date 缺失/
 *   非法 → 否（信后端 status）；
 * - 其它状态（如取消）沿用旧口径：days_left <= 0 视为过期候选。
 */
function isExpiredCandidate(s: MySubscription, nowMs: number): boolean {
  if (s.status === 'expired') return true
  if (s.status === 'active') {
    if (Number(s.days_left) > 0) return false
    const endMs = parseSubEndMs(s.end_date)
    if (endMs == null) return false
    return endMs <= nowMs
  }
  return !(Number(s.days_left) > 0)
}

/**
 * 从订阅列表里挑出「最近一条已过期」记录（2026-12-21，照友站概览「已到期」态）：
 * - 已有生效中订阅时恒返回 null，生效中/临期/未开通口径不受影响；
 * - 候选口径见 isExpiredCandidate：到期前最后 24 小时（active + days_left 0 +
 *   end_date 仍未来）不入选已过期；
 * - 按 end_date 降序取最新一条（非法日期不抢位）。
 */
export function pickExpiredSubscription(
  subs: MySubscription[],
  hasActive: boolean,
  nowMs: number = Date.now(),
): MySubscription | null {
  if (hasActive) return null
  let latest: MySubscription | null = null
  let latestTs = -Infinity
  for (const s of subs) {
    if (!isExpiredCandidate(s, nowMs)) continue
    const ts = parseSubEndMs(s.end_date)
    const isNewer =
      latest === null ||
      (ts != null && (latestTs === -Infinity || ts > latestTs))
    if (isNewer) {
      latest = s
      latestTs = ts ?? -Infinity
    }
  }
  return latest
}
