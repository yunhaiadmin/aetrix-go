<script setup lang="ts">
/**
 * 会员管理
 *
 * v2.4.0 新增：此前会员只能靠数据库查看——用户管理页只显示「生效中/无会员」两态。
 * 本页提供会员总览：生效中 / 即将到期 / 已过期，支持搜索、状态筛选、延长与授予。
 *
 * v2.6.20：会员是**一个服一个**的。默认只看面板当前服（会员开在哪个服、能在哪台 EA 上播
 * 都由它决定），顶部可以切到「全部服」做跨服汇总——这时列表会多一列归属服。
 *
 * v2.54（ax 口径）：PageHeader（范围切换 + 刷新）· 四个 StatTile 兼作状态筛选按钮
 * （外面包一层 button，选中走主色描边）· 到期提醒与订阅清单都换成 SectionCard，
 * 清单是 flush 表格 + 统一工具条；加载失败给可重试的错误态。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { formatServerDate } from '@/utils/serverTime'
import { ElMessage } from 'element-plus'
import {
  AlertTriangle, BellRing, CalendarClock, Crown, RefreshCw, TimerOff, Users,
} from 'lucide-vue-next'
import { EmptyState, SectionCard, StatTile } from '@/components/ui'
import { useRowKeys } from '@/composables/useRowKeys'
import { fetchPlans, fetchRealmSubscriptions, type PlanRow } from '@/api/admin'
import {
  extendUserSubscription, grantUserSubscription,
  fetchReminderStatus, runReminders, updateReminderSettings,
  type ReminderStatus,
} from '@/api/economy'
import type { SubscriptionOverviewRow } from '@/types'
import { useQueryFilter } from '@/composables/useQueryFilter'
import { useRealmStore } from '@/stores/realm'
import DataTable from '@/components/DataTable.vue'
import type { DataColumn } from '@/components/DataTable.vue'
import BxDeck from '@/components/BxDeck.vue'
import FilterBar from '@/components/FilterBar.vue'
import type { AppliedFilter, FilterConfig } from '@/components/FilterBar.vue'

const realm = useRealmStore()
/** 统计范围：当前服（默认）或全部服 */
const scope = ref<'realm' | 'all'>('realm')
const scopeRealmName = ref('')

/** 会员列表：手机端用户名做标题，「剩余」保留桌面端排序 */
const columns = computed<DataColumn[]>(() => [
  { key: 'username', label: '用户', minWidth: 140, mobile: 'title' },
  { key: 'plan_name', label: '套餐', minWidth: 140 },
  // 只有跨服汇总时才需要归属服这一列
  ...(scope.value === 'all'
    ? [{ key: 'realm_name', label: '归属服', minWidth: 130 } as DataColumn]
    : []),
  { key: 'period', label: '有效期', minWidth: 200 },
  { key: 'days_left', label: '剩余', width: 110, sortable: true },
  { key: 'status', label: '状态', width: 110 },
  { key: 'actions', label: '操作', width: 150, align: 'right' },
])

const loading = ref(false)
const rows = ref<SubscriptionOverviewRow[]>([])
const summary = ref({ active: 0, expiring_7d: 0, expired: 0 })
/** 统计与总数是否已拿到：首屏加载完成前显示「—」，不显示 0 或空白 */
const summaryReady = ref(false)
const statusFilter = ref<string>('')
const search = ref('')
/** 清单加载失败（区别于「没有符合条件的记录」） */
const loadError = ref(false)
const page = ref(1)
const PAGE_SIZE = 20
const total = ref(0)
// 深链：仪表盘 / 命令面板带筛选过来（Phase 5，如 /subscriptions?status=expiring）
useQueryFilter(statusFilter, 'status', () => { page.value = 1; void load() })

/** 顶部四个数字块 = 四个筛选入口（点一下就把下面的清单筛成这个状态） */
function filterBy(status: string) {
  statusFilter.value = statusFilter.value === status ? '' : status
  page.value = 1
  load()
}

function onPageChange(p: number) {
  page.value = p
  void load()
}
const plans = ref<PlanRow[]>([])

/** 请求序号：连续切筛选 / 范围时只采纳最后一次请求，避免旧响应覆盖新结果 */
let loadSeq = 0
/** 最近一次实际查询用的关键字：防抖回调据此跳过重复查询 */
let lastSearch = ''

