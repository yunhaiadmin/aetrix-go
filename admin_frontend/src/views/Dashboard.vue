<script setup lang="ts">
/**
 * 运营总览（Signal Desk 改版批 1，2026-12-07）
 *
 * 版式按设计稿：问候标题区（英文日期眉题 + 时段问候 + 更新时间/刷新）、
 * 「今日经营」4 张统计卡、「需要你处理」待办面板、「系统与服务」面板
 * （健康条 + 扫描/刮削/存储量表 + 每个服务角色的真实心跳）、
 * 「经营趋势」双线面板、「最近动态」表。样式走 ax-admin.css 的 sd- 组件，
 * 本页 scoped 只管版式骨架（网格/标题区/趋势图/服务行）。
 *
 * 数据只许真数，全部复用既有接口（口径与旧仪表盘一致）：
 * - 聚合优先 fetchDashboardAggregate（overview / playback / economy /
 *   trend / ops 五 part），失败回退逐个调用；
 * - 今日营收 / 今日新增用户取趋势序列末点（后端按上海日界补零、序列恒
 *   以今日收尾），涨跌与序列倒数第二点（昨日）同口径计算；
 * - 已支付订单 = economy 的 today_paid_count，注脚待支付 = orders.pending；
 * - 当前播放 = playback.now_playing 条数，注脚活跃会话 = overview.emby.active_sessions；
 * - 待办四行：工单 open / 求片 pending / 订单 pending 走 overview+economy，
 *   识别审查 pending 走审查队列接口的 total；每行「最早等待」由各队列列表
 *   接口按创建时间倒序分页取末行聚合（求片列表有 200 条上限且计数口径
 *   对不上时不下结论），拿不到就不显示，绝不编数；
 * - 系统状态：ops.health + probe（扫描队列）/ enrich（刮削任务）/ disk（存储）。
 *   扫描与刮削队列接口只给待处理数与速率、没有总量分母，量表条无真实
 *   比例可画，故这两条只显数字不画条；存储有真实百分比，照稿画条；
 * - 最近动态 = 操作日志最近 4 条（fetchLogs）；操作列走前端中文映射表
 *   （ACTION_LABELS，未知动作码回退原文），对象列走 TARGET_TYPE_LABELS。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'
import {
  AlertTriangle, ArrowUpRight, ListChecks, Receipt, RefreshCw, Search, UserPlus, Wallet, Play,
} from 'lucide-vue-next'
import {
  fetchOverview, fetchPlaybackStats,
  fetchStatsTrend, fetchDashboardAggregate, fetchLogs, fetchIdentifyReviewTasks,
  fetchTickets, fetchMediaSeeks, fetchBackendServices,
  type BackendServiceStatus, type DashboardAggregate, type DashboardOps } from '@/api/admin'
import { fetchEconomyStats, fetchEconomyOrders, type EconomyStats } from '@/api/economy'
import type { OverviewStats, PlaybackStats, TrendStats, AdminLogRow } from '@/types'
import { useAuthStore } from '@/stores/auth'
import { parseServerTime } from '@/utils/serverTime'

const auth = useAuthStore()

const overview = ref<OverviewStats | null>(null)
const playback = ref<PlaybackStats | null>(null)
const economy = ref<EconomyStats | null>(null)
const trend = ref<TrendStats | null>(null)
/** 聚合 ops part：健康 / 磁盘 / 探测与刮削积压 */
const ops = ref<DashboardOps | null>(null)
/** 后台服务角色（/services/status）：拿不到为 null，面板走占位，不编造角色 */
const services = ref<BackendServiceStatus[] | null>(null)
/** 识别审查待确认数（审查队列接口 total）；拿不到为 null，待办行计数显「—」 */
const identifyCount = ref<number | null>(null)
/** 最近动态：操作日志最近 4 条 */
const recentLogs = ref<AdminLogRow[] | null>(null)
const loading = ref(true)
const trendLoading = ref(false)
/** 核心三项（概览 / 播放 / 经营）里拿不到的那几项：页面照常渲染其余部分，顶部给一条可重试的提示 */
const failedParts = ref<string[]>([])
/** 本次数据加载完成时刻（标题区「数据更新于」与系统状态「最近检查」同源） */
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

/** 眉题英文日期（设计稿形态）：MONDAY, DECEMBER 07 */
const eyebrowDate = computed(() => {
  const d = new Date()
  return `${WEEKDAYS_EN[d.getDay()]}, ${MONTHS_EN[d.getMonth()]} ${String(d.getDate()).padStart(2, '0')}`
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

/** 涨跌文案：与昨日同口径比，绿涨红跌；昨日为 0 或缺数时返回 null（注脚改走累计口径） */
function deltaHint(today: number | null, yesterday: number | null): { text: string; cls: string } | null {
  if (today == null || yesterday == null || yesterday <= 0) return null
  if (today === yesterday) return { text: '与昨日持平', cls: '' }
  const pct = Math.abs(((today - yesterday) / yesterday) * 100).toFixed(1)
  return today > yesterday
    ? { text: `↑ ${pct}%`, cls: 'sd-up' }
    : { text: `↓ ${pct}%`, cls: 'sd-down' }
}

const revenueDelta = computed(() => deltaHint(todayRevenue.value, yesterdayPoint.value?.revenue ?? null))
const usersDelta = computed(() => deltaHint(todayNewUsers.value, yesterdayPoint.value?.new_users ?? null))

/** 当前播放：正在播的条目数（playback.now_playing），注脚活跃会话数 */
const nowPlayingCount = computed(() => playback.value?.now_playing.length ?? null)

function fmtMoney(v: number): string {
  return `$${v.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`
}

// ==================== 需要你处理 ====================

interface TodoRow {
  key: string
  title: string
  desc: string
  count: number | null
  to: string
  iconTone: 'red' | 'amber' | 'blue'
  /** 图标位：字形（! / $）或 lucide 组件名标记 */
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
      count: t, to: '/tickets?status=open', iconTone: 'red',
    },
    {
      key: 'seeks', title: '求片审核', useIcon: 'search',
      desc: todoDesc('seeks', s == null ? '求片数据暂未拿到' : s > 0 ? '新请求等待审核' : '暂无待审求片', s),
      count: s, to: '/media-seek?status=pending', iconTone: 'amber',
    },
    {
      key: 'orders', title: '待支付订单', glyph: '$',
      desc: todoDesc('orders', o == null ? '订单数据暂未拿到' : o > 0 ? '尚未完成支付' : '暂无待支付订单', o),
      count: o, to: '/orders?status=pending', iconTone: 'blue',
    },
    {
      key: 'identify', title: '媒体识别审查', useIcon: 'list',
      desc: todoDesc('identify', identifyCount.value == null ? '审查数据暂未拿到' : identifyCount.value > 0 ? '有条目需要人工确认' : '暂无待确认条目', identifyCount.value),
      count: identifyCount.value, to: '/identify-review', iconTone: 'blue',
    },
  ]
})

