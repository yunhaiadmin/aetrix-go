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
 * - 当前播放 = playback.now_playing_total 真实场数（列表 LIMIT 10 只作展示），
 *   活跃会话 = overview.emby.active_sessions；放映带 30 秒轻量轮询
 *   /stats/now-playing（页面不可见时跳过），不再是打开时的快照；
 * - 待办四行：工单 open / 求片 pending / 订单 pending 走 overview+economy，
 *   识别审查 pending 走审查队列接口 total；「最早等待」由各队列列表接口按创建
 *   时间倒序取末行聚合（拿不到就不显示）；
 * - 系统状态：ops.health + probe / enrich / disk；服务角色走 /services/status。
 *
 * 三期升级（2026-12-15，版式不动、只叠交互与质感）：
 * - 放映带牌位可点：原地弹轻量「放映监视卡」（片名/剧集、观看用户、设备与
 *   客户端、实时走秒进度 + 「查看用户 360°」）；接口没有转码 / 直链 / 码率
 *   字段，所以卡片不写播放方式，也不假装转码状态；
 * - 趋势图加磁吸游标 + 浮动数据胶囊（日期 / 营收 / 新增用户），7·14·30 天
 *   切换时两条折线按数值插值缓过云（交替采样重算路径，不硬切）；
 * - 待办批完一条：右列冒一个微弹勾号，角标数字跟着弹一下；
 * - 今日营收数字更新时，暖黄油卡片扫过一道柔光。
 */
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  AlertTriangle, ArrowUpRight, Check, ChevronRight, Keyboard, ListChecks, RefreshCw, Search, X,
} from 'lucide-vue-next'
import {
  fetchOverview, fetchPlaybackStats, fetchNowPlaying,
  fetchStatsTrend, fetchDashboardAggregate, fetchLogs, fetchIdentifyReviewTasks,
  fetchTickets, fetchMediaSeeks, fetchBackendServices, fetchUsers,
  closeTicket, ignoreIdentifyReviewTask, rerunIdentifyReviewTask, updateMediaSeek,
  type BackendServiceStatus, type DashboardAggregate, type DashboardOps,
  type IdentifyReviewTask } from '@/api/admin'
import {
  fetchEconomyStats, fetchEconomyOrders, closeOrder, markOrderPaid,
  type EconomyStats, type OrderRow,
} from '@/api/economy'
import { actionLabel, targetTypeLabel } from '@/utils/auditLabels'
import type {
  OverviewStats, PlaybackStats, TrendStats, AdminLogRow, MediaSeekRow, NowPlayingItem,
  NowPlayingSnapshot, TicketRow,
} from '@/types'
import { useAuthStore } from '@/stores/auth'
import { parseServerTime } from '@/utils/serverTime'
import { useAnimatedNumber } from '@/composables/useAnimatedNumber'
import { useFocusTrap } from '@/composables/useFocusTrap'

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
 * 求片：管理列表带 status_filter=pending 在后端过滤、按创建时间倒序、
 * 200 条硬上限（全服口径 realm_id=0）。只有未触上限（返回不足 200 条
 * = pending 集合完整）且条数与总览计数一致时，min(created_at) 才是
 * 真值；否则不下结论。
 */
async function oldestPendingSeek(): Promise<string | null> {
  try {
    const list = await fetchMediaSeeks({ realm_id: 0, status_filter: 'pending' })
    if (!Array.isArray(list) || list.length >= 200) return null
    const expected = overview.value?.media_seeks.pending ?? null
    if (expected != null && expected !== list.length) return null
    return minCreatedAt(list.map((s) => s.created_at))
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
  // 手动刷新后放映带回到聚合口径，不让旧轮询快照压住新数据
  reelLive.value = null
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

onMounted(() => {
  loadAll()
  // 就地批处理的键盘流转（只在抽屉打开时生效，函数内部自己判定）
  window.addEventListener('keydown', onFlowKey)
  // 放映带轻量轮询：30 秒一跳、页面不可见跳过、切回前台立即补一跳
  reelTimer = window.setInterval(() => { void pollReel() }, REEL_POLL_MS)
  document.addEventListener('visibilitychange', onReelVisibility)
})

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onFlowKey)
  if (reelTimer != null) window.clearInterval(reelTimer)
  document.removeEventListener('visibilitychange', onReelVisibility)
  stopReelTick()
  window.removeEventListener('keydown', onReelPopKey)
  window.removeEventListener('resize', onReelResize)
  document.removeEventListener('pointerdown', onReelDocDown, true)
})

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

/** 涨跌文案：与昨日同口径比，绿涨红跌；昨日为 0 或缺数时返回 null。
 * 持平单独标 flat：模板据此只显「与昨日持平」，不再拼「较昨日 与昨日持平」。 */
function deltaHint(
  today: number | null,
  yesterday: number | null,
): { text: string; up: boolean; flat: boolean } | null {
  if (today == null || yesterday == null || yesterday <= 0) return null
  if (today === yesterday) return { text: '与昨日持平', up: true, flat: true }
  const pct = Math.abs(((today - yesterday) / yesterday) * 100).toFixed(1)
  return { text: `${today > yesterday ? '↑' : '↓'} ${pct}%`, up: today > yesterday, flat: false }
}

const revenueDelta = computed(() => deltaHint(todayRevenue.value, yesterdayPoint.value?.revenue ?? null))
const usersDelta = computed(() => deltaHint(todayNewUsers.value, yesterdayPoint.value?.new_users ?? null))

/** 当前播放：真实场数（now_playing_total），注脚活跃会话数；
 * 数据还没拿到时为 null（显「—」），拿到且 0 场就显 0，不混淆。 */
const nowPlayingCount = computed(
  () => (playback.value || reelLive.value ? reelCount.value : null),
)

// ==================== 实时放映带（2026-12-14） ====================
//
// 数据真源只有 now_playing（片名 / 剧名 / 观看人 / 客户端 / 进度 ticks）。
// 接口**没有封面图字段**，所以不做「猜封面地址」的假图：每条用按片名哈希出来的
// 电影感渐变牌位 + 首字，不会破图，也不会把别人的海报安错片子。
// 0 场时整条不渲染（Hero 保持原高度），会话多了只展示前 4 条并给「+N」。
//
// 实时口径（#358 深审 P2-6）：首屏用聚合 playback part，之后 30 秒一跳
// 走轻量接口 /stats/now-playing（只回快照、2 条查询；页面不可见跳过、
// 切回前台立即补一跳、失败静默保留旧快照下跳再试）。场数/人数走后端
// 真实计数 now_playing_total / now_playing_users，列表 LIMIT 10 截断
// 不再让「N 场」少报。选轮询不选改文案：放映带叫「实时」就得是实时的，
// 30 秒克制间隔 + 不可见停跳，成本可忽略。

const REEL_LIMIT = 4
const REEL_POLL_MS = 30_000
/** 轮询拿到的最新快照；null = 还没轮询过，用首屏聚合的 playback */
const reelLive = ref<NowPlayingSnapshot | null>(null)
let reelTimer: number | null = null
let reelPolling = false

const reelSource = computed(() => reelLive.value?.now_playing ?? playback.value?.now_playing ?? [])
const reelItems = computed(() => reelSource.value.slice(0, REEL_LIMIT))
/** 真实场数；旧后端无 total 时至少按已展示条数报，不编造 */
const reelCount = computed(
  () => reelLive.value?.now_playing_total ?? playback.value?.now_playing_total ?? reelItems.value.length,
)
const reelMore = computed(() => Math.max(0, reelCount.value - reelItems.value.length))
/** 在看人数（后端去重计数；无字段时按已展示列表去重兜底） */
const reelUsers = computed(
  () => reelLive.value?.now_playing_users
    ?? playback.value?.now_playing_users
    ?? new Set(reelSource.value.map((i) => i.username)).size,
)

