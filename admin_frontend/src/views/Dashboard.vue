<script setup lang="ts">
/**
 * 运营总览（Bento 悬浮总览版，2026-12-13 定版）
 *
 * 版式对着 work/design-real-data.html：
 *   - 顶部舞台：英文日期眉题 + 时段问候 + 服务一句话；右侧两块实时读数
 *     （当前播放 / 活跃会话、Emby 媒体库条目）；
 *   - 中部非对称 Bento：暖黄油今日营收（涨跌 / 累计 / 已付待付）＋
 *     经营趋势双线（7 / 14 / 30 天）＋ 存储盘；
 *   - 底部：扫描与刮削队列（只列真实待处理数与速率）＋ 用户与有效订阅；
 *   - 右侧常驻列：需要你处理（四项真实计数）＋ 最近动态（操作日志最近 4 条）。
 *
 * 数据只许真数，全部复用既有接口（口径与上一版一致）：
 * - 聚合优先 fetchDashboardAggregate（overview / playback / economy / trend / ops
 *   五 part），失败回退逐个调用；
 * - 今日营收 / 今日新增用户取趋势序列末点（后端按上海日界补零、序列恒以今日
 *   收尾），涨跌与倒二点（昨日）同口径；
 * - 已支付 = economy.today_paid_count，待支付 = orders.pending；
 * - 当前播放 = playback.now_playing 条数，活跃会话 = overview.emby.active_sessions；
 * - 待办四行：工单 open / 求片 pending / 订单 pending 走 overview+economy，
 *   识别审查 pending 走审查队列接口 total；「最早等待」由各队列列表接口按创建
 *   时间倒序取末行聚合（拿不到就不显示）；
 * - 系统状态：ops.health + probe / enrich / disk；服务角色走 /services/status。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'
import {
  AlertTriangle, ArrowUpRight, ListChecks, RefreshCw, Search,
} from 'lucide-vue-next'
import {
  fetchOverview, fetchPlaybackStats,
  fetchStatsTrend, fetchDashboardAggregate, fetchLogs, fetchIdentifyReviewTasks,
  fetchTickets, fetchMediaSeeks, fetchBackendServices,
  type BackendServiceStatus, type DashboardAggregate, type DashboardOps } from '@/api/admin'
import { fetchEconomyStats, fetchEconomyOrders, type EconomyStats } from '@/api/economy'
import { actionLabel, targetTypeLabel } from '@/utils/auditLabels'
import type { OverviewStats, PlaybackStats, TrendStats, AdminLogRow } from '@/types'
import { useAuthStore } from '@/stores/auth'
import { parseServerTime } from '@/utils/serverTime'

const auth = useAuthStore()

const overview = ref<OverviewStats | null>(null)
const playback = ref<PlaybackStats | null>(null)
const economy = ref<EconomyStats | null>(null)
const trend = ref<TrendStats | null>(null)
/** 聚合 ops part：健康 / 磁盘 / 探测与刮削积压 / 订阅 */
const ops = ref<DashboardOps | null>(null)
/** 后台服务角色（/services/status）：拿不到为 null，文案走占位，不编造角色 */
const services = ref<BackendServiceStatus[] | null>(null)
/** 识别审查待确认数（审查队列接口 total）；拿不到为 null，待办行计数显「—」 */
const identifyCount = ref<number | null>(null)
/** 最近动态：操作日志最近 4 条 */
const recentLogs = ref<AdminLogRow[] | null>(null)
const loading = ref(true)
const trendLoading = ref(false)
/** 核心三项（概览 / 播放 / 经营）里拿不到的那几项：页面照常渲染其余部分，顶部给一条可重试的提示 */
const failedParts = ref<string[]>([])
/** 本次数据加载完成时刻（服务状态一行与「最近检查」同源） */
const updatedAt = ref<Date | null>(null)

const days = ref(14)

async function loadTrend() {
  trendLoading.value = true
  try {
    trend.value = await fetchStatsTrend(days.value)
  } catch {
    // GET 静默：趋势拿不到就显示空图，不让切 7/14/30 天抛出未处理的 rejection
    trend.value = null
  } finally {
    trendLoading.value = false
  }
}

watch(days, loadTrend)

/**
 * 聚合优先：一次拿回首屏数据（省多次跨洋往返）。
 * 聚合接口本身失败（网络/5xx/鉴权等）时返回 false，调用方回退逐个调用。
 * parts 里为 null 的项按原 soft() 语义点名并给重试。
 */