/** 待办合计：四项全取到才显示 pill（半截合计会误导） */
const todoTotal = computed<number | null>(() => {
  const counts = todoRows.value.map((r) => r.count)
  if (counts.some((c) => c == null)) return null
  return counts.reduce((sum: number, c) => sum + (c ?? 0), 0)
})

// ==================== 系统状态 ====================

const health = computed(() => ops.value?.health ?? null)

const healthTone = computed<'ok' | 'warn' | 'bad'>(() => {
  const h = health.value
  if (!h) return 'warn'
  return h.status === 'healthy' ? 'ok' : 'bad'
})

const healthTitle = computed(() => {
  const h = health.value
  if (!h) return '系统状态暂未拿到'
  return h.status === 'healthy' ? '所有服务运行正常' : '有服务异常，需要关注'
})

const healthNote = computed(() => {
  const h = health.value
  if (!h) return '健康数据暂未拿到，稍后刷新重试'
  if (h.status === 'healthy') return '服务可用性良好，暂无高优先级告警'
  return h.reasons.length ? h.reasons.join('；') : '后端报告异常，原因未细化'
})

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
  if (!d) return '—'
  if (diskUsedPct.value != null) return `${diskUsedPct.value}% 已用`
  if (d.free_bytes != null) return `${(d.free_bytes / 2 ** 30).toFixed(1)} GB 可用`
  return '余量未知'
})

// ==================== 服务角色（单容器多进程的真实心跳） ====================

/** 后端 role 码 → 大白话角色名；未知回退 role 原文，再回退服务名 */
const ROLE_LABELS: Record<string, string> = {
  api: '核心接口',
  worker: '后台任务',
  conductor: '容器编排',
  biz: '核心业务',
  readapi: '只读与封面',
  proto: '播放门禁',
  relay: '流媒体中继',
}

function roleLabelOf(s: BackendServiceStatus): string {
  return ROLE_LABELS[s.role] || s.role || s.name
}

/** 心跳滞后：只有后端真的给了 lag_seconds 才写，没给不编 */
function serviceLag(s: BackendServiceStatus): string {
  if (s.lag_seconds == null) return ''
  const lag = Math.max(0, s.lag_seconds)
  if (lag < 60) return `心跳 ${Math.round(lag)} 秒前`
  if (lag < 3600) return `心跳 ${Math.round(lag / 60)} 分钟前`
  return `心跳 ${Math.round(lag / 3600)} 小时前`
}

/** 状态码 → 中文 + 语气（healthy / stale / no_heartbeat / unknown / error） */
const SERVICE_STATES: Record<string, { text: string; tone: string }> = {
  healthy: { text: '正常', tone: 'ok' },
  stale: { text: '心跳滞后', tone: 'warn' },
  no_heartbeat: { text: '无心跳', tone: 'warn' },
  unknown: { text: '未知', tone: 'mute' },
  error: { text: '异常', tone: 'bad' },
}

function serviceState(s: BackendServiceStatus): { text: string; tone: string } {
  return SERVICE_STATES[s.status] || { text: s.status || '未知', tone: 'mute' }
}

const healthyServices = computed(
  () => (services.value ?? []).filter((s) => s.status === 'healthy').length,
)
const servicesNote = computed(() =>
  services.value == null
    ? '心跳状态暂未拿到'
    : `${healthyServices.value} / ${services.value.length} 正常`,
)
const servicesTone = computed(() => {
  if (services.value == null) return 'warn'
  return healthyServices.value === services.value.length ? 'ok' : 'warn'
})

// ==================== 经营趋势 ====================

const series = computed(() => trend.value?.series ?? [])

/** 一条序列 → SVG polyline 点串（各自按自身最大值归一，viewBox 640×100） */
function toPoints(values: number[]): string {
  const n = values.length
  if (n < 2) return ''
  const max = Math.max(...values, 1)
  return values
    .map((v, i) => `${((i * 640) / (n - 1)).toFixed(1)},${(92 - (v / max) * 84).toFixed(1)}`)
    .join(' ')
}

const revenuePoints = computed(() => toPoints(series.value.map((p) => Number(p.revenue) || 0)))
const usersPoints = computed(() => toPoints(series.value.map((p) => Number(p.new_users) || 0)))

/** 面积填充：同一条折线落到基线 y=92 上再闭合（图表底部那层淡淡的色） */
function toArea(points: string): string {
  if (!points) return ''
  return `0,92 ${points} 640,92`
}
const revenueArea = computed(() => toArea(revenuePoints.value))
const usersArea = computed(() => toArea(usersPoints.value))

/** 末端点坐标（x 恒为 640，y 与 polyline 同一归一）：末点带光圈，像播放器进度头 */
function toEnd(values: number[]): { x: number; y: number } | null {
  const n = values.length
  if (n < 2) return null
  const max = Math.max(...values, 1)
  return { x: 640, y: 92 - ((values[n - 1] || 0) / max) * 84 }
}
const revenueEnd = computed(() => toEnd(series.value.map((p) => Number(p.revenue) || 0)))
const usersEnd = computed(() => toEnd(series.value.map((p) => Number(p.new_users) || 0)))