async function pollReel() {
  if (document.hidden || reelPolling) return
  reelPolling = true
  try {
    reelLive.value = await fetchNowPlaying()
  } catch {
    /* 静默保留旧快照，下一跳再试，不弹错打扰 */
  } finally {
    reelPolling = false
  }
}

function onReelVisibility() {
  if (!document.hidden) void pollReel()
}

function hashText(text: string): number {
  let h = 0
  for (let i = 0; i < text.length; i += 1) h = (h * 31 + text.charCodeAt(i)) % 360
  return h
}

/** 片名哈希 → 两档邻近色相的渐变牌位（同一部片每次打开颜色一致） */
function posterStyle(item: NowPlayingItem): Record<string, string> {
  const h = hashText(item.series_name || item.name || item.username || 'aetrix')
  const h2 = (h + 38) % 360
  return {
    background: `radial-gradient(circle at 28% 18%, hsl(${h} 68% 58% / 0.55), transparent 62%), linear-gradient(160deg, hsl(${h} 56% 34%) 0%, hsl(${h2} 62% 18%) 68%, #0c0e15 100%)`,
  }
}

function posterInitial(item: NowPlayingItem): string {
  const text = (item.name || item.series_name || item.username || '?').trim()
  return text.slice(0, 1).toUpperCase()
}

/** 播放进度（百分比）；duration 缺失或为 0 时返回 null，不编一个百分比 */
function progressPct(item: NowPlayingItem): number | null {
  if (!item.duration_ticks || item.duration_ticks <= 0) return null
  const pct = (Number(item.position_ticks) / Number(item.duration_ticks)) * 100
  if (Number.isNaN(pct)) return null
  return Math.max(0, Math.min(100, pct))
}

function progressText(item: NowPlayingItem): string {
  if (item.is_paused) return '已暂停'
  const pct = progressPct(item)
  return pct == null ? '进度未知' : `${Math.round(pct)}%`
}

function fmtMoney(v: number): string {
  return `$${v.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`
}

// ==================== 放映监视卡片（v3 · 2026-12-15） ====================
//
// 点放映带里任意一场，原地弹一张轻量监视卡：只展示 NowPlayingItem 真实返回的
// 字段——片名 / 剧集、观看用户、设备与客户端、实时走秒进度（position_ticks ÷
// duration_ticks），加一个「查看用户 360°」直达。
//
// 口径：
//   1. 接口没有转码 / 直链字段，也没有码率分辨率，所以卡片**不写播放方式**，
//      更不假装转码状态（「现在没有转码」）——没有的字段一律不展示；
//   2. 走秒只在有 duration_ticks（>0）时进行：每秒把 position_ticks 加一秒的
//      tick 数，30 秒轮询回来的真值到了就以真值为准（用户拖了进度条也能对上）；
//      暂停的会话显示「已暂停」并且不走秒；
//   3. 会话在下一次轮询里消失（散场）就自动收起卡片，不留在页面上报旧数据。

/** Emby 口径：1 秒 = 10,000,000 ticks */
const TICKS_PER_SECOND = 10_000_000

const reelSelected = ref<NowPlayingItem | null>(null)
const reelPopRef = ref<HTMLElement | null>(null)
const reelAnchorEl = ref<HTMLElement | null>(null)
/** 浮卡点击定位：桌面贴在被点的那张牌位下方，窄屏改底部抽屉（见样式） */
const reelPopPos = ref({ left: 0, top: 0 })
const reelSheet = ref(false)
/** 走秒中的当前进度（ticks）；打开时取快照值，之后每秒 +1 秒 */
const reelTicks = ref(0)
let reelTickTimer: number | null = null

const REEL_POP_W = 316
const REEL_POP_GAP = 10
const REEL_SHEET_MAX = 900

function reelDuration(it: NowPlayingItem | null): number {
  const d = Number(it?.duration_ticks ?? 0)
  return Number.isFinite(d) && d > 0 ? d : 0
}

/** 走秒百分比：没有时长就返回 null（只显示已有字段，不编百分比） */
const reelPct = computed<number | null>(() => {
  const dur = reelDuration(reelSelected.value)
  if (!dur) return null
  return Math.max(0, Math.min(100, (reelTicks.value / dur) * 100))
})

/** ticks → 时间码（H:MM:SS / M:SS） */
function fmtTicks(ticks: number): string {
  const total = Math.max(0, Math.round(Number(ticks) / TICKS_PER_SECOND))
  const h = Math.floor(total / 3600)
  const m = Math.floor((total % 3600) / 60)
  const s = total % 60
  return h > 0
    ? `${h}:${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`
    : `${m}:${String(s).padStart(2, '0')}`
}

/** 设备 / 客户端：接口给的两个字段都可能是空串，有什么显示什么 */
function reelDeviceText(it: NowPlayingItem): string {
  const parts = [it.device_name, it.client_name].map((s) => (s || '').trim()).filter(Boolean)
  return parts.length ? parts.join(' · ') : '未上报'
}

function stopReelTick() {
  if (reelTickTimer != null) window.clearInterval(reelTickTimer)
  reelTickTimer = null
}

function startReelTick() {
  stopReelTick()
  reelTicks.value = Number(reelSelected.value?.position_ticks ?? 0) || 0
  const dur = reelDuration(reelSelected.value)
  if (!dur) return
  const paused = Boolean(reelSelected.value?.is_paused)
  if (paused) return
  reelTickTimer = window.setInterval(() => {
    const it = reelSelected.value
    if (!it || it.is_paused) return
    const max = reelDuration(it)
    if (!max) return
    // 到片尾就停在整段，不越过 duration 报 101%
    reelTicks.value = Math.min(max, reelTicks.value + TICKS_PER_SECOND)
  }, 1000)
}

/** 浮卡定位：牌位下方优先，放不下就翻到上方，再不行贴住可视区底边 */
function placeReelPop() {
  const el = reelAnchorEl.value
  const box = reelPopRef.value
  if (!el || !box) return
  const rect = el.getBoundingClientRect()
  const w = box.offsetWidth || REEL_POP_W
  const h = box.offsetHeight || 220
  const margin = 10
  const left = Math.min(Math.max(margin, rect.left), Math.max(margin, window.innerWidth - w - margin))
  let top = rect.bottom + REEL_POP_GAP
  if (top + h > window.innerHeight - margin) {
    const up = rect.top - h - REEL_POP_GAP
    top = up > margin ? up : Math.max(margin, window.innerHeight - h - margin)
  }
  reelPopPos.value = { left, top }
}

function openReelPop(it: NowPlayingItem, el: HTMLElement) {
  reelSelected.value = it
  reelAnchorEl.value = el
  reelSheet.value = window.innerWidth <= REEL_SHEET_MAX
  startReelTick()
  if (!reelSheet.value) {
    // 先按已知宽度放一版再量真实高度，避免首帧跳到 (0,0)
    const rect = el.getBoundingClientRect()
    reelPopPos.value = { left: rect.left, top: rect.bottom + REEL_POP_GAP }
    nextTick(placeReelPop)
  }
}

function closeReelPop() {
  reelSelected.value = null
  reelAnchorEl.value = null
  stopReelTick()
}

function toggleReelPop(it: NowPlayingItem, el: HTMLElement) {
  const same = reelSelected.value
    && reelSelected.value.username === it.username
    && reelSelected.value.name === it.name
    && reelSelected.value.start_time === it.start_time
  if (same) closeReelPop()
  else openReelPop(it, el)
}

/** Esc 收卡片 / 窗口变化重排（只在卡片开着时挂） */
function onReelPopKey(e: KeyboardEvent) {
  if (!reelSelected.value) return
  if (e.key === 'Escape') {
    e.preventDefault()
    closeReelPop()
  }
}
function onReelResize() {
  if (!reelSelected.value) return
  reelSheet.value = window.innerWidth <= REEL_SHEET_MAX
  if (!reelSheet.value) placeReelPop()
}