async function loadAggregate(): Promise<boolean> {
  const d = days.value
  let agg: DashboardAggregate
  try {
    agg = await fetchDashboardAggregate(days.value)
  } catch {
    return false
  }
  const parts = agg?.parts
  if (!parts) return false
  const failed: string[] = []
  const take = <T,>(label: string, v: T | null): T | null => {
    if (v == null) failed.push(label)
    return v
  }
  overview.value = take('概览', parts.overview)
  playback.value = take('播放统计', parts.playback)
  economy.value = take('经营数据', parts.economy)
  // 天数在请求途中被用户切换：沿用 watch 触发的新请求数据，不覆盖
  if (days.value === d) trend.value = parts.trend
  // ops 拿不到不点名进 failedParts，各区块自己走占位
  ops.value = parts.ops ?? null
  // 服务角色：聚合里有就收下；没有就单独补一次（补失败也只是占位，不点名）
  services.value = parts.backend_services?.services ?? null
  if (!parts.backend_services) void loadServices()
  failedParts.value = failed
  loading.value = false
  return true
}

async function loadLogs() {
  try {
    const res = await fetchLogs({ limit: 4 })
    recentLogs.value = Array.isArray(res) ? res.slice(0, 4) : res.items.slice(0, 4)
  } catch {
    recentLogs.value = null
  }
}

/** 服务角色状态：聚合 part 缺失时的备用拉取（失败保留 null，面板显占位） */
async function loadServices() {
  try {
    const res = await fetchBackendServices()
    services.value = res.services
  } catch {
    services.value = null
  }
}

async function loadIdentifyCount() {
  try {
    const res = await fetchIdentifyReviewTasks('pending', 1, 1)
    identifyCount.value = res.total
  } catch {
    identifyCount.value = null
  }
}

// ==================== 待办「最早等待」（前端聚合，只用真值） ====================

/** 四个队列各自最老一条的创建时间（原始字符串）；拿不到 / 无待办为 null */
const oldestByKey = ref<Record<string, string | null>>({})

function minCreatedAt(values: (string | null | undefined)[]): string | null {
  let best: string | null = null
  let bestMs = Number.POSITIVE_INFINITY
  for (const v of values) {
    if (!v) continue
    const ms = parseServerTime(v).getTime()
    if (Number.isNaN(ms)) continue
    if (ms < bestMs) {
      bestMs = ms
      best = v
    }
  }
  return best
}

/** 工单：列表按 created_at DESC, id DESC 全序分页，末行（offset = total-1）即最老 */
async function oldestOpenTicket(): Promise<string | null> {
  try {
    const first = await fetchTickets({ status_filter: 'open', limit: 1, offset: 0 })
    if (Array.isArray(first)) return minCreatedAt(first.map((t) => t.created_at))
    if (!first.total) return null
    const last = await fetchTickets({ status_filter: 'open', limit: 1, offset: first.total - 1 })
    const rows = Array.isArray(last) ? last : last.tickets
    return rows[0]?.created_at ?? null
  } catch {
    return null
  }
}

/**
 * 求片：管理列表不带状态过滤、按创建时间倒序且有 200 条硬上限（全服口径
 * realm_id=0）。只有未触上限（返回不足 200 条 = 集合完整）且前端过滤出的
 * pending 数与总览计数一致时，min(created_at) 才是真值；否则不下结论。
 */
async function oldestPendingSeek(): Promise<string | null> {
  try {
    const list = await fetchMediaSeeks({ realm_id: 0 })
    if (!Array.isArray(list) || list.length >= 200) return null
    const pending = list.filter((s) => s.status === 'pending')
    const expected = overview.value?.media_seeks.pending ?? null
    if (expected != null && expected !== pending.length) return null
    return minCreatedAt(pending.map((s) => s.created_at))
  } catch {
    return null
  }
}

/** 订单：列表按 created_at DESC NULLS LAST 分页，末行 created_at 即最小值（同刻并列同值） */
async function oldestPendingOrder(): Promise<string | null> {
  try {
    const first = await fetchEconomyOrders({ status_filter: 'pending', limit: 1, offset: 0 })
    if (!first.total) return null
    const last = await fetchEconomyOrders({ status_filter: 'pending', limit: 1, offset: first.total - 1 })
    return last.orders[0]?.created_at ?? null
  } catch {
    return null
  }
}

