<script setup lang="ts">
/**
 * 用户管理
 *
 * v2.4.0 重构：
 * - 新增「用户 360°」详情抽屉（资料 / 会员 / 订单 / 邀请 / 观看）
 * - 授予会员、重置密码、发送消息改为正规对话框（原先靠输入序号）
 * - 行内操作收敛为「详情 + 更多」下拉，表格不再横向堆 6 个按钮
 *
 * v2.6.10：手机（≤640px）下表格列收窄并隐藏「注册时间」（详情抽屉里本来就有），
 * 否则 375px 宽的屏幕上列宽合计近 1000px，必须先横向拖很远才能看到操作列。
 */
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  Check, CircleCheck, CircleSlash, Crown, Download, Eye, EyeOff, Film, Gift,
  History, KeyRound, Mail, PlayCircle, RefreshCw,
  Server, ShieldCheck, Smartphone, UserX, Wallet,
} from 'lucide-vue-next'
import { EmptyState, StatTile } from '@/components/ui'
import { useBreakpoint } from '@/composables/useBreakpoint'
import {
  extendSubscription, fetchDevices, fetchOverview, fetchPlans, fetchUserDetail, fetchUsers,
  fetchUserGrants, grantSubscription, removeDevice, resetUserPassword, sendUserMessage, setDeviceBlocked,
  updateUser, type PlanRow,
} from '@/api/admin'
import { parseServerTime, formatServerTime, formatServerDate, formatLocalDate } from '@/utils/serverTime'
import type { AdminUserRow, DeviceRow, UserDetail, UserGrantCard, UserGrants } from '@/types'
import { useAuthStore } from '@/stores/auth'
import DataTable from '@/components/DataTable.vue'
import UserTotpPanel from '@/components/UserTotpPanel.vue'
import UserPasskeyPanel from '@/components/UserPasskeyPanel.vue'
import type { DataColumn } from '@/components/DataTable.vue'
import FilterBar from '@/components/FilterBar.vue'
import type { AppliedFilter, FilterConfig } from '@/components/FilterBar.vue'
import { useTableSelection } from '@/composables/useTableSelection'
import { runBulkOperation, bulkSummaryText, BULK_LIMIT } from '@/utils/runBulkOperation'
import type { RowKey } from '@/composables/useTableSelection'

const auth = useAuthStore()
/** 手机上详情抽屉铺满整屏（620px 抽屉在 390px 屏幕上会被裁掉） */
const { isPhone } = useBreakpoint()
const drawerSize = computed(() => (isPhone.value ? '100%' : '620px'))

/** 抽屉里的会员记录（抽屉在手机上接近全宽，也用卡片形态） */
const historyColumns: DataColumn[] = [
  { key: 'plan_name', label: '套餐', minWidth: 120, mobile: 'title' },
  { key: 'period', label: '有效期', minWidth: 180 },
  { key: 'days_left', label: '剩余', width: 80 },
  { key: 'status', label: '状态', width: 90 },
]

/** 对照 Jellyfin 的用户详情：把设备审查放进用户上下文，不必跳到全局风控页再搜索用户 */
const deviceColumns: DataColumn[] = [
  { key: 'name', label: '设备', minWidth: 150, mobile: 'title' },
  { key: 'client', label: '客户端', minWidth: 120 },
  { key: 'ip', label: 'IP', width: 130 },
  { key: 'last_seen_at', label: '最近活跃', width: 150 },
  { key: 'is_blocked', label: '状态', width: 90 },
  { key: 'actions', label: '操作', width: 150, fixed: 'right', align: 'right' },
]

const users = ref<AdminUserRow[]>([])
const total = ref(0)
const search = ref('')
/** 最近一次已提交查询用的关键字（FilterBar chips 只展示已提交条件，不拿草稿冒充） */
const appliedSearch = ref('')
const activeFilter = ref<string>('')
/** 用户类型筛选：空=全部，paid=付费（会员生效中），normal=普通（无会员） */
const typeFilter = ref<string>('')
/** 注册渠道枚举由后端下发（含「未记录」），前端不自己拼一份 */
const channelFilter = ref<string>('')
const channels = ref<Array<{ value: string; label: string }>>([])
const loading = ref(false)
/** 列表加载失败：表格空态换成可重试的错误提示，而不是「没有匹配的用户」 */
const loadError = ref(false)
const page = ref(0)
const PAGE_SIZE = 20

/** 是否有任何筛选条件（决定空态文案：没匹配 vs 还没有用户） */
const hasFilter = computed(() =>
  Boolean(search.value || activeFilter.value || channelFilter.value || typeFilter.value),
)

/**
 * 搜索框输入防抖：停手 350ms 自动查询（清空仍立即查询，同 FilterBar 口径）。
 * FilterBar 以 debounceMs: 0 逐键同步 search，防抖只由这里负责，避免叠加等待。
 */
let searchTimer: ReturnType<typeof setTimeout> | undefined
watch(search, () => {
  clearTimeout(searchTimer)
  if (!search.value) {
    applyFilter()
    return
  }
  searchTimer = setTimeout(applyFilter, 350)
})
onBeforeUnmount(() => clearTimeout(searchTimer))

/**
 * 行选择 + 批量禁用/启用（v2.58）
 * - 选择是纯前端状态，筛选提交时清空；翻页保留（后端分页、每页重新勾选成本高）
 * - 自己和超管（is_staff）不可勾选：批量操作不该动到自己或超管账号
 */
const selection = useTableSelection()
/**
 * 模板 v-model 用的可写代理：`selection.selectedKeys` 是对象里的嵌套 ref，
 * 模板不会自动解包（直接绑会把 Ref 对象传给子组件导致类型错乱），包一层 computed 最稳。
 */
const selectedKeys = computed<RowKey[]>({
  get: () => selection.selectedKeys.value,
  set: (v) => { selection.selectedKeys.value = v },
})
const bulkBusy = ref(false)

// ==================== 右列 360° 画像（定稿右侧常驻面板） ====================

/** 近 7 日活跃用户数（总览接口真实字段）：拿不到就不写，不编数 */
const activeUsers = ref<number | null>(null)
/** 当前在右列选中的用户（行点击），与「完整画像」抽屉互相独立 */
const selectedUser = ref<AdminUserRow | null>(null)
const inspDetail = ref<UserDetail | null>(null)
const inspDevices = ref<DeviceRow[]>([])
const inspLoading = ref(false)
let inspSeq = 0

async function loadActiveUsers() {
  try {
    activeUsers.value = (await fetchOverview()).users.active
  } catch {
    activeUsers.value = null
  }
}

/** 行内圆形勾选：与批量工具条同一份 selectedKeys，规则同 isRowSelectable */
function toggleRowSelection(row: AdminUserRow) {
  if (!isRowSelectable(row)) return
  const keys = selection.selectedKeys.value as number[]
  selection.selectedKeys.value = keys.includes(row.id)
    ? keys.filter((k) => k !== row.id)
    : [...keys, row.id]
}

/** 点一行 → 右侧画像（资料 + 设备）；失败保留行本身，只有副信息走占位 */
async function selectUser(u: AdminUserRow) {
  selectedUser.value = u
  const seq = ++inspSeq
  inspLoading.value = true
  inspDetail.value = null
  inspDevices.value = []
  try {
    const [detailRes, deviceRes] = await Promise.all([
      fetchUserDetail(u.id),
      fetchDevices({ user_id: u.id, limit: 100 }),
    ])
    if (seq !== inspSeq) return
    inspDetail.value = detailRes ?? null
    inspDevices.value = deviceRes?.devices ?? []
  } catch {
    if (seq === inspSeq) {
      inspDetail.value = null
      inspDevices.value = []
    }
  } finally {
    if (seq === inspSeq) inspLoading.value = false
  }
}

// ==================== 命令面板直达：?user=<id> 打开该用户的 360° 画像 ====================