watch(reelSelected, (it) => {
  if (it) {
    window.addEventListener('keydown', onReelPopKey)
    window.addEventListener('resize', onReelResize)
    document.addEventListener('pointerdown', onReelDocDown, true)
  } else {
    window.removeEventListener('keydown', onReelPopKey)
    window.removeEventListener('resize', onReelResize)
    document.removeEventListener('pointerdown', onReelDocDown, true)
  }
})

/**
 * 点浮卡外面就收起（桌面）：不用盖一层全屏遮罩，
 * 否则浮卡开着时点别的牌位会先被遮罩吃掉（得点两次才能切）。
 * 点别的牌位不在这里收：那条的 click 自己会把旧卡换成新的。
 */
function onReelDocDown(e: Event) {
  if (!reelSelected.value || reelSheet.value) return
  const t = e.target as HTMLElement | null
  if (!t) return
  if (t.closest('.bx-watch') || t.closest('.bx-reel-card')) return
  closeReelPop()
}

/**
 * 轮询快照到了：仍在这场就同步真进度（拖进度条 / 暂停都跟得上），
 * 已经不在列表里说明散场了——收起卡片，不留在页面上报旧数据。
 */
watch(reelSource, (list) => {
  const cur = reelSelected.value
  if (!cur) return
  const live = list.find((i) => i.username === cur.username
    && i.name === cur.name
    && i.start_time === cur.start_time)
  if (!live) {
    closeReelPop()
    return
  }
  reelSelected.value = live
  reelTicks.value = Number(live.position_ticks ?? 0) || 0
  startReelTick()
})

/** 「查看用户 360°」：按用户名查一次真实用户表拿 id，落到用户页右列画像 */
const reelUserJumping = ref(false)
async function openReelUser360() {
  const it = reelSelected.value
  if (!it || reelUserJumping.value) return
  reelUserJumping.value = true
  try {
    const res = await fetchUsers({ search: it.username, limit: 10 })
    const hit = res.users.find((u) => u.username === it.username)
    closeReelPop()
    // 查不到 id 就带着用户名去用户页筛（页面支持 ?search=），不瞎猜 id
    router.push(hit ? { path: '/users', query: { user: String(hit.id) } }
      : { path: '/users', query: { search: it.username } })
  } catch {
    closeReelPop()
    router.push({ path: '/users', query: { search: it.username } })
  } finally {
    reelUserJumping.value = false
  }
}

function fmtCount(v: number | null | undefined): string {
  if (v == null) return '—'
  return v.toLocaleString('en-US')
}

// ==================== KPI 计数感（微交互） ====================
// 接口值变化时缓动到新值；`prefers-reduced-motion` 下直接跳变（composable 内处理）。
// 渲染层拿到的仍是数字，金额的千分位与两位小数不会被动画拆坏。

const animatedRevenue = useAnimatedNumber(() => todayRevenue.value)
const animatedNewUsers = useAnimatedNumber(() => todayNewUsers.value)
const animatedPlaying = useAnimatedNumber(() => nowPlayingCount.value)
const animatedTotalUsers = useAnimatedNumber(() => overview.value?.users.total ?? null)
const animatedActiveSubs = useAnimatedNumber(() => ops.value?.subscriptions?.active ?? null)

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
  // 2026-12-17 巡检补：后端 /services/status 在 Redis 不通时回这个枚举，
  // 以前没映射会把英文键直接打在舞台副题上。
  redis_unavailable: 'Redis 不可用',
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

type TodoKey = 'tickets' | 'seeks' | 'orders' | 'identify'