/** 识别审查：列表按 created_at DESC, id DESC 分页，最后一页末条即最老 */
async function oldestPendingIdentify(): Promise<string | null> {
  try {
    const first = await fetchIdentifyReviewTasks('pending', 1, 1)
    if (!first.total) return null
    const last = await fetchIdentifyReviewTasks('pending', first.total, 1)
    return last.items[0]?.created_at ?? null
  } catch {
    return null
  }
}

/** 四个队列互相独立：任一失败只让自己那行不显示「最早等待」 */
async function loadOldest() {
  const [tickets, seeks, orders, identify] = await Promise.all([
    oldestOpenTicket(),
    oldestPendingSeek(),
    oldestPendingOrder(),
    oldestPendingIdentify(),
  ])
  oldestByKey.value = { tickets, seeks, orders, identify }
}

/** 待办行描述：有计数且拿到最老时间时补「· 最早 x 前」（设计稿行形态） */
function todoDesc(key: string, base: string, count: number | null): string {
  if (count == null || count <= 0) return base
  const oldest = oldestByKey.value[key]
  if (!oldest) return base
  const rel = relTime(oldest)
  return rel ? `${base} · 最早 ${rel}` : base
}

/**
 * 首屏：优先走聚合接口，失败则回退逐个调用（概览/播放/经营/趋势）。
 * 任一形态下各区块的失败兜底语义保持一致：失败的那几项在顶部点名并给「重试」。
 */
async function loadAll() {
  loading.value = true
  void loadLogs()
  void loadIdentifyCount()
  if (await loadAggregate()) {
    updatedAt.value = new Date()
    void loadOldest()
    return
  }
  void loadServices()
  const failed: string[] = []
  const soft = <T,>(label: string, p: Promise<T>) => p.catch(() => { failed.push(label); return null })
  try {
    const [o, p, e] = await Promise.all([
      soft('概览', fetchOverview()),
      soft('播放统计', fetchPlaybackStats()),
      soft('经营数据', fetchEconomyStats()),
      loadTrend(),
    ])
    overview.value = o
    playback.value = p
    economy.value = e
  } finally {
    failedParts.value = failed
    loading.value = false
    updatedAt.value = new Date()
    void loadOldest()
  }
}

onMounted(() => { loadAll() })

// ==================== 标题区 ====================

const WEEKDAYS_EN = ['SUNDAY', 'MONDAY', 'TUESDAY', 'WEDNESDAY', 'THURSDAY', 'FRIDAY', 'SATURDAY']
const MONTHS_EN = [
  'JANUARY', 'FEBRUARY', 'MARCH', 'APRIL', 'MAY', 'JUNE',
  'JULY', 'AUGUST', 'SEPTEMBER', 'OCTOBER', 'NOVEMBER', 'DECEMBER',
]

/** 眉题英文日期（设计稿形态）：SUNDAY, DECEMBER 13 · 总览与监控 */
const eyebrowDate = computed(() => {
  const d = new Date()
  return `${WEEKDAYS_EN[d.getDay()]}, ${MONTHS_EN[d.getMonth()]} ${String(d.getDate()).padStart(2, '0')} · 总览与监控`
})

/** 问候按本地时段：早上好 / 下午好 / 晚上好 */
const greeting = computed(() => {
  const h = new Date().getHours()
  const word = h < 12 ? '早上好' : h < 18 ? '下午好' : '晚上好'
  return `${word}，${auth.admin?.username || '管理员'}`
})

const updatedText = computed(() => {
  if (!updatedAt.value) return ''
  const d = updatedAt.value
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
})

// ==================== 今日经营 ====================

/**
 * 趋势序列末点 = 今天（后端按上海日界补零生成，序列恒以今日收尾）：
 * 今日营收 / 今日新增用户都取它，与趋势图同源同口径，不另拉接口。
 * 倒数第二点 = 昨日，涨跌与它算。
 */
const todayPoint = computed(() => {
  const s = trend.value?.series ?? []
  return s.length ? s[s.length - 1] : null
})
const yesterdayPoint = computed(() => {
  const s = trend.value?.series ?? []
  return s.length > 1 ? s[s.length - 2] : null
})
const todayRevenue = computed(() => todayPoint.value?.revenue ?? null)
const todayNewUsers = computed(() => todayPoint.value?.new_users ?? null)

/** 涨跌文案：与昨日同口径比，绿涨红跌；昨日为 0 或缺数时返回 null */
function deltaHint(today: number | null, yesterday: number | null): { text: string; up: boolean } | null {
  if (today == null || yesterday == null || yesterday <= 0) return null
  if (today === yesterday) return { text: '与昨日持平', up: true }
  const pct = Math.abs(((today - yesterday) / yesterday) * 100).toFixed(1)
  return { text: `${today > yesterday ? '↑' : '↓'} ${pct}%`, up: today > yesterday }
}

