// 活动中心纯计算回归（2026-12-25，跨年年卡季）：
// 倒计时、三类身份判定、新到期日、年卡每天折算、窗口边界 fail-closed。
// 口径对齐 internal/biz/econ_promo_newyear.go（step143 / PR #458）。
// 运行：cd user_frontend && node --experimental-strip-types tests/eventsPromo.test.mjs
import assert from 'node:assert'

const {
  parseServerTime,
  resolvePromo,
  countdownParts,
  daysLeftPhrase,
  derivePersona,
  extendExpiry,
  cheapestAnnualValue,
  formatShanghaiDate,
  formatShanghaiDateTime,
} = await import('../src/utils/eventsPromo.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function near(name, actual, expected, eps = 1e-9) {
  assert.ok(
    typeof actual === 'number' && Math.abs(actual - expected) <= eps,
    `${name}: ${actual} vs ${expected}`,
  )
  passed += 1
  console.log(`PASS ${name}`)
}

const HOUR = 3600 * 1000
const DAY = 24 * HOUR
/** 上海墙钟（UTC+8）拾取 epoch ms：与测试里手写的上海时间对拍 */
const sh = (y, mo, d, h = 0, mi = 0, s = 0) => Date.UTC(y, mo - 1, d, h, mi, s) - 8 * HOUR

/* ---------------- parseServerTime ---------------- */
check('上海墙钟 naive → UTC 前一日 16:00', parseServerTime('2027-01-04 00:00:00'), Date.UTC(2027, 0, 3, 16, 0, 0))
check('T 分隔同样按上海墙钟', parseServerTime('2027-01-04T00:00:00'), Date.UTC(2027, 0, 3, 16, 0, 0))
check('仅日期按上海零点', parseServerTime('2027-01-04'), Date.UTC(2027, 0, 3, 16, 0, 0))
check('到时带 Z 按 UTC', parseServerTime('2027-01-04T00:00:00Z'), Date.UTC(2027, 0, 4, 0, 0, 0))
check('带 +08:00 偏移', parseServerTime('2027-01-04T08:00:00+08:00'), Date.UTC(2027, 0, 4, 0, 0, 0))
check('分秒精度', parseServerTime('2026-12-25 09:30:15'), sh(2026, 12, 25, 9, 30, 15))
check('非法月份 fail-closed', parseServerTime('2027-13-01 00:00:00'), null)
check('2 月 30 日 fail-closed', parseServerTime('2027-02-30 00:00:00'), null)
check('25 点 fail-closed', parseServerTime('2027-01-04 25:00:00'), null)
check('乱码 fail-closed', parseServerTime('not-a-date'), null)
check('空串 fail-closed', parseServerTime(''), null)
check('null fail-closed', parseServerTime(null), null)

/* ---------------- 格式化 ---------------- */
check('上海日期串', formatShanghaiDate(sh(2027, 3, 1, 0, 0, 0)), '2027.03.01')
check('上海日期时间串', formatShanghaiDateTime(sh(2027, 1, 4, 0, 0, 0)), '2027.01.04 00:00')

/* ---------------- resolvePromo：窗口边界 fail-closed ---------------- */
const END = '2027-01-04 00:00:00'
const endMs = sh(2027, 1, 4)
const PROMO = {
  active: true,
  annual_bonus_days: 60,
  return_bonus_days: 15,
  invite_bonus_days: 7,
  end: END,
}
const off = { active: false, endMs: null, annualDays: 0, returnDays: 0, inviteDays: 0, endLabel: '' }

