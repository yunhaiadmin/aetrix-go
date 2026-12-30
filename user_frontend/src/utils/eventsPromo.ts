/**
 * 跨年活动中心纯计算（不摸 DOM、不碰后端，供活动页 / 入口胶囊 / node 单测共用）。
 *
 * 口径逐条对齐后端 internal/biz/econ_promo_newyear.go（step143 / PR #458）：
 * - 活动总闸：后端 /api/user/economy/payment/plans 下发 promo.active，前端只认
 *   `active === true`；窗口外 / 开关关闭 / 字段缺失一律按「未开启」处理（fail-closed）。
 * - 结束时间 promo.end 是上海墙钟无时区字符串（后端 parseBonusTime 按上海时间
 *   与 shanghaiNowNaive 比较），前端同样按 Asia/Shanghai（UTC+8）解析；给了结束
 *   时间但解析不合法，按未开启处理；到点（now >= end）立即视为已结束。
 *   end 为空串＝后端不设上界，此时 active 为真即视为进行中（只是没有倒计时）。
 * - 年卡（12 个月档，grantDays >= 365）额外 +annual；回归（无有效订阅、最近一次
 *   到期在 30 天内，且活动期未用过回归赠送）续费任意档额外 +return；两者不叠加
 *   取高；邀请双方各 +invite。
 * - 回归资格只看得到用户侧接口（我的订阅）：后端「活动期是否已用过回归礼」
 *   （订单 promo_source='return'）没有下发到用户端。界面因此不臆测「已使用」——
 *   只有调用方明确传入 returnUsed: true（例如未来接口下发）才标已使用。
 */

import { pickActiveSubscription } from './subscriptionExpired.ts'

export interface PromoInfoLike {
  active?: boolean
  annual_bonus_days?: number
  return_bonus_days?: number
  invite_bonus_days?: number
  end?: string
}

export interface ResolvedPromo {
  /** 活动此刻是否真实进行中（false 时页面切换为常驻福利中心） */
  active: boolean
  /** 结束时刻（epoch ms）；无上界时为 null */
  endMs: number | null
  annualDays: number
  returnDays: number
  inviteDays: number
  /** 结束时间展示串（上海时间 YYYY.MM.DD HH:mm）；无上界为空串 */
  endLabel: string
}

export interface CountdownParts {
  days: number
  hours: number
  mins: number
  secs: number
  totalSec: number
}

export interface SubLike {
  id?: number
  status: string
  days_left: number
  start_date?: string | null
  end_date?: string | null
  plan_name?: string
  realm_id?: number | null
}

export type PersonaKind = 'member' | 'return' | 'new'

/**
 * 回归续费礼卡片状态：
 * - unlocked  已解锁（无有效订阅，最近一次到期在 30 天内，可用）
 * - used      已使用（只在调用方明确传入 returnUsed 时出现）
 * - expiring  即将到期（有效会员，days_left ≤ 30，含最后 24 小时 days_left=0：
 *             到期后 30 天内续费可解锁回归礼）
 * - member    有效会员（年卡礼 +60 天更优；回归礼不叠加）
 * - ineligible 未满足条件（从未开通，或最后一次到期已超过 30 天）
 */
export type ReturnGiftState = 'unlocked' | 'used' | 'expiring' | 'member' | 'ineligible'

export interface PersonaResult {
  kind: PersonaKind
  /** 生效中的订阅（与 stores/subscription.ts 的 activeSub 同口径） */
  activeSub: SubLike | null
  activeEndMs: number | null
  activeEndLabel: string
  /** 有效会员且 30 天内到期（含到期前最后 24 小时 days_left=0） */
  expiringSoon: boolean
  /** 生效中订阅的剩余天数（后端 days_left 向下取整，缺失时按 end_date 兜底；
   *  非会员为 null）。最后 24 小时为 0，展示统一走 daysLeftPhrase。 */
  activeDaysLeft: number | null
  /** 是否开通过订阅（有任意历史订阅记录） */
  everSubscribed: boolean
  /** 最近一次到期时刻（所有订阅里最晚的 end_date） */
  lastEndMs: number | null
  lastEndLabel: string
  /** 最近一次到期距今多少天（已过期时非负；未过期/无记录为 null） */
  daysSinceExpiry: number | null
  returnState: ReturnGiftState
  /** 是否从「无有效订阅且 30 天内到期」这一后端资格口径判定为可领回归礼 */
  returnEligible: boolean
}