const revenueDelta = computed(() => deltaHint(todayRevenue.value, yesterdayPoint.value?.revenue ?? null))
const usersDelta = computed(() => deltaHint(todayNewUsers.value, yesterdayPoint.value?.new_users ?? null))

/** 当前播放：正在播的条目数（playback.now_playing），注脚活跃会话数 */
const nowPlayingCount = computed(() => playback.value?.now_playing.length ?? null)

function fmtMoney(v: number): string {
  return `$${v.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`
}

function fmtCount(v: number | null | undefined): string {
  if (v == null) return '—'
  return v.toLocaleString('en-US')
}

// ==================== 舞台：服务一句话 ====================

function serviceLagText(s: BackendServiceStatus): string {
  if (s.lag_seconds == null) return ''
  const lag = Math.max(0, s.lag_seconds)
  if (lag < 60) return `心跳 ${Math.round(lag)} 秒前`
  if (lag < 3600) return `心跳 ${Math.round(lag / 60)} 分钟前`
  return `心跳 ${Math.round(lag / 3600)} 小时前`
}

const SERVICE_STATES: Record<string, string> = {
  healthy: '正常',
  stale: '心跳滞后',
  no_heartbeat: '无心跳',
  unknown: '未知',
  error: '异常',
}

/** 舞台副题的真实片段：服务名 + 状态（有滞后就带心跳），最后一句告警结论 */
const heroLine = computed<string[]>(() => {
  const parts: string[] = []
  for (const s of services.value ?? []) {
    if (s.name === 'aetrix-api') parts.push(`${s.name} ${SERVICE_STATES[s.status] || s.status}`)
    else if (s.role === 'worker') {
      const lag = serviceLagText(s)
      parts.push(`${s.name} ${SERVICE_STATES[s.status] || s.status}${lag ? ` · ${lag}` : ''}`)
    }
  }
  if (!parts.length) {
    parts.push(services.value == null ? '服务状态暂未拿到' : '后端还没有上报服务角色')
  }
  const h = ops.value?.health
  parts.push(!h ? '告警状态暂未拿到' : h.status === 'healthy' ? '无高优先级告警' : (h.reasons[0] || '有服务异常，需要关注'))
  return parts
})

/** 服务角色健康比（存储卡右上角的「2 / 2 正常」） */
const servicesNote = computed(() => {
  const list = services.value
  if (!list || !list.length) return '服务状态待检查'
  const ok = list.filter((s) => s.status === 'healthy').length
  return `${ok} / ${list.length} 正常`
})

// ==================== 需要你处理 ====================

interface TodoRow {
  key: string
  title: string
  desc: string
  count: number | null
  to: string
  tone: 'coral' | 'butter' | 'indigo' | 'sky'
  glyph?: string
  useIcon?: 'search' | 'list'
}

const todoRows = computed<TodoRow[]>(() => {
  const t = overview.value?.tickets.open ?? null
  const s = overview.value?.media_seeks.pending ?? null
  const o = economy.value?.orders.pending ?? null
  return [
    {
      key: 'tickets', title: '用户工单', glyph: '!',
      desc: todoDesc('tickets', t == null ? '工单数据暂未拿到' : t > 0 ? '有用户等待回复' : '暂无待回复工单', t),
      count: t, to: '/tickets?status=open', tone: 'coral',
    },
    {
      key: 'seeks', title: '求片审核', useIcon: 'search',
      desc: todoDesc('seeks', s == null ? '求片数据暂未拿到' : s > 0 ? '新请求等待审核' : '暂无待审求片', s),
      count: s, to: '/media-seek?status=pending', tone: 'butter',
    },
    {
      key: 'orders', title: '待支付订单', glyph: '$',
      desc: todoDesc('orders', o == null ? '订单数据暂未拿到' : o > 0 ? '尚未完成支付' : '暂无待支付订单', o),
      count: o, to: '/orders?status=pending', tone: 'indigo',
    },
    {
      key: 'identify', title: '媒体识别审查', useIcon: 'list',
      desc: todoDesc('identify', identifyCount.value == null ? '审查数据暂未拿到' : identifyCount.value > 0 ? '有条目需要人工确认' : '暂无待确认条目', identifyCount.value),
      count: identifyCount.value, to: '/identify-review', tone: 'sky',
    },
  ]
})