check('活动前/窗口内有效', resolvePromo(PROMO, sh(2026, 12, 25)), {
  active: true, endMs, annualDays: 60, returnDays: 15, inviteDays: 7, endLabel: '2027.01.04 00:00',
})
check('结束前 1 秒仍开启', resolvePromo(PROMO, endMs - 1000).active, true)
check('恰好在 end 边界即结束（fail-closed）', resolvePromo(PROMO, endMs), off)
check('越过 end 即结束', resolvePromo(PROMO, endMs + 1), off)
check('active=false 不开启', resolvePromo({ ...PROMO, active: false }, sh(2026, 12, 31)), off)
check('active 缺失不开启', resolvePromo({ ...PROMO, active: undefined }, sh(2026, 12, 31)), off)
check('active 非布尔 true 不开启（严格判定）', resolvePromo({ ...PROMO, active: 'true' }, sh(2026, 12, 31)), off)
check('promo 为空不开启', resolvePromo(null, sh(2026, 12, 31)), off)
check('undefined 不开启', resolvePromo(undefined, sh(2026, 12, 31)), off)
check('end 非法 fail-closed', resolvePromo({ ...PROMO, end: '2027-13-99 00:00:00' }, sh(2026, 12, 31)), off)
check('end 乱码 fail-closed', resolvePromo({ ...PROMO, end: 'soon' }, sh(2026, 12, 31)), off)
check('end 为空＝后端不设上界：进行中但无倒计时', resolvePromo({ ...PROMO, end: '' }, sh(2026, 12, 31)), {
  active: true, endMs: null, annualDays: 60, returnDays: 15, inviteDays: 7, endLabel: '',
})
check('天数缺失/负数/非数按 0', resolvePromo({
  active: true, end: END, annual_bonus_days: -5, return_bonus_days: 'x', invite_bonus_days: undefined,
}, sh(2026, 12, 31)), {
  active: true, endMs, annualDays: 0, returnDays: 0, inviteDays: 0, endLabel: '2027.01.04 00:00',
})

/* ---------------- 倒计时 ---------------- */
check('倒计时 3 天 0 时 0 分 1 秒', countdownParts(endMs, endMs - (3 * DAY + 1000)), {
  days: 3, hours: 0, mins: 0, secs: 1, totalSec: 3 * 86400 + 1,
})
check('倒计时拆天/时/分/秒', countdownParts(endMs, endMs - (2 * DAY + 5 * HOUR + 7 * 60000 + 9000)), {
  days: 2, hours: 5, mins: 7, secs: 9, totalSec: 2 * 86400 + 5 * 3600 + 7 * 60 + 9,
})
check('到点返回 null', countdownParts(endMs, endMs), null)
check('过点返回 null', countdownParts(endMs, endMs + 5000), null)
check('不足 1 秒返回 null', countdownParts(endMs, endMs - 999), null)
check('无结束时间返回 null', countdownParts(null, sh(2026, 12, 31)), null)
check('NaN 截止返回 null', countdownParts(Number.NaN, sh(2026, 12, 31)), null)

/* ---------------- 身份判定 ---------------- */
const NOW = sh(2026, 12, 31, 12, 0, 0)
const mkSub = (over = {}) => ({
  id: 1,
  plan_name: 'Global 家庭版',
  status: 'expired',
  days_left: 0,
  start_date: '2026-11-18 00:00:00',
  end_date: '2026-12-20 00:00:00',
  ...over,
})