/** x 轴日期：首 / 中 / 末（M/D 形态） */
const axisDates = computed(() => {
  const list = series.value
  if (!list.length) return []
  const idx = [0, Math.floor(list.length / 2), list.length - 1]
  return [...new Set(idx)].map((i) => list[i].date.slice(5).replace('-', '/'))
})

// ==================== 最近动态 ====================

/**
 * 操作列中文映射：后端动作码 → 大白话。与操作日志页 ACTION_LABELS 同源
 * （那边未导出，这里同值镜像并补齐后端审计动作全集与点号写法）；
 * 未知动作码回退原文，不吞数据。
 */
const ACTION_LABELS: Record<string, string> = {
  // 操作日志页既有口径
  admin_change_password: '修改管理员密码',
  update_user: '更新用户',
  reset_user_password: '重置用户密码',
  send_user_message: '发送用户消息',
  broadcast_message: '全站广播',
  create_registration_codes: '生成注册码',
  update_registration_code: '更新注册码',
  set_registration_mode: '设置注册模式',
  create_announcement: '发布公告',
  update_announcement: '更新公告',
  delete_announcement: '删除公告',
  update_ticket: '更新工单',
  reply_ticket: '回复工单',
  update_media_seek: '审核求片',
  grant_subscription: '授予订阅',
  extend_subscription: '延长订阅',
  economy_create_plan: '新建套餐',
  economy_update_plan: '修改套餐',
  economy_delete_plan: '删除套餐',
  economy_create_package: '新建充值包',
  economy_update_package: '修改充值包',
  economy_delete_package: '删除充值包',
  economy_create_exchange_codes: '生成兑换码',
  economy_update_exchange_code: '修改兑换码',
  economy_mark_order_paid: '人工补单',
  economy_update_settings: '修改经济设置',
  // 经济 / 订单 / 钱包
  economy_refund_order: '订单退款',
  economy_close_order: '关闭订单',
  economy_create_coupons: '生成优惠券',
  economy_update_coupon: '修改优惠券',
  economy_delete_coupon: '删除优惠券',
  economy_coupon_settings: '修改优惠券设置',
  wallet_adjust: '钱包调账',
  wallet_update_settings: '更新钱包设置',
  wallet_retry_rebate_reversal: '重试返利撤回',
  wallet_waive_rebate_reversal: '免除返利撤回',
  invite_promoter_update: '更新邀请推广设置',
  invite_rebate_settle: '结算邀请返利',
  invite_trial_policy_update: '更新邀请试用策略',
  generate_invitation_codes: '生成邀请码',
  update_invitation_code: '更新邀请码',
  revoke_invitation_codes: '吊销邀请码',
  // 管理员 / 账号 / 安全
  admin_grant: '授予管理员',
  admin_update: '更新管理员',
  admin_revoke: '撤销管理员',
  admin_logout: '管理员退出登录',
  admin_magic_login: '免登链接登录',
  admin_magic_link_generate: '生成免登链接',
  admin_magic_link_disable: '停用免登链接',
  admin_magic_frontend_handoff: '免登交接',
  login_lockout_update_config: '更新登录锁定配置',
  user_passkey_revoke: '吊销用户 Passkey',
  user_totp_reset: '重置用户两步验证',
  create_api_key: '创建 API Key',
  update_api_key: '更新 API Key',
  revoke_api_key: '吊销 API Key',
  capability_update: '更新功能开关',
  capability_test: '测试功能开关',
  // 媒体库（emby 写操作审计中间件）
  emby_create_library: '新建媒体库',
  emby_update_library: '更新媒体库',
  emby_delete_library: '删除媒体库',
  emby_scan_library: '扫描媒体库',
  emby_upload_library_cover: '上传库封面',
  emby_remove_library_cover: '移除库封面',
  emby_generate_virtual_libraries: '生成虚拟库',
  emby_run_repair: '运行媒体库修复',
  emby_scan_cancel: '取消扫描',
  emby_delete_item: '删除媒体条目',
  emby_stop_session: '停止播放会话',
  emby_probe_queue_reset: '重置探测队列',
  emby_create_mount: '新建挂载',
  emby_update_mount: '更新挂载',
  emby_delete_mount: '删除挂载',
  emby_admin_write: '媒体库写操作',
  save_emby_server_connection: '保存服务器连接',
  save_emby_server_name: '保存服务器名称',
  refresh_ea_mounts_health: '刷新节点健康',
  // 线路 / 可见范围
  create_realm_line: '新建线路',
  update_realm_line: '更新线路',
  delete_realm_line: '删除线路',
  reset_realm_line_traffic: '重置线路流量',
  sync_realm_nodes: '同步线路节点',
  update_library_scope_default: '更新默认可见范围',
  update_library_scope_user: '更新用户可见范围',
  remove_library_scope_user: '移除用户可见范围',
  // 注册码 / 设备 / 日志
  generate_registration_codes: '生成注册码',
  disable_registration_code_batch: '停用整批注册码',
  delete_registration_code: '删除注册码',
  update_device: '更新设备',
  remove_device: '移除设备',
  revoke_emby_token: '吊销播放令牌',
  revoke_whitelist_account: '撤销白名单账号',
  purge_login_logs: '清理登录日志',
  gdrive_sa_rotate: '轮换云盘子账号',
  // 内容 / 人物 / 封面
  person_merge: '合并人物',
  person_rename: '人物改名',
  merge_episode_versions: '合并剧集版本',
  unmerge_version: '拆分版本',
  unmerge_all_versions: '拆分全部版本',
  artwork_override_set: '设置图墙覆盖',
  artwork_override_delete: '删除图墙覆盖',
  cover_strategy_save: '保存封面策略',
  cover_mirror_retry: '重试封面镜像',
  // 治理
  governance_report_decide: '处置举报',
  governance_suspension_create: '停权处理',
  governance_suspension_revoke: '撤销停权',
  governance_freeze: '冻结账号',
  governance_freeze_release: '解除冻结',
  share_guard_policy_update: '更新防共享策略',
  purge_share_guard_events: '清理防共享事件',
  access_guard_policy_update: '更新访问拦截策略',
  access_guard_preview: '预览访问拦截',
  player_blacklist_update_config: '更新播放器黑名单',
  // 告警 / 提醒
  update_alert_rule: '更新告警规则',
  update_alert_settings: '更新告警设置',
  ack_alert: '确认告警',
  send_test_alert: '发送测试告警',
  run_expiry_reminders: '发送到期提醒',
  update_expiry_reminder_settings: '更新到期提醒设置',
  // 插件 / 官网 / 配置
  plugin_config: '更新插件配置',
  plugin_install: '安装插件',
  plugin_uninstall: '卸载插件',
  plugin_reinstall: '重装插件',
  plugin_purge_data: '清除插件数据',
  landing_content_update: '更新官网内容',
  landing_content_reset: '重置官网内容',
  privacy_policy_update: '更新隐私政策',
  site_drawer_config_update: '更新站点抽屉配置',
  license_update_config: '更新授权配置',
  license_verify_now: '立即校验授权',
  // 弹幕 / 热搜 / 其他配置
  danmaku_update_config: '更新弹幕配置',
  danmaku_delete_comment: '删除弹幕',
  danmaku_mute_user: '禁言弹幕用户',
  danmaku_unmute_user: '解除弹幕禁言',
  danmu_api_update_lines: '更新弹幕接口线路',
  search_hot_override_set: '设置热搜覆盖',
  search_hot_override_reorder: '热搜覆盖排序',
  search_hot_override_remove: '移除热搜覆盖',
  search_hot_stats_delete: '删除热搜统计',
  series_follow_admin_cancel: '取消追剧订阅',
  team_update_config: '更新团队配置',
  team_activate_playback: '开通团队播放',
  transfer_variant_transfer: '转存变体转移',
  transfer_variant_unbind: '解绑转存变体',
  stream_path_policies_import: '导入播放路径策略',
  delivery_plan_update_config: '更新交付计划配置',
  drive_api_update_config: '更新云盘接口配置',
  hotlink_update_config: '更新防盗链配置',
  mount_serving_update_config: '更新挂载供给配置',
  transfer_update_config: '更新转存配置',
  softdecode_update_config: '更新软解配置',
  install_app_update_config: '更新装机应用配置',
  items_dedup_cache_update_config: '更新去重缓存配置',
  welfare_config_update: '更新福利配置',
  // 点号写法（历史数据）
  'order.refund': '完成退款',
}

