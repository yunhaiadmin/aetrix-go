<script setup lang="ts">
/**
 * 待处理队列（Signal Desk 改版批 1 新增页，2026-12-07）
 *
 * 四个队列一页看完：工单待回复 / 求片待审 / 待支付订单 / 识别审查待确认。
 * 每队列给计数 + 最近 5 条，点任意一行（或「查看全部」）跳对应管理页的
 * 已筛选深链（与运营总览待办、命令面板「常用定位」同一套口径）。
 *
 * 数据只用既有接口：工单 fetchTickets(status=open)、求片
 * fetchMediaSeeks(status=pending)、订单 fetchEconomyOrders(status=pending)、
 * 识别审查 fetchIdentifyReviewTasks(status=pending)。求片接口只返回数组、
 * 没有 total，计数走 stats/overview 的 media_seeks.pending（同一口径），
 * overview 拿不到时退回数组长度。任一队列失败只影响自己那块（显占位），
 * 不拖垮整页；四项计数全取到时页首才显合计。
 */
import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { ListChecks, Search } from 'lucide-vue-next'
import {
  fetchTickets, fetchMediaSeeks, fetchOverview, fetchIdentifyReviewTasks,
  type IdentifyReviewTask,
} from '@/api/admin'
import { fetchEconomyOrders, type OrderRow } from '@/api/economy'
import type { TicketRow, MediaSeekRow } from '@/types'
import { parseServerTime } from '@/utils/serverTime'

const RECENT_LIMIT = 5

const tickets = ref<TicketRow[] | null>(null)
const ticketsTotal = ref<number | null>(null)
const seeks = ref<MediaSeekRow[] | null>(null)
const seeksTotal = ref<number | null>(null)
const orders = ref<OrderRow[] | null>(null)
const ordersTotal = ref<number | null>(null)
const identify = ref<IdentifyReviewTask[] | null>(null)
const identifyTotal = ref<number | null>(null)
const updatedAt = ref<Date | null>(null)

/** 四项计数全取到才显合计（与侧栏角标同一口径） */
const grandTotal = computed<number | null>(() => {
  const counts = [ticketsTotal.value, seeksTotal.value, ordersTotal.value, identifyTotal.value]
  if (counts.some((c) => c == null)) return null
  return counts.reduce((sum: number, c) => sum + (c ?? 0), 0)
})

const updatedText = computed(() => {
  if (!updatedAt.value) return ''
  const d = updatedAt.value
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
})

async function loadTickets() {
  try {
    const res = await fetchTickets({ status_filter: 'open', limit: RECENT_LIMIT })
    if (Array.isArray(res)) {
      tickets.value = res.slice(0, RECENT_LIMIT)
      ticketsTotal.value = res.length
    } else {
      tickets.value = res.tickets
      ticketsTotal.value = res.total
    }
  } catch {
    tickets.value = null
    ticketsTotal.value = null
  }
}

async function loadSeeks() {
  // 计数与列表并行：计数优先 overview（权威口径），列表拿不到计数时退回列表长度
  const [list, overview] = await Promise.all([
    fetchMediaSeeks({ status_filter: 'pending' }).catch(() => null),
    fetchOverview().catch(() => null),
  ])
  seeks.value = list ? list.slice(0, RECENT_LIMIT) : null
  seeksTotal.value = overview?.media_seeks.pending ?? (list ? list.length : null)
}

async function loadOrders() {
  try {
    const res = await fetchEconomyOrders({ status_filter: 'pending', limit: RECENT_LIMIT })
    orders.value = res.orders
    ordersTotal.value = res.total
  } catch {
    orders.value = null
    ordersTotal.value = null
  }
}

async function loadIdentify() {
  try {
    const res = await fetchIdentifyReviewTasks('pending', 1, RECENT_LIMIT)
    identify.value = res.items
    identifyTotal.value = res.total
  } catch {
    identify.value = null
    identifyTotal.value = null
  }
}

async function loadAll() {
  await Promise.all([loadTickets(), loadSeeks(), loadOrders(), loadIdentify()])
  updatedAt.value = new Date()
}

onMounted(() => { loadAll() })

