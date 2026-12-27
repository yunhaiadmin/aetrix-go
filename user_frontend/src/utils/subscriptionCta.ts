/**
 * 会员主按钮文案判定（2026-12-27 用户亲抓的文案 bug）：
 * 概览页会员卡明明写着「未开通」，卡片下方主按钮却写死成「续费订阅」。
 *
 * 口径（按真实会员状态区分）：
 * - 未开通（从未订阅 / 无任何订阅记录）→ 「立即开通」；
 * - 已开通（生效中）/ 已过期（确有订阅历史）→ 「续费订阅」。
 *
 * 纯函数（不摸 DOM / store），供概览页与访问门禁页共用，node 单测直接 import。
 */
export type PlanPrimaryCta = '立即开通' | '续费订阅'

export interface PlanCtaInput {
  /** 有生效中的订阅 */
  active: boolean
  /** 有已到期订阅（且当前无生效订阅） */
  expired: boolean
  /** 有任意历史订阅记录（含已取消/已结束） */
  hasHistory: boolean
}

export function primaryPlanCta(input: PlanCtaInput): PlanPrimaryCta {
  if (input.active || input.expired || input.hasHistory) return '续费订阅'
  return '立即开通'
}