/** 对象列类型中文：与操作日志页 TARGET_TYPE_LABEL 同源，未知回退原文 */
const TARGET_TYPE_LABELS: Record<string, string> = {
  user: '用户',
  web_user: '用户',
  admin: '管理员',
  subscription: '订阅',
  plan: '套餐',
  package: '充值包',
  order: '订单',
  code: '码',
  registration_code: '注册码',
  invitation_code: '邀请码',
  exchange_code: '兑换码',
  invitation: '邀请',
  coupon: '优惠券',
  announcement: '公告',
  ticket: '工单',
  media_seek: '求片',
  media_item: '媒体条目',
  media_request: '媒体请求',
  device: '设备',
  user_device: '用户设备',
  realm: '服',
  server: '服务器',
  library: '媒体库',
  member_level: '会员等级',
  system: '系统',
  system_config: '系统配置',
  config: '配置',
  gdrive_sa: 'Google 子账号',
  emby: 'Emby',
  all_users: '全部用户',
  alert: '告警',
  alert_rule: '告警规则',
  api_key: 'API Key',
  client: '客户端',
  share_guard_event: '防共享事件',
  login_log: '登录日志',
  capability: '功能开关',
  self: '自己',
  plugin: '插件',
  playback_session: '播放会话',
  storage_mount: '存储挂载',
  pan115_account: '115 账号',
  probe: '探测队列',
  emby_api_token: '播放令牌',
}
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
  if (!log.target_type) return '—'
  const label = TARGET_TYPE_LABELS[log.target_type] ?? log.target_type
  return log.target_id != null ? `${label} #${log.target_id}` : label
}

/** 操作列：后端大白话标题（error_hint）优先，其次前端中文映射，未知回退动作码原文 */
function logAction(log: AdminLogRow): string {
  return log.error_hint?.title || ACTION_LABELS[log.action] || log.action
}
</script>