interface TodoRow {
  key: TodoKey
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

// ==================== 就地批处理（2026-12-14） ====================
//
// 右列四项待办不再是「跳去别的页」，而是在总览页里滑出一块批处理抽屉：
// 拉该分类的真实待办列表，原地执行「关闭工单 / 批准·拒绝求片 / 补单·关单 /
// 忽略·重跑识别」，键盘 ↑↓ 选行、1–9 处理、Esc 收尾。
//
// 口径：
//   1. 写操作全部走现有管理端接口，确认文案与对应页面一致（工单关单、求片拒绝
//      必须先写理由、订单补单/作废都要二次确认）——抽屉是同一动作的另一个入口，
//      不是「快捷跳过确认」；
//   2. 处理后计数立刻就地减一，并在后台重新拉一次概览/经营/审查的真实总量，
//      右列数字与侧栏角标不会停留在旧值；
//   3. 列表本身拿不到时只说「直接打开完整页」，不造假列表；
//   4. 防重锁点击时上、覆盖确认框，处理中禁关抽屉、点其他行给提示；
//      每批 20 条、处理完自动续拉下一批，剩余数走真实计数不假清空
//      （#358 深审 P2，契约脚本 check_dashboard_flow_guards 钉死）。

interface FlowAction {
  label: string
  tone: 'ok' | 'warn' | 'mute'
  run: () => void | Promise<void>
}

interface FlowRow {
  /** 列表内唯一键（跨分类也不重复） */
  id: string
  title: string
  sub: string
  meta: string
  /** 一行原文预览（工单最新一句 / 求片备注）：就地处理前至少能看到对方说了什么 */
  preview?: string
  tag?: string
  tagTone?: string
  actions: FlowAction[]
}

const FLOW_META: Record<TodoKey, { title: string; en: string; to: string; empty: string }> = {
  tickets: { title: '用户工单', en: 'TICKETS', to: '/tickets?status=open', empty: '没有待回复的工单' },
  seeks: { title: '求片审核', en: 'REQUESTS', to: '/media-seek?status=pending', empty: '没有待审核的求片' },
  orders: { title: '待支付订单', en: 'ORDERS', to: '/orders?status=pending', empty: '没有待支付的订单' },
  identify: { title: '媒体识别审查', en: 'IDENTIFY', to: '/identify-review', empty: '没有待确认的条目' },
}

const PRIORITY_LABELS: Record<string, string> = { low: '低', medium: '中', high: '高', urgent: '紧急' }
const ORDER_STATUS_LABELS: Record<string, string> = {
  pending: '待支付', paid: '已支付', refunded: '已退款', closed: '已关闭',
}

const router = useRouter()
const flowKey = ref<TodoKey | null>(null)
const flowOpen = computed(() => flowKey.value !== null)
const flowMeta = computed(() => FLOW_META[flowKey.value ?? 'tickets'])
const flowRef = ref<HTMLElement | null>(null)
useFocusTrap(flowRef, flowOpen)
const flowRows = ref<FlowRow[]>([])
const flowLoading = ref(false)
const flowLoadingMore = ref(false)
const flowError = ref('')
const flowActive = ref(0)
/**
 * 正在处置的那一行（防重复点击 / 键盘连发）。锁在点击时就上、
 * 覆盖确认框阶段（#358 深审 P2-1）：旧口径确认后才上锁，连点
 * 叠两个确认框、逐个确认对同一行发两次处置。
 */
const flowBusy = ref<string | null>(null)
/** 本次抽屉会话已处理条数 */
const flowDone = ref(0)
/** 后端是否还有下一批（某批返回不足一批即到底） */
const flowHasMore = ref(false)
/** 列表接口报的真实总数（求片无总数，走右列计数口径） */
const flowTotal = ref<number | null>(null)
/** 抽屉会话序号：关抽屉/换分类后，旧请求的迟到结果不许覆盖新列表 */
let flowSeq = 0
/** 在飞续拉所属会话：旧会话的 finally 不许清新会话的 loading 标志 */
let flowLoadingMoreSeq = 0
const flowBodyRef = ref<HTMLElement | null>(null)

/** 每批条数：首批与续拉同口径 */
const FLOW_BATCH = 20

/** 当前分类的真实待办计数（右列同源，处理后后台重拉刷新） */
function flowLiveCount(key: TodoKey): number | null {
  if (key === 'tickets') return overview.value?.tickets.open ?? null
  if (key === 'seeks') return overview.value?.media_seeks.pending ?? null
  if (key === 'orders') return economy.value?.orders.pending ?? null
  return identifyCount.value
}

/**
 * 真实剩余条数（#358 深审 P2-4）：旧口径只数已加载的 20 条，
 * 处理完报「已清空」与右列计数（>20）矛盾。口径：还有下一批时
 * 取真实计数与已加载的较大者；已到底（无下一批）时以已加载为准
 * （他人并发处理掉的行不该让页脚虚报剩余）。
 */
const flowRemaining = computed(() => {
  if (!flowHasMore.value) return flowRows.value.length
  const live = flowKey.value ? flowLiveCount(flowKey.value) : null
  const known = live ?? flowTotal.value
  return Math.max(flowRows.value.length, known ?? flowRows.value.length)
})

const ticketPriorityTone = (p: string): string => (p === 'urgent' || p === 'high' ? 'is-coral' : 'is-mute')

interface FlowBatch {
  rows: FlowRow[]
  /** 本批原始条数（判断是否还有下一批） */
  raw: number
  /** 接口报的真实总数；求片列表无总数为 null（走右列计数） */
  total: number | null
}

/**
 * 各分类的真实待办列表（全部复用既有 GET 接口，口径与对应页面一致）。
 * offset = 已加载未处理行数：已处理行离开待办集，续拉从 offset 处
 * 精确接上，不跳行不重复（#358 深审 P2-4）。
 */
async function loadFlowRows(key: TodoKey, offset: number): Promise<FlowBatch> {
  if (key === 'tickets') {
    const res = await fetchTickets({ status_filter: 'open', limit: FLOW_BATCH, offset })
    const rows = Array.isArray(res) ? res : res.tickets
    return {
      total: Array.isArray(res) ? null : res.total,
      raw: (rows ?? []).length,
      rows: (rows ?? []).map((t: TicketRow) => ({
        id: `ticket-${t.id}`,
        title: t.title,
        sub: `${t.user_name} · #${t.id}`,
        meta: relTime(t.updated_at || t.created_at),
        preview: t.latest_message || undefined,
        tag: PRIORITY_LABELS[t.priority] ?? t.priority,
        tagTone: ticketPriorityTone(t.priority),
        actions: [{ label: '关闭工单', tone: 'warn', run: () => flowCloseTicket(t) }],
      })),
    }
  }

  if (key === 'seeks') {
    // realm_id=0＝全部服，与总览待办计数同一口径（不传只看当前服会少算）；
    // status_filter 后端过滤（P2-5：旧口径全量拉回前端过滤，pending
    // 会被后端 200 条全状态窗口挤出）。
    const list = await fetchMediaSeeks({
      realm_id: 0, status_filter: 'pending', limit: FLOW_BATCH, offset,
    })
    const rows = Array.isArray(list) ? list : []
    return {
      total: null,
      raw: rows.length,
      rows: rows.map((s: MediaSeekRow) => ({
        id: `seek-${s.id}`,
        title: `${s.movie_name}${s.year ? ` (${s.year})` : ''}`,
        sub: `${s.user_name} · ${s.season_label || (s.type === 'tv' ? '剧集' : '电影')}`,
        meta: relTime(s.created_at),
        preview: s.note || undefined,
        tag: '待审核',
        tagTone: 'is-butter',
        actions: [
          { label: '批准', tone: 'ok', run: () => flowApproveSeek(s) },
          { label: '拒绝', tone: 'warn', run: () => flowRejectSeek(s) },
        ],
      })),
    }
  }

  if (key === 'orders') {
    const res = await fetchEconomyOrders({ status_filter: 'pending', limit: FLOW_BATCH, offset })
    return {
      total: res.total,
      raw: (res.orders ?? []).length,
      rows: (res.orders ?? []).map((o: OrderRow) => ({
        id: `order-${o.order_id}`,
        title: o.order_id,
        sub: `${o.username} · ${o.item_name}`,
        meta: `${fmtMoney(Number(o.amount ?? 0))}${o.created_at ? ` · ${relTime(o.created_at)}` : ''}`,
        tag: ORDER_STATUS_LABELS[o.status] || o.status,
        tagTone: 'is-indigo',
        actions: [
          { label: '补单', tone: 'ok', run: () => flowMarkPaid(o) },
          { label: '关闭', tone: 'warn', run: () => flowCloseOrder(o) },
        ],
      })),
    }
  }

  const res = await fetchIdentifyReviewTasks('pending', 1, FLOW_BATCH, offset)
  return {
    total: res.total,
    raw: (res.items ?? []).length,
    rows: (res.items ?? []).map((t: IdentifyReviewTask) => ({
      id: `identify-${t.id}`,
      title: t.item_name || `条目 #${t.item_id}`,
      sub: `#${t.id}${t.item_type ? ` · ${t.item_type}` : ''}${t.reason ? ` · ${t.reason}` : ''}`,
      meta: relTime(t.created_at || ''),
      tag: '待确认',
      tagTone: 'is-sky',
      actions: [
        { label: '忽略', tone: 'mute', run: () => flowIgnoreIdentify(t) },
        { label: '重跑识别', tone: 'ok', run: () => flowRerunIdentify(t) },
      ],
    })),
  }
}

async function openFlow(key: TodoKey) {
  if (flowBusy.value) {
    ElMessage.info('上一条还在处理中，处理完再切换分类')
    return
  }
  const seq = ++flowSeq
  flowKey.value = key
  flowActive.value = 0
  flowDone.value = 0
  flowRows.value = []
  flowError.value = ''
  flowHasMore.value = false
  flowTotal.value = null
  flowLoadingMore.value = false
  flowLoading.value = true
  try {
    const batch = await loadFlowRows(key, 0)
    if (seq !== flowSeq) return
    flowRows.value = batch.rows
    flowTotal.value = batch.total
    flowHasMore.value = batch.raw >= FLOW_BATCH
  } catch {
    if (seq === flowSeq) flowError.value = '列表没拿到，可以直接打开完整页处理'
  } finally {
    if (seq === flowSeq) flowLoading.value = false
  }
}

/**
 * 加载下一批（手动按钮与处理完本批自动续拉共用）。
 * 手动续拉在 busy 期间禁行：offset 按当前已加载行数算，在飞行
 * 处置完成后离开待办集，窗口会错位跳过一行。自动续拉由
 * finishFlowRow 在行已移除后触发（fromFinish），offset 已是
 * 移除后的口径，放行。
 */
async function loadMoreFlow(fromFinish = false) {
  const key = flowKey.value
  if (!key || !flowHasMore.value || flowLoading.value || flowLoadingMore.value) return
  if (flowBusy.value && !fromFinish) return
  const seq = flowSeq
  flowLoadingMoreSeq = seq
  flowLoadingMore.value = true
  try {
    const batch = await loadFlowRows(key, flowRows.value.length)
    if (seq !== flowSeq) return
    const seen = new Set(flowRows.value.map((r) => r.id))
    const fresh = batch.rows.filter((r) => !seen.has(r.id))
    flowRows.value.push(...fresh)
    if (batch.total != null) flowTotal.value = batch.total
    // 本批不足一批、或全是重复行（并发变动把窗口推满）都算到底，
    // 不许无限续拉；剩余口径随之切回已加载行数，不虚报。
    flowHasMore.value = batch.raw >= FLOW_BATCH && fresh.length > 0
  } catch {
    if (seq === flowSeq) ElMessage.warning('下一批没拿到，稍后再试')
  } finally {
    if (flowLoadingMoreSeq === seq) flowLoadingMore.value = false
  }
}

/**
 * 关抽屉。处理中禁关（#358 深审 P2-2）：旧口径关抽屉把 busy 锁
 * 一起清掉，重开后与在飞请求并发处置同一行。返回是否真的关了，
 * 跳完整页等调用方据此决定要不要继续。
 */
function closeFlow(): boolean {
  if (flowBusy.value) {
    ElMessage.info('正在处理中，处理完再关闭')
    return false
  }
  flowSeq += 1
  flowKey.value = null
  flowRows.value = []
  flowError.value = ''
  flowHasMore.value = false
  flowTotal.value = null
  return true
}

function jumpFlowFull() {
  const to = flowMeta.value.to
  if (!closeFlow()) return
  router.push(to)
}

/** 处理完一行：从本地列表移除、焦点下移、计数立即减一 + 后台重拉真实总量；
 * 本批处理完且还有下一批时自动续拉，不报假清空（P2-4）。 */
function finishFlowRow(rowId: string, key: TodoKey) {
  const i = flowRows.value.findIndex((r) => r.id === rowId)
  if (i >= 0) flowRows.value.splice(i, 1)
  if (flowActive.value >= flowRows.value.length) {
    flowActive.value = Math.max(0, flowRows.value.length - 1)
  }
  flowDone.value += 1
  if (key === 'tickets' && overview.value && overview.value.tickets.open > 0) {
    overview.value.tickets.open -= 1
  } else if (key === 'seeks' && overview.value && overview.value.media_seeks.pending > 0) {
    overview.value.media_seeks.pending -= 1
  } else if (key === 'orders' && economy.value && economy.value.orders.pending > 0) {
    economy.value.orders.pending -= 1
  } else if (key === 'identify' && identifyCount.value != null && identifyCount.value > 0) {
    identifyCount.value -= 1
  }
  pulseTodo(key)
  void refreshTodoCounts()
  if (!flowRows.value.length && flowHasMore.value) void loadMoreFlow(true)
}

/** 只重拉三路真实计数（不整页重载，抽屉不被打断） */
async function refreshTodoCounts() {
  const [o, e, i] = await Promise.allSettled([
    fetchOverview(),
    fetchEconomyStats(),
    fetchIdentifyReviewTasks('pending', 1, 1),
  ])
  if (o.status === 'fulfilled') overview.value = o.value
  if (e.status === 'fulfilled') economy.value = e.value
  if (i.status === 'fulfilled') identifyCount.value = i.value.total
}

/**
 * 防重锁：点击时上锁，覆盖确认框 + 请求全程（P2-1）。
 * busy 期间再点任何一行都给提示（P2-3）：旧口径确认框弹完、
 * 确认后静默无事，用户以为处理了。
 */
async function withFlowBusy(rowId: string, fn: () => Promise<void>) {
  if (flowBusy.value) {
    ElMessage.info('上一条还在处理中，稍等一下再操作')
    return
  }
  flowBusy.value = rowId
  try {
    await fn()
  } finally {
    flowBusy.value = null
  }
}

// ---- 各分类的真实处置（确认文案与对应页面一致，退款不在此处：它要选区金额） ----
// 每个处置都先 withFlowBusy 上锁再弹确认框（P2-1）：连点第二下直接
// 吃提示，不会叠出第二个确认框；取消确认在锁内 return，锁随之释放。

async function flowCloseTicket(t: TicketRow) {
  await withFlowBusy(`ticket-${t.id}`, async () => {
    try {
      await ElMessageBox.confirm(
        `关闭「${t.title}」后用户不能再回复，确定吗？`,
        '关闭工单',
        { type: 'warning' },
      )
    } catch { return }
    try {
      await closeTicket(t.id)
      ElMessage.success('工单已关闭')
      finishFlowRow(`ticket-${t.id}`, 'tickets')
    } catch {
      /* 拦截器已提示 */
    }
  })
}

async function flowApproveSeek(s: MediaSeekRow) {
  await withFlowBusy(`seek-${s.id}`, async () => {
    try {
      await updateMediaSeek(s.id, { status: 'approved' })
      ElMessage.success('已批准')
      finishFlowRow(`seek-${s.id}`, 'seeks')
    } catch {
      /* 拦截器已提示 */
    }
  })
}

async function flowRejectSeek(s: MediaSeekRow) {
  await withFlowBusy(`seek-${s.id}`, async () => {
    let note = ''
    try {
      const res = await ElMessageBox.prompt(
        '拒绝求片要给用户一个理由，这条说明会直接发给他。',
        '拒绝求片',
        {
          confirmButtonText: '拒绝',
          cancelButtonText: '取消',
          inputPlaceholder: '例如：片源不存在 / 版权限制',
          inputValidator: (v: string) => (v && v.trim() ? true : '请填写拒绝理由'),
        },
      )
      note = (res.value || '').trim()
    } catch { return }
    try {
      await updateMediaSeek(s.id, { status: 'rejected', admin_note: note })
      ElMessage.success('已拒绝')
      finishFlowRow(`seek-${s.id}`, 'seeks')
    } catch {
      /* 拦截器已提示 */
    }
  })
}

async function flowMarkPaid(o: OrderRow) {
  await withFlowBusy(`order-${o.order_id}`, async () => {
    try {
      await ElMessageBox.confirm(
        `确认将订单 ${o.order_id} 标记为已支付并履约？用于线下收款或回调丢失的补单。`,
        '人工补单',
        { confirmButtonText: '确认补单', cancelButtonText: '取消', type: 'warning' },
      )
    } catch { return }
    try {
      await markOrderPaid(o.order_id)
      ElMessage.success('补单成功，已发货')
      finishFlowRow(`order-${o.order_id}`, 'orders')
    } catch {
      /* 拦截器已提示 */
    }
  })
}

async function flowCloseOrder(o: OrderRow) {
  await withFlowBusy(`order-${o.order_id}`, async () => {
    try {
      await ElMessageBox.confirm(
        `订单 ${o.order_id} 将被作废；它还没有支付，用户不会收到通知。`,
        '关闭订单',
        { confirmButtonText: '关闭这个订单', cancelButtonText: '取消', type: 'warning' },
      )
    } catch { return }
    try {
      await closeOrder(o.order_id)
      ElMessage.success('订单已关闭')
      finishFlowRow(`order-${o.order_id}`, 'orders')
    } catch {
      /* 拦截器已提示 */
    }
  })
}

async function flowIgnoreIdentify(t: IdentifyReviewTask) {
  const name = t.item_name || `条目 #${t.item_id}`
  await withFlowBusy(`identify-${t.id}`, async () => {
    try {
      await ElMessageBox.confirm(
        `忽略「${name}」这条审查记录吗？条目保持现状（仍未识别），这条记录会标记为已忽略留痕。`,
        '确认忽略',
        { type: 'warning' },
      )
    } catch { return }
    try {
      await ignoreIdentifyReviewTask(t.id)
      ElMessage.success(`「${name}」已忽略`)
      finishFlowRow(`identify-${t.id}`, 'identify')
    } catch {
      /* 拦截器已提示 */
    }
  })
}

async function flowRerunIdentify(t: IdentifyReviewTask) {
  const name = t.item_name || `条目 #${t.item_id}`
  await withFlowBusy(`identify-${t.id}`, async () => {
    try {
      await ElMessageBox.confirm(
        `把「${name}」送回重新识别吗？条目会重新排入补全队列，自动刮削再试一遍。`,
        '确认重跑',
        { type: 'warning' },
      )
    } catch { return }
    try {
      await rerunIdentifyReviewTask(t.id)
      ElMessage.success(`「${name}」已重新排入补全队列`)
      finishFlowRow(`identify-${t.id}`, 'identify')
    } catch {
      /* 拦截器已提示 */
    }
  })
}

// ---- 键盘流转：↑↓ 选行 · 1–9 处理当前行 · Esc 关闭 ----

function moveFlow(step: number) {
  const total = flowRows.value.length
  if (!total) return
  flowActive.value = (flowActive.value + step + total) % total
}

function isTypingTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el || !el.tagName) return false
  return el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable
}