/**
 * ⌘K 里搜到一个用户后选中：落到本页并带 `?user=<id>`，右列直接切换到他的画像。
 * 不在当前页时用用户详情合成一行（比再打一次列表接口省一次往返），
 * 详情拿不到就什么都不改（拦截器已经提示），不把「失败」渲染成「无此用户」。
 */
const route = useRoute()
let focusSeq = 0

async function focusUserFromQuery() {
  const raw = route.query.user
  const id = Number(Array.isArray(raw) ? raw[0] : raw)
  if (!id || Number.isNaN(id)) return
  const seq = ++focusSeq
  const row = users.value.find((u) => u.id === id)
  if (row) {
    void selectUser(row)
    return
  }
  try {
    const d = await fetchUserDetail(id)
    if (seq !== focusSeq) return
    const p = d.profile
    const synth: AdminUserRow = {
      id: p.id,
      username: p.username,
      email: p.email,
      is_active: p.is_active,
      is_staff: p.is_staff,
      has_subscription: Boolean(d.subscription?.active),
      subscription_id: d.subscription?.active?.id ?? null,
      subscription_end: d.subscription?.active?.end_date ?? null,
      last_login_at: p.last_login_at,
      register_channel: '',
      register_channel_label: '',
      created_at: p.created_at ?? '',
      user_type: d.subscription?.active ? 'paid' : 'normal',
      tg_bound: false,
      parent_user_id: null,
      parent_username: null,
    }
    void selectUser(synth)
  } catch {
    /* 拦截器已提示；保留原选中 */
  }
}

watch(() => route.query.user, () => { void focusUserFromQuery() }, { immediate: true })

// ==================== J / K 键盘流（v3 · 2026-12-15） ====================
//
// 与工单 / 求片同一套手：J 下一行、K 上一行，选中即刷新右列 360° 画像；
// 指针在输入框里打字时不抢键；开着的弹框（确认 / 软盘）也不拦。
// Esc 只用来关「完整画像」抽屉（右列是常驻的，不清空）。

/** 当前高亮的行下标（-1 = 还没用键盘选过） */
const activeIdx = ref(-1)

function pickUser(row: AdminUserRow, index: number) {
  activeIdx.value = index
  void selectUser(row)
}

function isTypingTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el || !el.tagName) return false
  return el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable
}

function moveUser(step: number) {
  const total = users.value.length
  if (!total) return
  const next = activeIdx.value < 0
    ? (step > 0 ? 0 : total - 1)
    : (activeIdx.value + step + total) % total
  const row = users.value[next]
  if (!row) return
  pickUser(row, next)
  // 键盘选中后把那一行滚进视区（翻页 / 长列表都跟得上）
  requestAnimationFrame(() => {
    document.querySelector<HTMLElement>(`.bx-trow[data-row-idx="${next}"]`)
      ?.scrollIntoView({ block: 'nearest' })
  })
}

function onRowKey(e: KeyboardEvent) {
  if (e.metaKey || e.ctrlKey || e.altKey) return
  if (isTypingTarget(e.target)) return
  if (document.querySelector('.el-overlay-message-box, .el-message-box, .el-dialog')) return
  const k = e.key.toLowerCase()
  if (k === 'j') {
    e.preventDefault()
    moveUser(1)
  } else if (k === 'k') {
    e.preventDefault()
    moveUser(-1)
  } else if (e.key === 'Escape' && detailVisible.value) {
    detailVisible.value = false
  }
}

// ==================== 深链 ?search=<关键词>（v3） ====================
//
// 总览「放映监视卡」里点「查看用户 360°」时，按改名 / 查不到 id 就带用户名过来，
// 这里把它当搜索条件预填并查一次（与手打搜索同口径，不另造接口）。

let queryApplied = false

function syncSearchFromQuery() {
  const raw = route.query.search
  const q = (Array.isArray(raw) ? raw[0] : raw) ?? ''
  const text = String(q).trim()
  if (!text) return
  if (text === search.value && text === appliedSearch.value) return
  search.value = text
  appliedSearch.value = text
  page.value = 0
}

watch(() => route.query.search, () => {
  if (!queryApplied) return
  syncSearchFromQuery()
  void load()
})

/** 画像里的会员一句话：有生效订阅说套餐与剩余天数，否则直说没有 */
const inspPlanText = computed(() => {
  const active = inspDetail.value?.subscription?.active
  if (active) return `${active.plan_name} · 剩 ${active.days_left} 天`
  if (selectedUser.value?.has_subscription) return '会员生效中'
  return '无会员'
})

/** 最近关联记录：设备按 last_seen_at 取最近一台（拿不到时间就按原顺序） */
const latestDevice = computed<DeviceRow | null>(() => {
  let best: DeviceRow | null = null
  for (const d of inspDevices.value) {
    if (!best) { best = d; continue }
    const a = d.last_seen_at ? parseServerTime(d.last_seen_at).getTime() : Number.NEGATIVE_INFINITY
    const b = best.last_seen_at ? parseServerTime(best.last_seen_at).getTime() : Number.NEGATIVE_INFINITY
    if (a > b) best = d
  }
  return best
})

const pageCount = computed(() => Math.max(1, Math.ceil(total.value / PAGE_SIZE)))

function gotoPage(p: number) {
  page.value = Math.min(Math.max(0, p), pageCount.value - 1)
  void load()
}

/** 相对时间（列表与画像共用）：刚刚 / x 分钟前 / x 小时前 / 昨天 / M月D日 */
function relAgo(raw: string | null): string {
  if (!raw) return '—'
  const d = parseServerTime(raw)
  if (Number.isNaN(d.getTime())) return '—'
  const mins = Math.floor((Date.now() - d.getTime()) / 60000)
  if (mins < 1) return '刚刚'
  if (mins < 60) return `${mins} 分钟前`
  const hours = Math.floor(mins / 60)
  if (hours < 24) return `${hours} 小时前`
  const daysAgo = Math.floor(hours / 24)
  if (daysAgo === 1) return '昨天'
  if (daysAgo < 7) return `${daysAgo} 天前`
  return `${d.getMonth() + 1}月${d.getDate()}日`
}

/** 行可勾选规则：排除自己和超管 */
function isRowSelectable(row: AdminUserRow): boolean {
  return row.id !== auth.admin?.id && !row.is_staff
}

async function bulkToggleActive(enable: boolean) {
  const keys = selection.selectedKeys.value as number[]
  if (!keys.length) return
  if (keys.length > BULK_LIMIT) {
    ElMessage.warning(`一次最多操作 ${BULK_LIMIT} 项`)
    return
  }
  const action = enable ? '启用' : '禁用'
  try {
    await ElMessageBox.confirm(
      `确定要${action}选中的 ${keys.length} 个用户吗？`,
      `批量${action}`,
      { type: 'warning', confirmButtonText: `确认${action}`, cancelButtonText: '取消' },
    )
  } catch {
    return
  }
  bulkBusy.value = true
  try {
    const summary = await runBulkOperation(keys, (id) => updateUser(id, { is_active: enable }))
    // 失败项保留选中态，方便直接重试；成功项已在 load() 后刷新，无需保留
    selection.selectedKeys.value = summary.failedKeys as RowKey[]
    ElMessage[summary.failed ? 'warning' : 'success'](bulkSummaryText(summary, action))
    await load()
  } finally {
    bulkBusy.value = false
  }
}

function applyFilter() {
  // 筛选提交清空选择：老选择对应的行可能已不在结果里
  selection.clear()
  appliedSearch.value = search.value
  page.value = 0
  load()
}

function resetFilters() {
  selection.clear()
  search.value = ''
  activeFilter.value = ''
  channelFilter.value = ''
  typeFilter.value = ''
  applyFilter()
}

