<script setup lang="ts">
/**
 * 运营总览（Signal Desk 改版批 1，2026-12-07）
 *
 * 版式按设计稿：问候标题区（英文日期眉题 + 时段问候 + 更新时间/刷新）、
 * 「今日经营」4 张统计卡、「需要你处理」待办面板、「系统状态」面板、
 * 「经营趋势」双线面板、「最近动态」表。样式走 ax-admin.css 的 sd- 组件，
 * 本页 scoped 只管版式骨架（网格/标题区/趋势图）。
 *
 * 数据只许真数，全部复用既有接口（口径与旧仪表盘一致）：
 * - 聚合优先 fetchDashboardAggregate（overview / playback / economy /
 *   trend / ops 五 part），失败回退逐个调用；
 * - 今日营收 / 今日新增用户取趋势序列末点（后端按上海日界补零、序列恒
 *   以今日收尾），涨跌与序列倒数第二点（昨日）同口径计算；
 * - 已支付订单 = economy 的 today_paid_count，注脚待支付 = orders.pending；
 * - 当前播放 = playback.now_playing 条数，注脚活跃会话 = overview.emby.active_sessions；
 * - 待办四行：工单 open / 求片 pending / 订单 pending 走 overview+economy，
 *   识别审查 pending 走审查队列接口的 total；
 * - 系统状态：ops.health + probe（扫描队列）/ enrich（刮削任务）/ disk（存储）。
 *   扫描与刮削队列接口只给待处理数与速率、没有总量分母，量表条无真实
 *   比例可画，故这两条只显数字不画条；存储有真实百分比，照稿画条；
 * - 最近动态 = 操作日志最近 4 条（fetchLogs）。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'
import { AlertTriangle, ListChecks, Search } from 'lucide-vue-next'
import {
  fetchOverview, fetchPlaybackStats,
  fetchStatsTrend, fetchDashboardAggregate, fetchLogs, fetchIdentifyReviewTasks,
  type DashboardAggregate, type DashboardOps } from '@/api/admin'
import { fetchEconomyStats, type EconomyStats } from '@/api/economy'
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

async function loadIdentifyCount() {
  try {
    const res = await fetchIdentifyReviewTasks('pending', 1, 1)
    identifyCount.value = res.total
  } catch {
    identifyCount.value = null
  }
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
    return
  }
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
      desc: t == null ? '工单数据暂未拿到' : t > 0 ? '有用户等待回复' : '暂无待回复工单',
      count: t, to: '/tickets?status=open', iconTone: 'red',
    },
    {
      key: 'seeks', title: '求片审核', useIcon: 'search',
      desc: s == null ? '求片数据暂未拿到' : s > 0 ? '新请求等待审核' : '暂无待审求片',
      count: s, to: '/media-seek?status=pending', iconTone: 'amber',
    },
    {
      key: 'orders', title: '待支付订单', glyph: '$',
      desc: o == null ? '订单数据暂未拿到' : o > 0 ? '尚未完成支付' : '暂无待支付订单',
      count: o, to: '/orders?status=pending', iconTone: 'blue',
    },
    {
      key: 'identify', title: '媒体识别审查', useIcon: 'list',
      desc: identifyCount.value == null ? '审查数据暂未拿到' : identifyCount.value > 0 ? '有条目需要人工确认' : '暂无待确认条目',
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

/** x 轴日期：首 / 中 / 末（M/D 形态） */
const axisDates = computed(() => {
  const list = series.value
  if (!list.length) return []
  const idx = [0, Math.floor(list.length / 2), list.length - 1]
  return [...new Set(idx)].map((i) => list[i].date.slice(5).replace('-', '/'))
})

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

/** 对象列：类型 + #编号（缺什么省什么） */
function logTarget(log: AdminLogRow): string {
  if (!log.target_type) return '—'
  return log.target_id != null ? `${log.target_type} #${log.target_id}` : log.target_type
}

/** 操作列：后端给了大白话标题（error_hint）时优先用它，否则原样显示动作码 */
function logAction(log: AdminLogRow): string {
  return log.error_hint?.title || log.action
}
</script>