// 有效会员（不临期）
{
  const p = derivePersona([mkSub({ status: 'active', days_left: 66, end_date: '2027-03-07 00:00:00' })], NOW)
  check('有效会员 kind', p.kind, 'member')
  check('有效会员不临期', p.expiringSoon, false)
  check('有效会员 returnState=member', p.returnState, 'member')
  check('有效会员 returnEligible=false', p.returnEligible, false)
  check('有效会员到期日', p.activeEndLabel, '2027.03.07')
}
// 即将到期（≤30 天）
{
  const p = derivePersona([mkSub({ status: 'active', days_left: 12, end_date: '2027-01-12 00:00:00' })], NOW)
  check('即将到期仍算会员', p.kind, 'member')
  check('30 天内到期 expiringSoon', p.expiringSoon, true)
  check('即将到期 returnState=expiring', p.returnState, 'expiring')
}
{
  const p = derivePersona([mkSub({ status: 'active', days_left: 31, end_date: '2027-01-31 00:00:00' })], NOW)
  check('31 天不算临期', p.expiringSoon, false)
}
// 有生效订阅时历史过期记录不影响身份
{
  const p = derivePersona([
    mkSub({ id: 1, status: 'expired', end_date: '2026-12-20 00:00:00' }),
    mkSub({ id: 2, status: 'active', days_left: 10, end_date: '2027-01-10 00:00:00' }),
  ], NOW)
  check('active 优先于过期记录', p.kind, 'member')
  check('active 优先：取生效订阅', p.activeSub?.id, 2)
}
// #3 到期前最后 24 小时：status=active + days_left=0 + end_date 仍未来 → 仍是有效会员
// 且归入临期（expiringSoon / returnState=expiring），不再落回普通有效会员丢掉回归礼提示
{
  const p = derivePersona([
    mkSub({ status: 'active', days_left: 0, end_date: '2026-12-31 20:00:00' }),
  ], NOW)
  check('最后 24h 仍算有效会员（不误判过期）', p.kind, 'member')
  check('最后 24h 仍取到 activeSub', p.activeSub?.status, 'active')
  check('最后 24h 到期日展示', p.activeEndLabel, '2026.12.31')
  check('最后 24h 不是回归资格', p.returnEligible, false)
  check('最后 24h（days_left=0 仍有效）归入临期', p.expiringSoon, true)
  check('最后 24h returnState=expiring', p.returnState, 'expiring')
  check('最后 24h activeDaysLeft=0', p.activeDaysLeft, 0)
}
// 临期上边界：days_left=30 仍临期、31 不算临期
{
  const p30 = derivePersona([
    mkSub({ status: 'active', days_left: 30, end_date: '2027-01-30 12:00:00' }),
  ], NOW)
  check('恰好 30 天 expiringSoon', p30.expiringSoon, true)
  check('恰好 30 天 returnState=expiring', p30.returnState, 'expiring')
}
// days_left 异常/缺失：按 end_date 与 now 的剩余天数兜底（floor 同后端口径）
{
  const pBad = derivePersona([
    mkSub({ status: 'active', days_left: 'x', end_date: '2027-02-15 00:00:00' }),
  ], NOW)
  check('days_left 非数按 end_date 兜底', pBad.activeDaysLeft, 45)
  check('days_left 非数兜底 45 天不临期', pBad.expiringSoon, false)
  check('days_left 非数兜底 returnState=member', pBad.returnState, 'member')
}
{
  const pMissing = derivePersona([
    mkSub({ status: 'active', days_left: undefined, end_date: undefined }),
  ], NOW)
  check('days_left/end_date 全缺按 0 归临期', pMissing.expiringSoon, true)
  check('days_left/end_date 全缺 activeDaysLeft=0', pMissing.activeDaysLeft, 0)
}
// 非会员 activeDaysLeft 恒为 null
{
  check('回归用户 activeDaysLeft=null', derivePersona([mkSub({ end_date: '2026-12-21 12:00:00' })], NOW).activeDaysLeft, null)
  check('新朋友 activeDaysLeft=null', derivePersona([], NOW).activeDaysLeft, null)
}
// 剩余天数文案：0 天不写「还剩 0 天」
check('剩余 0 天文案', daysLeftPhrase(0), '不足 1 天')
check('剩余 1 天文案', daysLeftPhrase(1), '还剩 1 天')
check('剩余 12 天文案', daysLeftPhrase(12), '还剩 12 天')
check('剩余 30 天文案', daysLeftPhrase(30), '还剩 30 天')
check('剩余天数空值文案', daysLeftPhrase(null), '不足 1 天')
check('剩余天数负数文案', daysLeftPhrase(-3), '不足 1 天')
check('剩余天数字符串文案', daysLeftPhrase('7'), '还剩 7 天')
// #3 陈旧 active（status=active 但 end_date 已过）不误判为会员
{
  const p = derivePersona([
    mkSub({ status: 'active', days_left: 0, end_date: '2026-12-30 12:00:00' }),
  ], NOW)
  check('陈旧 active 不算有效会员', p.kind, 'return')
  check('陈旧 active 没有 activeSub', p.activeSub, null)
}
// #14 多条 active：按 end_date 最新取（列表顺序不参与判定）
{
  const p = derivePersona([
    mkSub({ id: 41, status: 'active', days_left: 0, end_date: '2026-12-31 00:00:00' }),
    mkSub({ id: 42, status: 'active', days_left: 5, end_date: '2027-01-05 00:00:00' }),
    mkSub({ id: 43, status: 'active', days_left: 1, end_date: '2027-01-01 00:00:00' }),
  ], NOW)
  check('多条 active 取 end_date 最新', p.activeSub?.id, 42)
  check('多条 active 到期日取最新', p.activeEndLabel, '2027.01.05')
}
{
  const p = derivePersona([
    mkSub({ id: 52, status: 'active', days_left: 5, end_date: '2027-01-05 00:00:00' }),
    mkSub({ id: 51, status: 'active', days_left: 0, end_date: '2026-12-31 00:00:00' }),
  ], NOW)
  check('多条 active 倒序仍取 end_date 最新', p.activeSub?.id, 52)
}
// 回归用户：过期 10 天（30 天内）
{
  const p = derivePersona([mkSub({ end_date: '2026-12-21 12:00:00' })], NOW)
  check('过期 10 天 → 回归', p.kind, 'return')
  check('回归礼已解锁', p.returnState, 'unlocked')
  check('回归可领', p.returnEligible, true)
  check('到期日展示', p.lastEndLabel, '2026.12.21')
  check('过期天数', p.daysSinceExpiry, 10)
  check('开通过订阅', p.everSubscribed, true)
}
// 边界：恰好 30 天仍可领（后端 !lastEnd.Before(now-30d)）
{
  const p = derivePersona([mkSub({ end_date: '2026-12-01 12:00:00' })], NOW)
  check('恰好 30 天仍解锁', p.kind, 'return')
  check('恰好 30 天 unlocked', p.returnState, 'unlocked')
  check('恰好 30 天 returnEligible', p.returnEligible, true)
}
// 超过 30 天 1 秒 → 未满足条件
{
  const p = derivePersona([mkSub({ end_date: '2026-12-01 11:59:59' })], NOW)
  check('超过 30 天 → 新客口径', p.kind, 'new')
  check('超过 30 天未满足条件', p.returnState, 'ineligible')
  check('超过 30 天仍算开通过', p.everSubscribed, true)
  check('超过 30 天可领 false', p.returnEligible, false)
}
// 多条订阅：取最晚 end_date
{
  const p = derivePersona([
    mkSub({ id: 1, end_date: '2026-10-01 00:00:00' }),
    mkSub({ id: 2, end_date: '2026-12-27 00:00:00' }),
    mkSub({ id: 3, end_date: '2026-11-01 00:00:00' }),
  ], NOW)
  check('多条订阅取最晚到期', p.lastEndLabel, '2026.12.27')
  check('多条订阅仍解锁', p.returnState, 'unlocked')
}
// 从未开通
{
  const p = derivePersona([], NOW)
  check('从未开通 → 新朋友', p.kind, 'new')
  check('从未开通 returnState=ineligible', p.returnState, 'ineligible')
  check('从未开通 everSubscribed=false', p.everSubscribed, false)
  check('从未开通 lastEnd=null', p.lastEndMs, null)
  check('从未开通 daysSinceExpiry=null', p.daysSinceExpiry, null)
}
check('订阅数组为空值兜底', derivePersona(null, NOW).kind, 'new')
// 已使用（仅在调用方明确传入时）
{
  const p = derivePersona([mkSub({ end_date: '2026-12-21 12:00:00' })], NOW, { returnUsed: true })
  check('明确 returnUsed → 已使用', p.returnState, 'used')
  check('已使用 kind 仍为回归', p.kind, 'return')
}
// status=active 但 days_left<=0 按过期处理
{
  const p = derivePersona([mkSub({ status: 'active', days_left: 0, end_date: '2026-12-21 12:00:00' })], NOW)
  check('days_left<=0 不算有效会员', p.kind, 'return')
}
// 无生效订阅但 end_date 在未来（异常数据）→ 不满足回归资格
{
  const p = derivePersona([mkSub({ status: 'expired', days_left: 0, end_date: '2027-01-05 00:00:00' })], NOW)
  check('未来到期不算回归', p.kind, 'new')
  check('未来到期 returnState', p.returnState, 'ineligible')
}
// 非法 end_date 不抢位
{
  const p = derivePersona([
    mkSub({ id: 1, end_date: 'bad-date' }),
    mkSub({ id: 2, end_date: '2026-12-21 00:00:00' }),
  ], NOW)
  check('非法日期被跳过', p.lastEndLabel, '2026.12.21')
  check('非法日期不影响解锁', p.returnState, 'unlocked')
}

