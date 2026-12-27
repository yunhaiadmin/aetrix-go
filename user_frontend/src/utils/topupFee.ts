/**
 * 充值手续费纯计算/格式化（2026-12-27 分渠道 + 小数费率）。
 *
 * 与后端 internal/biz/econ_fee.go / computeTopupBp 同口径：
 *   - 费率一律换算成整数基点 bp（1bp = 0.01%，5% = 500、5.5% = 550、
 *     5.75% = 575），展示文本由整数拆分生成，不出现 5.500000001% 这类
 *     浮点毛刺；
 *   - 应付金额 = 美元美分 × 生效汇率 ×（10000 + bp）/ 10000，
 *     ROUND_HALF_UP 取整到分；用 BigInt 有理数精确计算，与后端
 *     big.Rat 结果逐分一致（例如 10 美分 × 1 × 1.05 = 10.5 → 11 分）；
 *   - 费率来源：优先 info.fee_bps[method]，其次 info.fee_rates[method]，
 *     最后回退旧字段 info.fee_rate（旧后端兼容）；数字货币恒 0。
 */

export interface TopupFeeInfo {
  /** 旧版单一全局费率（兼容字段） */
  fee_rate?: number | string | null
  /** 按支付方式（payment_method）的百分比数字，如 { alipay: 5, wxpay: 5.5 } */
  fee_rates?: Record<string, number> | null
  /** 按支付方式的整数基点，如 { alipay: 500, wxpay: 550 } */
  fee_bps?: Record<string, number> | null
}

/** 基点 → 百分比展示文本：500→"5"、550→"5.5"、575→"5.75"、1→"0.01" */
export function formatFeeBpPct(bp: number): string {
  const n = Number.isFinite(bp) && bp > 0 ? Math.round(bp) : 0
  const whole = Math.floor(n / 100)
  const frac = n % 100
  if (frac === 0) return String(whole)
  if (frac % 10 === 0) return `${whole}.${frac / 10}`
  return `${whole}.${String(frac).padStart(2, '0')}`
}

/** 当前选中支付方式适用的手续费基点（整数）；数字货币恒 0 */
export function resolveTopupFeeBp(
  info: TopupFeeInfo | null | undefined,
  method: string,
  isCrypto: boolean,
): number {
  if (!info) return 0
  if (isCrypto) return 0
  const has = (o: Record<string, unknown> | null | undefined): o is Record<string, unknown> =>
    !!o && Object.prototype.hasOwnProperty.call(o, method)
  const bps = info.fee_bps
  if (has(bps)) {
    const v = Number(bps[method])
    if (Number.isFinite(v) && v >= 0) return Math.round(v)
  }
  const rates = info.fee_rates
  if (has(rates)) {
    const v = Number(rates[method])
    if (Number.isFinite(v) && v >= 0) return Math.round(v * 100)
  }
  const legacy = Number(info.fee_rate)
  if (Number.isFinite(legacy) && legacy > 0) return Math.round(legacy * 100)
  return 0
}

/**
 * 10 的 n 次幂（BigInt 纯整数循环）。
 *
 * 不用 `10n ** BigInt(n)`：vite.config.ts 的 build.target 为 'es2015'，esbuild
 * 会把 BigInt 的 `**` 错误降级为 `Math.pow(10n, n)`，生产构建一运行就抛
 * `TypeError: Cannot convert a BigInt value to a number`（2026-12-28 充值弹窗
 * 崩溃事故）。循环乘法任何 target 下都原样保留。
 */
export function pow10(n: number): bigint {
  let r = 1n
  for (let i = 0; i < n; i++) r *= 10n
  return r
}

/**
 * 应付人民币（分）：usdFen × rateText × (10000 + feeBp) / 10000，
 * ROUND_HALF_UP。汇率/金额非法返回 null。全程 BigInt 精确有理数。
 */
export function calcTopupCnyFen(
  usdFen: number,
  rateText: string | null | undefined,
  feeBp: number,
): number | null {
  if (!Number.isFinite(usdFen) || !Number.isInteger(usdFen) || usdFen < 0) return null
  if (rateText === null || rateText === undefined) return null
  const m = /^(\d+)(?:\.(\d+))?$/.exec(String(rateText).trim())
  if (!m) return null
  const frac = m[2] ?? ''
  const rateNum = BigInt(m[1] + frac)
  if (rateNum <= 0n) return null
  const rateDen = pow10(frac.length)
  const bp = BigInt(Number.isFinite(feeBp) && feeBp > 0 ? Math.round(feeBp) : 0)
  const num = BigInt(usdFen) * rateNum * (10000n + bp)
  const den = rateDen * 10000n
  // ROUND_HALF_UP（非负数）：floor((2*num + den) / (2*den))
  const rounded = (2n * num + den) / (2n * den)
  const out = Number(rounded)
  return Number.isSafeInteger(out) ? out : null
}

/** 分 → 两位小数金额文本（整数运算，无浮点）：1134 → "11.34" */
export function formatFenText(fen: number): string {
  const n = Math.round(fen)
  const sign = n < 0 ? '-' : ''
  const abs = Math.abs(n)
  const whole = Math.floor(abs / 100)
  const frac = abs % 100
  return `${sign}${whole}.${String(frac).padStart(2, '0')}`
}