/** FilterBar 声明式筛选配置：三个下拉与原手写 select 同字段、同选项、同清空口径 */
const userFilters = computed<FilterConfig[]>(() => [
  {
    key: 'active',
    label: '账号状态',
    type: 'select',
    value: activeFilter.value,
    placeholder: '账号状态',
    options: [
      { label: '正常', value: 'true' },
      { label: '已禁用', value: 'false' },
    ],
  },
  {
    key: 'channel',
    label: '注册来源',
    type: 'select',
    value: channelFilter.value,
    placeholder: '注册来源',
    options: channels.value.map((c) => ({ label: c.label, value: c.value })),
  },
  {
    key: 'type',
    label: '用户类型',
    type: 'select',
    value: typeFilter.value,
    placeholder: '用户类型',
    options: [
      { label: '付费（会员生效中）', value: 'paid' },
      { label: '普通（无会员）', value: 'normal' },
    ],
  },
])

/** chips 只反映已提交条件：下拉即选即提交，关键字以 applyFilter 的快照为准 */
const appliedFilters = computed<AppliedFilter[]>(() => {
  const items: AppliedFilter[] = []
  if (appliedSearch.value) {
    items.push({ key: 'search', label: '关键词', text: appliedSearch.value })
  }
  if (activeFilter.value) {
    items.push({
      key: 'active',
      label: '账号状态',
      text: activeFilter.value === 'true' ? '正常' : '已禁用',
    })
  }
  if (channelFilter.value) {
    const ch = channels.value.find((c) => c.value === channelFilter.value)
    items.push({ key: 'channel', label: '注册来源', text: ch?.label ?? channelFilter.value })
  }
  if (typeFilter.value) {
    items.push({
      key: 'type',
      label: '用户类型',
      text: typeFilter.value === 'paid' ? '付费（会员生效中）' : '普通（无会员）',
    })
  }
  return items
})

function onFilterChange(key: string, value: string) {
  if (key === 'active') activeFilter.value = value
  else if (key === 'channel') channelFilter.value = value
  else if (key === 'type') typeFilter.value = value
  else return
  applyFilter()
}

function removeFilterChip(key: string) {
  if (key === 'search') {
    // 清空走 watch 的立即查询分支，这里只改值
    search.value = ''
    return
  }
  onFilterChange(key, '')
}

/** 请求序号：筛选连续变化时只采纳最后一次请求的结果，避免旧响应覆盖新筛选 */
let loadSeq = 0

async function load() {
  const seq = ++loadSeq
  loading.value = true
  loadError.value = false
  try {
    const params: Record<string, unknown> = { limit: PAGE_SIZE, offset: page.value * PAGE_SIZE }
    if (search.value) params.search = search.value
    if (activeFilter.value !== '') params.active = activeFilter.value === 'true'
    if (channelFilter.value) params.channel = channelFilter.value
    if (typeFilter.value) params.user_type = typeFilter.value
    const res = await fetchUsers(params)
    if (seq !== loadSeq) return
    // 操作后（禁用等）当前页可能被筛空：回退到最后一页而不是显示「没有匹配」
    if (!res.users.length && res.total > 0 && page.value > 0) {
      page.value = Math.max(0, Math.ceil(res.total / PAGE_SIZE) - 1)
      void load()
      return
    }
    users.value = res.users
    total.value = res.total
    if (res.channels?.length) channels.value = res.channels
    // 右列选中的用户跟着刷新后的行走：还能在本页找到就换成新对象，翻页找不到就保持原样
    const fresh = selectedUser.value
      ? res.users.find((u) => u.id === selectedUser.value?.id)
      : undefined
    if (fresh) selectedUser.value = fresh
  } catch {
    if (seq !== loadSeq) return
    /* 拦截器已提示；保留上一页数据，空态换成可重试的错误提示 */
    loadError.value = true
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

onMounted(async () => {
  // 深链关键词先落到筛选状态，首次加载只跑一次
  syncSearchFromQuery()
  queryApplied = true
  window.addEventListener('keydown', onRowKey)
  await Promise.all([load(), loadPlans(), loadActiveUsers()])
})

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onRowKey)
})

function fmtDate(s: string | null): string {
  if (!s) return '—'
  return formatServerTime(s) || '—'
}

function fmtDay(s: string | null): string {
  return formatServerDate(s) || '—'
}

// ==================== 套餐 ====================

const plans = ref<PlanRow[]>([])

async function loadPlans() {
  try {
    plans.value = (await fetchPlans()).plans
  } catch {
    plans.value = []
  }
}

// ==================== 360° 详情 ====================

const detailVisible = ref(false)
const detailLoading = ref(false)
const detail = ref<UserDetail | null>(null)
const userDevices = ref<DeviceRow[]>([])
const deviceLoading = ref(false)
const detailTab = ref('overview')
const detailUser = ref<AdminUserRow | null>(null)
// 授权资源卡片（Phase 4）：与详情同一次交互取回，但**单独兜底**——
// 它挂了不能连累 360° 详情（面板与后端分开部署时可能短暂 404）
const grants = ref<UserGrants | null>(null)
const grantsLoading = ref(false)

async function openDetail(u: AdminUserRow, tab = 'overview') {
  detailUser.value = u
  detailTab.value = tab
  detail.value = null
  grants.value = null
  detailVisible.value = true
  detailLoading.value = true
  try {
    const [userDetail, deviceResult] = await Promise.all([
      fetchUserDetail(u.id),
      fetchDevices({ user_id: u.id, limit: 100 }),
    ])
    detail.value = userDetail
    userDevices.value = deviceResult.devices
  } catch {
    // 错误提示由 HTTP 拦截器统一弹出，这里只需收尾
  } finally {
    detailLoading.value = false
  }
  grantsLoading.value = true
  fetchUserGrants(u.id)
    .then((res) => { grants.value = res })
    .catch(() => { grants.value = null })
    .finally(() => { grantsLoading.value = false })
}

/** 详情里的快捷操作后刷新两侧数据 */
async function refreshDetail() {
  if (detailUser.value) await openDetail(detailUser.value)
}

function fmtDeviceDate(value: string | null): string {
  return formatServerTime(value) || '—'
}

async function toggleUserDevice(device: DeviceRow) {
  const action = device.is_blocked ? '解封' : '封禁'
  try {
    await ElMessageBox.confirm(
      device.is_blocked
        ? `确认解封 ${device.username} 的设备「${device.name || device.device_id}」？`
        : `封禁后该设备已签发的令牌会被吊销，且无法再次登录。确认封禁 ${device.username} 的设备「${device.name || device.device_id}」？`,
      `${action}设备`,
      { type: 'warning' },
    )
  } catch {
    return
  }
  deviceLoading.value = true
  try {
    const nextBlocked = !device.is_blocked
    const res = await setDeviceBlocked(device.user_id, device.device_id, nextBlocked)
    ElMessage.success(res.message)
    userDevices.value = (await fetchDevices({ user_id: device.user_id, limit: 100 })).devices
  } catch {
    // 拦截器已提示
  } finally {
    deviceLoading.value = false
  }
}

async function removeUserDevice(device: DeviceRow) {
  try {
    await ElMessageBox.confirm(
      `移除「${device.name || device.device_id}」后客户端需要重新登录，确定吗？`,
      '移除设备',
      { type: 'warning' },
    )
  } catch {
    return // 取消
  }
  deviceLoading.value = true
  try {
    const res = await removeDevice(device.user_id, device.device_id)
    ElMessage.success(res.message)
    userDevices.value = (await fetchDevices({ user_id: device.user_id, limit: 100 })).devices
  } catch {
    // 拦截器已提示
  } finally {
    deviceLoading.value = false
  }
}

// ==================== 授予 / 延长会员 ====================

const subDialog = reactive({
  visible: false,
  mode: 'grant' as 'grant' | 'extend',
  user: null as AdminUserRow | null,
  planId: undefined as number | undefined,
  days: 30,
})