function onFlowKey(e: KeyboardEvent) {
  if (!flowOpen.value) return
  // 确认框 / 理由输入框开着时把按键让给弹层自己处理（Enter·Esc·输入）
  if (document.querySelector('.el-overlay-message-box, .el-message-box')) return
  if (isTypingTarget(e.target)) return
  if (e.key === 'Escape') {
    e.preventDefault()
    closeFlow()
    return
  }
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    e.preventDefault()
    moveFlow(e.key === 'ArrowDown' ? 1 : -1)
    return
  }
  if (!/^[1-9]$/.test(e.key)) return
  const row = flowRows.value[flowActive.value]
  const action = row?.actions[Number(e.key) - 1]
  if (!action) return
  e.preventDefault()
  void action.run()
}

watch(flowActive, () => {
  nextTick(() => {
    flowBodyRef.value?.querySelector('.bx-flow-row.active')?.scrollIntoView({ block: 'nearest' })
  })
})

// ==================== 完成微弹（v3 · 2026-12-15） ====================
//
// 批完一条待办时给两个克制的物理反馈，不做庆祝动效：
//   1. 右列那一行冒出一个小勾，按 0.72 → 1.08 → 1 的微弹曲线弹一下，900ms 后消失；
//   2. 角标数字用 keyed 重挂载触发一次「从 1.18 缩回 1」的弹跳，进出数字有感但不跳字。
// 系统要求减少动态时两者都直接不过渡（见 ax-admin.css 的 reduced-motion 段）。