export interface PlanLike {
  id?: number
  name?: string
  price?: number
  duration_days?: number
  monthly_price?: number
  base_months?: number
  purchase_enabled?: boolean
}

export interface AnnualPlanValue {
  id: number
  name: string
  /** 12 个月年付总价（月价 × 11，与 SubscriptionPlansView listPriceFor 同口径） */
  annualPrice: number
  /** 年卡总天数（365 + 活动加赠天数） */
  totalDays: number
  /** 每天折合价（annualPrice / totalDays） */
  perDay: number
  /** 展示用每天价（如 `$0.03`） */
  perDayText: string
}

const SHANGHAI_OFFSET_MS = 8 * 60 * 60 * 1000
const DAY_MS = 24 * 60 * 60 * 1000
/** 回归资格窗口：到期后 30 天内（后端 now.AddDate(0, 0, -30)） */
export const RETURN_WINDOW_DAYS = 30

function normDays(v: unknown): number {
  const n = typeof v === 'number' ? v : Number(v)
  if (!Number.isFinite(n) || n <= 0) return 0
  return Math.floor(n)
}

function pad2(n: number): string {
  return String(n).padStart(2, '0')
}

const NAIVE_RE = /^(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{2}):(\d{2})(?::(\d{2}))?)?$/
const TZ_SUFFIX_RE = /(?:[zZ]|[+-]\d{2}:?\d{2})$/

/**
 * 解析后端时间串为 epoch ms：
 * - 带时区后缀（Z / ±HH:MM）→ 原生 Date.parse；
 * - 无时区（"2026-12-25 00:00:00" / "2026-12-25T00:00" / "2026-12-25"）→ 按上海墙钟；
 * - 非法日期（2 月 31 日、13 月等）→ null（fail-closed）。
 */