const grantPreview = computed(() => {
  const u = subDialog.user
  if (!u) return ''
  const base = u.has_subscription && u.subscription_end ? parseServerTime(u.subscription_end) : new Date()
  const from = base.getTime() > Date.now() ? base : new Date()
  const end = new Date(from.getTime() + subDialog.days * 86400000)
  return `${formatLocalDate(from)} → ${formatLocalDate(end)}`
})

function openGrant(u: AdminUserRow) {
  subDialog.mode = 'grant'
  subDialog.user = u
  subDialog.planId = plans.value[0]?.id
  subDialog.days = plans.value[0]?.duration_days ?? 30
  subDialog.visible = true
}

function openExtend(u: AdminUserRow) {
  subDialog.mode = 'extend'
  subDialog.user = u
  subDialog.days = 30
  subDialog.visible = true
}

function onPlanChange(id: number | undefined) {
  const plan = plans.value.find((p) => p.id === id)
  if (plan) subDialog.days = plan.duration_days
}

const subSaving = ref(false)

async function submitSub() {
  const u = subDialog.user
  if (!u) return
  subSaving.value = true
  try {
    if (subDialog.mode === 'grant') {
      if (!subDialog.planId) {
        ElMessage.warning('请选择套餐')
        return
      }
      await grantSubscription(u.id, { plan_id: subDialog.planId, duration_days: subDialog.days })
      ElMessage.success('会员已授予并通知用户')
    } else {
      if (!u.subscription_id) return
      await extendSubscription(u.subscription_id, subDialog.days)
      ElMessage.success('会员已延长并通知用户')
    }
    subDialog.visible = false
    await load()
    if (detailVisible.value) await refreshDetail()
  } catch {
    // 拦截器已提示
  } finally {
    subSaving.value = false
  }
}

// ==================== 其他操作 ====================

async function toggleActive(u: AdminUserRow) {
  const action = u.is_active ? '禁用' : '启用'
  try {
    await ElMessageBox.confirm(`确定要${action}用户「${u.username}」吗？`, '确认', { type: 'warning' })
  } catch {
    return // 取消
  }
  try {
    await updateUser(u.id, { is_active: !u.is_active })
    ElMessage.success(`已${action}`)
    load()
  } catch {
    // 拦截器已提示
  }
}

async function toggleStaff(u: AdminUserRow) {
  if (u.id === auth.admin?.id) {
    ElMessage.warning('不能修改自己的权限')
    return
  }
  const action = u.is_staff ? '移除管理员' : '设为管理员'
  try {
    await ElMessageBox.confirm(`确定要${action}「${u.username}」吗？`, '确认', { type: 'warning' })
  } catch {
    return // 取消
  }
  try {
    await updateUser(u.id, { is_staff: !u.is_staff })
    ElMessage.success('已更新')
    load()
  } catch {
    // 拦截器已提示
  }
}

const pwdDialog = reactive({ visible: false, user: null as AdminUserRow | null, value: '' })
const pwdSaving = ref(false)

function openPwd(u: AdminUserRow) {
  pwdDialog.user = u
  pwdDialog.value = ''
  pwdDialog.visible = true
}

async function submitPwd() {
  const u = pwdDialog.user
  if (!u) return
  if (pwdDialog.value.length < 6) {
    ElMessage.warning('密码长度需为 6-64 位')
    return
  }
  pwdSaving.value = true
  try {
    await resetUserPassword(u.id, pwdDialog.value)
    ElMessage.success('密码已重置')
    pwdDialog.visible = false
  } catch {
    // 拦截器已提示
  } finally {
    pwdSaving.value = false
  }
}

const msgDialog = reactive({ visible: false, user: null as AdminUserRow | null, title: '', content: '' })
const msgSaving = ref(false)

function openMsg(u: AdminUserRow) {
  msgDialog.user = u
  msgDialog.title = '管理员消息'
  msgDialog.content = ''
  msgDialog.visible = true
}

async function submitMsg() {
  const u = msgDialog.user
  if (!u || !msgDialog.content.trim()) {
    ElMessage.warning('请输入消息内容')
    return
  }
  msgSaving.value = true
  try {
    await sendUserMessage(u.id, { title: msgDialog.title || '管理员消息', content: msgDialog.content })
    ElMessage.success('消息已发送')
    msgDialog.visible = false
  } catch {
    // 拦截器已提示
  } finally {
    msgSaving.value = false
  }
}

// ==================== 授权资源卡片（Phase 4） ====================

/** 卡片状态点：生效 / 即将到期 / 未授权（颜色只在点上，卡片本体不染色） */
const BADGE_BY_STATE: Record<string, string> = { ok: 'au-badge-green', warn: 'au-badge-amber', off: 'au-badge-muted' }
function grantState(card: UserGrantCard): { cls: string; text: string } {
  if (card.state === 'warn') return { cls: 'warn', text: `${card.subscription?.days_left ?? 0} 天后到期` }
  if (card.state === 'ok') return { cls: 'ok', text: card.grant_label }
  return { cls: 'off', text: card.grant_label }
}

/** 授权来源的一句话：管理员不展开卡片也能知道「凭什么能看」 */
function grantReason(card: UserGrantCard): string {
  const sub = card.subscription
  if (card.grant === 'subscription') {
    return `${sub?.plan_name || '会员'} · ${fmtDay(sub?.end_date ?? null)} 到期`
  }
  if (card.grant === 'expired') {
    if (sub?.cancelled) return `${sub.plan_name || '会员'} 已退款取消`
    return `${sub?.plan_name || '会员'} 已于 ${fmtDay(sub?.end_date ?? null)} 到期`
  }
  return '未开通会员，播放会被付费墙拦下'
}

/** 资源数字：条目数常在十万级，给个千分位比堆 6 位数字好读；null 显示「—」而不是 0 */
function fmtCount(n: number | null | undefined): string {
  if (n === null || n === undefined) return '—'
  return n.toLocaleString('zh-CN')
}

</script>