<template>
  <div>
    <!-- 标题区 -->
    <section class="ov-heading">
      <div>
        <div class="sd-eyebrow">{{ eyebrowDate }}</div>
        <h1 class="ov-h1">{{ greeting }}</h1>
        <div class="ov-sub">这是今天的运营概况。先处理待办，再看看全站运行状态。</div>
      </div>
      <div class="ov-updated">
        <span v-if="updatedText">数据更新于 {{ updatedText }}　·　</span>
        <button type="button" class="ov-refresh" @click="loadAll">刷新 ↻</button>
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
      <div class="sd-stat">
        <div class="sd-stat-label">今日营收</div>
        <div class="sd-stat-value">{{ todayRevenue != null ? fmtMoney(todayRevenue) : '—' }}</div>
        <div class="sd-stat-hint">
          <template v-if="revenueDelta">
            <span :class="revenueDelta.cls">{{ revenueDelta.text }}</span>　较昨日
          </template>
          <template v-else>累计营收 {{ fmtMoney(economy?.orders.revenue ?? 0) }}</template>
        </div>
      </div>
      <div class="sd-stat">
        <div class="sd-stat-label">已支付订单</div>
        <div class="sd-stat-value">{{ economy?.orders.today_paid_count ?? '—' }}</div>
        <div class="sd-stat-hint">
          其中 <span class="sd-amber">{{ economy?.orders.pending ?? '—' }} 笔</span>待支付
        </div>
      </div>
      <div class="sd-stat">
        <div class="sd-stat-label">新增用户</div>
        <div class="sd-stat-value">{{ todayNewUsers ?? '—' }}</div>
        <div class="sd-stat-hint">
          <template v-if="usersDelta">
            <span :class="usersDelta.cls">{{ usersDelta.text }}</span>　较昨日
          </template>
          <template v-else>近 {{ days }} 天共新增 {{ trend?.totals.new_users ?? 0 }}</template>
        </div>
      </div>
      <div class="sd-stat">
        <div class="sd-stat-label">当前播放</div>
        <div class="sd-stat-value">{{ nowPlayingCount ?? '—' }}</div>
        <div class="sd-stat-hint">活跃会话　{{ overview?.emby.active_sessions ?? '—' }}</div>
      </div>
    </section>

    <div class="ov-mid">
      <!-- 需要你处理 -->
      <section class="sd-panel" aria-label="需要你处理">
        <div class="sd-panel-head">
          <div>
            <div class="sd-panel-title">需要你处理</div>
            <div class="sd-meta">按优先级排列 · 点击进入对应队列</div>
          </div>
          <span v-if="todoTotal != null" class="sd-pill">{{ todoTotal }} 项待办</span>
        </div>
        <div>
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
      </section>

      <!-- 系统状态 -->
      <section class="sd-panel" aria-label="系统状态">
        <div class="sd-panel-head">
          <div class="sd-panel-title">系统状态</div>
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
          <line x1="0" y1="20" x2="640" y2="20" />
          <line x1="0" y1="50" x2="640" y2="50" />
          <line x1="0" y1="80" x2="640" y2="80" />
          <polyline v-if="revenuePoints" :points="revenuePoints" style="stroke: var(--blue)" />
          <polyline v-if="usersPoints" :points="usersPoints" style="stroke: var(--green)" />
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
          <RouterLink to="/logs" class="sd-meta" style="text-decoration: none">全部记录 →</RouterLink>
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
/* 版式骨架（设计稿数值）；组件形态走 ax-admin.css 的 sd- 一节 */
.ov-heading {
  display: flex;
  justify-content: space-between;
  align-items: flex-end;
  gap: 18px;
  margin-bottom: 23px;
}

.ov-h1 {
  font-size: 26px;
  line-height: 1.2;
  letter-spacing: -0.03em;
  margin: 8px 0 5px;
  font-weight: 650;
  color: var(--text);
}

.ov-sub { color: var(--muted); font-size: 12px; }

.ov-updated {
  color: var(--dim);
  font-size: 11px;
  white-space: nowrap;
}

.ov-refresh {
  border: 0;
  background: none;
  padding: 0;
  color: var(--blue);
  font: inherit;
  cursor: pointer;
}

.ov-stats {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 11px;
  margin-bottom: 18px;
}

.ov-mid,
.ov-bottom {
  display: grid;
  gap: 12px;
}

.ov-mid {
  grid-template-columns: minmax(0, 1.3fr) minmax(260px, 0.8fr);
  margin-bottom: 12px;
}

.ov-bottom {
  grid-template-columns: minmax(0, 1.2fr) minmax(260px, 0.8fr);
}

.ov-ranges { display: inline-flex; gap: 10px; }

.ov-range {
  border: 0;
  background: none;
  padding: 0;
  font-size: 10px;
  font-family: inherit;
  color: var(--dim);
  cursor: pointer;
}

.ov-range.active { color: var(--text); font-weight: 650; }

.ov-spark {
  width: 100%;
  height: 90px;
  display: block;
  margin: 9px 0;
}

.ov-spark line { stroke: #2a2d35; }

.ov-spark polyline {
  fill: none;
  stroke-width: 2;
}

@media (max-width: 940px) {
  .ov-mid,
  .ov-bottom { grid-template-columns: 1fr; }
  .ov-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}

@media (max-width: 650px) {
  .ov-heading { display: block; margin-bottom: 18px; }
  .ov-h1 { font-size: 23px; }
  .ov-updated { margin-top: 10px; }
  .ov-stats { gap: 8px; }
  .ov-mid,
  .ov-bottom { gap: 9px; }
}
</style>