<template>
  <div>
    <!-- 标题区 -->
    <section class="ov-heading">
      <div class="ov-heading-text">
        <div class="sd-eyebrow ov-eyebrow">{{ eyebrowDate }}</div>
        <h1 class="ov-h1">{{ greeting }}</h1>
        <div class="ov-sub">这是今天的运营概况。先处理待办，再看看全站运行状态。</div>
      </div>
      <div class="ov-updated">
        <span v-if="updatedText" class="ov-updated-time"><i class="ov-live-dot" aria-hidden="true" />数据更新于 {{ updatedText }}</span>
        <button type="button" class="ov-refresh" @click="loadAll">
          <RefreshCw :size="14" /> 刷新
        </button>
      </div>
    </section>

    <el-alert
      v-if="!loading && failedParts.length"
      type="warning"
      :closable="false"
      show-icon
      style="margin-bottom: 18px"
      :title="`部分数据没拿到：${failedParts.join('、')}。下面对应的数字暂按占位显示。`"
    >
      <template #default>
        <el-button size="small" :icon="AlertTriangle" @click="loadAll">重新加载</el-button>
      </template>
    </el-alert>

    <!-- 今日经营 -->
    <div class="sd-section-title">今日经营</div>
    <section class="ov-stats" aria-label="今日经营">
      <div class="sd-stat ov-stat ov-stat--hero">
        <div class="sd-stat-label">
          <span class="ov-stat-badge"><Wallet :size="14" /></span>今日营收
        </div>
        <div class="sd-stat-value">{{ todayRevenue != null ? fmtMoney(todayRevenue) : '—' }}</div>
        <div class="sd-stat-hint">
          <template v-if="revenueDelta">
            <span class="ov-delta" :class="revenueDelta.cls">{{ revenueDelta.text }}</span>较昨日
          </template>
          <template v-else>累计营收 {{ fmtMoney(economy?.orders.revenue ?? 0) }}</template>
        </div>
      </div>
      <div class="sd-stat ov-stat">
        <div class="sd-stat-label">
          <span class="ov-stat-badge ov-stat-badge--ice"><Receipt :size="14" /></span>已支付订单
        </div>
        <div class="sd-stat-value">{{ economy?.orders.today_paid_count ?? '—' }}</div>
        <div class="sd-stat-hint">
          其中 <span class="sd-amber">{{ economy?.orders.pending ?? '—' }} 笔</span>待支付
        </div>
      </div>
      <div class="sd-stat ov-stat">
        <div class="sd-stat-label">
          <span class="ov-stat-badge ov-stat-badge--green"><UserPlus :size="14" /></span>新增用户
        </div>
        <div class="sd-stat-value">{{ todayNewUsers ?? '—' }}</div>
        <div class="sd-stat-hint">
          <template v-if="usersDelta">
            <span class="ov-delta" :class="usersDelta.cls">{{ usersDelta.text }}</span>较昨日
          </template>
          <template v-else>近 {{ days }} 天共新增 {{ trend?.totals.new_users ?? 0 }}</template>
        </div>
      </div>
      <div class="sd-stat ov-stat">
        <div class="sd-stat-label">
          <span class="ov-stat-badge ov-stat-badge--amber"><Play :size="14" /></span>当前播放
        </div>
        <div class="sd-stat-value">{{ nowPlayingCount ?? '—' }}</div>
        <div class="sd-stat-hint">活跃会话　{{ overview?.emby.active_sessions ?? '—' }}</div>
      </div>
    </section>

    <div class="ov-mid">
      <!-- 需要你处理 -->
      <section class="sd-panel ov-todo" aria-label="需要你处理">
        <div class="sd-panel-head">
          <div>
            <div class="sd-panel-title">需要你处理</div>
            <div class="sd-meta">按优先级排列 · 点击进入对应队列</div>
          </div>
          <span v-if="todoTotal != null" class="sd-pill">{{ todoTotal }} 项待办</span>
        </div>
        <div class="ov-todo-body">
          <RouterLink v-for="row in todoRows" :key="row.key" :to="row.to" class="sd-row">
            <span class="sd-row-icon" :class="row.iconTone === 'amber' ? '' : row.iconTone">
              <template v-if="row.glyph">{{ row.glyph }}</template>
              <Search v-else-if="row.useIcon === 'search'" />
              <ListChecks v-else />
            </span>
            <span>
              <span class="sd-row-title" style="display: block">{{ row.title }}</span>
              <span class="sd-row-desc" style="display: block">{{ row.desc }}</span>
            </span>
            <span class="sd-count">{{ row.count ?? '—' }}</span>
            <span class="sd-arrow">›</span>
          </RouterLink>
        </div>
        <div class="ov-todo-foot">
          <span class="sd-meta">按排队时间先到先处理</span>
          <RouterLink to="/queue" class="ov-more">全部队列 <ArrowUpRight :size="13" /></RouterLink>
        </div>
      </section>

      <!-- 系统与服务：健康、队列与存储 + 每个角色的真实心跳 -->
      <section class="sd-panel" aria-label="系统与服务">
        <div class="sd-panel-head">
          <div class="sd-panel-title">系统与服务</div>
          <span class="sd-meta">最近检查 {{ updatedText || '—' }}</span>
        </div>
        <div class="sd-health" :class="healthTone === 'ok' ? '' : healthTone">
          <b>●</b>{{ healthTitle }}
          <small>{{ healthNote }}</small>
        </div>
        <div class="sd-meter">
          媒体扫描队列 <span class="sd-meter-val">{{ probeText }}</span>
        </div>
        <div class="sd-meter">
          刮削任务 <span class="sd-meter-val">{{ enrichText }}</span>
        </div>
        <div class="sd-meter">
          存储空间 <span class="sd-meter-val">{{ diskText }}</span>
          <div v-if="diskUsedPct != null" class="sd-track">
            <div class="sd-fill amber" :style="{ width: `${diskUsedPct}%` }" />
          </div>
        </div>

        <!-- 服务角色（单容器多进程的真实心跳；后端没报就显占位，不画假角色） -->
        <div class="ov-svc-head">
          <span class="ov-svc-cap">服务角色 · {{ servicesNote }}</span>
          <span class="ov-svc-pill" :class="servicesTone">
            {{ services == null ? '待检查' : servicesTone === 'ok' ? '运行正常' : '需要关注' }}
          </span>
        </div>
        <div v-if="services && services.length" class="ov-svc-list">
          <div v-for="s in services" :key="s.name" class="ov-svc">
            <span class="ov-svc-main">
              <span class="ov-svc-name">{{ roleLabelOf(s) }}</span>
              <span class="ov-svc-sub">{{ s.name }}<template v-if="serviceLag(s)"> · {{ serviceLag(s) }}</template></span>
            </span>
            <span class="ov-svc-state" :class="serviceState(s).tone">
              <i aria-hidden="true" />{{ serviceState(s).text }}
            </span>
          </div>
        </div>
        <div v-else class="sd-empty">
          {{ services == null ? '服务状态暂未拿到，稍后刷新重试' : '后端还没有上报服务角色' }}
        </div>
      </section>
    </div>

    <div class="ov-bottom">
      <!-- 经营趋势 -->
      <section class="sd-panel" aria-label="经营趋势">
        <div class="sd-panel-head">
          <div>
            <div class="sd-panel-title">经营趋势</div>
            <div class="sd-meta">营收与新增用户 · 近 {{ days }} 天</div>
          </div>
          <span class="ov-ranges">
            <button
              v-for="d in [7, 14, 30]"
              :key="d"
              type="button"
              class="ov-range"
              :class="{ active: days === d }"
              @click="days = d"
            >
              {{ d }}天
            </button>
          </span>
        </div>
        <svg class="ov-spark" viewBox="0 0 640 100" preserveAspectRatio="none" role="img" aria-label="经营趋势">
          <defs>
            <linearGradient id="ovRevFill" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" class="ov-stop-rev" />
              <stop offset="58%" class="ov-stop-rev-2" />
              <stop offset="100%" class="ov-stop-fade" />
            </linearGradient>
            <linearGradient id="ovUsrFill" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" class="ov-stop-usr" />
              <stop offset="58%" class="ov-stop-usr-2" />
              <stop offset="100%" class="ov-stop-fade" />
            </linearGradient>
          </defs>
          <line x1="0" y1="20" x2="640" y2="20" />
          <line x1="0" y1="50" x2="640" y2="50" />
          <line x1="0" y1="80" x2="640" y2="80" />
          <polygon v-if="revenueArea" class="ov-area" :points="revenueArea" fill="url(#ovRevFill)" />
          <polygon v-if="usersArea" class="ov-area" :points="usersArea" fill="url(#ovUsrFill)" />
          <polyline v-if="revenuePoints" class="ov-line ov-line-rev" :points="revenuePoints" />
          <polyline v-if="usersPoints" class="ov-line ov-line-usr" :points="usersPoints" />
          <circle v-if="revenueEnd" class="ov-dot ov-dot-rev" :cx="revenueEnd.x" :cy="revenueEnd.y" r="3" />
          <circle v-if="usersEnd" class="ov-dot ov-dot-usr" :cx="usersEnd.x" :cy="usersEnd.y" r="3" />
        </svg>
        <div class="sd-legend">
          <span style="color: var(--blue)">●</span> 营收　
          <span style="color: var(--green)">●</span> 新增用户
          <span style="float: right">{{ axisDates.join('　　') }}</span>
        </div>
        <div v-if="!trendLoading && !series.length" class="sd-empty">趋势数据暂未拿到</div>
      </section>

      <!-- 最近动态 -->
      <section class="sd-panel" aria-label="最近动态">
        <div class="sd-panel-head">
          <div class="sd-panel-title">最近动态</div>
          <RouterLink to="/logs" class="ov-more">全部记录 <ArrowUpRight :size="13" /></RouterLink>
        </div>
        <table v-if="recentLogs && recentLogs.length" class="sd-table">
          <thead>
            <tr><th>操作</th><th>对象</th><th>时间</th></tr>
          </thead>
          <tbody>
            <tr v-for="log in recentLogs" :key="log.id">
              <td>{{ logAction(log) }}</td>
              <td>{{ logTarget(log) }}</td>
              <td>{{ relTime(log.created_at) }}</td>
            </tr>
          </tbody>
        </table>
        <div v-else class="sd-empty">{{ recentLogs == null ? '动态暂未拿到' : '暂无记录' }}</div>
      </section>
    </div>
  </div>
