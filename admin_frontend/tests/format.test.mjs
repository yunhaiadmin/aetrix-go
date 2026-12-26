// 管理端共享展示格式单测（2026-12-26）：node 直接运行（无需前端测试框架，仓库惯例）。
// 运行：cd admin_frontend && node --experimental-strip-types --no-warnings tests/format.test.mjs
// 断言与本地时区无关：期望值由同一时间戳的本地 Date 现算，不写死时区换算结果。
import assert from 'node:assert'
import { readFileSync, readdirSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import {
  formatBytes,
  formatDate,
  formatDateTime,
  formatIsoTime,
  formatLocaleTime,
  formatRelativeTime,
  formatStorage,
  ZH_CN_24H,
} from '../src/utils/format.ts'

const here = dirname(fileURLToPath(import.meta.url))
let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const pad2 = (n) => String(n).padStart(2, '0')
function localDateTime(d, seconds = false) {
  const base = `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`
  return seconds ? `${base}:${pad2(d.getSeconds())}` : base
}
function localDate(d) {
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`
}

// ---------- formatDateTime：naive UTC 串按 UTC 解析，输出本地时间 ----------
const naive = '2026-12-26T12:34:56'
const sameInstant = new Date('2026-12-26T12:34:56Z')

check('formatDateTime 无时区串按 UTC 解析', formatDateTime(naive), localDateTime(sameInstant))
check('formatDateTime 带 Z 后缀原样解析', formatDateTime('2026-12-26T12:34:56Z'), localDateTime(sameInstant))
check('formatDateTime 带 +08:00 偏移等价', formatDateTime('2026-12-26T20:34:56+08:00'), localDateTime(sameInstant))
check('formatDateTime 带秒', formatDateTime(naive, { seconds: true }), localDateTime(sameInstant, true))
check('formatDateTime 空格分隔的 naive 串也按 UTC', formatDateTime('2026-12-26 12:34:56'), localDateTime(sameInstant))
check('formatDateTime 无秒时不带秒', formatDateTime(naive).length, 16)

// 空值 / 非法兜底
check('formatDateTime null 默认 —', formatDateTime(null), '—')
check('formatDateTime undefined 默认 —', formatDateTime(undefined), '—')
check('formatDateTime 空串默认 —', formatDateTime(''), '—')
check('formatDateTime 兜底可改空白', formatDateTime(null, { empty: '' }), '')
check('formatDateTime 兜底可改文案', formatDateTime('', { empty: '未测试' }), '未测试')
check('formatDateTime 兜底可改连字符', formatDateTime('oops', { empty: '-' }), '-')
check('formatDateTime 非法串默认走兜底', formatDateTime('not-a-date'), '—')
check('formatDateTime rawInvalid 原样返回', formatDateTime('not-a-date', { rawInvalid: true }), 'not-a-date')

// 历史本地解析口径（Teams）：显式 parse: 'native' 才用裸 new Date()
const nativeDate = new Date(naive) // 无时区串按运行环境本地时区解释
check('formatDateTime parse native 与裸 new Date 一致', formatDateTime(naive, { parse: 'native' }), localDateTime(nativeDate))
check('formatDateTime parse native 非法串原样', formatDateTime('bad', { parse: 'native', rawInvalid: true }), 'bad')
if (nativeDate.getTime() !== sameInstant.getTime()) {
  assert.notDeepStrictEqual(
    formatDateTime(naive, { parse: 'native' }),
    formatDateTime(naive),
    '非 UTC 时区下 native 与 server 口径必须不同（显式参数生效）',
  )
  passed += 1
  console.log('PASS parse native 与默认口径可区分')
}

// ---------- formatDate ----------
check('formatDate 日期部分', formatDate(naive), localDate(sameInstant))
check('formatDate 兜底 —', formatDate(null), '—')
check('formatDate 兜底可改', formatDate('', { empty: '' }), '')
check('formatDate native 口径', formatDate(naive, { parse: 'native' }), localDate(nativeDate))

// ---------- formatLocaleTime ----------
check('formatLocaleTime 默认 toLocaleString', formatLocaleTime(naive), sameInstant.toLocaleString())
check('formatLocaleTime zh-CN 24h', formatLocaleTime(naive, { locale: 'zh-CN', hour12: false }), sameInstant.toLocaleString('zh-CN', { hour12: false }))
check('formatLocaleTime ZH_CN_24H 预设', formatLocaleTime(naive, ZH_CN_24H), sameInstant.toLocaleString('zh-CN', { hour12: false }))
check('formatLocaleTime 空值 —', formatLocaleTime(null), '—')
check('formatLocaleTime 空串 —', formatLocaleTime(''), '—')
check('formatLocaleTime 非法串原样（默认 rawInvalid）', formatLocaleTime('garbage'), 'garbage')
check('formatLocaleTime rawInvalid=false 走兜底', formatLocaleTime('garbage', { rawInvalid: false }), '—')
check('formatLocaleTime 自定义兜底', formatLocaleTime(null, { empty: '' }), '')

// ---------- formatRelativeTime ----------
const now = Date.UTC(2026, 11, 26, 12, 0, 0)
const ago = (ms) => new Date(now - ms).toISOString()
const HOUR = 3600000
const DAY = 86400000

check('rel 未来/30 秒内 → 刚刚', formatRelativeTime(ago(-30000), { now }), '刚刚')
check('rel 5 分钟前', formatRelativeTime(ago(5 * 60000), { now }), '5 分钟前')
check('rel 59 分钟前', formatRelativeTime(ago(59 * 60000), { now }), '59 分钟前')
check('rel 3 小时前', formatRelativeTime(ago(3 * HOUR), { now }), '3 小时前')
check('rel 26 小时前 → 昨天', formatRelativeTime(ago(26 * HOUR), { now }), '昨天')
check('rel 3 天前', formatRelativeTime(ago(3 * DAY), { now }), '3 天前')
const old = new Date(now - 10 * DAY)
check('rel 10 天前 → M月D日 HH:mm', formatRelativeTime(old.toISOString(), { now }), `${old.getMonth() + 1}月${old.getDate()}日 ${pad2(old.getHours())}:${pad2(old.getMinutes())}`)
check('rel oldFormat=date → M月D日', formatRelativeTime(old.toISOString(), { now, oldFormat: 'date' }), `${old.getMonth() + 1}月${old.getDate()}日`)
check('rel 空值默认空串', formatRelativeTime(null, { now }), '')
check('rel 空串默认空串', formatRelativeTime('', { now }), '')
check('rel 非法串默认空串', formatRelativeTime('bad', { now }), '')
check('rel 自定义空兜底 —', formatRelativeTime(null, { now, empty: '—' }), '—')
check('rel naive 串按 UTC 解析', formatRelativeTime('2026-12-26T09:00:00', { now }), '3 小时前')

// ---------- formatIsoTime ----------
check('formatIsoTime 原样截取 19 位', formatIsoTime('2026-12-26T12:34:56.789+08:00'), '2026-12-26 12:34:56')
check('formatIsoTime 空值 —', formatIsoTime(null), '—')
check('formatIsoTime 空串可改空白', formatIsoTime('', { empty: '' }), '')
check('formatIsoTime 不做时区换算', formatIsoTime('2026-12-26T00:00:00'), '2026-12-26 00:00:00')

// ---------- formatBytes（Lines 口径） ----------
check('bytes 0 → 0 B', formatBytes(0), '0 B')
check('bytes null → 0 B', formatBytes(null), '0 B')
check('bytes 负数归零', formatBytes(-5), '0 B')
check('bytes 512 B', formatBytes(512), '512 B')
check('bytes 1023 B 四舍五入', formatBytes(1023.6), '1024 B')
check('bytes 1024 → 1.0 KB', formatBytes(1024), '1.0 KB')
check('bytes 1536 → 1.5 KB', formatBytes(1536), '1.5 KB')
check('bytes 1 GB', formatBytes(1024 ** 3), '1.0 GB')
check('bytes 1 TB', formatBytes(1024 ** 4), '1.0 TB')
check('bytes 超过 TB 按 TB 展示', formatBytes(1024 ** 5), '1024.0 TB')

// ---------- formatStorage（Teams 口径） ----------
check('storage 0 → —', formatStorage(0), '—')
check('storage null → —', formatStorage(null), '—')
check('storage 1 GB 整数不带小数', formatStorage(1024 ** 3), '1 GB')
check('storage 1.5 GB', formatStorage(1.5 * 1024 ** 3), '1.5 GB')
check('storage 1 TB（10^12）', formatStorage(10 ** 12), '1 TB')
check('storage 1.6 TB', formatStorage(1.6 * 10 ** 12), '1.6 TB')
check('storage 小于 1 GB 折 GB 一位小数', formatStorage(1536 * 1024 ** 2), '1.5 GB')

// ---------- 源码门：视图层不再各自手抄 fmt*/relTime 与 offset 分页公式 ----------
const viewsDir = join(here, '../src/views')
const vueFiles = readdirSync(viewsDir).filter((f) => f.endsWith('.vue'))
const dupFormatter = /function\s+(fmtTime|fmtDate|fmtDateTime|fmtDay|fmtBytes|formatTime|relTime|relAgo|fmtRunTime|fmtMagicTime|shortDate|alertTimeLabel|fmt)\s*\(/
const dupOffsetPage = /Math\.floor\(offset\.value\s*\/\s*PAGE_SIZE\)\s*\+\s*1/
for (const file of vueFiles) {
  const src = readFileSync(join(viewsDir, file), 'utf8')
  assert.ok(!dupFormatter.test(src), `${file} 又手写了本地时间/体积格式化函数，请用 @/utils/format`)
  assert.ok(!dupOffsetPage.test(src), `${file} 又手写了 offset→页码换算，请用 useListPage`)
}
passed += 1
console.log(`PASS 源码门：${vueFiles.length} 个视图无重复格式化 / 分页换算样板`)

console.log(`\n${passed} passed`)