<template>
  <div class="bx-split bx-split--wide">
    <section class="bx-main" aria-label="全部用户">
      <div class="bx-pagehead">
        <div>
          <h1 class="bx-h1">用户与风控 · 全部用户</h1>
          <p class="bx-sub">
            共 {{ total }} 位用户<template v-if="activeUsers != null"> · {{ activeUsers }} 位近 7 日活跃</template> · 点任意行在右侧查看 360° 画像
            <span class="bx-kbd-hint"><kbd>J</kbd><kbd>K</kbd> 切行 · <kbd>Esc</kbd> 关完整画像</span>
          </p>
        </div>
        <div class="bx-head-actions">
          <button type="button" class="bx-btn" :disabled="loading" @click="load">
            <RefreshCw />刷新
          </button>
          <button
            type="button"
            class="bx-btn bx-btn--primary"
            :disabled="!selection.selectedCount.value || bulkBusy"
            @click="bulkToggleActive(false)"
          >
            + 批量操作<template v-if="selection.selectedCount.value"> · {{ selection.selectedCount.value }}</template>
          </button>
        </div>
      </div>

      <!-- 筛选一律走共享 FilterBar（统一标准第 4 条），外面套一层 Bento 卡片 -->
      <div class="bx-filterbar">
        <FilterBar
          :search="{
            value: search,
            placeholder: '搜索用户名 / 邮箱',
            mode: 'debounced',
            debounceMs: 0,
          }"
          :filters="userFilters"
          :applied-filters="appliedFilters"
          :loading="loading"
          @update:search="search = $event"
          @filter-change="onFilterChange"
          @remove-chip="removeFilterChip"
          @clear="resetFilters"
        />
      </div>

      <div class="bx-tablecard">
        <div v-if="selectedKeys.length" class="bx-bulkbar">
          <span>已选 {{ selectedKeys.length }} 位</span>
          <button type="button" class="bx-btn" :disabled="bulkBusy" @click="bulkToggleActive(false)">批量禁用</button>
          <button type="button" class="bx-btn" :disabled="bulkBusy" @click="bulkToggleActive(true)">批量启用</button>
          <button type="button" class="bx-btn" style="margin-left: auto" @click="selection.clear()">取消选择</button>
        </div>

        <div class="bx-thead">
          <div></div>
          <div>用户</div>
          <div>TG</div>
          <div>会员等级</div>
          <div>来源</div>
          <div>最近登录</div>
          <div style="text-align: right">操作</div>
        </div>

        <div v-if="loading && !users.length" class="bx-empty">用户加载中…</div>
        <div v-else-if="loadError" class="bx-empty">
          用户列表读取失败，可能是网络或后端暂时不可用。
          <button type="button" class="bx-btn" style="margin-left: 8px" @click="load">重试</button>
        </div>
        <div v-else-if="!users.length" class="bx-empty">
          {{ hasFilter ? '没有匹配的用户' : '用户注册后会出现在这里' }}
        </div>

        <div class="bx-rows">
          <div
            v-for="(row, index) in users"
            :key="row.id"
            class="bx-trow"
            :class="{ 'is-selected': selectedUser?.id === row.id }"
            :data-row-idx="index"
            @click="pickUser(row, index)"
          >
            <button
              type="button"
              class="bx-chk"
              :class="{ on: selectedKeys.includes(row.id) }"
              :disabled="!isRowSelectable(row)"
              :aria-label="`选择 ${row.username}`"
              @click.stop="toggleRowSelection(row)"
            >
              <Check v-if="selectedKeys.includes(row.id)" />
            </button>
            <div style="min-width: 0">
              <div class="bx-u-name">
                {{ row.username }}
                <span class="bx-pill" :class="row.is_active ? 'is-mint' : 'is-coral'">
                  {{ row.is_active ? '正常' : '已禁用' }}
                </span>
                <span v-if="row.is_staff" class="bx-pill is-butter">管理员</span>
                <span v-if="row.parent_username" class="bx-pill is-indigo">子账号</span>
              </div>
              <div class="bx-u-mail">{{ row.email || '未绑定邮箱' }}</div>
            </div>
            <div class="bx-cell-tg">
              <span class="bx-pill" :class="row.tg_bound ? 'is-indigo' : 'is-mute'">
                {{ row.tg_bound ? '已绑' : '未绑' }}
              </span>
            </div>
            <div>
              <span v-if="row.has_subscription" class="bx-pill is-mint">VIP</span>
              <span v-else class="bx-pill is-mute">{{ row.user_type === 'paid' ? '付费' : '无会员' }}</span>
              <div v-if="row.subscription_end" class="bx-u-mail">至 {{ fmtDay(row.subscription_end) }}</div>
            </div>
            <div class="bx-cell-source">{{ row.register_channel_label || '未记录' }}</div>
            <div class="bx-cell-login bx-num">{{ relAgo(row.last_login_at) }}</div>
            <div class="bx-cell-act bx-cell-right" @click.stop="openDetail(row, 'overview')">详情 →</div>
          </div>
        </div>
        <div class="bx-tablefoot">
          <span>共 {{ total }} 位 · 每页 {{ PAGE_SIZE }} 位</span>
          <div class="bx-pager">
            <button type="button" :disabled="page <= 0 || loading" @click="gotoPage(page - 1)">上一页</button>
            <span>第 {{ page + 1 }} / {{ pageCount }} 页</span>
            <button type="button" :disabled="page >= pageCount - 1 || loading" @click="gotoPage(page + 1)">下一页</button>
          </div>
        </div>
      </div>
    </section>

    <!-- 右列：360° 画像 + 四个即时动作（零弹窗能定的就在这儿定） -->
    <aside class="bx-deck" aria-label="用户 360° 画像">
      <div class="bx-insp-head">
        <span style="font-size: 14px; font-weight: 800">用户 360° 画像</span>
        <span v-if="selectedUser" class="bx-pill is-indigo">#{{ selectedUser.id }} · 选中</span>
      </div>

      <div v-if="!selectedUser" class="bx-deck-empty">
        点左侧任意一行，这里显示会员、来源、设备与四个即时动作。
      </div>

      <template v-else>
        <div class="bx-insp-card">
          <div class="bx-insp-top">
            <div class="bx-insp-ava">{{ (selectedUser.username || 'U').slice(0, 2).toUpperCase() }}</div>
            <div style="min-width: 0; flex: 1">
              <div class="bx-insp-name">{{ selectedUser.username }}</div>
              <div class="bx-insp-mail">
                {{ selectedUser.email || '未绑定邮箱' }}<template v-if="selectedUser.tg_bound"> · TG 已绑</template>
              </div>
            </div>
            <span class="bx-pill" :class="selectedUser.is_active ? 'is-mint' : 'is-coral'">
              {{ selectedUser.is_active ? '正常' : '已禁用' }}
            </span>
          </div>

          <div class="bx-kv">
            <div class="bx-kv-box">
              <div class="bx-kv-k">会员权益</div>
              <div class="bx-kv-v" :style="{ color: selectedUser.has_subscription ? 'var(--bx-mint)' : 'var(--bx-text-2)' }">
                {{ inspPlanText }}
              </div>
            </div>
            <div class="bx-kv-box">
              <div class="bx-kv-k">注册来源</div>
              <div class="bx-kv-v">{{ selectedUser.register_channel_label || '未记录' }}</div>
            </div>
            <div class="bx-kv-box">
              <div class="bx-kv-k">注册时间</div>
              <div class="bx-kv-v">{{ fmtDay(selectedUser.created_at) }}</div>
            </div>
            <div class="bx-kv-box">
              <div class="bx-kv-k">绑定设备</div>
              <div class="bx-kv-v">{{ inspLoading ? '读取中…' : inspDevices.length ? `${inspDevices.length} 台` : '—' }}</div>
            </div>
          </div>
        </div>

        <div class="bx-insp-actions">
          <button type="button" class="bx-actbtn" @click="openGrant(selectedUser)">授予订阅</button>
          <button type="button" class="bx-actbtn" @click="openPwd(selectedUser)">重置密码</button>
          <button type="button" class="bx-actbtn" @click="openDetail(selectedUser, 'orders')">查看订单</button>
          <button type="button" class="bx-actbtn is-warn" @click="toggleActive(selectedUser)">
            {{ selectedUser.is_active ? '停用账号' : '启用账号' }}
          </button>
        </div>

        <div class="bx-deck-sub">最近关联记录</div>
        <div v-if="latestDevice" class="bx-mini-record">
          <b>
            {{ latestDevice.name || latestDevice.device_id }}<template v-if="latestDevice.client"> · {{ latestDevice.client }}</template>
          </b>
          <div>{{ relAgo(latestDevice.last_seen_at) }}<template v-if="latestDevice.ip"> · {{ latestDevice.ip }}</template></div>
        </div>
        <div v-else class="bx-mini-record">
          <b>{{ selectedUser.has_subscription ? '会员生效中' : '暂无设备记录' }}</b>
          <div>
            {{ inspLoading
              ? '设备与观看数据读取中…'
              : inspDetail
                ? `累计付费 $${(inspDetail.orders?.paid_total ?? 0).toFixed(2)} · 观看 ${inspDetail.watch?.plays ?? 0} 次`
                : '设备与观看数据暂未拿到' }}
          </div>
        </div>

        <div style="margin-top: 12px; display: flex; gap: 8px; flex-wrap: wrap">
          <button type="button" class="bx-btn" @click="openDetail(selectedUser)">打开完整画像</button>
          <button type="button" class="bx-btn" @click="openMsg(selectedUser)">发送消息</button>
        </div>

        <p style="margin-top: 14px; color: var(--bx-text-3); font-size: 11px; line-height: 1.6">
          会员记录、授权资源、订单与设备处置都在「完整画像」里；这一列只放一眼能定的四个动作。
        </p>
      </template>
    </aside>

    <!-- ==================== 用户 360° 详情 ==================== -->
    <el-drawer
      v-model="detailVisible"
      :size="drawerSize"
      :title="detailUser ? `用户画像 · ${detailUser.username}` : '用户详情'"
      class="user-drawer"
    >
      <div v-loading="detailLoading" class="detail-body">
        <EmptyState
          v-if="!detailLoading && !detail"
          :icon="UserX"
          title="用户详情读取失败"
          description="可能是网络或后端暂时不可用。"
        >
          <template #actions><el-button size="small" @click="refreshDetail">重试</el-button></template>
        </EmptyState>

        <template v-if="detail">
          <!-- 概览 -->
          <div class="detail-hero">
            <div class="hero-avatar" aria-hidden="true">{{ detail.profile.username.charAt(0).toUpperCase() }}</div>
            <div class="hero-main">
              <div class="hero-name">
                <span class="au-serif">{{ detail.profile.username }}</span>
                <span v-if="detail.profile.is_staff" class="au-badge au-badge-amber">管理员</span>
                <span v-if="!detail.profile.is_active" class="au-badge au-badge-rose">已禁用</span>
              </div>
              <div class="hero-sub">
                ID {{ detail.profile.id }} · {{ detail.profile.email || '未绑定邮箱' }}
              </div>
              <div class="hero-sub">注册 {{ fmtDate(detail.profile.created_at) }} · 最近登录 {{ fmtDate(detail.profile.last_login_at) }}</div>
            </div>
          </div>

          <div class="detail-stats">
            <StatTile
              label="会员"
              :icon="Crown"
              :value="detail.subscription.active ? detail.subscription.active.plan_name : '无会员'"
              :suffix="detail.subscription.active ? `剩 ${detail.subscription.active.days_left} 天` : ''"
              class="text-tile"
            />
            <StatTile
              label="邀请"
              :icon="Gift"
              :value="detail.invitation.count"
              :suffix="'人'"
            />
            <StatTile label="累计付费" :icon="Wallet" :value="`$${detail.orders.paid_total.toFixed(2)}`" />
            <StatTile
              label="观看"
              :icon="Film"
              :value="detail.watch.plays"
              :suffix="`次 · 已看 ${detail.watch.watched_items}`"
            />
          </div>

          <div class="detail-actions">
            <el-button size="small" type="primary" @click="detailUser && openGrant(detailUser)">
              <Crown :size="13" class="btn-ico" />授予会员
            </el-button>
            <el-button v-if="detailUser?.subscription_id" size="small" @click="detailUser && openExtend(detailUser)">延长会员</el-button>
            <el-button size="small" @click="detailUser && openPwd(detailUser)">
              <KeyRound :size="13" class="btn-ico" />重置密码
            </el-button>
            <el-button size="small" @click="detailUser && openMsg(detailUser)">
              <Mail :size="13" class="btn-ico" />发送消息
            </el-button>
            <el-button size="small" @click="detailUser && toggleStaff(detailUser)">
              <ShieldCheck :size="13" class="btn-ico" />{{ detailUser?.is_staff ? '移除管理员' : '设为管理员' }}
            </el-button>
          </div>

          <el-tabs v-model="detailTab" class="detail-tabs">
            <!-- 动态验证码（二期 · 项 4）：TOTP 状态查看/强制重置，账号恢复场景 -->
            <el-tab-pane label="动态验证码" name="totp">
              <template #label>
                <span class="tab-label"><ShieldCheck :size="13" />动态验证码</span>
              </template>
              <UserTotpPanel
                v-if="detailTab === 'totp'"
                :user-id="detail.profile.id"
                :username="detail.profile.username"
              />
            </el-tab-pane>

            <!-- 授权资源：一个服一张卡（Phase 4） -->
            <el-tab-pane label="授权资源" name="grants">
              <template #label>
                <span class="tab-label"><Server :size="13" />授权资源</span>
              </template>
              <div v-if="grantsLoading" class="grant-skeleton" aria-busy="true" aria-label="授权卡片读取中">
                <div class="au-skeleton sk-row" />
                <div class="au-skeleton sk-card" />
              </div>
              <EmptyState
                v-else-if="!grants"
                compact
                :icon="Server"
                title="授权卡片读取失败"
                description="不影响上面的资料与操作；关掉抽屉重开可重试。"
              />
              <template v-else>
                <div class="grant-summary">
                  <div class="gs-item">
                    <span class="gs-label">可播放</span>
                    <span class="gs-value">
                      {{ grants.summary.realms_playable }} / {{ grants.summary.realms_total }} 个服
                    </span>
                  </div>
                  <div class="gs-item" :class="{ 'is-warn': grants.summary.realms_expiring > 0 }">
                    <span class="gs-label">即将到期</span>
                    <span class="gs-value">
                      {{ grants.summary.realms_expiring }} 个服
                    </span>
                  </div>
                  <div class="gs-item">
                    <span class="gs-label">已过期</span>
                    <span class="gs-value">{{ grants.summary.realms_expired }} 个服</span>
                  </div>
                  <div class="gs-item">
                    <span class="gs-label">活跃设备</span>
                    <span class="gs-value">
                      {{ grants.summary.devices_used === null ? '—' : `${grants.summary.devices_used} 台` }}
                      <em v-if="grants.summary.device_limit !== null">
                        {{ grants.summary.device_limit ? `/ 上限 ${grants.summary.device_limit}` : '（不限）' }}
                      </em>
                    </span>
                  </div>
                  <div class="gs-item">
                    <span class="gs-label">播放线路</span>
                    <span class="gs-value">{{ grants.summary.play_line_label }}</span>
                  </div>
                </div>

                <EmptyState
                  v-if="grants.cards.length === 0"
                  compact
                  :icon="Server"
                  title="还没有配置任何服"
                  description="先到「服管理」建一个。"
                />
                <div v-else class="grant-grid">
                  <div v-for="card in grants.cards" :key="card.realm_id" class="grant-card">
                    <div class="grant-head">
                      <span class="grant-dot" :class="grantState(card).cls" />
                      <b class="grant-name">{{ card.realm_name }}</b>
                      <span class="au-badge" :class="BADGE_BY_STATE[grantState(card).cls] || 'au-badge-muted'">{{ grantState(card).text }}</span>
                      <span v-if="card.is_default" class="au-badge au-badge-muted">默认服</span>
                      <span v-if="!card.is_active" class="au-badge au-badge-rose">已停用</span>
                    </div>

                    <p class="grant-reason">{{ grantReason(card) }}</p>

                    <div class="grant-caps">
                      <span class="cap" :class="card.can_play ? 'on' : 'off'">
                        <PlayCircle :size="12" />{{ card.can_play ? '可播放' : '不可播放' }}
                      </span>
                      <span class="cap" :class="card.view_granted ? 'on' : 'off'">
                        <component :is="card.view_granted ? Eye : EyeOff" :size="12" />
                        {{ card.view_granted ? '可见账号' : '账号未下发' }}
                      </span>
                      <span class="cap" :class="card.download_allowed ? 'on' : 'off'">
                        <Download :size="12" />{{ card.download_allowed ? '可下载' : '禁下载' }}
                      </span>
                      <span v-if="card.subscription?.auto_renew" class="cap on">
                        <CircleCheck :size="12" />自动续订
                      </span>
                    </div>

                    <div class="grant-metrics">
                      <div class="grant-metric">
                        <b>
                          {{ fmtCount(card.resources.enabled_libraries) }}<em v-if="card.resources.libraries !== null">/{{ card.resources.libraries }}</em>
                        </b>
                        <span>媒体库</span>
                      </div>
                      <div class="grant-metric">
                        <b>{{ fmtCount(card.resources.items) }}</b>
                        <span>条目</span>
                      </div>
                      <div class="grant-metric">
                        <b>
                          {{ fmtCount(card.resources.nodes_online) }}<em v-if="card.resources.nodes !== null">/{{ card.resources.nodes }}</em>
                        </b>
                        <span>出流节点</span>
                      </div>
                    </div>

                    <p v-if="!card.can_play" class="grant-note muted">
                      <CircleSlash :size="12" />到「订阅套餐」授予该服会员，或用该服的会员卡码开通
                    </p>
                  </div>
                </div>

                <p class="grant-scope">{{ grants.summary.scope_note }}</p>
              </template>
            </el-tab-pane>

            <el-tab-pane label="订阅记录" name="overview">
              <EmptyState
                v-if="detail.subscription.history.length === 0"
                compact
                :icon="History"
                title="暂无订阅记录"
                description="授予或用户自己购买订阅后会出现在这里。"
              />
              <DataTable
                v-else
                :rows="detail.subscription.history"
                :columns="historyColumns"
                empty="暂无订阅记录"
              >
                <template #cell-plan_name="{ row }">{{ row.plan_name }}</template>

                <template #cell-period="{ row }">
                  {{ fmtDay(row.start_date) }} → {{ fmtDay(row.end_date) }}
                </template>

                <template #cell-days_left="{ row }">{{ row.days_left }} 天</template>

                <template #cell-status="{ row }">
                  <span class="au-badge" :class="row.status === 'active' && row.days_left > 0 ? 'au-badge-green' : 'au-badge-muted'">
                    {{ row.status === 'active' && row.days_left > 0 ? '生效中' : '已结束' }}
                  </span>
                </template>
              </DataTable>
            </el-tab-pane>

            <el-tab-pane label="订单" name="orders">
              <EmptyState
                v-if="!detail.orders.subscription.length"
                compact
                :icon="Wallet"
                title="暂无订单"
              />
              <div v-for="o in detail.orders.subscription" :key="o.order_id" class="line-row">
                <span class="au-badge au-badge-amber line-tag">订阅</span>
                <span class="line-desc">{{ o.item_name }}</span>
                <span class="line-amount">${{ o.amount }}</span>
                <span class="line-date">{{ fmtDate(o.created_at) }}</span>
              </div>
            </el-tab-pane>

            <el-tab-pane label="邀请" name="invite">
              <EmptyState v-if="detail.invitation.invitees.length === 0" compact :icon="Gift" title="暂无邀请记录" />
              <div v-for="(i, idx) in detail.invitation.invitees" :key="idx" class="line-row">
                <span class="au-badge au-badge-amber line-tag">邀请</span>
                <span class="line-desc">{{ i.username }}</span>
                <span class="line-date">{{ fmtDate(i.created_at) }}</span>
              </div>
            </el-tab-pane>

            <el-tab-pane label="设备" name="devices">
              <div class="mini-summary">共 {{ userDevices.length }} 台设备 · 可直接禁用异常设备或踢下线</div>
              <DataTable
                :rows="userDevices"
                :columns="deviceColumns"
                :loading="deviceLoading || detailLoading"
                row-key="device_id"
                empty="该用户还没有登录设备"
              >
                <template #empty>
                  <EmptyState compact :icon="Smartphone" title="该用户还没有登录设备" />
                </template>
                <template #cell-name="{ row }">{{ row.name || row.device_id }}</template>
                <template #cell-client="{ row }">{{ row.client || '—' }}</template>
                <template #cell-ip="{ row }"><span class="mono">{{ row.ip || '—' }}</span></template>
                <template #cell-last_seen_at="{ row }">{{ fmtDeviceDate(row.last_seen_at) }}</template>
                <template #cell-is_blocked="{ row }">
                  <span class="au-badge" :class="row.is_blocked ? 'au-badge-rose' : 'au-badge-green'">{{ row.is_blocked ? '已禁用' : '正常' }}</span>
                </template>
                <template #cell-actions="{ row }">
                  <el-button size="small" text :type="row.is_blocked ? 'success' : 'warning'" @click="toggleUserDevice(row)">
                    {{ row.is_blocked ? '启用' : '禁用' }}
                  </el-button>
                  <el-button size="small" text type="danger" @click="removeUserDevice(row)">踢下线</el-button>
                </template>
              </DataTable>
            </el-tab-pane>

            <!-- 账号安全（二期 · 项 3）：Passkey 凭据查看/吊销，账号恢复场景 -->
            <el-tab-pane label="账号安全" name="security">
              <template #label>
                <span class="tab-label"><KeyRound :size="13" />账号安全</span>
              </template>
              <UserPasskeyPanel v-if="detailTab === 'security'" :user-id="detail.profile.id" />
            </el-tab-pane>
          </el-tabs>
        </template>
      </div>
    </el-drawer>

    <!-- ==================== 授予 / 延长会员 ==================== -->
    <el-dialog
      v-model="subDialog.visible"
      :title="subDialog.mode === 'grant' ? '授予会员' : '延长会员'"
      width="min(440px, 92vw)"
    >
      <el-form label-width="90px">
        <el-form-item label="用户">
          <span class="dialog-user">{{ subDialog.user?.username }}</span>
        </el-form-item>
        <el-form-item v-if="subDialog.mode === 'grant'" label="套餐">
          <el-select v-model="subDialog.planId" class="w-full" @change="onPlanChange">
            <el-option
              v-for="p in plans"
              :key="p.id"
              :label="`${p.name}（${p.duration_days} 天 / $${p.price}）`"
              :value="p.id"
            />
          </el-select>
        </el-form-item>
        <el-form-item v-else label="当前到期">
          <span class="dialog-user">{{ fmtDay(subDialog.user?.subscription_end ?? null) }}</span>
        </el-form-item>
        <el-form-item label="天数">
          <el-input-number v-model="subDialog.days" :min="1" :max="3650" class="w-full" />
        </el-form-item>
        <el-form-item label="预期区间">
          <span class="dialog-hint">{{ grantPreview }}</span>
        </el-form-item>
        <el-form-item v-if="plans.length === 0 && subDialog.mode === 'grant'" label=" ">
          <span class="dialog-hint warn">还没有可授予的套餐，先去「订阅套餐」页创建一个，回来再选</span>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="subDialog.visible = false">取消</el-button>
        <el-button type="primary" :loading="subSaving" @click="submitSub">确认</el-button>
      </template>
    </el-dialog>

    <!-- ==================== 重置密码 ==================== -->
    <el-dialog v-model="pwdDialog.visible" title="重置密码" width="min(400px, 92vw)">
      <el-form label-width="90px">
        <el-form-item label="用户">
          <span class="dialog-user">{{ pwdDialog.user?.username }}</span>
        </el-form-item>
        <el-form-item label="新密码">
          <el-input v-model="pwdDialog.value" type="password" show-password placeholder="6-64 位" />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="pwdDialog.visible = false">取消</el-button>
        <el-button type="primary" :loading="pwdSaving" @click="submitPwd">确认重置</el-button>
      </template>
    </el-dialog>

    <!-- ==================== 发送消息 ==================== -->
    <el-dialog v-model="msgDialog.visible" title="发送站内消息" width="min(460px, 92vw)">
      <el-form label-width="90px">
        <el-form-item label="收件人">
          <span class="dialog-user">{{ msgDialog.user?.username }}</span>
        </el-form-item>
        <el-form-item label="标题">
          <el-input v-model="msgDialog.title" />
        </el-form-item>
        <el-form-item label="内容">
          <el-input v-model="msgDialog.content" type="textarea" :rows="4" placeholder="输入消息内容…" />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="msgDialog.visible = false">取消</el-button>
        <el-button type="primary" :loading="msgSaving" @click="submitMsg">发送</el-button>
      </template>
    </el-dialog>

      </div>