const todoTick = ref<Record<string, number>>({})
const todoTickTimers = new Map<string, number>()

function pulseTodo(key: TodoKey) {
  todoTick.value = { ...todoTick.value, [key]: Date.now() }
  const prev = todoTickTimers.get(key)
  if (prev) window.clearTimeout(prev)
  todoTickTimers.set(key, window.setTimeout(() => {
    const next = { ...todoTick.value }
    delete next[key]
    todoTick.value = next
    todoTickTimers.delete(key)
  }, 900))
}

// ==================== 暖黄油营收卡：数字更新时的一道柔光（v3） ====================
// 数字本身由 useAnimatedNumber 缓动；这里只在「今日营收真的变了」时给卡片一道
// 从左往右淡出的光带（820ms），提示「这个数刚刷新」，不用闪烁、不用位移。

const butterFresh = ref(false)
let butterTimer: number | null = null

watch(todayRevenue, (v, old) => {
  if (v == null || old == null || v === old) return
  butterFresh.value = false
  nextTick(() => { butterFresh.value = true })
  if (butterTimer != null) window.clearTimeout(butterTimer)
  butterTimer = window.setTimeout(() => { butterFresh.value = false }, 820)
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
//
// v3（2026-12-15）：
//   1. 指针悬停「磁吸游标」：鼠标在图上时取最近的日点，画一根竖线与两条线上的
//      高亮点，浮一枚数据胶囊（日期 / 营收 / 新增用户）；离开图面就收起；
//   2. 切 7 / 14 / 30 天（或新数据到了）时，两条折线按**数值插值**从旧形状缓到
//      新形状（点权重采样后再重算路径），不是硬切——SVG 的 d 属性本身没有过渡，
//      只靠 CSS 做不到，所以这里用 rAF 推进。
//
// 口径：数值只来自趋势接口 series（真数）；没有数据的点不计数，百分比 / 日点
// 一律按接口给的日期显示。

const series = computed(() => trend.value?.series ?? [])

const VIEW_W = 380
const VIEW_H = 125
const PAD_X = 5
const BASE_Y = 104
const TOP_Y = 20

const reduceMotion = typeof window !== 'undefined'
  && typeof window.matchMedia === 'function'
  && window.matchMedia('(prefers-reduced-motion: reduce)').matches

/** 画在 SVG 上的两条序列（插值中间帧）；与接口 series 等长 */
const drawRev = ref<number[]>([])
const drawUsr = ref<number[]>([])

/** 把旧序列重采样成新长度：点数变了（7↔30 天）也能从当前形状接着长 */
function resample(values: number[], n: number): number[] {
  if (!values.length) return new Array(n).fill(0)
  if (n <= 1) return [values[values.length - 1] ?? 0]
  if (values.length === n) return values.slice()
  const out: number[] = []
  for (let i = 0; i < n; i += 1) {
    const t = (i / (n - 1)) * (values.length - 1)
    const lo = Math.floor(t)
    const hi = Math.min(values.length - 1, lo + 1)
    out.push(values[lo] + (values[hi] - values[lo]) * (t - lo))
  }
  return out
}

let drawRaf = 0

function animateDraw(nextRev: number[], nextUsr: number[]) {
  if (drawRaf) cancelAnimationFrame(drawRaf)
  drawRaf = 0
  const n = nextRev.length
  if (!n) {
    drawRev.value = []
    drawUsr.value = []
    return
  }
  if (reduceMotion || !drawRev.value.length || drawRev.value.length === 0) {
    drawRev.value = nextRev
    drawUsr.value = nextUsr
    return
  }
  const fromRev = resample(drawRev.value, n)
  const fromUsr = resample(drawUsr.value, n)
  const startedAt = performance.now()
  const dur = 420
  const ease = (t: number): number => 1 - (1 - t) ** 3
  const step = (now: number) => {
    const t = Math.min(1, (now - startedAt) / dur)
    const k = ease(t)
    drawRev.value = nextRev.map((v, i) => fromRev[i] + (v - fromRev[i]) * k)
    drawUsr.value = nextUsr.map((v, i) => fromUsr[i] + (v - fromUsr[i]) * k)
    if (t < 1) drawRaf = requestAnimationFrame(step)
    else drawRaf = 0
  }
  drawRaf = requestAnimationFrame(step)
}

watch(series, (list) => {
  animateDraw(
    list.map((p) => Number(p.revenue) || 0),
    list.map((p) => Number(p.new_users) || 0),
  )
}, { immediate: true })

onBeforeUnmount(() => {
  if (drawRaf) cancelAnimationFrame(drawRaf)
})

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

const revenuePath = computed(() => toPath(drawRev.value))
const usersPath = computed(() => toPath(drawUsr.value))

/** 面积填充：同一条曲线落到基线再闭合（图表底部那层淡淡的色） */
function toAreaPath(values: number[]): string {
  const path = toPath(values)
  const pts = toCoords(values)
  if (!path || !pts.length) return ''
  return `${path} L ${pts[pts.length - 1].x.toFixed(1)},${BASE_Y} L ${pts[0].x.toFixed(1)},${BASE_Y} Z`
}
const revenueArea = computed(() => toAreaPath(drawRev.value))

/** 末端点坐标（末点带光圈） */
function toEnd(values: number[]): { x: number; y: number } | null {
  const pts = toCoords(values)
  return pts.length ? pts[pts.length - 1] : null
}
const revenueEnd = computed(() => toEnd(drawRev.value))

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

// ==================== 趋势图磁吸游标（v3） ====================

const sparkSvgRef = ref<SVGSVGElement | null>(null)
const hoverIdx = ref<number | null>(null)

const revCoords = computed(() => toCoords(drawRev.value))
const usrCoords = computed(() => toCoords(drawUsr.value))

interface HoverPoint {
  x: number
  /** 胶囊水平定位（viewBox 百分比） */
  pct: number
  /** 数据胶囊靠左 / 居中 / 靠右：贴边时不把胶囊顶出卡片 */
  align: 'left' | 'center' | 'right'
  date: string
  revenue: number
  users: number
  revY: number | null
  usrY: number | null
}

const hover = computed<HoverPoint | null>(() => {
  const i = hoverIdx.value
  const list = series.value
  if (i == null || !list[i] || list.length < 2) return null
  const n = list.length
  const x = PAD_X + (i * (VIEW_W - PAD_X * 2)) / (n - 1)
  const ratio = x / VIEW_W
  const d = list[i].date
  const dt = d ? new Date(`${d}T00:00:00`) : null
  const dateText = dt && !Number.isNaN(dt.getTime())
    ? `${dt.getMonth() + 1} 月 ${dt.getDate()} 日`
    : d
  return {
    x,
    pct: ratio * 100,
    align: ratio < 0.2 ? 'left' : ratio > 0.8 ? 'right' : 'center',
    date: dateText,
    revenue: Number(list[i].revenue) || 0,
    users: Number(list[i].new_users) || 0,
    revY: revCoords.value[i]?.y ?? null,
    usrY: usrCoords.value[i]?.y ?? null,
  }
})

/** 指针位置 → 最近的日点（磁吸）：按 SVG 实际宽度换算回 viewBox 坐标 */
function onSparkMove(e: PointerEvent) {
  const svg = sparkSvgRef.value
  const n = series.value.length
  if (!svg || n < 2) return
  const rect = svg.getBoundingClientRect()
  if (!rect.width) return
  const ratio = Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width))
  hoverIdx.value = Math.round(ratio * (n - 1))
}