async function load() {
  const seq = ++loadSeq
  lastSearch = search.value.trim()
  loading.value = true
  loadError.value = false
  try {
    const params: Record<string, unknown> = { limit: PAGE_SIZE, offset: (page.value - 1) * PAGE_SIZE }
    if (statusFilter.value) params.status_filter = statusFilter.value
    if (search.value.trim()) params.search = search.value.trim()
    // realm_id=0 → 全部服；其余按服过滤（后端 `active_realm_id` 作为兜底）
    const res = await fetchRealmSubscriptions(scope.value === 'all' ? 0 : realm.activeId ?? 0, params)
    if (seq !== loadSeq) return
    rows.value = res.subscriptions
    if (selected.value) {
      const fresh = res.subscriptions.find((r) => r.id === selected.value?.id)
      selected.value = fresh ?? null
    }
    const s = res.summary
    // 后端 /realms/{id}/subscriptions 的 summary 只回 active / expiring_7d / expired，
    // 总数在顶层 total（带当前筛选口径）——以前直接读 summary.total，线上是 undefined，
    // 副标题「共 条订阅记录」与第 4 张「记录总数」瓦片就都空白了。
    const summaryTotal = s && typeof s.total === 'number' && Number.isFinite(s.total) ? s.total : undefined
    const totalCount = typeof res.total === 'number' && Number.isFinite(res.total)
      ? res.total
      : summaryTotal ?? res.subscriptions.length
    summary.value = {
      active: Number(s?.active) || 0,
      expiring_7d: Number(s?.expiring_7d) || 0,
      expired: Number(s?.expired) || 0,
    }
    total.value = totalCount
    summaryReady.value = true
    scopeRealmName.value = res.realm_name
  } catch {
    if (seq !== loadSeq) return
    // 错误提示由 HTTP 拦截器统一处理；这里只记下「失败了」好给出重试入口
    loadError.value = true
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

/** 筛选一律 FilterBar（统一标准第 4 条）：搜索 350ms 防抖自动查（组件内防抖），
 * 点「查询」立即按当前草稿查；chips 只反映已提交条件。状态与 URL 同步仍走
 * useQueryFilter（它监听 statusFilter，FilterBar 改值后自动跟随）。 */
const subFilterConfigs = computed<FilterConfig[]>(() => [
  {
    key: 'status', label: '状态', type: 'select', value: statusFilter.value, placeholder: '全部状态',
    options: [
      { value: 'active', label: '生效中' },
      { value: 'expiring', label: '7 天内到期' },
      { value: 'expired', label: '已过期' },
    ],
  },
])

const STATUS_CHIP_LABELS: Record<string, string> = {
  active: '生效中', expiring: '7 天内到期', expired: '已过期',
}

const appliedFilters = computed<AppliedFilter[]>(() => {
  const items: AppliedFilter[] = []
  if (search.value.trim()) {
    items.push({ key: 'search', label: '关键词', text: search.value.trim() })
  }
  if (statusFilter.value) {
    items.push({ key: 'status', label: '状态', text: STATUS_CHIP_LABELS[statusFilter.value] ?? statusFilter.value })
  }
  return items
})

function onSearchUpdate(value: string) {
  search.value = value
  if (value.trim() !== lastSearch) { page.value = 1; load() }
}

function onFilterChange(key: string, value: string | number | boolean) {
  if (key !== 'status') return
  statusFilter.value = String(value)
  page.value = 1
  load()
}

function onRemoveChip(key: string) {
  if (key === 'search') search.value = ''
  else if (key === 'status') statusFilter.value = ''
  else return
  page.value = 1
  load()
}

/** 可授予的套餐：跨服汇总时列出全部服的套餐（授予时按套餐所属的服开会员） */
async function loadPlans() {
  try {
    plans.value = (await fetchPlans(scope.value === 'all' ? 0 : undefined)).plans
  } catch {
    plans.value = []
  }
}

// 三个接口互不依赖：并行拉，别排成瀑布（原来要等清单回来才开始拉套餐与提醒状态）
onMounted(() => {
  load()
  loadPlans()
  loadReminders()
})

function onScopeChange() {
  page.value = 1
  load()
  loadPlans()
}

const activeCount = computed(() => summary.value.active)

const hasFilter = computed(() => !!(statusFilter.value || search.value.trim()))

function resetFilters() {
  statusFilter.value = ''
  search.value = ''
  page.value = 1
  load()
}

/** 顶部数字块（兼作筛选按钮）：数字走正文色，只有「7 天内到期 > 0」染警示 */
const statTiles = computed(() => [
  { key: 'active', label: '生效中', value: summaryReady.value ? summary.value.active : '—', icon: Crown, tone: 'plain' as const, title: '只看生效中的会员' },
  {
    key: 'expiring', label: '7 天内到期', value: summaryReady.value ? summary.value.expiring_7d : '—', icon: CalendarClock,
    tone: summary.value.expiring_7d > 0 ? ('warn' as const) : ('plain' as const), title: '只看 7 天内到期的会员',
  },
  { key: 'expired', label: '已过期', value: summaryReady.value ? summary.value.expired : '—', icon: TimerOff, tone: 'plain' as const, title: '只看已过期的会员' },
  { key: '', label: '记录总数', value: summaryReady.value ? total.value : '—', icon: Users, tone: 'plain' as const, title: '取消筛选，看全部记录' },
])

function daysTone(row: SubscriptionOverviewRow): string {
  if (row.days_left <= 0) return 'off'
  if (row.days_left <= 7) return 'warn'
  return 'ok'
}

/** 状态徽章：生效中绿 / 临期警示 / 已过期中性 */
function badgeClass(row: SubscriptionOverviewRow): string {
  const tone = daysTone(row)
  if (tone === 'ok') return 'au-badge-green'
  if (tone === 'warn') return 'badge-warn'
  return 'au-badge-muted'
}

function statusText(row: SubscriptionOverviewRow): string {
  if (row.days_left <= 0) return '已过期'
  if (row.days_left <= 7) return '即将到期'
  return '生效中'
}

function fmtDay(s: string | null): string {
  return formatServerDate(s) || '—'
}

// ==================== 到期续费提醒（v2.8.0） ====================
// 会员到期前按 7/3/1 天自动发到期提醒（1 小时检查一次，靠去重表保证不重复打扰）：
// 后端实际渠道是 Telegram 机器人私聊（tg_notify_expiry 关掉则静默）+ 一条站内记录，
// 但用户端已摘除站内信入口，用户真正收得到的是 Telegram 私聊。
// 这里给出「到底有没有在跑」的口径：档位、待发条数、最近发送记录，并可手动跑一轮。
const reminders = ref<ReminderStatus | null>(null)
const reminderSaving = ref(false)
const reminderRunning = ref(false)
const reminderDays = ref('')

async function loadReminders() {
  try {
    reminders.value = await fetchReminderStatus()
    reminderDays.value = reminders.value.thresholds.join(',')
  } catch {
    // 错误提示由 HTTP 拦截器统一处理
  }
}

async function saveReminderDays() {
  reminderSaving.value = true
  try {
    const res = await updateReminderSettings({ expiry_reminder_days: reminderDays.value })
    reminders.value = res.status
    reminderDays.value = res.status.thresholds.join(',')
    ElMessage.success(`提醒档位已保存：${res.status.thresholds.map((d) => `${d} 天`).join(' / ')}`)
  } catch {
    await loadReminders()
  } finally {
    reminderSaving.value = false
  }
}

/** dryRun=true 只看会发给谁，不打扰任何用户 */
async function runReminderPass(dryRun: boolean) {
  reminderRunning.value = true
  try {
    const res = await runReminders(dryRun)
    if (!res.enabled) {
      ElMessage.warning('到期提醒未开启（由服务端配置控制）')
    } else if (dryRun) {
      ElMessage.info(res.due.length ? `待发 ${res.due.length} 条（未发送）` : '当前没有待发的提醒')
    } else if (res.reminded + res.expired_notified === 0) {
      ElMessage.info(res.skipped ? `无需重复提醒（跳过 ${res.skipped} 条）` : '当前没有待发的提醒')
    } else {
      ElMessage.success(`已发送：临期 ${res.reminded} 条 / 已到期 ${res.expired_notified} 条`)
    }
    await loadReminders()
  } catch {
    // 拦截器已提示
  } finally {
    reminderRunning.value = false
  }
}

/** 检查间隔：字段缺失时给「—」，不把 NaN 分钟摆到面板上 */
const reminderIntervalText = computed(() => {
  const sec = reminders.value?.interval_seconds
  if (!sec || !Number.isFinite(sec)) return '—'
  return `${Math.round(sec / 60)} 分钟`
})

/** 发送档位的中文说明（面板上不想让运营自己去猜 kind 的含义） */
function kindText(kind: string): string {
  return kind === 'expired' ? '已到期' : `剩 ${kind.replace('d', '')} 天`
}

// ==================== 右列详情（2026-12-16：列表 + 面板，J / K 切行） ====================

const selected = ref<SubscriptionOverviewRow | null>(null)

function pickRow(row: SubscriptionOverviewRow) {
  selected.value = row
}

useRowKeys({
  count: () => rows.value.length,
  currentIndex: () => rows.value.findIndex((r) => r.id === selected.value?.id),
  pick: (i) => {
    const row = rows.value[i]
    if (row) pickRow(row)
  },
  cancel: () => {
    selected.value = null
  },
})

// ==================== 延长 / 授予 ====================

const dialog = reactive({
  visible: false,
  mode: 'extend' as 'extend' | 'grant',
  row: null as SubscriptionOverviewRow | null,
  planId: undefined as number | undefined,
  days: 30,
})
const saving = ref(false)

function openExtend(row: SubscriptionOverviewRow) {
  dialog.mode = 'extend'
  dialog.row = row
  dialog.days = row.days_left > 0 ? 30 : 30
  dialog.visible = true
}

function openGrant(row: SubscriptionOverviewRow) {
  dialog.mode = 'grant'
  dialog.row = row
  dialog.planId = plans.value[0]?.id
  dialog.days = plans.value[0]?.duration_days ?? 30
  dialog.visible = true
}

function onPlanChange(id: number | undefined) {
  const plan = plans.value.find((p) => p.id === id)
  if (plan) dialog.days = plan.duration_days
}

async function submit() {
  const row = dialog.row
  if (!row) return
  saving.value = true
  try {
    if (dialog.mode === 'extend') {
      await extendUserSubscription(row.id, dialog.days)
      ElMessage.success('会员已延长并通知用户')
    } else {
      if (!dialog.planId) {
        ElMessage.warning('请选择套餐')
        return
      }
      const plan = plans.value.find((p) => p.id === dialog.planId)
      await grantUserSubscription(row.user_id, {
        plan_id: dialog.planId,
        duration_days: dialog.days,
        // 会员开在哪个服：优先跟随所选套餐，避免在多服面板里开错服
        ...(plan?.realm_id ? { realm_id: plan.realm_id } : {}),
      })
      ElMessage.success('会员已授予并通知用户')
    }
    dialog.visible = false
    await load()
  } catch {
    // 拦截器已提示
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <div class="bx-split bx-split--wide">
    <section class="bx-main" aria-label="订阅清单">
      <div class="bx-pagehead">
        <div>
          <h1 class="bx-h1">商业与运营 · 会员与权益</h1>
          <p class="bx-sub">
            共 {{ summaryReady ? total : '—' }} 条订阅记录 · {{ summaryReady ? activeCount : '—' }} 位会员生效中<template v-if="scopeRealmName"> · 范围：{{ scopeRealmName }}</template>
            <span class="bx-kbd-hint"><kbd>J</kbd><kbd>K</kbd> 切行 · 点行在右侧延长 / 续订</span>
          </p>
        </div>
        <div class="bx-head-actions">
          <el-radio-group v-model="scope" @change="onScopeChange">
            <el-radio-button value="realm">当前服</el-radio-button>
            <el-radio-button value="all">全部服</el-radio-button>
          </el-radio-group>
          <button type="button" class="bx-btn" :disabled="loading" @click="load"><RefreshCw />刷新</button>
        </div>
      </div>

      <!-- 四个数字块 = 四个筛选入口：点一下把下面的清单筛成这个状态，再点一下取消 -->
      <section class="au-stat-row" aria-label="会员概况（点击筛选）">
        <button
          v-for="t in statTiles"
          :key="t.key || 'all'"
          type="button"
          class="tile-btn"
          :class="{ 'is-active': statusFilter === t.key }"
          :aria-pressed="statusFilter === t.key"
          :title="t.title"
          @click="filterBy(t.key)"
        >
          <StatTile :label="t.label" :value="t.value" :icon="t.icon" :tone="t.tone" />
        </button>
      </section>

      <!-- 到期提醒：会员到期前自动触达，是续费率最直接的一环；面板要能看出它在跑 -->
      <SectionCard :icon="BellRing" description="会员到期前按档位经 Telegram 机器人私聊提醒（用户绑定 TG 且开着到期提醒才会收到）；每个档位只提醒一次。">
        <template #title>
          到期续费提醒
          <span class="au-badge" :class="reminders?.enabled ? 'au-badge-green' : 'au-badge-muted'">
            {{ reminders?.enabled ? '已开启' : '已关闭' }}
          </span>
        </template>
        <template #actions>
          <el-button size="small" :loading="reminderRunning" @click="runReminderPass(true)">预览</el-button>
          <el-button
            size="small"
            type="primary"
            :loading="reminderRunning"
            :disabled="!reminders?.enabled"
            @click="runReminderPass(false)"
          >立即检查并发送</el-button>
        </template>

        <div class="reminder-body">
          <div class="reminder-field">
            <label class="field-label" for="reminder-days">提前提醒档位</label>
            <div class="reminder-input">
              <el-input id="reminder-days" v-model="reminderDays" size="small" placeholder="7,3,1" class="days-input" />
              <el-button size="small" :loading="reminderSaving" @click="saveReminderDays">保存</el-button>
            </div>
            <p class="field-hint">
              逗号分隔的天数（当前：{{ reminders?.thresholds?.join(' / ') || '—' }} 天）
            </p>
          </div>
          <dl class="reminder-stats">
            <div class="reminder-stat">
              <dt>待发 · 临期</dt>
              <dd>{{ reminders?.pending_reminders ?? '—' }}</dd>
            </div>
            <div class="reminder-stat">
              <dt>待发 · 已到期</dt>
              <dd>{{ reminders?.pending_expired ?? '—' }}</dd>
            </div>
            <div class="reminder-stat">
              <dt>累计已发</dt>
              <dd>{{ reminders?.total_sent ?? '—' }}</dd>
            </div>
            <div class="reminder-stat">
              <dt>检查间隔</dt>
              <dd>{{ reminderIntervalText }}</dd>
            </div>
          </dl>
        </div>

        <template #footer>
          <div v-if="reminders?.recent?.length" class="reminder-recent">
            <span class="rr-label">最近发送</span>
            <span v-for="r in reminders.recent.slice(0, 6)" :key="r.id" class="au-badge au-badge-muted">
              {{ r.username }}<em class="rr-kind">{{ kindText(r.kind) }}</em>
            </span>
          </div>
          <template v-else>还没有发送记录。已有会员临期时，这里会出现「谁 · 哪一档」的明细。</template>
        </template>
      </SectionCard>

      <div class="bx-filterbar">
        <FilterBar
          :search="{ value: search, placeholder: '搜索用户名', mode: 'debounced', debounceMs: 350 }"
          :filters="subFilterConfigs"
          :applied-filters="appliedFilters"
          :loading="loading"
          query-button
          @update:search="onSearchUpdate"
          @query="() => { page = 1; load() }"
          @filter-change="onFilterChange"
          @remove-chip="onRemoveChip"
          @clear="resetFilters"
        />
      </div>

      <div class="bx-tablecard">
        <EmptyState
          v-if="loadError && !rows.length"
          :icon="AlertTriangle"
          title="订阅清单加载失败"
          description="网络或服务暂时不可用，稍后重试。"
        >
          <template #actions><el-button :loading="loading" @click="load">重试</el-button></template>
        </EmptyState>

        <DataTable
          v-else
          class="flush-table"
          :rows="rows"
          :columns="columns"
          :loading="loading"
          empty="没有符合条件的订阅记录"
          clickable
          row-key="id"
          :active-key="selected?.id ?? null"
          :pagination="{ total, page, pageSize: PAGE_SIZE }"
          @page-change="onPageChange"
          @row-click="pickRow"
        >
          <template #cell-username="{ row }">
            <span class="user-name">{{ row.username }}</span>
          </template>

          <template #cell-plan_name="{ row }">{{ row.plan_name }}</template>

          <template #cell-realm_name="{ row }">
            <span class="au-badge au-badge-muted">{{ row.realm_name || '未标注' }}</span>
          </template>

          <template #cell-period="{ row }">
            <span class="period">{{ fmtDay(row.start_date) }} → {{ fmtDay(row.end_date) }}</span>
          </template>

          <template #cell-days_left="{ row }">
            <span class="days" :class="`is-${daysTone(row)}`">{{ row.days_left }} 天</span>
          </template>

          <template #cell-status="{ row }">
            <span class="au-badge" :class="badgeClass(row)">{{ statusText(row) }}</span>
          </template>

          <template #cell-actions="{ row }">
            <el-button
              v-if="row.days_left > 0"
              size="small"
              text
              type="primary"
              @click.stop="openExtend(row)"
            >延长</el-button>
            <el-button v-else size="small" text type="primary" @click.stop="openGrant(row)">续订</el-button>
          </template>

          <template #empty>
            <EmptyState
              compact
              :icon="Crown"
              :title="hasFilter ? '没有符合条件的订阅记录' : '还没有订阅记录'"
              :description="hasFilter ? '换个条件，或清空筛选看全部。' : '用户购买套餐或被授予订阅后会出现在这里。'"
            >
              <template v-if="hasFilter" #actions>
                <el-button size="small" @click="resetFilters">清空筛选</el-button>
              </template>
            </EmptyState>
          </template>
        </DataTable>
      </div>
    </section>

    <!-- 右列：这一条会员的全貌与续期入口（J / K 切行；手机端 ≤900px 收成底部抽屉） -->
    <BxDeck
      :open="!!selected"
      title="会员详情"
      :status="selected ? statusText(selected) : ''"
      :status-class="selected && selected.days_left > 0 ? 'is-mint' : 'is-mute'"
      @close="selected = null"
    >
      <div v-if="!selected" class="bx-deck-empty">
        点左侧任意一行（或按 <kbd>J</kbd> / <kbd>K</kbd> 切行），这里显示这一条会员的档期与续期入口。
      </div>

      <template v-else>
        <div class="sub-hero">
          <div class="sub-hero-top">
            <span class="sub-plan">{{ selected.plan_name }}</span>
            <span class="au-badge" :class="badgeClass(selected)">{{ statusText(selected) }}</span>
          </div>
          <div class="sub-days">{{ selected.days_left > 0 ? `剩 ${selected.days_left} 天` : '已到期' }}</div>
          <div class="sub-period">{{ fmtDay(selected.start_date) }} → {{ fmtDay(selected.end_date) }}</div>
        </div>

        <div class="bx-kv">
          <div class="bx-kv-box">
            <div class="bx-kv-k">用户</div>
            <div class="bx-kv-v">{{ selected.username }}</div>
          </div>
          <div class="bx-kv-box">
            <div class="bx-kv-k">归属服</div>
            <div class="bx-kv-v">{{ selected.realm_name || scopeRealmName || '未标注' }}</div>
          </div>
          <div class="bx-kv-box">
            <div class="bx-kv-k">档期</div>
            <div class="bx-kv-v">{{ selected.start_date ? '已开始' : '待开始' }}</div>
          </div>
          <div class="bx-kv-box">
            <div class="bx-kv-k">会员状态</div>
            <div class="bx-kv-v">{{ selected.status || statusText(selected) }}</div>
          </div>
        </div>

        <div class="deck-acts">
          <button v-if="selected.days_left > 0" type="button" class="bx-btn bx-btn--primary" @click="openExtend(selected)">延长会员</button>
          <button v-else type="button" class="bx-btn bx-btn--primary" @click="openGrant(selected)">续订会员</button>
        </div>

        <div class="bx-deck-sub">这一条的口径</div>
        <div class="bx-mini-record">
          <b>{{ daysTone(selected) === 'warn' ? '7 天内到期' : daysTone(selected) === 'off' ? '已过期' : '档期正常' }}</b>
          <div>到期前会按「{{ reminders?.thresholds?.join(' / ') || '7 / 3 / 1' }} 天」自动发 Telegram 提醒续费。</div>
        </div>
      </template>
    </BxDeck>

    <el-dialog
      v-model="dialog.visible"
      :title="dialog.mode === 'extend' ? '延长会员' : '续订 / 授予会员'"
      width="min(440px, 92vw)"
    >
      <el-form label-position="top">
        <el-form-item label="用户">
          <span class="dialog-user">{{ dialog.row?.username }}</span>
        </el-form-item>
        <el-form-item v-if="dialog.mode === 'extend'" label="当前到期">
          <span class="dialog-user">
            {{ fmtDay(dialog.row?.end_date ?? null) }}
            <em class="muted">（剩余 {{ dialog.row?.days_left }} 天）</em>
          </span>
        </el-form-item>
        <el-form-item v-else label="套餐">
          <el-select v-model="dialog.planId" style="width: 100%" @change="onPlanChange">
            <el-option
              v-for="p in plans"
              :key="p.id"
              :label="`${p.name}（${p.duration_days} 天 / $${p.price}）`"
              :value="p.id"
            />
          </el-select>
        </el-form-item>
        <el-form-item label="天数">
          <el-input-number v-model="dialog.days" :min="1" :max="3650" style="width: 100%" />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="dialog.visible = false">取消</el-button>
        <el-button type="primary" :loading="saving" @click="submit">确认</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
/* ---------- 数字块兼作筛选按钮：外层 button 只负责交互，外观交给 StatTile ---------- */

.tile-btn {
  display: block;
  padding: 0;
  border: 0;
  background: none;
  font: inherit;
  color: inherit;
  text-align: left;
  cursor: pointer;
  border-radius: var(--au-r-lg);
}

.tile-btn :deep(.au-stat) { height: 100%; transition: border-color var(--au-fast) var(--au-ease), background var(--au-fast) var(--au-ease); }
/* 悬停：瓦片自己会抬 1px，这里只提描边 */
.tile-btn:hover :deep(.au-stat) { border-color: var(--au-border-strong); }
/* 选中：主色描边＋主色淡底（筛选态提示色，保留淡底不玻璃化，避免与悬停混同） */
.tile-btn.is-active :deep(.au-stat) { border-color: var(--au-primary-border); background: var(--au-primary-soft); }
.tile-btn:focus-visible { outline: 2px solid var(--au-border-focus); outline-offset: 2px; }

.flush-table :deep(.dt-cards) { padding: 12px 12px 8px; }

/* ---------- 右列面板 ---------- */
.sub-hero {
  margin-top: 12px;
  padding: 15px;
  border: 1px solid var(--bx-line);
  border-radius: 18px;
  background: var(--bx-card);
}
.sub-hero-top { display: flex; align-items: center; justify-content: space-between; gap: 10px; }
.sub-plan { font-size: var(--ax-fs-aux); font-weight: 800; color: var(--bx-text-1); }
.sub-days {
  margin-top: 8px;
  font-size: var(--ax-fs-h3);
  font-weight: 900;
  letter-spacing: -0.03em;
  font-variant-numeric: tabular-nums;
  color: var(--bx-text-1);
}
.sub-period { margin-top: 3px; font-size: var(--ax-fs-micro); color: var(--bx-text-3); font-variant-numeric: tabular-nums; }

/* ---------- 表格单元 ---------- */
.period { font-variant-numeric: tabular-nums; color: var(--au-text-2); }
.days { font-weight: 600; font-variant-numeric: tabular-nums; }
.days.is-ok { color: var(--au-text); }
.days.is-warn { color: var(--au-warning); }
.days.is-off { color: var(--au-text-4); }
.badge-warn { background: var(--au-warning-soft); color: var(--au-warning); border-color: var(--au-warning-border); }

/* ---------- 到期提醒 ---------- */
.reminder-body {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px 24px;
  flex-wrap: wrap;
}

.field-label { display: block; margin-bottom: 6px; font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); }
.reminder-input { display: flex; align-items: center; gap: 8px; }
.days-input { width: 140px; }
.field-hint { margin: 6px 0 0; font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); }

.reminder-stats { display: flex; gap: 8px 24px; flex-wrap: wrap; margin: 0; }
.reminder-stat { display: flex; flex-direction: column; gap: 2px; }
.reminder-stat dt { font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); }
.reminder-stat dd { margin: 0; font-size: var(--ax-fs-lead); font-weight: 700; font-variant-numeric: tabular-nums; color: var(--au-text); }

.reminder-recent { display: flex; align-items: center; gap: 6px 8px; flex-wrap: wrap; }
.rr-label { color: var(--au-text-3); }
.rr-kind { font-style: normal; color: var(--au-text-4); margin-left: 4px; }

.dialog-user { font-weight: 600; }
.dialog-user em { font-style: normal; font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); font-weight: 400; }

@media (max-width: 768px) {
  .reminder-stats { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); width: 100%; }
  .reminder-field, .reminder-input { width: 100%; }
  .days-input { flex: 1; width: auto; }
}
</style>