/** 相对时间：x 分钟前 / x 小时前 / 昨天 / M月D日 HH:mm（与运营总览同口径） */
function relTime(raw: string | null | undefined): string {
  if (!raw) return ''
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

function fmtMoney(v: number): string {
  return `$${v.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`
}

/** 工单分类中文名：与工单页 CATEGORY_LABELS 同一张表（那边未导出，这里同值镜像）；
 * 未知值原样显示，不吞数据 */
const TICKET_CATEGORY_LABELS: Record<string, string> = {
  emby: '播放卡住',
  account: '账号问题',
  subscription: '订阅问题',
  payment: '支付问题',
  other: '其他问题',
  chase: '追新',
  chase_movie: '电影追新',
  chase_series: '剧集追新',
  correction: '修正信息',
}

function ticketCategoryLabel(category: string): string {
  return TICKET_CATEGORY_LABELS[category] ?? category
}

/** 求片行标题：片名 + 年份（有才带） */
function seekTitle(row: MediaSeekRow): string {
  return row.year ? `${row.movie_name}（${row.year}）` : row.movie_name
}

/** 识别审查行标题：入队时的条目名快照，条目已删时如实标注 */
function identifyTitle(row: IdentifyReviewTask): string {
  if (!row.item_exists) return '条目已删除'
  return row.item_name || '未命名条目'
}
</script>

<template>
  <div>
    <!-- 标题区（与运营总览同形态） -->
    <section class="q-heading">
      <div>
        <div class="sd-eyebrow">WORK QUEUE</div>
        <h1 class="q-h1">待处理队列</h1>
        <div class="q-sub">四个队列的待处理计数与最近条目，点击任意一行进入对应管理页。</div>
      </div>
      <div class="q-updated">
        <span v-if="updatedText">数据更新于 {{ updatedText }}　·　</span>
        <button type="button" class="q-refresh" @click="loadAll">刷新 ↻</button>
      </div>
    </section>

    <!-- 计数卡 -->
    <section class="q-stats" aria-label="队列计数">
      <RouterLink to="/tickets?status=open" class="sd-stat q-stat-link">
        <div class="sd-stat-label">工单待回复</div>
        <div class="sd-stat-value">{{ ticketsTotal ?? '—' }}</div>
        <div class="sd-stat-hint">有用户等待回复</div>
      </RouterLink>
      <RouterLink to="/media-seek?status=pending" class="sd-stat q-stat-link">
        <div class="sd-stat-label">求片待审</div>
        <div class="sd-stat-value">{{ seeksTotal ?? '—' }}</div>
        <div class="sd-stat-hint">新请求等待审核</div>
      </RouterLink>
      <RouterLink to="/orders?status=pending" class="sd-stat q-stat-link">
        <div class="sd-stat-label">待支付订单</div>
        <div class="sd-stat-value">{{ ordersTotal ?? '—' }}</div>
        <div class="sd-stat-hint">尚未完成支付</div>
      </RouterLink>
      <RouterLink to="/identify-review" class="sd-stat q-stat-link">
        <div class="sd-stat-label">识别审查待确认</div>
        <div class="sd-stat-value">{{ identifyTotal ?? '—' }}</div>
        <div class="sd-stat-hint">有条目需要人工确认</div>
      </RouterLink>
    </section>

    <div v-if="grandTotal != null" class="sd-section-title">全部待办 · {{ grandTotal }} 项</div>

    <div class="q-grid">
      <!-- 工单待回复 -->
      <section class="sd-panel" aria-label="工单待回复">
        <div class="sd-panel-head">
          <div>
            <div class="sd-panel-title">工单待回复</div>
            <div class="sd-meta">最近 {{ RECENT_LIMIT }} 条</div>
          </div>
          <RouterLink to="/tickets?status=open" class="sd-meta" style="text-decoration: none">查看全部 →</RouterLink>
        </div>
        <div v-if="tickets && tickets.length">
          <RouterLink v-for="t in tickets" :key="t.id" to="/tickets?status=open" class="sd-row">
            <span class="sd-row-icon red">!</span>
            <span>
              <span class="sd-row-title" style="display: block">{{ t.title }}</span>
              <span class="sd-row-desc" style="display: block">{{ t.user_name }} · {{ ticketCategoryLabel(t.category) }}</span>
            </span>
            <span class="sd-count">{{ relTime(t.created_at) }}</span>
            <span class="sd-arrow">›</span>
          </RouterLink>
        </div>
        <div v-else class="sd-empty">{{ tickets == null ? '工单数据暂未拿到' : '暂无待回复工单' }}</div>
      </section>

      <!-- 求片待审 -->
      <section class="sd-panel" aria-label="求片待审">
        <div class="sd-panel-head">
          <div>
            <div class="sd-panel-title">求片待审</div>
            <div class="sd-meta">最近 {{ RECENT_LIMIT }} 条</div>
          </div>
          <RouterLink to="/media-seek?status=pending" class="sd-meta" style="text-decoration: none">查看全部 →</RouterLink>
        </div>
        <div v-if="seeks && seeks.length">
          <RouterLink v-for="s in seeks" :key="s.id" to="/media-seek?status=pending" class="sd-row">
            <span class="sd-row-icon"><Search /></span>
            <span>
              <span class="sd-row-title" style="display: block">{{ seekTitle(s) }}</span>
              <span class="sd-row-desc" style="display: block">{{ s.user_name }} 提交</span>
            </span>
            <span class="sd-count">{{ relTime(s.created_at) }}</span>
            <span class="sd-arrow">›</span>
          </RouterLink>
        </div>
        <div v-else class="sd-empty">{{ seeks == null ? '求片数据暂未拿到' : '暂无待审求片' }}</div>
      </section>

      <!-- 待支付订单 -->
      <section class="sd-panel" aria-label="待支付订单">
        <div class="sd-panel-head">
          <div>
            <div class="sd-panel-title">待支付订单</div>
            <div class="sd-meta">最近 {{ RECENT_LIMIT }} 条</div>
          </div>
          <RouterLink to="/orders?status=pending" class="sd-meta" style="text-decoration: none">查看全部 →</RouterLink>
        </div>
        <div v-if="orders && orders.length">
          <RouterLink v-for="o in orders" :key="o.order_id" to="/orders?status=pending" class="sd-row">
            <span class="sd-row-icon blue">$</span>
            <span>
              <span class="sd-row-title" style="display: block">{{ o.item_name }}</span>
              <span class="sd-row-desc" style="display: block">{{ o.username }} · {{ fmtMoney(o.amount) }}</span>
            </span>
            <span class="sd-count">{{ relTime(o.created_at) }}</span>
            <span class="sd-arrow">›</span>
          </RouterLink>
        </div>
        <div v-else class="sd-empty">{{ orders == null ? '订单数据暂未拿到' : '暂无待支付订单' }}</div>
      </section>

      <!-- 识别审查待确认 -->
      <section class="sd-panel" aria-label="识别审查待确认">
        <div class="sd-panel-head">
          <div>
            <div class="sd-panel-title">识别审查待确认</div>
            <div class="sd-meta">最近 {{ RECENT_LIMIT }} 条</div>
          </div>
          <RouterLink to="/identify-review" class="sd-meta" style="text-decoration: none">查看全部 →</RouterLink>
        </div>
        <div v-if="identify && identify.length">
          <RouterLink v-for="r in identify" :key="r.id" to="/identify-review" class="sd-row">
            <span class="sd-row-icon blue"><ListChecks /></span>
            <span>
              <span class="sd-row-title" style="display: block">{{ identifyTitle(r) }}</span>
              <span class="sd-row-desc" style="display: block">{{ r.reason }}</span>
            </span>
            <span class="sd-count">{{ relTime(r.created_at) }}</span>
            <span class="sd-arrow">›</span>
          </RouterLink>
        </div>
        <div v-else class="sd-empty">{{ identify == null ? '审查数据暂未拿到' : '暂无待确认条目' }}</div>
      </section>
    </div>
  </div>
</template>

<style scoped>
/* 版式骨架与运营总览同形态（设计稿数值）；组件形态走 ax-admin.css 的 sd- 一节 */
.q-heading {
  display: flex;
  justify-content: space-between;
  align-items: flex-end;
  gap: 18px;
  margin-bottom: 23px;
}

.q-h1 {
  font-size: 26px;
  line-height: 1.2;
  letter-spacing: -0.03em;
  margin: 8px 0 5px;
  font-weight: 650;
  color: var(--text);
}

.q-sub { color: var(--muted); font-size: 12px; }

.q-updated {
  color: var(--dim);
  font-size: 11px;
  white-space: nowrap;
}

.q-refresh {
  border: 0;
  background: none;
  padding: 0;
  color: var(--blue);
  font: inherit;
  cursor: pointer;
}

.q-stats {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 11px;
  margin-bottom: 18px;
}

.q-stat-link { text-decoration: none; display: block; }
.q-stat-link:hover { border-color: var(--au-border-strong); }

.q-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
}

@media (max-width: 940px) {
  .q-grid { grid-template-columns: 1fr; }
  .q-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}

@media (max-width: 650px) {
  .q-heading { display: block; margin-bottom: 18px; }
  .q-h1 { font-size: 23px; }
  .q-updated { margin-top: 10px; }
  .q-stats { gap: 8px; }
  .q-grid { gap: 9px; }
}
</style>