/** 待办合计：四项全取到才显示 pill（半截合计会误导） */
const todoTotal = computed<number | null>(() => {
  const counts = todoRows.value.map((r) => r.count)
  if (counts.some((c) => c == null)) return null
  return counts.reduce((sum: number, c) => sum + (c ?? 0), 0)
})

/** 最急的一条：计数最大的那行做高亮（定稿里第一行是暖色高亮卡） */
const hottestKey = computed(() => {
  let key = ''
  let best = 0
  for (const row of todoRows.value) {
    if ((row.count ?? 0) > best) { best = row.count ?? 0; key = row.key }
  }
  return key
})

// ==================== 系统状态 ====================

/** 队列 meter 文案：待处理数 + 速率（有才带）；已暂停单独标注 */
function queueMeterText(q: DashboardOps['probe']): string {
  if (!q) return '—'
  const parts = [`${q.pending_ready} 条待处理`]
  if (q.rate_per_min != null) parts.push(`${q.rate_per_min} 条/分钟`)
  if (q.paused) parts.push('已暂停')
  return parts.join(' · ')
}

const probeText = computed(() => queueMeterText(ops.value?.probe ?? null))
const enrichText = computed(() => queueMeterText(ops.value?.enrich ?? null))

/** 存储：已用百分比 = 100 - 剩余百分比（disk part 真实字段） */
const diskUsedPct = computed<number | null>(() => {
  const d = ops.value?.disk
  if (!d || d.free_percent == null) return null
  return Math.max(0, Math.min(100, Math.round(100 - d.free_percent)))
})

const diskText = computed(() => {
  const d = ops.value?.disk
  if (!d) return '存储数据暂未拿到'
  if (d.free_bytes != null) return `剩余 ${(d.free_bytes / 2 ** 30).toFixed(1)} GB 可用`
  if (diskUsedPct.value != null) return `已用 ${diskUsedPct.value}%`
  return '余量未知'
})

/** 环形进度：r=35 的周长为 219.9，按百分比截取 */
const ringDash = computed(() => {
  const pct = diskUsedPct.value
  if (pct == null) return '0 220'
  return `${((pct / 100) * 219.9).toFixed(1)} 220`
})

// ==================== 经营趋势 ====================

const series = computed(() => trend.value?.series ?? [])

const VIEW_W = 380
const VIEW_H = 125
const PAD_X = 5
const BASE_Y = 104
const TOP_Y = 20

/** 一条序列 → 归一化坐标（各自按自身最大值归一，x 铺满 380 宽） */
function toCoords(values: number[]): { x: number; y: number }[] {
  const n = values.length
  if (n < 2) return []
  const max = Math.max(...values, 1)
  return values.map((v, i) => ({
    x: PAD_X + (i * (VIEW_W - PAD_X * 2)) / (n - 1),
    y: BASE_Y - (v / max) * (BASE_Y - TOP_Y),
  }))
}

/** 坐标 → 平滑曲线（相邻点中点做锚、原顶点做控制点：不抖的波浪线） */
function toPath(values: number[]): string {
  const pts = toCoords(values)
  if (pts.length < 2) return ''
  let d = `M ${pts[0].x.toFixed(1)},${pts[0].y.toFixed(1)}`
  for (let i = 1; i < pts.length; i += 1) {
    const p0 = pts[i - 1]
    const p1 = pts[i]
    const mx = ((p0.x + p1.x) / 2).toFixed(1)
    const my = ((p0.y + p1.y) / 2).toFixed(1)
    d += ` Q ${p0.x.toFixed(1)},${p0.y.toFixed(1)} ${mx},${my}`
  }
  const last = pts[pts.length - 1]
  d += ` L ${last.x.toFixed(1)},${last.y.toFixed(1)}`
  return d
}

const revenuePath = computed(() => toPath(series.value.map((p) => Number(p.revenue) || 0)))
const usersPath = computed(() => toPath(series.value.map((p) => Number(p.new_users) || 0)))

/** 面积填充：同一条曲线落到基线再闭合（图表底部那层淡淡的色） */
function toAreaPath(values: number[]): string {
  const path = toPath(values)
  const pts = toCoords(values)
  if (!path || !pts.length) return ''
  return `${path} L ${pts[pts.length - 1].x.toFixed(1)},${BASE_Y} L ${pts[0].x.toFixed(1)},${BASE_Y} Z`
}
const revenueArea = computed(() => toAreaPath(series.value.map((p) => Number(p.revenue) || 0)))