function leaveSpark() {
  hoverIdx.value = null
}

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
              {{ animatedPlaying ?? '—' }}<em>/ {{ overview?.emby.active_sessions ?? '—' }} 会话</em>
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

        <!-- 实时放映带：只在真的有会话时出现（0 场整条不渲染，Hero 高度不变） -->
        <div v-if="reelCount > 0" class="bx-reel" aria-label="实时放映带">
          <div class="bx-reel-head">
            <span class="bx-reel-live"><i aria-hidden="true" />正在放映</span>
            <span class="bx-reel-sub">{{ reelCount }} 场 · {{ reelUsers }} 人在看</span>
          </div>
          <div class="bx-reel-track">
            <button
              v-for="(it, i) in reelItems"
              :key="`${it.username}-${it.name}-${i}`"
              type="button"
              class="bx-reel-card"
              :class="{
                'is-paused': it.is_paused,
                'is-open': reelSelected && reelSelected.username === it.username
                  && reelSelected.name === it.name && reelSelected.start_time === it.start_time,
              }"
              :aria-label="`查看监视：${it.name || '未命名'} · ${it.username}（Enter 打开）`"
              :aria-expanded="reelSelected?.username === it.username"
              @click="toggleReelPop(it, $event.currentTarget as HTMLElement)"
            >
              <span class="bx-reel-poster" :style="posterStyle(it)" aria-hidden="true">
                <em>{{ posterInitial(it) }}</em>
              </span>
              <div class="bx-reel-body">
                <b>{{ it.name || '未命名' }}</b>
                <small>
                  <template v-if="it.series_name && it.series_name !== it.name">{{ it.series_name }} · </template>{{ it.username }}
                </small>
                <div class="bx-reel-bar">
                  <i :style="{ width: `${progressPct(it) ?? 0}%` }" />
                </div>
                <span class="bx-reel-foot">
                  {{ progressText(it) }}<em v-if="it.client_name">{{ it.client_name }}</em>
                </span>
              </div>
            </button>
            <span v-if="reelMore > 0" class="bx-reel-more">+{{ reelMore }}</span>
          </div>
        </div>
      </section>

      <!-- 2. 中部非对称 Bento -->
      <div class="bx-mid">
        <!-- 暖黄油：今日营收（数字缓动 + 更新时一道柔光） -->
        <section class="bx-butter" :class="{ 'is-fresh': butterFresh }" aria-label="今日营收">
          <div class="bx-watermark" aria-hidden="true">$</div>
          <div class="bx-butter-top">
            <span>今日营收</span>
            <span v-if="revenueDelta" class="bx-butter-delta">{{
              revenueDelta.flat ? revenueDelta.text : `${revenueDelta.text} 较昨日`
            }}</span>
          </div>
          <div>
            <div class="bx-rev">{{ animatedRevenue != null ? fmtMoney(animatedRevenue) : '—' }}</div>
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

          <!-- 趋势图：指针悬停磁吸游标 + 浮动数据胶囊（无指针操作时不占位） -->
          <div
            v-if="revenuePath || usersPath"
            class="bx-spark-wrap"
            @pointermove="onSparkMove"
            @pointerdown="onSparkMove"
            @pointerleave="leaveSpark"
            @pointercancel="leaveSpark"
          >
            <svg
              ref="sparkSvgRef"
              class="bx-spark"
              :viewBox="`0 0 ${VIEW_W} ${VIEW_H}`"
              preserveAspectRatio="none"
              role="img"
              :aria-label="hover ? `营收与新增用户趋势，${hover.date}：营收 ${fmtMoney(hover.revenue)}，新增用户 ${hover.users} 人` : '营收与新增用户趋势'"
            >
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
              <circle v-if="revenueEnd && hoverIdx == null" class="bx-dot-rev" :cx="revenueEnd.x" :cy="revenueEnd.y" r="4.5" />
              <!-- 游标：一根磁吸竖线 + 两条线上的高亮点 -->
              <g v-if="hover" class="bx-cursor" aria-hidden="true">
                <line :x1="hover.x" y1="8" :x2="hover.x" :y2="BASE_Y + 4" />
                <circle v-if="hover.revY != null" class="bx-dot-hover is-rev" :cx="hover.x" :cy="hover.revY" r="4" />
                <circle v-if="hover.usrY != null" class="bx-dot-hover is-usr" :cx="hover.x" :cy="hover.usrY" r="3.4" />
              </g>
              <text
                v-for="d in axisDates"
                :key="d.text"
                class="bx-axis"
                :x="d.x"
                y="121"
                :text-anchor="d.x < 20 ? 'start' : d.x > 360 ? 'end' : 'middle'"
              >{{ d.text }}</text>
            </svg>

            <!-- 数据胶囊：按游标位置定位，贴边时改靠左 / 靠右，不顶出卡片 -->
            <div
              v-if="hover"
              class="bx-tip"
              :class="`is-${hover.align}`"
              :style="{ left: `${hover.pct}%` }"
              role="status"
              aria-live="polite"
            >
              <div class="bx-tip-date">{{ hover.date }}</div>
              <div class="bx-tip-row"><i class="is-rev" aria-hidden="true" />营收 <b>{{ fmtMoney(hover.revenue) }}</b></div>
              <div class="bx-tip-row"><i class="is-usr" aria-hidden="true" />新增用户 <b>{{ hover.users }} 人</b></div>
            </div>
          </div>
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
              <b>{{ animatedNewUsers ?? '—' }}</b>
              <!-- 2026-12-17 巡检修复：左格大数字此前只有「delta 文案」一个有字标签，
                   昨日新增为 0/缺数时 delta 为空，数字下面就是空白（线上看到「0」悬空）。
                   标签改成常驻的「今日新增」，涨跌只做它后面的补充。 -->
              <small style="display: block; margin-top: 2px">
                今日新增<template v-if="usersDelta">
                  <span
                    class="bx-user-delta"
                    style="display: inline-block; margin-left: 4px"
                    :class="{ 'is-up': usersDelta.up }"
                  >{{ usersDelta.flat ? usersDelta.text : `较昨日 ${usersDelta.text}` }}</span>
                </template>
              </small>
              <small style="display: block; margin-top: 2px">
                总用户 {{ fmtCount(animatedTotalUsers) }} · 活跃 {{ fmtCount(overview?.users.active) }}
              </small>
            </div>
            <div style="text-align: right">
              <b style="font-size: 24px">{{ animatedActiveSubs ?? '—' }}</b>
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
        <!-- 点一行＝就地批处理（不跳离总览）；Shift+点或抽屉里的「打开完整页」才去原页面 -->
        <button
          v-for="row in todoRows"
          :key="row.key"
          type="button"
          class="bx-ticket"
          :class="{
            hi: row.key === hottestKey && (row.count ?? 0) > 0,
            'is-open': flowKey === row.key,
          }"
          :aria-label="`就地处理${row.title}（${row.count ?? 0} 项）`"
          @click="openFlow(row.key)"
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
          <!-- 刚批完一条：一个小勾微弹一下，900ms 后自己消失 -->
          <span
            v-if="todoTick[row.key]"
            :key="todoTick[row.key]"
            class="bx-ticket-tick"
            aria-hidden="true"
          ><Check :size="11" /></span>
          <!-- 角标：keyed 重挂载 → 数字变化时一次克制的弹跳 -->
          <span class="bx-ticket-count" :key="`${row.key}-${row.count ?? 'x'}`">{{ row.count ?? '—' }}</span>
          <ChevronRight class="bx-ticket-go" :size="14" aria-hidden="true" />
        </button>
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

    <!-- ==================== 放映监视卡片（v3） ====================
         点放映带里的一场就地弹轻量浮卡：片名/剧集、观看用户、设备与客户端、
         实时走秒进度条，以及「查看用户 360°」直达。
         接口没有转码 / 直链 / 码率字段，所以卡片不写播放方式，也不假装转码状态。
         桌面贴在牌位下方（放不下就翻上去），窄屏改成底部抽屉。 -->
    <Teleport to="body">
      <div v-if="reelSelected && reelSheet" class="bx-watch-mask is-sheet" @click.self="closeReelPop" />
      <aside
        v-if="reelSelected"
        ref="reelPopRef"
        class="bx-watch"
        :class="{ 'is-sheet': reelSheet }"
        role="dialog"
        :aria-label="`放映监视：${reelSelected.name || '未命名'} · ${reelSelected.username}`"
        :style="reelSheet ? undefined : { left: `${reelPopPos.left}px`, top: `${reelPopPos.top}px` }"
      >
        <header class="bx-watch-head">
          <span class="bx-reel-poster" :style="posterStyle(reelSelected)" aria-hidden="true">
            <em>{{ posterInitial(reelSelected) }}</em>
          </span>
          <div class="bx-watch-titles">
            <span class="bx-watch-eyebrow">{{ reelSelected.is_paused ? '已暂停' : '正在放映' }}</span>
            <b>{{ reelSelected.name || '未命名' }}</b>
            <small v-if="reelSelected.series_name && reelSelected.series_name !== reelSelected.name">
              {{ reelSelected.series_name }}
            </small>
          </div>
          <button type="button" class="bx-watch-x" aria-label="关闭监视卡片" @click="closeReelPop">
            <X :size="14" />
          </button>
        </header>

        <dl class="bx-watch-kv">
          <div>
            <dt>观看用户</dt>
            <dd>{{ reelSelected.username || '—' }}</dd>
          </div>
          <div>
            <dt>设备 / 客户端</dt>
            <dd>{{ reelDeviceText(reelSelected) }}</dd>
          </div>
        </dl>

        <div class="bx-watch-progress">
          <div class="bx-watch-bar" :class="{ 'is-paused': reelSelected.is_paused }">
            <i :style="{ width: `${reelPct ?? 0}%` }" />
          </div>
          <div class="bx-watch-time">
            <span>{{ reelSelected.is_paused ? '已暂停' : (reelPct == null ? '进度未知' : `已看 ${Math.round(reelPct)}%`) }}</span>
            <em v-if="reelPct != null">
              {{ fmtTicks(reelTicks) }} / {{ fmtTicks(reelDuration(reelSelected)) }}
            </em>
          </div>
        </div>

        <button
          type="button"
          class="bx-watch-go"
          :disabled="reelUserJumping"
          @click="openReelUser360"
        >
          {{ reelUserJumping ? '正在打开…' : '查看用户 360°' }}<ArrowUpRight :size="13" />
        </button>
      </aside>
    </Teleport>

    <!-- ==================== 就地批处理抽屉 ====================
         Teleport 到 body：主壳 .bx-shell 是 overflow:hidden，抽屉留在壳里会被裁。
         遮罩用 --au-scrim（与 ⌘K 面板同一枚令牌，不写字面量）。 -->
    <Teleport to="body">
      <div v-if="flowOpen" class="bx-flow-mask" @click.self="closeFlow">
        <aside
          ref="flowRef"
          class="bx-flow"
          role="dialog"
          aria-modal="true"
          :aria-label="`${flowMeta.title}就地批处理`"
        >
          <header class="bx-flow-head">
            <div>
              <div class="bx-flow-eyebrow">待办批处理 · {{ flowMeta.en }}</div>
              <h2 class="bx-flow-title">
                {{ flowMeta.title }}
                <span class="bx-flow-badge">{{ flowLoading ? '…' : flowRemaining }} 条</span>
              </h2>
            </div>
            <button type="button" class="bx-flow-x" aria-label="关闭批处理" @click="closeFlow">
              <X :size="16" />
            </button>
          </header>

          <div class="bx-flow-hint">
            <Keyboard :size="13" aria-hidden="true" />
            <span><kbd>↑</kbd><kbd>↓</kbd> 选行</span>
            <span><kbd>1</kbd>–<kbd>9</kbd> 处理</span>
            <span><kbd>Esc</kbd> 关闭</span>
            <span v-if="flowDone > 0" class="bx-flow-done">
              <i :key="flowDone" class="bx-flow-done-tick" aria-hidden="true"><Check :size="11" /></i>已处理 {{ flowDone }} 条
            </span>
          </div>

          <div ref="flowBodyRef" class="bx-flow-body">
            <div v-if="flowLoading" class="bx-flow-empty">正在读取真实待办…</div>
            <div v-else-if="flowError" class="bx-flow-empty">{{ flowError }}</div>
            <div v-else-if="!flowRows.length && (flowLoadingMore || flowHasMore)" class="bx-flow-empty">
              正在加载下一批…（还剩 {{ flowRemaining }} 条）
            </div>
            <div v-else-if="!flowRows.length" class="bx-flow-empty is-done">
              <Check :size="18" aria-hidden="true" />
              <span>{{ flowMeta.empty }}</span>
            </div>
            <ul v-else class="bx-flow-list">
              <li
                v-for="(row, i) in flowRows"
                :key="row.id"
                class="bx-flow-row"
                :class="{
                  active: i === flowActive,
                  busy: flowBusy === row.id,
                  'is-dimmed': !!flowBusy && flowBusy !== row.id,
                }"
                @mouseenter="flowActive = i"
              >
                <button type="button" class="bx-flow-pick" @click="flowActive = i">
                  <span class="bx-flow-rowtop">
                    <b>{{ row.title }}</b>
                    <span v-if="row.tag" class="bx-flow-tag" :class="row.tagTone">{{ row.tag }}</span>
                  </span>
                  <span class="bx-flow-rowsub">
                    {{ row.sub }}<template v-if="row.meta"> · {{ row.meta }}</template>
                  </span>
                  <span v-if="row.preview" class="bx-flow-preview">{{ row.preview }}</span>
                </button>
                <div class="bx-flow-actions">
                  <!-- busy 时不 disabled：点击要能到达防重锁吃提示（P2-3），
                       disabled 会让点击静默消失、用户以为没点上 -->
                  <button
                    v-for="(a, ai) in row.actions"
                    :key="a.label"
                    type="button"
                    class="bx-flow-act"
                    :class="`is-${a.tone}`"
                    :aria-disabled="!!flowBusy"
                    @click.stop="a.run()"
                  >
                    <kbd>{{ ai + 1 }}</kbd>{{ a.label }}
                  </button>
                  <span v-if="flowBusy === row.id" class="bx-flow-working">处理中…</span>
                </div>
              </li>
            </ul>
            <button
              v-if="flowHasMore && flowRows.length"
              type="button"
              class="bx-flow-more"
              :disabled="flowLoadingMore || !!flowBusy"
              @click="loadMoreFlow()"
            >
              {{ flowLoadingMore ? '正在加载…' : `加载下一批（还剩 ${flowRemaining} 条）` }}
            </button>
          </div>

          <footer class="bx-flow-foot">
            <span>
              {{ flowRemaining > 0 ? `还剩 ${flowRemaining} 条` : '本分类已清空' }}<template v-if="flowDone > 0"> · 已处理 {{ flowDone }} 条</template>
            </span>
            <button type="button" class="bx-btn bx-btn--primary" @click="jumpFlowFull">
              打开完整页 <ArrowUpRight :size="13" />
            </button>
          </footer>
        </aside>
      </div>
    </Teleport>
  </div>
</template>
