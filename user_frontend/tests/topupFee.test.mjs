// 充值手续费分渠道 + 小数费率纯计算回归（2026-12-27）。
// 口径对齐 internal/biz/econ_fee.go 与 computeTopupBp。
// 运行：cd user_frontend && node --experimental-strip-types tests/topupFee.test.mjs
import assert from 'node:assert'

const {
  formatFeeBpPct,
  resolveTopupFeeBp,
  calcTopupCnyFen,
  formatFenText,
} = await import('../src/utils/topupFee.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------------- formatFeeBpPct：无浮点毛刺 ---------------- */
check('format 500 → 5', formatFeeBpPct(500), '5')
check('format 550 → 5.5', formatFeeBpPct(550), '5.5')
check('format 575 → 5.75', formatFeeBpPct(575), '5.75')
check('format 0 → 0', formatFeeBpPct(0), '0')
check('format 1 → 0.01', formatFeeBpPct(1), '0.01')
check('format 10 → 0.1', formatFeeBpPct(10), '0.1')
check('format 9999 → 99.99', formatFeeBpPct(9999), '99.99')
check('format 10000 → 100', formatFeeBpPct(10000), '100')

/* ---------------- resolveTopupFeeBp：分渠道 + 回退 ---------------- */
const info = {
  fee_rate: 3,
  fee_rates: { alipay: 5, wxpay: 5.5, qqpay: 0, 'usdt.tron': 0 },
  fee_bps: { alipay: 500, wxpay: 550, qqpay: 0, 'usdt.tron': 0 },
}
check('alipay uses channel bp', resolveTopupFeeBp(info, 'alipay', false), 500)
check('wxpay uses decimal bp', resolveTopupFeeBp(info, 'wxpay', false), 550)
check('qqpay explicit 0 stays 0', resolveTopupFeeBp(info, 'qqpay', false), 0)
check('crypto always 0', resolveTopupFeeBp(info, 'usdt.tron', true), 0)
check('unknown method falls back to legacy fee_rate', resolveTopupFeeBp(info, 'other', false), 300)
check('legacy backend without fee_bps uses fee_rates', resolveTopupFeeBp(
  { fee_rate: 3, fee_rates: { wxpay: 5.5 } }, 'wxpay', false), 550)
check('legacy backend without fee_rates uses fee_rate', resolveTopupFeeBp(
  { fee_rate: 3 }, 'alipay', false), 300)
check('null info → 0', resolveTopupFeeBp(null, 'alipay', false), 0)
check('fractional legacy fee_rate 3.75', resolveTopupFeeBp(
  { fee_rate: 3.75 }, 'alipay', false), 375)

/* ---------------- calcTopupCnyFen：与后端 big.Rat 同口径 ---------------- */
// $10 = 1000 美分，汇率 7.2 → 72.00 元基数
check('5% @7.2 = 75.60', formatFenText(calcTopupCnyFen(1000, '7.2', 500)), '75.60')
check('5.5% @7.2 = 75.96', formatFenText(calcTopupCnyFen(1000, '7.2', 550)), '75.96')
check('5.75% @7.2 = 76.14', formatFenText(calcTopupCnyFen(1000, '7.2', 575)), '76.14')
check('0% @7.2 = 72.00', formatFenText(calcTopupCnyFen(1000, '7.2', 0)), '72.00')
check('5.55% @7.2 = 76.00', formatFenText(calcTopupCnyFen(1000, '7.2', 555)), '76.00')
// 取整边界：ROUND_HALF_UP
check('10 fen × 1 × 1.05 = 10.5 → 11', calcTopupCnyFen(10, '1', 500), 11)
check('10 fen × 1 × 1.0499 = 10.499 → 10', calcTopupCnyFen(10, '1', 499), 10)
check('105 fen × 7.2 × 1.055 = 797.58 → 798', calcTopupCnyFen(105, '7.2', 550), 798)
// 生产口径：生效汇率 7.344（7.2 × 缓冲 1.02）
check('5% @7.344 = 77.11', formatFenText(calcTopupCnyFen(1000, '7.344', 500)), '77.11')
check('5.5% @7.344 = 77.48', formatFenText(calcTopupCnyFen(1000, '7.344', 550)), '77.48')
check('5.75% @7.344 = 77.66', formatFenText(calcTopupCnyFen(1000, '7.344', 575)), '77.66')
// 六位小数汇率不丢精度（Number 浮点易出毛刺，BigInt 有理数精确）
check('长小数汇率 6.804012', formatFenText(calcTopupCnyFen(1000, '6.804012', 550)), '71.78')
// 非法输入
check('null rate → null', calcTopupCnyFen(1000, null, 500), null)
check('empty rate → null', calcTopupCnyFen(1000, '', 500), null)
check('zero rate → null', calcTopupCnyFen(1000, '0', 500), null)
check('bad rate → null', calcTopupCnyFen(1000, 'abc', 500), null)
check('negative usd → null', calcTopupCnyFen(-1, '7.2', 500), null)
check('non-integer usd → null', calcTopupCnyFen(10.5, '7.2', 500), null)

/* ---------------- formatFenText ---------------- */
check('fen 1134 → 11.34', formatFenText(1134), '11.34')
check('fen 100 → 1.00', formatFenText(100), '1.00')
check('fen 5 → 0.05', formatFenText(5), '0.05')
check('fen 0 → 0.00', formatFenText(0), '0.00')

console.log(`\n${passed} checks passed`)