</template>

<style scoped>
.users-page { gap: 16px; }
.btn-ico { margin-right: 4px; }
.btn-ico-sm { margin-right: 2px; }
.w-full { width: 100%; }

/* ===== 工具栏：筛选左、操作右 ===== */
.users-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 4px 20px 14px;
  border-bottom: 1px solid var(--au-border);
}
.users-toolbar .fb-grow { flex: 1 1 auto; min-width: 0; }

/* ===== 列表单元格 ===== */
.user-cell { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.user-link {
  background: none;
  border: none;
  padding: 0;
  color: var(--au-text);
  font-weight: 600;
  font-size: var(--ax-fs-caption);
  cursor: pointer;
  border-radius: var(--au-r-sm);
}
.user-link:hover { color: var(--au-primary); }
.user-link:focus-visible { outline: 2px solid var(--au-border-focus); outline-offset: 2px; }
.user-sub { font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); }

.pager { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }

/* ===== 详情抽屉 ===== */
.detail-body { min-height: 260px; }

.detail-hero { display: flex; gap: 14px; align-items: center; margin-bottom: 16px; }

.hero-avatar {
  width: 52px;
  height: 52px;
  border-radius: var(--au-r-md);
  display: flex;
  align-items: center;
  justify-content: center;
  /* ax 口径：标题一律无衬线（--au-font-serif 已由 ax-admin.css 重映射为无衬线栈） */
  font-size: var(--ax-fs-h3);
  font-weight: 700;
  color: var(--au-primary);
  background: var(--au-primary-soft);
  border: 1px solid var(--au-primary-border);
  flex-shrink: 0;
}