/** 末端点坐标（末点带光圈） */
function toEnd(values: number[]): { x: number; y: number } | null {
  const pts = toCoords(values)
  return pts.length ? pts[pts.length - 1] : null
}
const revenueEnd = computed(() => toEnd(series.value.map((p) => Number(p.revenue) || 0)))

/** x 轴日期：首 / 中 / 末（M/D 形态） */
const axisDates = computed(() => {
  const list = series.value
  if (!list.length) return [] as { x: number; text: string }[]
  const idx = [0, Math.floor(list.length / 2), list.length - 1]
  const seen = new Set<number>()
  const out: { x: number; text: string }[] = []
  for (const i of idx) {
    if (seen.has(i)) continue
    seen.add(i)
    out.push({
      x: PAD_X + (i * (VIEW_W - PAD_X * 2)) / (list.length - 1),
      text: list[i].date.slice(5).replace('-', '/'),
    })
  }
  return out
})

// ==================== 用户与订阅 ====================

const subscriptions = computed(() => ops.value?.subscriptions ?? null)

// ==================== 最近动态 ====================

/** 相对时间：x 分钟前 / x 小时前 / 昨天 / M月D日 HH:mm */
function relTime(raw: string): string {
  const d = parseServerTime(raw)
  if (Number.isNaN(d.getTime())) return ''
  const diffMs = Date.now() - d.getTime()
  const mins = Math.floor(diffMs / 60000)
  if (mins < 1) return '刚刚'
  if (mins < 60) return `${mins} 分钟前`
  const hours = Math.floor(mins / 60)
  if (hours < 24) return `${hours} 小时前`
  const daysAgo = Math.floor(hours / 24)
  if (daysAgo === 1) return '昨天'
  if (daysAgo < 7) return `${daysAgo} 天前`
  return `${d.getMonth() + 1}月${d.getDate()}日 ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

/** 对象列：类型中文 + #编号（缺什么省什么，未知类型回退原文） */
function logTarget(log: AdminLogRow): string {
  if (!log.target_type) return ''
  const label = targetTypeLabel(log.target_type)
  return log.target_id != null ? `${label} #${log.target_id}` : label
}

/** 操作列：后端大白话标题（error_hint）优先，其次前端中文映射，未知回退动作码原文 */
function logAction(log: AdminLogRow): string {
  return log.error_hint?.title || actionLabel(log.action) || log.action
}

/** 动态圆点语义色：按动作归属上色，未命中的轮转用中性色 */
const LOG_TONES: { test: RegExp; color: string }[] = [
  { test: /subscription|coupon/, color: 'var(--bx-mint)' },
  { test: /ticket|message/, color: '#818cf8' },
  { test: /order|refund|wallet/, color: 'var(--bx-amber)' },
  { test: /emby|library|media|scan|identify/, color: 'var(--bx-sky)' },
]
function logTone(log: AdminLogRow): string {
  const hit = LOG_TONES.find((t) => t.test.test(log.action))
  return hit ? hit.color : 'var(--bx-text-3)'
}
</script>

