<script setup lang="ts">
/**
 * 运营管理：经济总览 + 订单管理 + 人工补单
 *
 * v2.54（ax 口径）：PageHeader + StatTile 总览（待支付 > 0 才染警示、可点进带筛选的列表）+
 * flush SectionCard 订单表（筛选在左、查询在右，分页收进卡片底栏）；加载失败给可重试的错误态。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { formatServerTime } from '@/utils/serverTime'
import { ElMessage, ElMessageBox } from 'element-plus'
import { toAdminError } from '@/utils/errorMessage'
import { RefreshCw, Wallet, Clock3, UserPlus, AlertTriangle } from 'lucide-vue-next'
import { EmptyState, StatTile } from '@/components/ui'
import DataTable from '@/components/DataTable.vue'
import type { DataColumn } from '@/components/DataTable.vue'
import FilterBar from '@/components/FilterBar.vue'
import type { AppliedFilter, FilterConfig } from '@/components/FilterBar.vue'
import { useQueryFilter } from '@/composables/useQueryFilter'
import { useTableSelection } from '@/composables/useTableSelection'
import { useRowKeys } from '@/composables/useRowKeys'
import { runBulkOperation, bulkSummaryText, BULK_LIMIT } from '@/utils/runBulkOperation'
import type { RowKey } from '@/composables/useTableSelection'

/** 手机卡片：商品名为标题，金额/状态/用户/时间做键值行，订单号收进详情（太长会撑满一行） */
const columns: DataColumn[] = [
  { key: 'item_name', label: '商品', minWidth: 170, mobile: 'title' },
  { key: 'order_id', label: '订单号', width: 200, mobile: 'hide' },
  // 类型 / 支付方式收进右列详情：表格只留一眼要判断的列（2026-12-16 列密度收一档）
  { key: 'amount', label: '金额', width: 110 },
  { key: 'username', label: '用户', width: 110 },
  { key: 'status', label: '状态', width: 96 },
  { key: 'created_at', label: '创建时间', width: 150 },
  // 补单 / 关单 / 退款收进订单详情弹窗：行里只留一个入口（状态不同则可用动作不同）
  { key: 'actions', label: '操作', width: 100, fixed: 'right', align: 'right' },
]
import {
  fetchEconomyStats,
  fetchEconomyOrders,
  markOrderPaid,
  closeOrder,
  refundOrder,
  fetchRefundRecords,
  type EconomyStats,
  type OrderRow,
  type RefundRecord,
} from '@/api/economy'

const loading = ref(false)
const stats = ref<EconomyStats | null>(null)
const orders = ref<OrderRow[]>([])
const total = ref(0)
const page = ref(1)
const pageSize = 20
const statusFilter = ref('')
const kindFilter = ref('')
const search = ref('')
/** 订单主表加载失败（不是「没有订单」）：表格位置换成可重试的错误态 */
const loadError = ref('')
// 深链：仪表盘 KPI / 命令面板带筛选过来（Phase 5，如 /orders?status=pending）
// 回调里回到第一页：带着筛选翻到第 5 页是空页，深链不该把人送到空页上
useQueryFilter(statusFilter, 'status', () => { page.value = 1; load() })
useQueryFilter(kindFilter, 'kind', () => { page.value = 1; load() })
useQueryFilter(search, 'search', () => { page.value = 1; load() })

/**
 * 经济总览与筛选 / 翻页无关：单独拉，翻页、改筛选时不再重复请求统计接口。
 * 失败只隐藏总览，不影响订单主表。
 */
async function loadStats() {
  try {
    stats.value = await fetchEconomyStats()
  } catch {
    // 保留上一次的总览
  }
}

/** 请求序号：连续改筛选 / 翻页时只采纳最后一次请求，避免旧响应覆盖新结果 */
let loadSeq = 0
/** 最近一次实际查询用的关键字：防抖回调据此跳过重复查询（深链改 search 时 load 已经发过） */
let lastSearch = ''
/** lastSearch 的响应式镜像：FilterBar chips 只展示已提交的关键字，不拿草稿冒充 */
const appliedSearch = ref('')