.hero-main { min-width: 0; }
.hero-name { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; font-size: var(--ax-fs-title); font-weight: 600; color: var(--au-text); }
.hero-sub { font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); margin-top: 3px; word-break: break-all; }

.detail-stats {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: 10px;
  margin-bottom: 14px;
}
/* 会员格的值是套餐名（文字）：字号收一档，避免长名字换三行 */
.text-tile :deep(.au-stat__value) { font-size: var(--ax-fs-lead); }

.detail-actions { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 8px; }
.detail-actions .el-button { margin-left: 0; }
.detail-tabs { margin-top: 6px; }

.mini-summary { font-size: var(--ax-fs-aux-sm); color: var(--au-text-2); margin-bottom: 10px; }
.ok { color: var(--au-success); }
.bad { color: var(--au-danger); }

.line-row {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 9px 0;
  border-bottom: 1px solid var(--au-border);
  font-size: var(--ax-fs-aux);
  color: var(--au-text);
}
.line-row:last-child { border-bottom: none; }
.line-tag { flex-shrink: 0; }
.line-desc { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.line-amount { font-weight: 600; font-variant-numeric: tabular-nums; }
.line-date { font-size: var(--ax-fs-micro); color: var(--au-text-3); flex-shrink: 0; font-variant-numeric: tabular-nums; }
.mono { font-family: var(--font-mono); }

.dialog-user { font-weight: 600; color: var(--au-text); }
.dialog-hint { font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); line-height: 1.6; }
.dialog-hint.warn { color: var(--au-warning); }
.range-row { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; width: 100%; }
.range-num { width: 120px; }
.range-sep { color: var(--au-text-3); }