/* ---------------- 新到期日 ---------------- */
{
  const end = parseServerTime('2027-03-01 00:00:00')
  const plus60 = extendExpiry(end, 60)
  check('续年卡 +60 天新到期日', plus60?.label, '2027.04.30')
  check('续年卡 +60 天毫秒', plus60?.ms, end + 60 * DAY)
  // 同档续费年卡：到期日顺延 365 天 + 加赠 60 天（含 2028 闰年）
  const renewAnnual = extendExpiry(end, 365 + 60)
  check('同档续费年卡新到期日（365+60）', renewAnnual?.label, '2028.04.29')
  check('同档续费年卡毫秒', renewAnnual?.ms, end + 425 * DAY)
  check('回归 +15 天新到期日', extendExpiry(end, 15)?.label, '2027.03.16')
  check('跨年 +1 天', extendExpiry(parseServerTime('2026-12-31 00:00:00'), 1)?.label, '2027.01.01')
  check('end 缺失返回 null', extendExpiry(null, 60), null)
  check('加赠 0 天返回 null', extendExpiry(end, 0), null)
  check('加赠负数返回 null', extendExpiry(end, -3), null)
  check('加赠 NaN 返回 null', extendExpiry(end, Number.NaN), null)
}

/* ---------------- 年卡折算每天 ---------------- */
{
  const plans = [
    { id: 1, name: 'Global 国际版', price: 1.2, duration_days: 30, monthly_price: 1.2, base_months: 1, purchase_enabled: true },
    { id: 2, name: 'Global 家庭版', price: 3.6, duration_days: 30, monthly_price: 3.6, base_months: 1, purchase_enabled: true },
    { id: 3, name: '停售特价', price: 0.5, duration_days: 30, monthly_price: 0.5, base_months: 1, purchase_enabled: false },
  ]
  const v = cheapestAnnualValue(plans, 60)
  check('取可购最低档', v?.name, 'Global 国际版')
  near('年卡价格 = 月价 × 11', v?.annualPrice, 13.2, 1e-9)
  check('年卡总天数 = 365 + 60', v?.totalDays, 425)
  near('每天折合价', v?.perDay, 13.2 / 425, 1e-9)
  check('每天展示价', v?.perDayText, '$0.03')

  const family = cheapestAnnualValue([plans[1]], 60)
  check('家庭版每天展示价', family?.perDayText, '$0.09')
  check('家庭版年卡价', family?.annualPrice, 39.6)

  const derived = cheapestAnnualValue([
    { id: 9, name: '无月价套餐', price: 24, duration_days: 30, base_months: 2, purchase_enabled: true },
  ], 60)
  check('缺 monthly_price 用 price ÷ base_months', derived?.annualPrice, 132)

  check('无加赠时总天数 365', cheapestAnnualValue([plans[0]], 0)?.totalDays, 365)
  check('无合法价格返回 null', cheapestAnnualValue([], 60), null)
  check('全是停售返回 null', cheapestAnnualValue([plans[2]], 60), null)
  check('plan 非数组返回 null', cheapestAnnualValue(null, 60), null)
  check('价格非法返回 null', cheapestAnnualValue([{ id: 1, name: 'x', monthly_price: 0 }], 60), null)
  check('极小每天价保留四位', cheapestAnnualValue([
    { id: 1, name: '超低价', monthly_price: 0.1 },
  ], 60)?.perDayText, '$0.0026')
}

console.log(`\n全部通过：${passed} 项`)
