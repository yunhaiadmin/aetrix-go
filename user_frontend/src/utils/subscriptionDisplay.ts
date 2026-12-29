/**
 * 订阅页移动端展示小工具（2026-12-08 移动端全量 pass 第一批 P3）：
 * 纯函数，不摸 DOM、不碰后端，供 SubscriptionPlansView 与 node 回归用。
 * 桌面端一律不受影响——这些函数只在移动端才渲染的卡片/吸底栏里调用。
 */

/** 去尾零价：1.2 → "1.2"、13.2 → "13.2"、10 → "10"（友站 "USD 1.2" 写法） */
export function trimPrice(n: number | null | undefined): string {
  if (n == null || !Number.isFinite(n)) return '–'
  if (Number.isInteger(n)) return String(n)
  return String(parseFloat(n.toFixed(2)))
}

/**
 * 吸底栏人民币换算行：usd 为应付美元总价，rateText 为钱包接口下发的
 * 生效汇率 topup.usd2cny（市场价 × (1+缓冲%)，见 internal/biz/econ.go
 * topupEffectiveRate；主源 Frankfurter、备源 open.er-api.com、再备缓存价）。
 * 汇率缺失/非法/≤0 或金额缺失时返回 ''，调用方整行不渲染、不编数。
 */
export function usdToCnyText(
  usd: number | null | undefined,
  rateText: string | null | undefined,
): string {
  if (usd == null || !Number.isFinite(usd)) return ''
  if (rateText == null) return ''
  const rate = Number(rateText)
  if (!Number.isFinite(rate) || rate <= 0) return ''
  const cents = Math.round(usd * rate * 100) / 100
  return `约合 ¥${cents.toFixed(2)}`
}

/**
 * 移动端卡片规格行（友站对照，2026-12-30 行口径改月流量/适用人数）：
 * - 月流量行：有子账号（sub_account_limit > 0）的套餐补 " · 共享"
 *   （家庭版，照友站「1.465 TB / 月 · 共享」形态）；缺失 "—" 时不补。
 */
/**
 * 套餐显示名随线路切换（2026-12-30 用户拍板）：同一订阅两条线路
 * 都能用、套餐本体不变，但切到「国内直连」时再叫「Global 国际版」
 * 自相矛盾——国内下改叫「移动直连版 / 移动家庭版」，国际线路下
 * 保持原名。能力化口径：按线路大类映射、档位按子账号权益推导
 * （sub_account_limit > 0 = 家庭档，与套餐卡徽标同一判据），
 * 不硬编码套餐 ID；权益缺失时回退看原名是否含「家庭」；
 * 未知线路大类一律原名，不虚构叫法。下单/计价仍用套餐本体，
 * 本函数只管展示。
 */
export function planDisplayName(
  name: string,
  lineGroup: string | null | undefined,
  subAccountLimit: number | string | null | undefined,
): string {
  if (lineGroup !== '国内直连') return name
  const limit = subAccountLimit == null ? null : Number(subAccountLimit)
  const family =
    limit != null && Number.isFinite(limit) ? limit > 0 : name.includes('家庭')
  return family ? '移动家庭版' : '移动直连版'
}

export function mobileSpecValue(
  label: string,
  cell: string,
  subAccountLimit: number | null | undefined,
): string {
  if (
    label === '月流量' &&
    cell !== '—' &&
    subAccountLimit != null &&
    subAccountLimit > 0
  ) {
    return `${cell} · 共享`
  }
  return cell
}
