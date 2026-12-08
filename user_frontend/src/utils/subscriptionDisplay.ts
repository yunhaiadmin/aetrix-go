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
 * 移动端卡片规格行（友站对照，桌面端对照表不动）：
 * - 流量行：有子账号（sub_account_limit > 0）的套餐补 " 共享"（家庭版）；
 *   流量缺失 "—" 时不补；
 * - 子账号行：compareRows 里声明 0 的套餐显示 "无"，移动端改为 "—"（友站同款）。
 */
export function mobileSpecValue(
  label: string,
  cell: string,
  subAccountLimit: number | null | undefined,
): string {
  if (
    label === '流量' &&
    cell !== '—' &&
    subAccountLimit != null &&
    subAccountLimit > 0
  ) {
    return `${cell} 共享`
  }
  if (label === '子账号' && cell === '无') return '—'
  return cell
}