</template>

<style scoped>
/* 版式骨架；组件形态（卡片 / 行 / 表）走 ax-admin.css 的 sd- 一节 */
.ov-heading {
  position: relative;
  isolation: isolate;
  display: flex;
  justify-content: space-between;
  align-items: flex-end;
  gap: 18px;
  margin-bottom: 26px;
  padding-bottom: 20px;
}

/* 标题区背后的一层舞台光：左琥珀、右蓝宝石，向下渐隐——影厅开场的那束顶光。
   只活在标题区高度内，不压到下面的数据。 */
.ov-heading::before {
  content: '';
  position: absolute;
  left: -34px;
  right: -34px;
  top: -26px;
  bottom: 0;
  z-index: -1;
  pointer-events: none;
  background:
    radial-gradient(44% 120% at 10% 0%, rgba(255, 176, 102, 0.14) 0%, transparent 68%),
    radial-gradient(52% 128% at 80% 0%, rgba(86, 118, 255, 0.16) 0%, transparent 70%);
  -webkit-mask-image: linear-gradient(180deg, #000 34%, transparent 100%);
  mask-image: linear-gradient(180deg, #000 34%, transparent 100%);
}

/* 标题区下缘的一道渐隐光线：把「影厅开场」与下面的数据分开 */
.ov-heading::after {
  content: '';
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  height: 1px;
  pointer-events: none;
  background: linear-gradient(90deg, rgba(255, 255, 255, 0.18), rgba(255, 255, 255, 0.05) 42%, transparent 88%);
}

.ov-heading-text { min-width: 0; }

/* 眉题：日期前一颗琥珀色小灯（放映机指示灯），字距再开一点 */
.ov-eyebrow {
  display: inline-flex;
  align-items: center;
  gap: 8px;
}
.ov-eyebrow::before {
  content: '';
  width: 5px;
  height: 5px;
  border-radius: 50%;
  background: var(--au-warning);
  box-shadow: 0 0 10px 1px var(--au-amber-glow);
}

.ov-h1 {
  font-size: 42px;
  line-height: 1.08;
  letter-spacing: -0.045em;
  margin: 12px 0 10px;
  font-weight: 650;
  /* 顶端亮、底端沉的金属字：黑底上有一点银幕反光，不是纯白平涂 */
  background: linear-gradient(180deg, #ffffff 0%, #e3e9f7 56%, #b9c4dc 100%);
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
}

html[data-theme='light'] .ov-h1 {
  background: linear-gradient(180deg, #16181d 0%, #2a2f3a 60%, #4b5262 100%);
  -webkit-background-clip: text;
  background-clip: text;
}

.ov-sub { color: var(--au-text-3); font-size: var(--ax-fs-aux); }

.ov-updated {
  display: flex;
  align-items: center;
  gap: 10px;
  color: var(--au-text-4);
  font-size: var(--ax-fs-aux-sm);
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}

.ov-updated-time {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  color: var(--au-text-4);
}

/* 「数据更新于」前的呼吸灯：表示这是活数据 */
.ov-live-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--au-success);
  box-shadow: 0 0 0 3px rgba(98, 214, 160, 0.12), 0 0 10px 1px rgba(98, 214, 160, 0.55);
  animation: ax-live-pulse 2.6s var(--au-ease) infinite;
}

@media (prefers-reduced-motion: reduce) {
  .ov-live-dot { animation: none; }
}

/* 刷新：一颗小幽灵按钮（图标 + 文字），悬停提边、聚焦有环；玻璃质感与顶栏同档 */
.ov-refresh {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 30px;
  padding: 0 11px;
  border: 1px solid var(--au-glass-border);
  border-radius: var(--au-r-full);
  background: var(--au-glass-soft);
  color: var(--au-text-2);
  font: inherit;
  font-size: var(--ax-fs-aux-sm);
  cursor: pointer;
  -webkit-backdrop-filter: blur(12px);
  backdrop-filter: blur(12px);
  box-shadow: var(--au-rim-soft);
  transition: border-color var(--au-fast) var(--au-ease), color var(--au-fast) var(--au-ease),
    box-shadow var(--au-fast) var(--au-ease);
}

.ov-refresh:hover {
  border-color: var(--au-glass-border-hover);
  color: var(--au-text);
  box-shadow: var(--au-rim-soft), 0 0 24px -10px var(--au-primary-glow);
}
.ov-refresh:active { transform: translateY(1px); }
.ov-refresh:focus-visible { outline: 2px solid var(--au-border-focus); outline-offset: 2px; }

.ov-stats {
  display: grid;
  grid-template-columns: minmax(0, 1.22fr) repeat(3, minmax(0, 1fr));
  gap: 12px;
  margin-bottom: 16px;
}

/* 统计卡标签前的小图标：装在玻璃小方片里，主色发光（四张卡各有自己的语义词） */
.ov-stat-badge {
  width: 26px;
  height: 26px;
  flex: none;
  display: inline-grid;
  place-items: center;
  margin-right: 2px;
  border-radius: 8px;
  color: var(--au-primary);
  background: linear-gradient(150deg, rgba(140, 166, 255, 0.24), rgba(140, 166, 255, 0.04));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.18), 0 6px 18px -10px var(--au-primary-glow);
}

.ov-stat-badge--amber {
  color: var(--au-warning);
  background: linear-gradient(150deg, rgba(242, 192, 120, 0.26), rgba(242, 192, 120, 0.04));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.18), 0 6px 18px -10px var(--au-amber-glow);
}

