/**
 * 管理端展示格式统一收口（2026-12-26）。
 *
 * 背景：30 多个视图各自手抄一份 `fmtTime` / `fmtDate` / `fmtDateTime` / `fmtDay` /
 * `fmtBytes` / `relTime`，空值兜底（`'—'` / `'-'` / `''` / `'未测试'`）、是否带秒、
 * 时区口径全靠复制，改一处漏十处。这里按「展示口径」参数化，页面只传显式选项；
 * 时间解析一律复用 `utils/serverTime.ts`（无时区后缀的服务端 naive UTC 串按 UTC 解析）。
 *
 * 逐页与改造前核对过，正常输入下输出与原实现 100% 等价；差异全部走显式参数：
 * - `empty`：空值（null / undefined / 空串）或无法解析时的兜底，默认 `'—'`（管理端表格通行口径）。
 * - `rawInvalid`：非空但解析失败的串是否原样返回（默认 false，走 `empty`）。
 * - `parse: 'native'`：用裸 `new Date(v)`（无时区串按浏览器本地时区解释）——仅用于保留
 *   历史上如此写法的页面（Teams），不是推荐口径。
 */
import { parseServerTime } from './serverTime.ts'

const pad2 = (n: number) => String(n).padStart(2, '0')

interface DateResolveOptions {
  empty?: string
  rawInvalid?: boolean
  parse?: 'server' | 'native'
}

/**
 * 解析服务端时间串：空值 / 非法串按 `empty`（或 `rawInvalid` 时的原串）兜底，
 * 合法串返回本地 Date。与各页面原写法 `if (!v) return '—'; const d = ...; if (NaN) return ...` 等价。
 */
function resolveDate(
  value: string | null | undefined,
  options: DateResolveOptions,
): { date: Date } | { text: string } {
  const { empty = '—', rawInvalid = false, parse = 'server' } = options
  if (!value) return { text: empty }
  const d = parse === 'native' ? new Date(value) : parseServerTime(value)
  if (Number.isNaN(d.getTime())) return { text: rawInvalid ? value : empty }
  return { date: d }
}

export interface DateTimeOptions extends DateResolveOptions {
  /** 是否带秒（默认 false → `YYYY-MM-DD HH:mm`；true → 带 `:ss`） */
  seconds?: boolean
}

/** 服务端时间串 → 本地 `YYYY-MM-DD HH:mm`（`seconds: true` 时带秒）。 */
export function formatDateTime(value: string | null | undefined, options: DateTimeOptions = {}): string {
  const { seconds = false } = options
  const r = resolveDate(value, options)
  if (!('date' in r)) return r.text
  const d = r.date
  const base = `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`
  return seconds ? `${base}:${pad2(d.getSeconds())}` : base
}

