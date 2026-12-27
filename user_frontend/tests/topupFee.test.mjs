// 充值手续费分渠道 + 小数费率纯计算回归（2026-12-27）。
// 口径对齐 internal/biz/econ_fee.go 与 computeTopupBp。
// 运行：cd user_frontend && node --experimental-strip-types tests/topupFee.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const {
  formatFeeBpPct,
  resolveTopupFeeBp,
  calcTopupCnyFen,
  formatFenText,
  pow10,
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

/* ---------------- pow10：BigInt 纯整数幂（不用 `**`） ---------------- */
// 2026-12-28 事故：`10n ** BigInt(n)` 在 build.target='es2015' 下被 esbuild
// 降级成 Math.pow(BigInt(10), ...) → 运行时报 TypeError，充值弹窗渲染崩溃。
check('pow10(0) = 1n', pow10(0), 1n)
check('pow10(1) = 10n', pow10(1), 10n)
check('pow10(2) = 100n', pow10(2), 100n)
check('pow10(3) = 1000n', pow10(3), 1000n)
check('pow10(6) = 1000000n', pow10(6), 1000000n)
check('pow10(19) = 10^19n', pow10(19), 10000000000000000000n)
// 汇率小数位数覆盖：0 位（整数汇率）、1 位、2 位、6 位，5% 与 5.5% 场景
check('0 位小数 @7 5% = 73.50', formatFenText(calcTopupCnyFen(1000, '7', 500)), '73.50')
check('0 位小数 @7 5.5% = 73.85', formatFenText(calcTopupCnyFen(1000, '7', 550)), '73.85')
check('1 位小数 @7.2 5% = 75.60', formatFenText(calcTopupCnyFen(1000, '7.2', 500)), '75.60')
check('1 位小数 @7.2 5.5% = 75.96', formatFenText(calcTopupCnyFen(1000, '7.2', 550)), '75.96')
check('2 位小数 @7.25 5% = 76.13', formatFenText(calcTopupCnyFen(1000, '7.25', 500)), '76.13')
check('2 位小数 @7.25 5.5% = 76.49', formatFenText(calcTopupCnyFen(1000, '7.25', 550)), '76.49')
check('6 位小数 @6.804012 5% = 71.44', formatFenText(calcTopupCnyFen(1000, '6.804012', 500)), '71.44')
check('6 位小数 @6.804012 5.5% = 71.78', formatFenText(calcTopupCnyFen(1000, '6.804012', 550)), '71.78')

/* ---------------- 源码守卫：不许对 BigInt 使用 `**` ---------------- */
const feeSrc = readFileSync(new URL('../src/utils/topupFee.ts', import.meta.url), 'utf8')
const feeCode = feeSrc.replace(/\/\*[\s\S]*?\*\//g, '').replace(/\/\/.*$/gm, '')
assert.ok(
  !feeCode.includes('**'),
  'topupFee.ts 不许使用 `**` 幂运算符：esbuild 在 es2015 目标下会把它降级成 Math.pow，BigInt 直接崩',
)
passed += 1
console.log('PASS topupFee.ts 源码不含 `**` 幂运算符')

/* ---------------- formatFenText ---------------- */
check('fen 1134 → 11.34', formatFenText(1134), '11.34')
check('fen 100 → 1.00', formatFenText(100), '1.00')
check('fen 5 → 0.05', formatFenText(5), '0.05')
check('fen 0 → 0.00', formatFenText(0), '0.00')

console.log(`\n${passed} checks passed`)