/* ===== 授权资源卡片（Phase 4）===== */
.tab-label { display: inline-flex; align-items: center; gap: 4px; }
.grant-skeleton { display: flex; flex-direction: column; gap: 10px; }
.sk-row { height: 56px; border-radius: var(--au-r-md); }
.sk-card { height: 160px; border-radius: var(--au-r-md); }

.grant-summary {
  display: grid;
  /* 104px 下限：620px 抽屉里一行放得下 5 项，手机上一行 3 项自动换行 */
  grid-template-columns: repeat(auto-fit, minmax(104px, 1fr));
  gap: 8px;
  margin-bottom: 12px;
}

.gs-item {
  /* 设计稿口径 · 实色平面：抽屉内卡片，实色面 + 1px 线 + 13px 圆角 */
  background: var(--au-surface-2);
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-lg);
  padding: 8px 10px;
}
.gs-item.is-warn { border-color: var(--au-warning-border); }
.gs-item.is-warn .gs-value { color: var(--au-warning); }

.gs-label { display: block; font-size: var(--ax-fs-micro); color: var(--au-text-3); }
.gs-value { display: block; margin-top: 2px; font-size: var(--ax-fs-caption); font-weight: 600; color: var(--au-text); }
.gs-value em { font-style: normal; margin-left: 4px; font-size: var(--ax-fs-micro); font-weight: 400; color: var(--au-text-2); }

.grant-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(240px, 1fr));
  gap: 10px;
}

.grant-card {
  display: flex;
  flex-direction: column;
  gap: 7px;
  padding: 12px;
  /* 设计稿口径 · 实色平面：抽屉内卡片，实色面 + 1px 线 + 13px 圆角 */
  background: var(--au-surface-2);
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-lg);
}

/* 状态色只落在标题行的点上，卡片本体不染色 */
.grant-head { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.grant-name { font-size: var(--ax-fs-caption); font-weight: 600; color: var(--au-text); }

.grant-dot {
  width: 7px;
  height: 7px;
  border-radius: var(--au-r-full);
  flex-shrink: 0;
  background: var(--au-text-4);
}
.grant-dot.ok { background: var(--au-success); }
.grant-dot.warn { background: var(--au-warning); }

.grant-reason {
  margin: 0;
  font-size: var(--ax-fs-aux-sm);
  color: var(--au-text-2);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.grant-caps { display: flex; flex-wrap: wrap; gap: 5px; }
.cap {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 1px 7px;
  border-radius: var(--au-r-full);
  border: 1px solid transparent;
  font-size: var(--ax-fs-micro);
  font-weight: 500;
}
.cap.on { background: var(--au-success-soft); color: var(--au-success); border-color: var(--au-success-border); }
.cap.off { background: var(--au-violet-soft); color: var(--au-text-3); border-color: var(--au-border); }

.grant-metrics {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 8px;
  margin-top: 2px;
}
.grant-metric { display: flex; flex-direction: column; gap: 1px; }
.grant-metric b {
  font-size: var(--ax-fs-lead);
  font-weight: 600;
  color: var(--au-text);
  font-variant-numeric: tabular-nums;
}
.grant-metric b em { font-style: normal; font-size: var(--ax-fs-micro); font-weight: 400; color: var(--au-text-3); }
.grant-metric span { font-size: var(--ax-fs-micro); color: var(--au-text-3); }

.grant-note {
  display: flex;
  align-items: flex-start;
  gap: 5px;
  margin: 0;
  font-size: var(--ax-fs-micro);
  line-height: 1.5;
  color: var(--au-text-2);
}
.grant-note svg { margin-top: 2px; flex-shrink: 0; }
.grant-note.muted { color: var(--au-text-3); }

.grant-scope {
  margin: 10px 0 0;
  font-size: var(--ax-fs-micro);
  line-height: 1.6;
  color: var(--au-text-3);
}

/* flush 卡片里的手机卡片列表：DataTable 本身不留边距，这里补回左右内距 */
.users-page :deep(.dt-cards) { padding: 0 12px 12px; }

/* 弹窗里的行内提示 */
.au-hint {
  margin-left: 8px;
  color: var(--au-text-2);
}

@media (max-width: 768px) {
  .users-toolbar { padding: 2px 16px 12px; }
  .pager { justify-content: center; }
  .detail-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .grant-metric b { font-size: var(--ax-fs-caption); }
  .grant-reason { white-space: normal; }
  .line-row { flex-wrap: wrap; row-gap: 2px; }
  .line-desc { flex: 1 1 60%; }
  .line-date { flex: 1 1 100%; }
}
</style>