/** 服务端时间串 → 本地日期 `YYYY-MM-DD`。 */
export function formatDate(
  value: string | null | undefined,
  options: Omit<DateTimeOptions, 'seconds'> = {},
): string {
  const r = resolveDate(value, options)
  if (!('date' in r)) return r.text
  const d = r.date
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`
}

export interface LocaleTimeOptions {
  /** 空值兜底，默认 `'—'` */
  empty?: string
  /** 非空但解析失败的串原样返回（默认 true，与多数页面原口径一致） */
  rawInvalid?: boolean
  /** `toLocaleString` 的 locale；不传则用运行环境默认 locale */
  locale?: string
  /** `toLocaleString` 的 hour12；不传则按 locale 默认（传 false 即 24 小时制） */
  hour12?: boolean
}

/** 中文 24 小时制 `toLocaleString('zh-CN', { hour12: false })` 预设（凭证 / 识别审查等页口径） */
export const ZH_CN_24H: LocaleTimeOptions = { locale: 'zh-CN', hour12: false }

/**
 * 服务端时间串 → `toLocaleString(...)` 口径的本地可读时间。
 * 默认不带参数（运行环境默认 locale），`ZH_CN_24H` 为 24 小时制中文格式。
 */
export function formatLocaleTime(value: string | null | undefined, options: LocaleTimeOptions = {}): string {
  const { empty = '—', rawInvalid = true, locale, hour12 } = options
  if (!value) return empty
  const d = parseServerTime(value)
  if (Number.isNaN(d.getTime())) return rawInvalid ? value : empty
  const intl: Intl.DateTimeFormatOptions = {}
  if (hour12 !== undefined) intl.hour12 = hour12
  if (locale === undefined && hour12 === undefined) return d.toLocaleString()
  return d.toLocaleString(locale, intl)
}

export interface RelativeTimeOptions {
  /** 空值/非法时间串的兜底，默认 `''`（运营总览 / 待办中心口径） */
  empty?: string
  /** 7 天前及更早的写法：`'datetime'`（默认，`M月D日 HH:mm`）或 `'date'`（`M月D日`，用户档案口径） */
  oldFormat?: 'datetime' | 'date'
  /** 计算基准时刻（毫秒），默认 `Date.now()`；单测可传固定时刻 */
  now?: number
}

/** 相对时间：刚刚 / x 分钟前 / x 小时前 / 昨天 / x 天前 / M月D日 HH:mm（或 M月D日）。 */
export function formatRelativeTime(
  value: string | null | undefined,
  options: RelativeTimeOptions = {},
): string {
  const { empty = '', oldFormat = 'datetime', now = Date.now() } = options
  if (!value) return empty
  const d = parseServerTime(value)
  if (Number.isNaN(d.getTime())) return empty
  const diffMs = now - d.getTime()
  const mins = Math.floor(diffMs / 60000)
  if (mins < 1) return '刚刚'
  if (mins < 60) return `${mins} 分钟前`
  const hours = Math.floor(mins / 60)
  if (hours < 24) return `${hours} 小时前`
  const daysAgo = Math.floor(hours / 24)
  if (daysAgo === 1) return '昨天'
  if (daysAgo < 7) return `${daysAgo} 天前`
  if (oldFormat === 'date') return `${d.getMonth() + 1}月${d.getDate()}日`
  return `${d.getMonth() + 1}月${d.getDate()}日 ${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}

/**
 * 原样截取服务端 ISO 串前 19 位（`YYYY-MM-DD HH:mm:ss`），不做时区换算。
 * 治理冻结 / 可见性两页沿用后端字符串原样展示口径（`iso.replace('T', ' ').slice(0, 19)`）。
 */
export function formatIsoTime(value: string | null | undefined, options: { empty?: string } = {}): string {
  const { empty = '—' } = options
  if (!value) return empty
  return value.replace('T', ' ').slice(0, 19)
}

/**
 * 二进制（1024 进位）流量口径：B 取整，KB 及以上保留 1 位小数；0 / 空 → `'0 B'`。
 * 节点管理的节点流量展示沿用此口径（原 Lines.vue fmtBytes）。
 */
export function formatBytes(bytes: number | null | undefined): string {
  let value = Math.max(0, Number(bytes || 0))
  for (const unit of ['B', 'KB', 'MB', 'GB', 'TB']) {
    if (value < 1024 || unit === 'TB') {
      return unit === 'B' ? `${Math.round(value)} B` : `${value.toFixed(1)} ${unit}`
    }
    value /= 1024
  }
  return `${value.toFixed(1)} TB`
}

/**
 * 团队流量口径：只出 GB / TB 两档，整数不带小数、其余 1 位小数；0 / 空 → `'—'`。
 * （原 Teams.vue fmtBytes：按 1024 进制折算 GB，≥ 10^12 折 TB。）
 */
export function formatStorage(bytes: number | null | undefined): string {
  if (!bytes) return '—'
  if (bytes >= 10 ** 12) {
    const tb = bytes / 10 ** 12
    return `${Number.isInteger(tb) ? tb : tb.toFixed(1)} TB`
  }
  const gb = bytes / 1024 ** 3
  return `${Number.isInteger(gb) ? gb : gb.toFixed(1)} GB`
}