<template>
  <div class="bx-split">
    <!-- 左列：舞台 + 中部 Bento + 底部两栏 -->
    <section class="bx-main" aria-label="运营总览">
      <el-alert
        v-if="!loading && failedParts.length"
        type="warning"
        :closable="false"
        show-icon
        style="margin-bottom: 12px"
        :title="`部分数据没拿到：${failedParts.join('、')}。下面对应的数字暂按占位显示。`"
      >
        <template #default>
          <el-button size="small" :icon="AlertTriangle" @click="loadAll">重新加载</el-button>
        </template>
      </el-alert>

      <!-- 1. 舞台：问候 + 实时读数 -->
      <section class="bx-hero">
        <div>
          <div class="bx-eyebrow">{{ eyebrowDate }}</div>
          <h1 class="bx-hero-title">{{ greeting }}</h1>
          <div class="bx-hero-sub">
            <template v-for="(part, i) in heroLine" :key="part">
              <i v-if="i > 0" aria-hidden="true" />
              <span>{{ part }}</span>
            </template>
          </div>
        </div>
        <div class="bx-tiles">
          <div class="bx-tile">
            <div class="bx-tile-lbl">当前播放 / 活跃会话</div>
            <div class="bx-tile-val">
              {{ nowPlayingCount ?? '—' }}<em>/ {{ overview?.emby.active_sessions ?? '—' }} 会话</em>
            </div>
            <div class="bx-tile-foot">
              今日播放 {{ playback?.today.plays ?? '—' }} 次 · {{ playback?.today.users ?? '—' }} 人
            </div>
          </div>
          <div class="bx-tile">
            <div class="bx-tile-lbl">Emby 媒体库条目</div>
            <div class="bx-tile-val">{{ fmtCount(overview?.emby.total_items) }}</div>
            <div class="bx-tile-foot is-mint">
              今日新增 {{ overview ? `+${overview.emby.today_new_items}` : '—' }} 条
            </div>
          </div>
        </div>
      </section>

      <!-- 2. 中部非对称 Bento -->
      <div class="bx-mid">
        <!-- 暖黄油：今日营收 -->
        <section class="bx-butter" aria-label="今日营收">
          <div class="bx-watermark" aria-hidden="true">$</div>
          <div class="bx-butter-top">
            <span>今日营收</span>
            <span v-if="revenueDelta" class="bx-butter-delta">{{ revenueDelta.text }} 较昨日</span>
          </div>
          <div>
            <div class="bx-rev">{{ todayRevenue != null ? fmtMoney(todayRevenue) : '—' }}</div>
            <div class="bx-rev-sub">累计营收 {{ fmtMoney(economy?.orders.revenue ?? 0) }}</div>
          </div>
          <div class="bx-butter-split">
            <span>已支付 {{ economy?.orders.today_paid_count ?? '—' }} 笔</span>
            <span>待支付 {{ economy?.orders.pending ?? '—' }} 笔</span>
          </div>
        </section>

        <!-- 经营趋势：营收 × 新增用户 -->
        <section class="bx-cardpad" aria-label="经营趋势">
          <div class="bx-cardhead">
            <div>
              <span class="bx-cardtitle">经营趋势</span>
              <span class="bx-cardsub">营收与新增用户</span>
            </div>
            <div class="bx-mini-seg">
              <button
                v-for="d in [7, 14, 30]"
                :key="d"
                type="button"
                :class="{ on: days === d }"
                @click="days = d"
              >{{ d }}天</button>
            </div>
          </div>

          <svg v-if="revenuePath || usersPath" class="bx-spark" :viewBox="`0 0 ${VIEW_W} ${VIEW_H}`" preserveAspectRatio="none" role="img" aria-label="营收与新增用户趋势">
            <defs>
              <linearGradient id="bxRevFill" x1="0" y1="0" x2="0" y2="1">
                <stop offset="0%" stop-color="#818CF8" stop-opacity="0.28" />
                <stop offset="100%" stop-color="#818CF8" stop-opacity="0" />
              </linearGradient>
            </defs>
            <line class="bx-grid" x1="0" y1="28" x2="380" y2="28" />
            <line class="bx-grid" x1="0" y1="68" x2="380" y2="68" />
            <path v-if="revenueArea" class="bx-area" :d="revenueArea" fill="url(#bxRevFill)" />
            <path v-if="revenuePath" class="bx-line-rev" :d="revenuePath" />
            <path v-if="usersPath" class="bx-line-usr" :d="usersPath" />
            <circle v-if="revenueEnd" class="bx-dot-rev" :cx="revenueEnd.x" :cy="revenueEnd.y" r="4.5" />
            <text
              v-for="d in axisDates"
              :key="d.text"
              class="bx-axis"
              :x="d.x"
              y="121"
              :text-anchor="d.x < 20 ? 'start' : d.x > 360 ? 'end' : 'middle'"
            >{{ d.text }}</text>
          </svg>
          <div v-else class="bx-empty">{{ trendLoading ? '趋势加载中…' : '趋势数据暂未拿到' }}</div>

          <div class="bx-legend">
            <span><i class="is-rev" />营收</span>
            <span><i class="is-usr" />新增用户</span>
            <span style="margin-left: auto">近 {{ days }} 天</span>
          </div>
        </section>

        <!-- 存储盘 + 服务状态 -->
        <section class="bx-dial" aria-label="存储空间">
          <div class="bx-dial-head">
            <span>存储空间</span>
            <em>{{ servicesNote }}</em>
          </div>
          <svg class="bx-ring" width="110" height="110" viewBox="0 0 110 110" role="img" aria-label="存储已用比例">
            <circle class="bx-ring-dots" cx="55" cy="55" r="45" />
            <circle class="bx-ring-track" cx="55" cy="55" r="35" />
            <circle
              class="bx-ring-val"
              cx="55" cy="55" r="35"
              :stroke-dasharray="ringDash"
              transform="rotate(-90 55 55)"
            />
            <text x="55" y="53" text-anchor="middle">{{ diskUsedPct != null ? `${diskUsedPct}%` : '—' }}</text>
            <text x="55" y="68" text-anchor="middle">已用</text>
          </svg>
          <div class="bx-dial-foot">{{ diskText }}</div>
        </section>
      </div>

      <!-- 3. 底部两栏 -->
      <div class="bx-bottom">
        <section class="bx-stripcard" aria-label="扫描与刮削队列">
          <div class="bx-striphead">
            <span>扫描与刮削队列</span>
            <em>仅列真实待处理数与速率</em>
          </div>
          <div class="bx-qrow">
            <span>媒体扫描队列</span>
            <b>{{ probeText }}</b>
          </div>
          <div class="bx-qrow">
            <span>刮削任务</span>
            <b>{{ enrichText }}</b>
          </div>
        </section>

        <section class="bx-stripcard" aria-label="用户与有效订阅">
          <div class="bx-striphead">
            <span>用户与有效订阅</span>
            <em class="is-amber">
              {{ subscriptions ? `${subscriptions.expiring_7d} 个 7 日内到期` : '订阅数据暂未拿到' }}
            </em>
          </div>
          <div class="bx-usersrow">
            <div>
              <b>{{ todayNewUsers ?? '—' }}</b>
              <span v-if="usersDelta" class="bx-user-delta" :class="{ 'is-up': usersDelta.up }">
                今日新增 · {{ usersDelta.text }}
              </span>
              <small style="display: block; margin-top: 2px">
                总用户 {{ fmtCount(overview?.users.total) }} · 活跃 {{ fmtCount(overview?.users.active) }}
              </small>
            </div>
            <div style="text-align: right">
              <b style="font-size: 24px">{{ subscriptions?.active ?? '—' }}</b>
              <small style="display: block">有效订阅</small>
            </div>
          </div>
        </section>
      </div>
    </section>

    <!-- 右列：需要你处理 + 最近动态 -->
    <aside class="bx-deck" aria-label="需要你处理">
      <div class="bx-deck-head">
        <span>需要你处理</span>
        <span v-if="todoTotal != null" class="bx-deck-badge">{{ todoTotal }} 项待办</span>
      </div>

      <div class="bx-ticket-stack">
        <RouterLink
          v-for="row in todoRows"
          :key="row.key"
          :to="row.to"
          class="bx-ticket"
          :class="{ hi: row.key === hottestKey && (row.count ?? 0) > 0 }"
        >
          <span class="bx-ticket-left">
            <span class="bx-ticket-ico" :class="`is-${row.tone}`">
              <template v-if="row.glyph">{{ row.glyph }}</template>
              <Search v-else-if="row.useIcon === 'search'" />
              <ListChecks v-else />
            </span>
            <span style="min-width: 0">
              <span class="bx-ticket-name" style="display: block">{{ row.title }}</span>
              <span class="bx-ticket-sub" style="display: block">{{ row.desc }}</span>
            </span>
          </span>
          <span class="bx-ticket-count">{{ row.count ?? '—' }}</span>
        </RouterLink>
      </div>

      <div class="bx-deck-head" style="margin-top: 18px">
        <span>最近动态</span>
        <RouterLink to="/logs" class="bx-deck-link">全部记录 <ArrowUpRight :size="12" style="vertical-align: -1px" /></RouterLink>
      </div>

      <div v-if="recentLogs && recentLogs.length" class="bx-audit">
        <div v-for="log in recentLogs" :key="log.id" class="bx-audit-row">
          <i :style="{ background: logTone(log), boxShadow: `0 0 8px ${logTone(log)}` }" aria-hidden="true" />
          <span><b>{{ logAction(log) }}</b><template v-if="logTarget(log)"> · {{ logTarget(log) }}</template></span>
          <time>{{ relTime(log.created_at) }}</time>
        </div>
      </div>
      <div v-else class="bx-deck-empty">{{ recentLogs == null ? '动态暂未拿到' : '暂无记录' }}</div>

      <div style="margin-top: 12px; display: flex; align-items: center; gap: 8px; color: var(--bx-text-3); font-size: 11px">
        <RefreshCw :size="12" />
        <span>{{ updatedText ? `数据更新于 ${updatedText}` : '正在读取真实数据' }}</span>
        <button type="button" class="bx-btn" style="margin-left: auto; padding: 4px 10px" @click="loadAll">刷新</button>
      </div>
    </aside>
  </div>
</template>