export function parseServerTime(raw: string | null | undefined): number | null {
  if (raw == null) return null
  const s = String(raw).trim()
  if (!s) return null
  if (TZ_SUFFIX_RE.test(s)) {
    const t = Date.parse(s)
    return Number.isFinite(t) ? t : null
  }
  const m = NAIVE_RE.exec(s)
  if (!m) return null
  const y = Number(m[1])
  const mo = Number(m[2])
  const d = Number(m[3])
  const h = m[4] != null ? Number(m[4]) : 0
  const mi = m[5] != null ? Number(m[5]) : 0
  const sec = m[6] != null ? Number(m[6]) : 0
  if (mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || sec > 59) return null
  const utcWall = Date.UTC(y, mo - 1, d, h, mi, sec)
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

/** 上海墙钟的日期串：YYYY.MM.DD */
export function formatShanghaiDate(ms: number): string {
  const d = new Date(ms + SHANGHAI_OFFSET_MS)
  return `${d.getUTCFullYear()}.${pad2(d.getUTCMonth() + 1)}.${pad2(d.getUTCDate())}`
}

/** 上海墙钟的日期时间串：YYYY.MM.DD HH:mm */
export function formatShanghaiDateTime(ms: number): string {
  const d = new Date(ms + SHANGHAI_OFFSET_MS)
  return `${formatShanghaiDate(ms)} ${pad2(d.getUTCHours())}:${pad2(d.getUTCMinutes())}`
}

/**
 * 解析后端 promo 对象，得到「此刻是否真正进行中」与各项天数。
 * 任何窗口字段异常都 fail-closed 为未开启，绝不展示过期倒计时或假活动。
 */
export function resolvePromo(promo: PromoInfoLike | null | undefined, nowMs: number): ResolvedPromo {
  const off: ResolvedPromo = {
    active: false,
    endMs: null,
    annualDays: 0,
    returnDays: 0,
    inviteDays: 0,
    endLabel: '',
  }
  if (!promo || promo.active !== true) return off
  const annualDays = normDays(promo.annual_bonus_days)
  const returnDays = normDays(promo.return_bonus_days)
  const inviteDays = normDays(promo.invite_bonus_days)
  const endRaw = promo.end == null ? '' : String(promo.end).trim()
  let endMs: number | null = null
  if (endRaw !== '') {
    const parsed = parseServerTime(endRaw)
    if (parsed == null) return off // 结束时间给了但非法：fail-closed
    if (!(nowMs < parsed)) return off // 到点（含恰好等于 end）即已结束
    endMs = parsed
  }
  return {
    active: true,
    endMs,
    annualDays,
    returnDays,
    inviteDays,
    endLabel: endMs != null ? formatShanghaiDateTime(endMs) : '',
  }
}

/** 倒计时：已到点 / 无结束时间返回 null（界面不渲染倒计时）。 */
export function countdownParts(endMs: number | null | undefined, nowMs: number): CountdownParts | null {
  if (endMs == null || !Number.isFinite(endMs) || !Number.isFinite(nowMs)) return null
  const totalSec = Math.floor((endMs - nowMs) / 1000)
  if (totalSec <= 0) return null
  const days = Math.floor(totalSec / 86400)
  const hours = Math.floor((totalSec % 86400) / 3600)
  const mins = Math.floor((totalSec % 3600) / 60)
  const secs = totalSec % 60
  return { days, hours, mins, secs, totalSec }
}

/**
 * 剩余天数自然文案（全站最后 24h 口径）：days_left 是后端 floor 值，
 * 到期前最后 24 小时为 0，不能写成「还剩 0 天」——统一说「不足 1 天」；
 * 其余为正整数时输出「还剩 N 天」。
 */
export function daysLeftPhrase(daysLeft: number | string | null | undefined): string {
  const n = Number(daysLeft)
  if (!Number.isFinite(n) || n <= 0) return '不足 1 天'
  return `还剩 ${Math.floor(n)} 天`
}

/**
 * 用户身份判定（三类：有效会员 / 30 天内到期回归 / 新朋友），与后端 promoReturnState 同口径：
 * - 有效会员：status === 'active' 且 end_date 仍未来（最后 24 小时 days_left=0
 *   仍算会员；多条 active 按 end_date 最新取，口径见 utils/subscriptionExpired）；
 * - 回归可领：无有效订阅，所有订阅里最晚的 end_date 不晚于现在、且不早于 30 天前；
 * - 其余归为新朋友（含从未开通与过期超过 30 天，用 everSubscribed 区分文案）。
 */
export function derivePersona(
  subs: SubLike[] | null | undefined,
  nowMs: number,
  opts?: { returnUsed?: boolean },
): PersonaResult {
  const list = Array.isArray(subs) ? subs : []
  // #3：不再用 days_left > 0 当生效门槛（最后 24 小时后端 floor 成 0 会误判过期）；
  // #14：多条 active 按 end_date 最新取（陈旧 active 行由 end_date 兜底排除）。
  const activeSub = pickActiveSubscription(list, nowMs)
  const everSubscribed = list.length > 0

  let lastEndMs: number | null = null
  for (const s of list) {
    if (!s) continue
    const ms = parseServerTime(s.end_date)
    if (ms == null) continue
    if (lastEndMs == null || ms > lastEndMs) lastEndMs = ms
  }
  const lastEndLabel = lastEndMs != null ? formatShanghaiDate(lastEndMs) : ''
  const daysSinceExpiry =
    lastEndMs != null && lastEndMs <= nowMs
      ? Math.floor((nowMs - lastEndMs) / DAY_MS)
      : null

  if (activeSub) {
    const activeEndMs = parseServerTime(activeSub.end_date)
    // 后端 days_left = floor(剩余秒/86400) 且最小 0：到期前最后 24 小时
    // status 仍是 'active' 但 days_left=0（仍属有效会员），这里与全站
    // 「不足 1 天到期」口径一致归入临期，不能落回普通有效会员丢掉回归礼提示。
    const rawDaysLeft = Number(activeSub.days_left)
    const daysLeft =
      activeSub.days_left != null && Number.isFinite(rawDaysLeft)
        ? Math.max(0, Math.floor(rawDaysLeft))
        : activeEndMs != null
          ? Math.max(0, Math.floor((activeEndMs - nowMs) / DAY_MS))
          : 0
    const expiringSoon = daysLeft <= RETURN_WINDOW_DAYS
    return {
      kind: 'member',
      activeSub,
      activeEndMs,
      activeEndLabel: activeEndMs != null ? formatShanghaiDate(activeEndMs) : '',
      expiringSoon,
      activeDaysLeft: daysLeft,
      everSubscribed: true,
      lastEndMs,
      lastEndLabel,
      daysSinceExpiry: null,
      returnState: expiringSoon ? 'expiring' : 'member',
      returnEligible: false,
    }
  }

  const windowStart = nowMs - RETURN_WINDOW_DAYS * DAY_MS
  const returnEligible =
    lastEndMs != null && lastEndMs <= nowMs && lastEndMs >= windowStart

  if (returnEligible) {
    return {
      kind: 'return',
      activeSub: null,
      activeEndMs: null,
      activeEndLabel: '',
      expiringSoon: false,
      activeDaysLeft: null,
      everSubscribed: true,
      lastEndMs,
      lastEndLabel,
      daysSinceExpiry,
      returnState: opts?.returnUsed === true ? 'used' : 'unlocked',
      returnEligible: true,
    }
  }

  return {
    kind: 'new',
    activeSub: null,
    activeEndMs: null,
    activeEndLabel: '',
    expiringSoon: false,
    activeDaysLeft: null,
    everSubscribed,
    lastEndMs,
    lastEndLabel,
    daysSinceExpiry,
    returnState: 'ineligible',
    returnEligible: false,
  }
}

/** 有效会员续/升年卡后的新到期日（end_date + 加赠天数，按上海墙钟展示 YYYY.MM.DD）。 */
export function extendExpiry(
  endMs: number | null | undefined,
  bonusDays: number,
): { ms: number; label: string } | null {
  if (endMs == null || !Number.isFinite(endMs)) return null
  const bonus = normDays(bonusDays)
  if (bonus <= 0) return null
  const ms = endMs + bonus * DAY_MS
  return { ms, label: formatShanghaiDate(ms) }
}

function monthlyPriceOf(plan: PlanLike): number | null {
  const mp = plan.monthly_price
  if (typeof mp === 'number' && Number.isFinite(mp) && mp > 0) return mp
  const price = typeof plan.price === 'number' && Number.isFinite(plan.price) ? plan.price : NaN
  if (!(price > 0)) return null
  let base = typeof plan.base_months === 'number' && plan.base_months > 0 ? plan.base_months : 0
  if (!base) {
    const dur = typeof plan.duration_days === 'number' && plan.duration_days > 0 ? plan.duration_days : 0
    base = dur ? Math.max(1, Math.round((dur * 12) / 365)) : 1
  }
  return Math.round((price / base) * 100) / 100
}

function perDayTextOf(perDay: number): string {
  if (!(perDay > 0)) return ''
  if (perDay >= 0.1) return `$${perDay.toFixed(2)}`
  // 0.03 级低价：保留两位；更小（< $0.005/天）保留四位，避免显示成 $0.00
  if (perDay >= 0.005) return `$${perDay.toFixed(2)}`
  return `$${perDay.toFixed(4)}`
}

/**
 * 年卡折算每天：取所有可购套餐里「年付价（月价 × 11）÷（365 + 年卡加赠天数）」最低的一档。
 * 读不到任何合法价格时返回 null（页面回落展示总天数/加赠天数，绝不编造价格）。
 */
export function cheapestAnnualValue(
  plans: PlanLike[] | null | undefined,
  annualDays: number,
): AnnualPlanValue | null {
  if (!Array.isArray(plans)) return null
  const bonus = normDays(annualDays)
  const totalDays = 365 + bonus
  let best: AnnualPlanValue | null = null
  for (const p of plans) {
    if (!p || p.purchase_enabled === false) continue
    const monthly = monthlyPriceOf(p)
    if (monthly == null) continue
    const annualPrice = Math.round(monthly * 11 * 100) / 100
    if (!(annualPrice > 0)) continue
    const perDay = annualPrice / totalDays
    if (!best || perDay < best.perDay) {
      best = {
        id: typeof p.id === 'number' ? p.id : 0,
        name: p.name || '年卡',
        annualPrice,
        totalDays,
        perDay,
        perDayText: perDayTextOf(perDay),
      }
    }
  }
  return best
}