.ov-stat-badge--green {
  color: var(--au-success);
  background: linear-gradient(150deg, rgba(98, 214, 160, 0.24), rgba(98, 214, 160, 0.04));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.18), 0 6px 18px -10px rgba(98, 214, 160, 0.45);
}

.ov-stat-badge--ice {
  color: #a9c4ff;
  background: linear-gradient(150deg, rgba(169, 196, 255, 0.26), rgba(169, 196, 255, 0.04));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.18), 0 6px 18px -10px var(--au-primary-glow);
}

/* 首卡（今日营收）做主位：琥珀散射光 + 更大的数字，四张卡有真正的层级 */
.ov-stat--hero {
  background:
    radial-gradient(120% 92% at 0% 0%, rgba(255, 176, 102, 0.17) 0%, rgba(255, 176, 102, 0.03) 46%, transparent 64%),
    radial-gradient(110% 90% at 100% 100%, rgba(140, 166, 255, 0.07), transparent 70%),
    var(--au-glass);
}
.ov-stat--hero .sd-stat-value { font-size: 40px; letter-spacing: -0.048em; }

/* 涨跌小牌：绿涨红跌，底色与描边同色系 */
.ov-delta {
  display: inline-flex;
  align-items: center;
  margin-right: 7px;
  padding: 1px 7px;
  border-radius: var(--au-r-full);
  font-size: var(--ax-fs-micro);
  font-weight: 650;
  background: rgba(255, 255, 255, 0.05);
  border: 1px solid var(--au-glass-border);
}
.ov-delta.sd-up {
  color: var(--au-success);
  background: var(--au-success-soft);
  border-color: var(--au-success-border);
  box-shadow: 0 0 16px -8px var(--au-success);
}
.ov-delta.sd-down {
  color: var(--au-danger);
  background: var(--au-danger-soft);
  border-color: var(--au-danger-border);
}

.ov-mid,
.ov-bottom {
  display: grid;
  gap: 14px;
}

.ov-mid {
  grid-template-columns: minmax(0, 1.35fr) minmax(280px, 0.85fr);
  margin-bottom: 14px;
}

.ov-bottom {
  grid-template-columns: minmax(0, 1.2fr) minmax(280px, 0.85fr);
}

/* 最近动态：右列，与趋势同高 */

/* 待办面板：固定四行，底部贴一条「全部队列」的尾行（把面板高度撑满右列） */
.ov-todo { display: flex; flex-direction: column; }
.ov-todo-body { flex: 1; }
.ov-todo-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  margin-top: 12px;
  padding-top: 10px;
  border-top: 1px solid var(--au-border);
}

.ov-todo-foot .ov-more { margin-top: 0; }

/* 服务角色：状态卡底部追加的一小节，眉行带状态胶囊 */
.ov-svc-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid var(--au-border);
}

.ov-svc-cap {
  font-size: var(--ax-fs-aux-sm);
  font-weight: 600;
  letter-spacing: 0.04em;
  color: var(--au-text-3);
}