async function load() {
  const seq = ++loadSeq
  loading.value = true
  loadError.value = ''
  lastSearch = search.value
  appliedSearch.value = search.value
  try {
    const o = await fetchEconomyOrders({
      status_filter: statusFilter.value || undefined,
      kind: kindFilter.value || undefined,
      search: search.value || undefined,
      limit: pageSize,
      offset: (page.value - 1) * pageSize,
    })
    if (seq !== loadSeq) return
    // 关单 / 退款后当前页可能被筛空：回到最后一页，而不是停在空页上显示「没有订单」
    if (!o.orders.length && o.total > 0 && page.value > 1) {
      page.value = Math.max(1, Math.ceil(o.total / pageSize))
      void load()
      return
    }
    orders.value = o.orders
    total.value = o.total
    // 面板跟列表同步：刷新/筛选后选中行不在了就清掉，不操作旧快照
    if (selectedOrder.value) selectedOrder.value = o.orders.find((x) => x.order_id === selectedOrder.value?.order_id) ?? null
  } catch (e: unknown) {
    if (seq !== loadSeq) return
    loadError.value = toAdminError(e, '加载失败')
    ElMessage.error(loadError.value)
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

/** 「刷新」：总览与订单一起重拉 */
function refreshAll() {
  loadStats()
  load()
}

/**
 * 行选择 + 批量标记已支付 / 批量退款（v2.58）
 * - 选择是纯前端状态，筛选提交时清空；翻页保留
 * - rowKey 是 order_id（string）
 */
const selection = useTableSelection()
/** 模板 v-model 用的可写代理：嵌套 ref 在模板里不会自动解包，直接绑 selection.selectedKeys 会传 Ref 对象 */
const selectedKeys = computed<RowKey[]>({
  get: () => selection.selectedKeys.value,
  set: (v) => { selection.selectedKeys.value = v },
})
const bulkBusy = ref(false)

function selectedOrders(): OrderRow[] {
  const ids = new Set(selection.selectedKeys.value as string[])
  return orders.value.filter((o) => ids.has(o.order_id))
}

/** 批量标记已支付：只对选中里的待支付订单执行 */
async function bulkMarkPaid() {
  if (bulkBusy.value) return
  const pendings = selectedOrders().filter((o) => o.status === 'pending')
  if (!pendings.length) {
    ElMessage.warning('所选项中没有待支付订单')
    return
  }
  if (pendings.length > BULK_LIMIT) {
    ElMessage.warning(`一次最多操作 ${BULK_LIMIT} 项`)
    return
  }
  try {
    await ElMessageBox.confirm(
      `确认将 ${pendings.length} 个待支付订单标记为已支付并履约？用于线下收款或回调丢失的补单。`,
      '批量人工补单',
      { type: 'warning', confirmButtonText: '确认补单', cancelButtonText: '取消' },
    )
  } catch {
    return
  }
  if (bulkBusy.value) return
  bulkBusy.value = true
  try {
    const summary = await runBulkOperation(pendings.map((o) => o.order_id), (id) => markOrderPaid(id))
    // 失败保留选中态可重试
    selection.selectedKeys.value = summary.failedKeys as RowKey[]
    ElMessage[summary.failed ? 'warning' : 'success'](bulkSummaryText(summary, '补单'))
    // 不调 afterAction：它会关掉订单详情弹窗；这里直接刷新三块数据
    load()
    loadStats()
    loadRecords()
  } finally {
    bulkBusy.value = false
  }
}

/** 批量退款对话框：独立于单条退款对话框（refundDialog），字段结构一致，现有单条逻辑不动 */
const batchRefundDialog = ref({
  visible: false,
  ids: [] as string[],
  reason: '',
  revoke: true,
  allowNegative: false,
  reverseRebate: true,
})

function openBatchRefund() {
  if (bulkBusy.value) return
  const ids = selectedOrders().filter((o) => o.status === 'paid').map((o) => o.order_id)
  if (!ids.length) {
    ElMessage.warning('所选项中没有已支付订单')
    return
  }
  if (ids.length > BULK_LIMIT) {
    ElMessage.warning(`一次最多操作 ${BULK_LIMIT} 项`)
    return
  }
  batchRefundDialog.value = {
    visible: true, ids, reason: '', revoke: true, allowNegative: false, reverseRebate: true,
  }
}

async function submitBatchRefund() {
  if (bulkBusy.value) return
  const d = batchRefundDialog.value
  if (!d.reason.trim()) {
    ElMessage.warning('请填写退款原因（对账与客服复盘都要用）')
    return
  }
  bulkBusy.value = true
  try {
    // 逐条执行退款，失败的不自动重试
    const summary = await runBulkOperation(
      d.ids,
      (id) => refundOrder(id, {
        reason: d.reason.trim(),
        revoke_entitlement: d.revoke,
        allow_negative: d.allowNegative,
        reverse_rebate: d.reverseRebate,
      }),
      { concurrency: 2 },
    )
    selection.selectedKeys.value = summary.failedKeys as RowKey[]
    ElMessage[summary.failed ? 'warning' : 'success'](bulkSummaryText(summary, '退款'))
    batchRefundDialog.value.visible = false
    load()
    loadStats()
    await loadRecords()
  } finally {
    bulkBusy.value = false
  }
}

/** 筛选变化 / 点「查询」：回到第一页再拉 */
function query() {
  selection.clear()
  page.value = 1
  load()
}

/**
 * 搜索框输入防抖：停手 350ms 自动查询（清空仍立即查询）。
 * FilterBar 以 debounceMs: 0 逐键同步 search，防抖只由这里负责，避免叠加等待。
 */
let searchTimer: ReturnType<typeof setTimeout> | undefined
watch(search, (value) => {
  clearTimeout(searchTimer)
  if (!value) {
    if (value !== lastSearch) query()
    return
  }
  searchTimer = setTimeout(() => {
    if (value !== lastSearch) query()
  }, 350)
})
onBeforeUnmount(() => clearTimeout(searchTimer))

const hasFilter = computed(() => !!(statusFilter.value || kindFilter.value || search.value))

function resetFilters() {
  selection.clear()
  statusFilter.value = ''
  kindFilter.value = ''
  search.value = ''
  query()
}

// ==================== 关单 / 退款（v2.9.0） ====================
// 以前订单只能「标记已支付」：线下多转一笔、点错套餐都没法处理，只能去改数据库。
// 现在：待支付 → 关闭（作废）；已支付 → 退款（默认回滚会员天数）。

/** 状态标签：四种状态的颜色与文案集中一处，表格与筛选共用 */
const STATUS_META: Record<string, { text: string; type: 'success' | 'warning' | 'info' | 'danger' }> = {
  paid: { text: '已支付', type: 'success' },
  pending: { text: '待支付', type: 'warning' },
  refunded: { text: '已退款', type: 'danger' },
  closed: { text: '已关闭', type: 'info' },
}

function statusText(status: string): string {
  return STATUS_META[status]?.text || status
}

function statusType(status: string) {
  return STATUS_META[status]?.type || 'info'
}

/** FilterBar 声明式筛选配置：与原手写 select 同字段、同选项；查询钮由 FilterBar 的 queryButton 出 */
const orderFilters = computed<FilterConfig[]>(() => [
  {
    key: 'kind',
    label: '类型',
    type: 'select',
    value: kindFilter.value,
    placeholder: '类型',
    options: [{ label: '订阅', value: 'subscription' }],
  },
  {
    key: 'status',
    label: '状态',
    type: 'select',
    value: statusFilter.value,
    placeholder: '状态',
    options: ['pending', 'paid', 'refunded', 'closed'].map((value) => ({
      label: STATUS_META[value].text,
      value,
    })),
  },
])

/** chips 只反映已提交条件：下拉即选即提交，关键字以 load() 的快照为准 */
const appliedFilters = computed<AppliedFilter[]>(() => {
  const items: AppliedFilter[] = []
  if (appliedSearch.value) {
    items.push({ key: 'search', label: '关键词', text: appliedSearch.value })
  }
  if (kindFilter.value) {
    items.push({ key: 'kind', label: '类型', text: '订阅' })
  }
  if (statusFilter.value) {
    items.push({ key: 'status', label: '状态', text: statusText(statusFilter.value) })
  }
  return items
})

function onFilterChange(key: string, value: string) {
  if (key === 'kind') kindFilter.value = value
  else if (key === 'status') statusFilter.value = value
  else return
  query()
}

function removeFilterChip(key: string) {
  if (key === 'search') {
    // 清空走 watch 的立即查询分支，这里只改值
    search.value = ''
    return
  }
  onFilterChange(key, '')
}

const records = ref<RefundRecord[]>([])

async function loadRecords() {
  try {
    records.value = (await fetchRefundRecords(8)).records
  } catch {
    // 记录区加载失败不该影响订单主表
  }
}

// ==================== 订单详情（右列常驻面板，2026-12-16） ====================
// 椭圆详情弹窗退场：点一行就在右侧面板里看全订单（订单号 / 用户 / 金额 / 支付方式 /
// 创建与支付时间）并就地处理。J / K 上下切行，Esc 取消选中，与用户页同一套手。
const selectedOrder = ref<OrderRow | null>(null)

/** 点行 / 按键选中：只切面板，不弹任何遮罩 */
function pickOrder(row: OrderRow) {
  selectedOrder.value = row
}

/** 选中这一笔的退款 / 关单记录（面板底部只显示与它相关的几条） */
const selectedOrderRecords = computed(() =>
  selectedOrder.value ? records.value.filter((r) => r.order_id === selectedOrder.value?.order_id) : [],
)

/** 状态胶囊的语气：待支付琥珀、已支付薄荷、退款珊瑚、关闭灰 */
function statusPill(status: string): string {
  if (status === 'pending') return 'is-butter'
  if (status === 'paid') return 'is-mint'
  if (status === 'refunded') return 'is-coral'
  return 'is-mute'
}

/** J / K 键盘切行：与用户页 / 工单页同款（打字时不抢键、弹层开着也不拦） */
useRowKeys({
  count: () => orders.value.length,
  currentIndex: () => orders.value.findIndex((o) => o.order_id === selectedOrder.value?.order_id),
  pick: (i) => {
    const row = orders.value[i]
    if (row) pickOrder(row)
  },
  cancel: () => {
    selectedOrder.value = null
  },
})

/** 动作后刷新订单与退款记录，并把面板里的订单换成最新快照 */
async function afterAction(orderId: string) {
  await Promise.all([load(), loadRecords(), loadStats()])
  const fresh = orders.value.find((o) => o.order_id === orderId)
  if (fresh) {
    selectedOrder.value = fresh
  } else {
    // 当前筛选下已不包含它（例如只看待支付时补了单）：取消选中并说明
    selectedOrder.value = null
    ElMessage.info('已完成，该订单不再符合当前筛选条件')
  }
}

async function handleClose(row: OrderRow) {
  try {
    await ElMessageBox.confirm(
      `订单 ${row.order_id} 将被作废；它还没有支付，用户不会收到通知。`,
      '关闭订单',
      {
        confirmButtonText: '关闭这个订单',
        cancelButtonText: '取消',
        type: 'warning',
        confirmButtonClass: 'el-button--danger',
      },
    )
  } catch {
    return
  }
  try {
    await closeOrder(row.order_id)
    ElMessage.success('订单已关闭')
    await afterAction(row.order_id)
  } catch (e: unknown) {
    ElMessage.error(toAdminError(e, '关单失败'))
  }
}

// 退款对话框：原因 + 两个开关。默认回滚权益（退款不退权益=白送），
// 余额不够时后端会拒绝并回报余额，管理员可以显式勾选「允许余额为负」再退。
const refundDialog = ref({
  visible: false,
  row: null as OrderRow | null,
  reason: '',
  revoke: true,
  allowNegative: false,
  reverseRebate: true,
})
const refundSaving = ref(false)

function openRefund(row: OrderRow) {
  refundDialog.value = {
    visible: true, row, reason: '', revoke: true, allowNegative: false, reverseRebate: true,
  }
}

async function submitRefund() {
  const row = refundDialog.value.row
  if (!row) return
  const d = refundDialog.value
  if (!d.reason.trim()) {
    ElMessage.warning('请填写退款原因（对账与客服复盘都要用）')
    return
  }
  refundSaving.value = true
  try {
    const res = await refundOrder(row.order_id, {
      reason: d.reason.trim(),
      revoke_entitlement: d.revoke,
      allow_negative: d.allowNegative,
      reverse_rebate: d.reverseRebate,
    })
    const bits: string[] = []
    if (res.rebate_reversed) bits.push(`撤回返利 $${res.rebate_reversed}`)
    if (res.rebate_reversal_failed) bits.push('返利未能撤回（邀请人余额不足，计提行已标记待处理）')
    if (res.revoked_days) bits.push(`回滚 ${res.revoked_days} 天`)
    if (res.cancelled) bits.push('该订阅已撤销')
    ElMessage.success(`退款完成${bits.length ? '：' + bits.join('、') : ''}`)
    refundDialog.value.visible = false
    await afterAction(row.order_id)
  } catch (e: unknown) {
    // 余额不足时后端给出可读原因，原样展示（引导勾选「允许余额为负」）
    ElMessage.error(toAdminError(e, '退款失败'))
  } finally {
    refundSaving.value = false
  }
}

async function handleMarkPaid(row: OrderRow) {
  try {
    await ElMessageBox.confirm(
      `确认将订单 ${row.order_id} 标记为已支付并履约？用于线下收款或回调丢失的补单。`,
      '人工补单',
      { confirmButtonText: '确认补单', cancelButtonText: '取消', type: 'warning' },
    )
  } catch {
    return
  }
  try {
    await markOrderPaid(row.order_id)
    ElMessage.success('补单成功，已发货')
    await afterAction(row.order_id)
  } catch (e: unknown) {
    ElMessage.error(toAdminError(e, '补单失败'))
  }
}

function fmtTime(iso?: string | null) {
  return formatServerTime(iso, true) || '—'
}

onMounted(() => {
  load()
  loadStats()
  loadRecords()
})
</script>

<template>
  <div class="bx-split bx-split--wide">
    <section class="bx-main" aria-label="全部订单">
      <div class="bx-pagehead">
        <div>
          <h1 class="bx-h1">商业与运营 · 订单</h1>
          <p class="bx-sub">
            共 {{ total }} 笔订单 · 充值 / 订阅订单、营收统计与人工补单
            <span class="bx-kbd-hint"><kbd>J</kbd><kbd>K</kbd> 切行 · 点行在右侧处理</span>
          </p>
        </div>
        <div class="bx-head-actions">
          <button type="button" class="bx-btn" :disabled="loading" @click="refreshAll">
            <RefreshCw />刷新
          </button>
          <button
            type="button"
            class="bx-btn bx-btn--primary"
            :disabled="!selection.selectedCount.value || bulkBusy"
            @click="openBatchRefund"
          >
            + 批量退款<template v-if="selection.selectedCount.value"> · {{ selection.selectedCount.value }}</template>
          </button>
        </div>
      </div>

      <!-- 经济总览：累计营收是主 KPI（暖黄油），待支付 > 0 才染警示 -->
      <section v-if="stats" class="au-stat-row" aria-label="经济总览">
        <StatTile label="累计营收" :value="stats.orders.revenue.toFixed(2)" suffix="$" :icon="Wallet" tone="accent" />
        <StatTile
          label="待支付订单"
          :value="stats.orders.pending"
          :icon="Clock3"
          :tone="stats.orders.pending > 0 ? 'warn' : 'plain'"
          :to="stats.orders.pending > 0 ? '/orders?status=pending' : undefined"
          :hint="stats.orders.pending > 0 ? '点开只看待支付' : '没有待处理的'"
        />
        <StatTile label="邀请总数" :value="stats.invitations" :icon="UserPlus" to="/invitations" />
      </section>

      <div class="bx-filterbar">
        <FilterBar
          :search="{
            value: search,
            placeholder: '搜索订单号 / 用户名',
            mode: 'debounced',
            debounceMs: 0,
          }"
          :filters="orderFilters"
          :applied-filters="appliedFilters"
          :query-button="true"
          :loading="loading"
          @update:search="search = $event"
          @filter-change="onFilterChange"
          @query="query"
          @remove-chip="removeFilterChip"
          @clear="resetFilters"
        />
      </div>

      <div class="bx-tablecard">
        <div v-if="selectedKeys.length" class="bx-bulkbar">
          <span>已选 {{ selectedKeys.length }} 笔</span>
          <button type="button" class="bx-btn" :disabled="bulkBusy" @click="bulkMarkPaid">批量标记已支付</button>
          <button type="button" class="bx-btn" :disabled="bulkBusy" @click="openBatchRefund">批量退款</button>
          <button type="button" class="bx-btn" style="margin-left: auto" @click="selection.clear()">取消选择</button>
        </div>

        <EmptyState
          v-if="loadError && !orders.length"
          :icon="AlertTriangle"
          title="订单加载失败"
          :description="loadError"
        >
          <template #actions><el-button :loading="loading" @click="load">重试</el-button></template>
        </EmptyState>

        <DataTable
          v-else
          :rows="orders"
          :columns="columns"
          :loading="loading"
          row-key="order_id"
          selectable
          v-model:selectedKeys="selectedKeys"
          clickable
          :active-key="selectedOrder?.order_id ?? null"
          empty="暂无订单"
          empty-description="用户充值或订阅后，订单会出现在这里。"
          :has-active-filters="hasFilter"
          :pagination="{ total, page, pageSize }"
          @page-change="(p: number) => { page = p; load() }"
          @row-click="pickOrder"
          @clear-filters="resetFilters"
        >
          <template #bulk-bar>
            <el-button type="success" plain size="small" :loading="bulkBusy" @click="bulkMarkPaid">批量标记已支付</el-button>
            <el-button type="danger" plain size="small" :loading="bulkBusy" @click="openBatchRefund">批量退款</el-button>
          </template>
          <template #cell-item_name="{ row }">{{ row.item_name }}</template>

          <template #cell-order_id="{ row }">
            <span class="mono">{{ row.order_id }}</span>
          </template>

          <template #cell-amount="{ row }">
            <span class="amount">$ {{ Number(row.amount).toFixed(2) }}</span>
          </template>

          <template #cell-username="{ row }">{{ row.username }}</template>

          <template #cell-status="{ row }">
            <el-tag :type="statusType(row.status)" size="small">{{ statusText(row.status) }}</el-tag>
          </template>

          <template #cell-created_at="{ row }">{{ fmtTime(row.created_at) }}</template>

          <template #cell-actions="{ row }">
            <el-button size="small" :type="row.status === 'pending' ? 'primary' : 'default'" plain @click.stop="pickOrder(row)">
              {{ row.status === 'pending' ? '处理' : '详情' }}
            </el-button>
          </template>
        </DataTable>
      </div>

      <!-- 退款 / 关单记录：订单表只有状态标签，说不清「为什么退的」 -->
      <section v-if="records.length" class="orders-records" aria-label="最近的退款与关单">
        <div class="orders-records-head">
          <span>最近的退款 / 关单</span>
          <em>原因会同时写进操作审计</em>
        </div>
        <ul class="records">
          <li v-for="r in records" :key="r.order_id + r.status" class="record">
            <span class="mono record-id">{{ r.order_id }}</span>
            <span class="au-badge" :class="r.status === 'refunded' ? 'au-badge-rose' : 'au-badge-muted'">
              {{ r.status === 'refunded' ? '已退款' : '已关闭' }}
            </span>
            <span class="record-user">{{ r.username }}</span>
            <span class="record-reason">{{ r.reason || '（未填原因）' }}</span>
            <span class="record-time">{{ fmtTime(r.at) }}</span>
          </li>
        </ul>
      </section>
    </section>

    <!-- 右列：订单详情与就地处理（补单 / 关单 / 退款都在这里发起） -->
    <aside class="bx-deck" aria-label="订单详情">
      <div class="bx-insp-head">
        <span class="deck-title">订单详情</span>
        <span v-if="selectedOrder" class="bx-pill is-indigo">{{ statusText(selectedOrder.status) }}</span>
      </div>

      <div v-if="!selectedOrder" class="bx-deck-empty">
        点左侧任意一行（或按 <kbd>J</kbd> / <kbd>K</kbd> 切行），这里显示订单全貌与可执行的动作。
      </div>

      <template v-else>
        <div class="od-card">
          <div class="od-top">
            <span class="od-amount">$ {{ Number(selectedOrder.amount).toFixed(2) }}</span>
            <span class="bx-pill" :class="statusPill(selectedOrder.status)">{{ statusText(selectedOrder.status) }}</span>
          </div>
          <div class="od-item">{{ selectedOrder.item_name }}</div>
          <div class="od-id mono">{{ selectedOrder.order_id }}</div>
        </div>

        <div class="bx-kv">
          <div class="bx-kv-box">
            <div class="bx-kv-k">用户</div>
            <div class="bx-kv-v">{{ selectedOrder.username }}</div>
          </div>
          <div class="bx-kv-box">
            <div class="bx-kv-k">支付方式</div>
            <div class="bx-kv-v">{{ selectedOrder.payment_method || '—' }}</div>
          </div>
          <div class="bx-kv-box">
            <div class="bx-kv-k">创建时间</div>
            <div class="bx-kv-v">{{ fmtTime(selectedOrder.created_at) }}</div>
          </div>
          <div class="bx-kv-box">
            <div class="bx-kv-k">支付时间</div>
            <div class="bx-kv-v">{{ selectedOrder.paid_at ? fmtTime(selectedOrder.paid_at) : '未支付' }}</div>
          </div>
        </div>

        <p class="deck-note">
          <template v-if="selectedOrder.status === 'pending'">
            补单用于线下收款或支付回调丢失（会按订单内容直接履约）；关闭则作废订单，用户不会收到通知。
          </template>
          <template v-else-if="selectedOrder.status === 'paid'">
            退款会按账本回滚权益（可逐项勾选），原因会写进操作审计与退款记录。
          </template>
          <template v-else>该订单已{{ statusText(selectedOrder.status) }}，无可执行的动作。</template>
        </p>

        <div v-if="selectedOrder.status === 'pending'" class="deck-acts">
          <button type="button" class="bx-btn bx-btn--primary" @click="handleMarkPaid(selectedOrder)">人工补单</button>
          <button type="button" class="bx-btn is-danger" @click="handleClose(selectedOrder)">关闭订单</button>
        </div>
        <div v-else-if="selectedOrder.status === 'paid'" class="deck-acts">
          <button type="button" class="bx-btn is-danger" @click="openRefund(selectedOrder)">退这笔款</button>
        </div>

        <div class="bx-deck-sub">这一笔的退款记录</div>
        <div v-if="!selectedOrderRecords.length" class="bx-mini-record">
          <b>没有退款 / 关单记录</b><div>正常完成的订单不会出现在这里</div>
        </div>
        <div v-for="r in selectedOrderRecords" :key="r.order_id + r.status" class="bx-mini-record">
          <b>{{ r.status === 'refunded' ? '已退款' : '已关闭' }}</b>
          <div>{{ r.reason || '（未填原因）' }} · {{ fmtTime(r.at) }}</div>
        </div>
      </template>
    </aside>

    <!-- 退款：默认回滚权益，余额不够时可显式允许扣成负数 -->
    <el-dialog v-model="refundDialog.visible" title="订单退款" width="min(480px, 92vw)">
      <el-form label-position="top">
        <el-form-item label="订单">
          <span class="dialog-order">
            <span class="mono">{{ refundDialog.row?.order_id }}</span>
            <em class="muted">（{{ refundDialog.row?.item_name }} · ${{ Number(refundDialog.row?.amount ?? 0).toFixed(2) }}）</em>
          </span>
        </el-form-item>
        <el-form-item label="退款原因（必填，写入审计）">
          <el-input v-model="refundDialog.reason" placeholder="例如：线下重复付款 / 用户申请退款" />
        </el-form-item>
        <el-form-item>
          <el-checkbox v-model="refundDialog.revoke">
            回滚权益（订阅回滚天数）
          </el-checkbox>
          <p class="opt-hint">
            取消勾选则只记账、不动权益——用于客服补偿这类“钱退了但东西留着”的场景。
          </p>
        </el-form-item>
        <el-form-item v-if="refundDialog.revoke">
          <el-checkbox v-model="refundDialog.reverseRebate">同时撤回邀请人返利</el-checkbox>
          <p class="opt-hint">
            返利是这笔订单产生的；只退买家不退返利，等于站点为一次退款付两遍钱。
          </p>
        </el-form-item>
        <el-form-item v-if="refundDialog.revoke">
          <el-checkbox v-model="refundDialog.allowNegative">用户余额不足时允许扣成负数</el-checkbox>
          <p class="opt-hint">
            不勾选时余额不够会被拒绝（并回报当前余额），避免悄悄把账户扣成负数。
          </p>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="refundDialog.visible = false">取消</el-button>
        <el-button type="danger" :loading="refundSaving" @click="submitRefund">退这笔款</el-button>
      </template>
    </el-dialog>

    <!-- 批量退款：字段与单条退款对话框一致（原因必填 + 三个开关），单条逻辑不动 -->
    <el-dialog v-model="batchRefundDialog.visible" :title="`批量退款（${batchRefundDialog.ids.length} 个订单）`" width="min(480px, 92vw)">
      <p class="muted" style="margin-bottom: 12px">将逐条执行退款，失败的不自动重试。</p>
      <el-form label-position="top">
        <el-form-item label="退款原因（必填，写入审计）">
          <el-input v-model="batchRefundDialog.reason" placeholder="例如：线下重复付款 / 用户申请退款" />
        </el-form-item>
        <el-form-item>
          <el-checkbox v-model="batchRefundDialog.revoke">
            回滚权益（订阅回滚天数）
          </el-checkbox>
          <p class="opt-hint">
            取消勾选则只记账、不动权益——用于客服补偿这类"钱退了但东西留着"的场景。
          </p>
        </el-form-item>
        <el-form-item>
          <el-checkbox v-model="batchRefundDialog.reverseRebate">同时撤回邀请人返利</el-checkbox>
          <p class="opt-hint">
            返利是这笔订单产生的；只退买家不退返利，等于站点为一次退款付两遍钱。
          </p>
        </el-form-item>
        <el-form-item>
          <el-checkbox v-model="batchRefundDialog.allowNegative">用户余额不足时允许扣成负数</el-checkbox>
          <p class="opt-hint">
            不勾选时余额不够会被拒绝（并回报当前余额），避免悄悄把账户扣成负数。
          </p>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button :disabled="bulkBusy" @click="batchRefundDialog.visible = false">取消</el-button>
        <el-button type="danger" :loading="bulkBusy" @click="submitBatchRefund">退这批款</el-button>
      </template>
    </el-dialog>

  </div>
</template>

<style scoped>
.mono { font-family: var(--font-mono); }

/* ---------- 退款 / 关单记录：贴边列表，发丝线分行 ---------- */
.orders-records {
  border: 1px solid var(--bx-line);
  border-radius: 22px;
  background: var(--bx-card);
  overflow: hidden;
}
.orders-records-head {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 13px 20px 11px;
  border-bottom: 1px solid var(--bx-line);
  font-size: var(--ax-fs-caption);
  font-weight: 750;
  color: var(--bx-text-1);
}
.orders-records-head em {
  color: var(--bx-text-3);
  font-size: var(--ax-fs-micro);
  font-style: normal;
  font-weight: 500;
}
.records { list-style: none; margin: 0; padding: 0; }
.record {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  padding: 10px 20px;
  font-size: var(--ax-fs-aux-sm);
  color: var(--bx-text-2);
}
.record + .record { border-top: 1px solid var(--bx-line-soft); }
.record-id { color: var(--bx-text-1); }
.record-user { color: var(--bx-text-3); }
.record-reason { flex: 1 1 160px; min-width: 120px; }
.record-time { font-variant-numeric: tabular-nums; color: var(--bx-text-3); }

/* ---------- 右侧订单面板 ---------- */

.od-card {
  margin-top: 12px;
  padding: 15px;
  border: 1px solid var(--bx-line);
  border-radius: 18px;
  background: var(--bx-card);
}
.od-top { display: flex; align-items: center; justify-content: space-between; gap: 10px; }
.od-amount {
  font-size: var(--ax-fs-h3);
  font-weight: 900;
  letter-spacing: -0.03em;
  font-variant-numeric: tabular-nums;
  color: var(--bx-text-1);
}
.od-item { margin-top: 8px; font-size: var(--ax-fs-aux); font-weight: 700; color: var(--bx-text-1); }
.od-id { margin-top: 2px; font-size: var(--ax-fs-micro); color: var(--bx-text-3); word-break: break-all; }



.deck-note {
  margin: 12px 0 0;
  padding: 10px 12px;
  border-radius: 12px;
  background: var(--bx-fill);
  font-size: var(--ax-fs-micro);
  line-height: 1.7;
  color: var(--bx-text-3);
}

/* 退款 / 批量退款对话框里的行内提示 */
.dialog-order { display: inline-flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.dialog-order em { font-style: normal; font-size: var(--ax-fs-aux-sm); }
.opt-hint { margin: 2px 0 0; font-size: var(--ax-fs-aux-sm); color: var(--bx-text-3); line-height: 1.5; }
.muted { color: var(--bx-text-3); }

/* flush 卡片里的手机卡片列表：DataTable 本身不留边距，这里补回左右内距 */
.bx-split :deep(.dt-cards) { padding: 12px 12px 8px; }

@media (max-width: 768px) {
  .record { padding: 10px 16px; }
}
</style>