/* 服务角色：一行一个角色，名字在上、服务名与心跳在下，右侧状态灯 */
.ov-svc-pill {
  flex: none;
  padding: 3px 9px;
  border-radius: var(--au-r-full);
  border: 1px solid var(--au-success-border);
  background: var(--au-success-soft);
  color: var(--au-success);
  font-size: var(--ax-fs-micro);
  font-weight: 600;
  white-space: nowrap;
  box-shadow: 0 0 18px -10px var(--au-success);
}

.ov-svc-pill.warn {
  border-color: var(--au-warning-border);
  background: var(--au-warning-soft);
  color: var(--au-warning);
  box-shadow: 0 0 18px -10px var(--au-amber-glow);
}

.ov-svc-list { display: flex; flex-direction: column; }

.ov-svc {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 10px 8px;
  margin: 0 -8px;
  border-radius: var(--au-r-sm);
  transition: background var(--au-fast) var(--au-ease);
}

.ov-svc + .ov-svc { box-shadow: inset 0 1px 0 var(--au-border); }

@media (hover: hover) and (pointer: fine) {
  .ov-svc:hover { background: var(--au-violet-soft); }
}

.ov-svc-main {
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.ov-svc-name {
  font-size: var(--ax-fs-aux);
  font-weight: 600;
  color: var(--au-text);
}

.ov-svc-sub {
  font-size: var(--ax-fs-micro);
  color: var(--au-text-4);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* 状态灯：小圆点自带光晖，颜色就是结论 */
.ov-svc-state {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: var(--ax-fs-micro);
  font-weight: 600;
  color: var(--au-success);
}

.ov-svc-state i {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
  box-shadow: 0 0 8px currentColor;
}

.ov-svc-state.warn { color: var(--au-warning); }
.ov-svc-state.bad { color: var(--au-danger); }
.ov-svc-state.mute { color: var(--au-text-4); }

/* 区间切换：分段控件（选中项浮起来一点，未选中是静的） */
.ov-ranges {
  display: inline-flex;
  gap: 2px;
  padding: 2px;
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-full);
  background: var(--au-surface-2);
}

.ov-range {
  border: 0;
  background: none;
  padding: 3px 10px;
  border-radius: var(--au-r-full);
  font-size: var(--ax-fs-micro);
  font-family: inherit;
  color: var(--au-text-3);
  cursor: pointer;
  transition: background var(--au-fast) var(--au-ease), color var(--au-fast) var(--au-ease);
}

.ov-range:hover { color: var(--au-text-2); }

.ov-range.active {
  background: var(--au-surface);
  color: var(--au-text);
  font-weight: 600;
  box-shadow: var(--au-shadow-1);
}

.ov-spark {
  width: 100%;
  height: 112px;
  display: block;
  margin: 12px 0 10px;
  overflow: visible;
  /* 图表整体的一层冷光：像投影打在幕布上的反射，不参与数据可读性 */
  filter: drop-shadow(0 12px 24px rgba(86, 118, 255, 0.1));
}

.ov-spark line {
  stroke: var(--au-border);
  stroke-width: 1;
  stroke-dasharray: 2 7;
  opacity: 0.75;
}

.ov-line {
  fill: none;
  stroke-width: 2;
  stroke-linecap: round;
  stroke-linejoin: round;
}

/* 两条线各自发光：营收走冰蓝、新增用户走翡翠绿 */
.ov-line-rev { stroke: var(--blue); filter: drop-shadow(0 0 7px rgba(140, 166, 255, 0.75)); }
.ov-line-usr { stroke: var(--green); filter: drop-shadow(0 0 7px rgba(98, 214, 160, 0.6)); }

/* 末点：实心亮点 + 晕开的光圈（进度头那种“正在发生”的感觉） */
.ov-dot { stroke: none; }
.ov-dot-rev { fill: #e6edff; filter: drop-shadow(0 0 8px rgba(140, 166, 255, 0.95)); }
.ov-dot-usr { fill: #dcffec; filter: drop-shadow(0 0 8px rgba(98, 214, 160, 0.9)); }

/* 面积色标：SVG 的 stop-color 不能吃 presentation attribute 里的 var()，
   走 CSS 属性就跟着主题走 */
.ov-stop-rev { stop-color: var(--blue); stop-opacity: 0.3; }
.ov-stop-rev-2 { stop-color: var(--blue); stop-opacity: 0.11; }
.ov-stop-usr { stop-color: var(--green); stop-opacity: 0.2; }
.ov-stop-usr-2 { stop-color: var(--green); stop-opacity: 0.07; }
.ov-stop-fade { stop-opacity: 0; }

/* 浅色档：纸底上的面积填充要退一档，不然像一块蓝绿实色板 */
html[data-theme='light'] .ov-stop-rev { stop-opacity: 0.16; }
html[data-theme='light'] .ov-stop-rev-2 { stop-opacity: 0.05; }
html[data-theme='light'] .ov-stop-usr { stop-opacity: 0.12; }
html[data-theme='light'] .ov-stop-usr-2 { stop-opacity: 0.04; }

.ov-area { stroke: none; }

/* 「全部记录 →」：右上角的小链接，悬停主色 */
.ov-more {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  margin-top: 3px;
  font-size: var(--ax-fs-aux-sm);
  color: var(--au-text-3);
  text-decoration: none;
  transition: color var(--au-fast) var(--au-ease);
}

.ov-more:hover { color: var(--au-primary); }
.ov-more:focus-visible { outline: 2px solid var(--au-border-focus); outline-offset: 2px; }

@media (max-width: 940px) {
  .ov-mid,
  .ov-bottom { grid-template-columns: 1fr; }
  .ov-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}

@media (max-width: 650px) {
  .ov-heading { display: block; margin-bottom: 18px; padding-bottom: 16px; }
  .ov-h1 { font-size: 30px; }
  .ov-updated { margin-top: 12px; }
  .ov-stats { gap: 9px; }
  .ov-stat--hero .sd-stat-value { font-size: 32px; }
  .ov-mid,
  .ov-bottom { gap: 10px; }
  .ov-spark { height: 92px; }
}
</style>
