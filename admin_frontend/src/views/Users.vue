<script setup lang="ts">
/**
 * 用户管理
 *
 * 2026-12-16 全盘 Bento 化（「用户管理还是用着旧逻辑，全体换成新逻辑」）：
 * - 旧居中弹窗（授予/延长会员、重置密码）与新抽屉（完整画像）全部退场，
 *   右侧常驻 bx-deck 改成分页面板：概览 / 会员 / 订单与设备 / 安全，
 *   一处面板看全貌、就地办完事，不再「弹窗与抽屉打架」；
 * - 「发送站内消息」整块摘除：用户端「信鸽（站内消息）」页已下线
 *   （user_frontend/src/views/game/AccountMenuView.vue 已摘除），后台再留
 *   这个入口只会写进一个没人看的收件箱；
 * - 保留 J / K 键盘切行、批量禁用、深链 ?user= / ?search= 与全部接口。
 *
 * v2.6.10：手机（≤640px）下列表收窄并隐藏「注册时间」，否则 375px 屏幕上
 * 列宽合计近 1000px，必须先横向拖很远才能看到操作列。
 */
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Check, KeyRound, RefreshCw, ShieldCheck } from 'lucide-vue-next'
import {
  extendSubscription, fetchDevices, fetchOverview, fetchPlans, fetchUserDetail, fetchUsers,
  fetchUserGrants, grantSubscription, removeDevice, resetUserPassword, setDeviceBlocked,
  updateUser, type PlanRow,
} from '@/api/admin'
import { parseServerTime, formatServerTime, formatServerDate, formatLocalDate } from '@/utils/serverTime'
import type { AdminUserRow, DeviceRow, UserDetail, UserGrantCard, UserGrants } from '@/types'
import { useAuthStore } from '@/stores/auth'
import FilterBar from '@/components/FilterBar.vue'
import type { AppliedFilter, FilterConfig } from '@/components/FilterBar.vue'
import UserTotpPanel from '@/components/UserTotpPanel.vue'
import UserPasskeyPanel from '@/components/UserPasskeyPanel.vue'
import BxDeck from '@/components/BxDeck.vue'
import { useTableSelection } from '@/composables/useTableSelection'
import { runBulkOperation, bulkSummaryText, BULK_LIMIT } from '@/utils/runBulkOperation'
import type { RowKey } from '@/composables/useTableSelection'

const auth = useAuthStore()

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
/** 当前在右列选中的用户（行点击 / J·K 切行） */
const selectedUser = ref<AdminUserRow | null>(null)
const inspDetail = ref<UserDetail | null>(null)
const inspDevices = ref<DeviceRow[]>([])
const inspLoading = ref(false)
const inspError = ref(false)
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

/** 点一行 → 右侧面板（资料 + 设备 + 授权）；失败保留行本身，只有副信息走占位 */
async function selectUser(u: AdminUserRow) {
  selectedUser.value = u
  activeIdx.value = users.value.findIndex((x) => x.id === u.id)
  const seq = ++inspSeq
  inspLoading.value = true
  inspError.value = false
  inspDetail.value = null
  inspDevices.value = []
  void loadGrants(u.id)
  try {
    const [detailRes, deviceRes] = await Promise.allSettled([
      fetchUserDetail(u.id),
      fetchDevices({ user_id: u.id, limit: 100 }),
    ])
    if (seq !== inspSeq) return
    if (detailRes.status === 'fulfilled') inspDetail.value = detailRes.value ?? null
    else inspError.value = true
    if (deviceRes.status === 'fulfilled') inspDevices.value = deviceRes.value?.devices ?? []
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
// Esc 只用来收起就地展开的表单（右列是常驻的，不清空）。

/** 当前高亮的行下标（-1 = 还没用键盘选过） */
const activeIdx = ref(-1)

function pickUser(row: AdminUserRow, index: number) {
  activeIdx.value = index
  void selectUser(row)
}

/** 手机关闭详情抽屉（返回 / ✕ / Esc / 点遮罩）：清掉选中与就地表单状态，
 *  列表停在原位，再点同一行会重新打开。 */
function closeUserDeck() {
  if (subForm.mode) subForm.mode = ''
  if (pwdForm.open) pwdForm.open = false
  selectedUser.value = null
  activeIdx.value = -1
}

function isTypingTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el || !el.tagName) return false
  return el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable
}

function moveUser(step: number) {
  const total = users.value.length
  if (!total) return
  const cur = users.value.findIndex((x) => x.id === selectedUser.value?.id)
  const base = cur >= 0 ? cur : activeIdx.value
  const next = base < 0 || base >= total
    ? (step > 0 ? 0 : total - 1)
    : (base + step + total) % total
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
  if (document.querySelector('.el-overlay:not([style*="display: none"]) .el-dialog, .el-overlay-message-box:not([style*="display: none"])')) return
  if (e.key === 'Escape') {
    if (subForm.mode) subForm.mode = ''
    else if (pwdForm.open) pwdForm.open = false
    return
  }
  if (isTypingTarget(e.target)) return
  const k = e.key.toLowerCase()
  if (k === 'j') {
    e.preventDefault()
    moveUser(1)
  } else if (k === 'k') {
    e.preventDefault()
    moveUser(-1)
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

/** 设备数文案：未加载完先占位，不把「还没读到」说成「0 台」 */
const userDeviceCountText = computed(() =>
  inspLoading.value ? '读取中…' : inspDevices.value.length ? `${inspDevices.value.length} 台` : '无',
)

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

// ==================== 360° 详情（右侧常驻面板的分页） ====================
//
// 2026-12-16：原来的「完整画像」抽屉与新弹窗全部收进这一块面板。
// 四个分页：概览 / 会员 / 订单与设备 / 安全。点行只切数据，不弹任何遮罩。

type DeckTab = 'overview' | 'member' | 'orders' | 'security'
const DECK_TABS: Array<{ id: DeckTab; label: string }> = [
  { id: 'overview', label: '概览' },
  { id: 'member', label: '会员' },
  { id: 'orders', label: '订单与设备' },
  { id: 'security', label: '安全' },
]
const deckTab = ref<DeckTab>('overview')
/** 设备操作的 loading（面板里的设备行会各自禁用按钮） */
const deviceLoading = ref(false)
// 授权资源卡片（Phase 4）：与详情分开取回、单独兜底——它挂了不能连累整个面板
const grants = ref<UserGrants | null>(null)
const grantsLoading = ref(false)

let grantsSeq = 0
async function loadGrants(userId: number) {
  const seq = ++grantsSeq
  grantsLoading.value = true
  grants.value = null
  try {
    const res = await fetchUserGrants(userId)
    if (seq === grantsSeq) grants.value = res
  } catch {
    if (seq === grantsSeq) grants.value = null
  } finally {
    if (seq === grantsSeq) grantsLoading.value = false
  }
}

/** 面板换人 / 换分页：只是切数据，不弹任何东西 */
function openDeck(u: AdminUserRow, tab: DeckTab = 'overview') {
  deckTab.value = tab
  void selectUser(u)
}

/** 面板里的快捷操作后刷新两侧数据 */
async function refreshDetail() {
  if (!selectedUser.value) return
  await selectUser(selectedUser.value)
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
    inspDevices.value = (await fetchDevices({ user_id: device.user_id, limit: 100 })).devices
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
    inspDevices.value = (await fetchDevices({ user_id: device.user_id, limit: 100 })).devices
  } catch {
    // 拦截器已提示
  } finally {
    deviceLoading.value = false
  }
}

// ==================== 授予 / 延长会员（面板内就地表单，2026-12-16） ====================
//
// 原来是一个居中弹窗：选套餐 → 定天数 → 确认。现在它展开在右列「会员」分页里，
// 选中的用户在左边、表单在右边，不再遮住列表；关掉表单＝点「收起」或换一行。

const subForm = reactive({
  userId: 0,
  /** 空 = 收起；grant 授予 / extend 延长 */
  mode: '' as '' | 'grant' | 'extend',
  planId: undefined as number | undefined,
  days: 30,
})

const grantPreview = computed(() => {
  const u = selectedUser.value
  if (!u) return ''
  const base = u.has_subscription && u.subscription_end ? parseServerTime(u.subscription_end) : new Date()
  const from = base.getTime() > Date.now() ? base : new Date()
  const end = new Date(from.getTime() + subForm.days * 86400000)
  return `${formatLocalDate(from)} → ${formatLocalDate(end)}`
})

function openGrant(u: AdminUserRow) {
  if (selectedUser.value?.id !== u.id) openDeck(u, 'member')
  else deckTab.value = 'member'
  subForm.userId = u.id
  subForm.mode = 'grant'
  subForm.planId = plans.value[0]?.id
  subForm.days = plans.value[0]?.duration_days ?? 30
}

function openExtend(u: AdminUserRow) {
  if (selectedUser.value?.id !== u.id) openDeck(u, 'member')
  else deckTab.value = 'member'
  subForm.userId = u.id
  subForm.mode = 'extend'
  subForm.days = 30
}

function onPlanChange(id: number | undefined) {
  subForm.planId = id
  const plan = plans.value.find((p) => p.id === id)
  if (plan) subForm.days = plan.duration_days
}

const subSaving = ref(false)

async function submitSub() {
  const u = selectedUser.value
  if (!u || !subForm.mode || subForm.userId !== u.id) return
  subSaving.value = true
  try {
    if (subForm.mode === 'grant') {
      if (!subForm.planId) {
        ElMessage.warning('请选择套餐')
        return
      }
      await grantSubscription(u.id, { plan_id: subForm.planId, duration_days: subForm.days })
      ElMessage.success('会员已授予')
    } else {
      if (!u.subscription_id) { ElMessage.warning('该用户当前无生效订阅，无法延长'); return }
      await extendSubscription(u.subscription_id, subForm.days)
      ElMessage.success('会员已延长')
    }
    subForm.mode = ''
    await load()
    await refreshDetail()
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

const pwdForm = reactive({ open: false, value: '', userId: 0 })
const pwdSaving = ref(false)

function openPwd(u: AdminUserRow) {
  if (selectedUser.value?.id !== u.id) openDeck(u, 'security')
  else deckTab.value = 'security'
  pwdForm.value = ''
  pwdForm.userId = u.id
  pwdForm.open = true
}

async function submitPwd() {
  const u = selectedUser.value
  if (!u || pwdForm.userId !== u.id) return
  if (pwdForm.value.length < 6) {
    ElMessage.warning('密码长度需为 6-64 位')
    return
  }
  pwdSaving.value = true
  try {
    await resetUserPassword(u.id, pwdForm.value)
    ElMessage.success('密码已重置')
    pwdForm.open = false
    pwdForm.value = ''
  } catch {
    // 拦截器已提示
  } finally {
    pwdSaving.value = false
  }
}

// ==================== 授权资源卡片（Phase 4） ====================

/** 卡片状态点：生效 / 即将到期 / 未授权（颜色只在点上，卡片本体不染色） */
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
            共 {{ total }} 位用户<template v-if="activeUsers != null"> · {{ activeUsers }} 位近 7 日活跃</template> · 点任意行在右侧查看资料与会员
            <span class="bx-kbd-hint"><kbd>J</kbd><kbd>K</kbd> 切行 · <kbd>Esc</kbd> 收起表单</span>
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
            tabindex="0"
            :aria-label="`查看 ${row.username} 详情`"
            @click="pickUser(row, index)"
            @keydown.enter="pickUser(row, index)"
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
            <button type="button" class="bx-cell-act bx-cell-right" @click.stop="openDeck(row, 'overview')">详情 →</button>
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

    <!-- 右列：用户面板（概览 / 会员 / 订单与设备 / 安全 —— 一处看全貌、就地办完；手机端 ≤900px 收成底部抽屉） -->
    <BxDeck
      :open="!!selectedUser"
      title="用户面板"
      :status="selectedUser ? `#${selectedUser.id}` : ''"
      status-class="is-indigo"
      @close="closeUserDeck"
    >
      <div v-if="!selectedUser" class="bx-deck-empty">
        点左侧任意一行（或按 <kbd>J</kbd> / <kbd>K</kbd> 切行），这里显示资料、会员、订单与设备。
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

          <div class="bx-insp-actions">
            <button type="button" class="bx-actbtn" @click="openGrant(selectedUser)">授予订阅</button>
            <button type="button" class="bx-actbtn" @click="openPwd(selectedUser)">重置密码</button>
            <button type="button" class="bx-actbtn" @click="deckTab = 'orders'">查看订单</button>
            <button type="button" class="bx-actbtn is-warn" @click="toggleActive(selectedUser)">
              {{ selectedUser.is_active ? '停用账号' : '启用账号' }}
            </button>
          </div>
        </div>

        <div v-if="inspError" class="bx-mini-record">
          <b>用户详情读取失败</b>
          <div>下方付费 / 观看 / 订单可能不完整。<button type="button" class="deck-refresh" @click="refreshDetail">重试</button></div>
        </div>

        <!-- 面板分页：胶囊标签（与中心标签条同一枚形状） -->
        <div class="deck-tabs" role="tablist" aria-label="用户面板分页">
          <button
            v-for="t in DECK_TABS"
            :key="t.id"
            type="button"
            role="tab"
            class="deck-tab"
            :class="{ on: deckTab === t.id }"
            :aria-selected="deckTab === t.id"
            :id="`deck-tab-${t.id}`"
            :aria-controls="`deck-pane-${t.id}`"
            @click="deckTab = t.id"
          >
            {{ t.label }}
          </button>
        </div>

        <!-- ---------- 概览 ---------- -->
        <div v-if="deckTab === 'overview'" class="deck-pane" role="tabpanel" id="deck-pane-overview" aria-labelledby="deck-tab-overview">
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
            <div class="bx-kv-box">
              <div class="bx-kv-k">累计付费</div>
              <div class="bx-kv-v">{{ inspDetail?.orders ? `$${inspDetail.orders.paid_total.toFixed(2)}` : '—' }}</div>
            </div>
            <div class="bx-kv-box">
              <div class="bx-kv-k">观看</div>
              <div class="bx-kv-v">{{ inspLoading ? '…' : inspDetail?.watch ? `${inspDetail.watch.plays} 次 · 已看 ${inspDetail.watch.watched_items} 部` : '—' }}</div>
            </div>
          </div>

          <div class="bx-deck-sub">
            授权资源<template v-if="grants"> ·
              {{ grants.summary.realms_playable }}/{{ grants.summary.realms_total }} 个服可播放</template>
          </div>
          <div v-if="grants" class="deck-grant-meta">
            即将到期 {{ grants.summary.realms_expiring }} 服 · 已过期 {{ grants.summary.realms_expired }} 服 ·
            设备 {{ grants.summary.devices_used === null ? '—' : grants.summary.devices_used }}<template v-if="grants.summary.device_limit !== null">{{ grants.summary.device_limit ? ` / 上限 ${grants.summary.device_limit}` : '（不限）' }}</template> ·
            线路 {{ grants.summary.play_line_label }}
          </div>
          <p v-if="grants?.summary.scope_note" class="deck-note">{{ grants.summary.scope_note }}</p>
          <div v-if="grantsLoading" class="bx-mini-record"><b>读取中…</b><div>正在汇总各服的授权</div></div>
          <div v-else-if="!grants" class="bx-mini-record"><b>授权汇总暂未拿到</b><div>不影响会员授予与资料查看</div></div>
          <div v-else-if="!grants.cards.length" class="bx-mini-record"><b>还没有配置任何服</b><div>先到「服管理」建一个</div></div>
          <div v-else class="deck-grants">
            <div v-for="card in grants.cards" :key="card.realm_id" class="deck-grant">
              <div class="deck-grant-head">
                <span class="grant-dot" :class="grantState(card).cls" />
                <b>{{ card.realm_name }}</b>
                <span class="bx-pill" :class="card.can_play ? 'is-mint' : 'is-mute'">{{ card.can_play ? '可播放' : '不可播放' }}</span>
              </div>
              <div class="deck-grant-meta">
                {{ grantReason(card) }} · 条目 {{ fmtCount(card.resources.items) }} ·
                库 {{ fmtCount(card.resources.enabled_libraries) }}<template v-if="card.resources.libraries !== null">/{{ card.resources.libraries }}</template> ·
                节点 {{ fmtCount(card.resources.nodes_online) }}<template v-if="card.resources.nodes !== null">/{{ card.resources.nodes }}</template> ·
                {{ card.view_granted ? '可见账号' : '账号未下发' }} · {{ card.download_allowed ? '可下载' : '禁下载' }}<template v-if="card.is_default"> · 默认服</template><template v-if="!card.is_active"> · 已停用</template><template v-if="card.subscription?.auto_renew"> · 自动续订</template>
              </div>
            </div>
          </div>

          <div class="bx-deck-sub">邀请</div>
          <div v-if="!inspDetail" class="bx-mini-record"><b>{{ inspError ? '邀请记录读取失败' : '读取中…' }}</b><div>{{ inspError ? '点上方重试' : '邀请记录随后就到' }}</div></div>
          <div v-else-if="!inspDetail.invitation.invitees.length" class="bx-mini-record">
            <b>还没有邀请</b><div>共 {{ inspDetail.invitation.count }} 人</div>
          </div>
          <template v-else>
            <div v-for="(i, idx) in inspDetail.invitation.invitees" :key="idx" class="deck-line">
              <span class="deck-line-main">{{ i.username }}</span>
              <span class="deck-line-side">{{ fmtDate(i.created_at) }}</span>
            </div>
            <p class="deck-note">共邀请 {{ inspDetail.invitation.count }} 人</p>
          </template>

          <div class="bx-deck-sub">最近关联记录</div>
          <div v-if="latestDevice" class="bx-mini-record">
            <b>
              {{ latestDevice.name || latestDevice.device_id }}<template v-if="latestDevice.client"> · {{ latestDevice.client }}</template>
            </b>
            <div>{{ relAgo(latestDevice.last_seen_at) }}<template v-if="latestDevice.ip"> · {{ latestDevice.ip }}</template></div>
          </div>
          <div v-else class="bx-mini-record">
            <b>{{ inspLoading ? '设备读取中…' : '暂无设备记录' }}</b>
            <div>设备与观看数据都在「订单与设备」分页</div>
          </div>
        </div>

        <!-- ---------- 会员 ---------- -->
        <div v-else-if="deckTab === 'member'" class="deck-pane" role="tabpanel" id="deck-pane-member" aria-labelledby="deck-tab-member">
          <div class="deck-member">
            <div class="deck-member-top">
              <span>当前会员</span>
              <span class="bx-pill" :class="inspDetail?.subscription.active ? 'is-mint' : 'is-mute'">
                {{ inspDetail?.subscription.active ? '生效中' : '无会员' }}
              </span>
            </div>
            <div class="deck-member-plan">
              {{ inspDetail?.subscription.active?.plan_name || '未开通' }}
            </div>
            <div v-if="inspDetail?.subscription.active" class="deck-member-sub">
              {{ fmtDay(inspDetail.subscription.active.start_date) }} → {{ fmtDay(inspDetail.subscription.active.end_date) }}
              · 剩 {{ inspDetail.subscription.active.days_left }} 天
            </div>
            <div v-else class="deck-member-sub">到「订阅套餐」授予，或用会员卡码开通</div>
            <div class="deck-member-acts">
              <button type="button" class="bx-btn bx-btn--primary" @click="openGrant(selectedUser)">授予会员</button>
              <button
                v-if="selectedUser.subscription_id"
                type="button"
                class="bx-btn"
                @click="openExtend(selectedUser)"
              >延长</button>
            </div>
          </div>

          <!-- 授予 / 延长：就地展开的表单卡（不再弹窗） -->
          <form v-if="subForm.mode && subForm.userId === selectedUser.id" class="deck-form" @submit.prevent="submitSub">
            <div class="deck-form-head">
              <b>{{ subForm.mode === 'grant' ? '授予会员' : '延长会员' }}</b>
              <button type="button" class="deck-form-x" aria-label="收起" @click="subForm.mode = ''">收起</button>
            </div>
            <label v-if="subForm.mode === 'grant'" class="deck-field">
              <span>套餐</span>
              <el-select :model-value="subForm.planId" class="w-full" @change="onPlanChange">
                <el-option
                  v-for="p in plans"
                  :key="p.id"
                  :label="`${p.name}（${p.duration_days} 天 / $${p.price}）`"
                  :value="p.id"
                />
              </el-select>
            </label>
            <div v-else class="deck-field">
              <span>当前到期</span>
              <div class="deck-field-static">{{ fmtDay(selectedUser.subscription_end) }}</div>
            </div>
            <label class="deck-field">
              <span>天数</span>
              <el-input-number v-model="subForm.days" :min="1" :max="3650" class="w-full" />
            </label>
            <div class="deck-field">
              <span>预期区间</span>
              <div class="deck-field-static">{{ grantPreview }}</div>
            </div>
            <p v-if="subForm.mode === 'grant' && !plans.length" class="deck-note is-warn">
              还没有可授予的套餐，先去「订阅套餐」页建一个。
            </p>
            <div class="deck-form-acts">
              <el-button size="small" @click="subForm.mode = ''">取消</el-button>
              <el-button size="small" type="primary" :loading="subSaving" native-type="submit">确认</el-button>
            </div>
          </form>

          <div class="bx-deck-sub">订阅记录</div>
          <div v-if="inspLoading" class="bx-mini-record"><b>读取中…</b><div>订阅记录随后就到</div></div>
          <div v-else-if="!inspDetail?.subscription.history.length" class="bx-mini-record">
            <b>暂无订阅记录</b><div>授予或用户自己购买后会出现在这里</div>
          </div>
          <template v-else>
            <div v-for="(h, idx) in inspDetail.subscription.history" :key="idx" class="deck-line">
              <span class="deck-line-main">
                {{ h.plan_name }}
                <span class="deck-line-sub">{{ fmtDay(h.start_date) }} → {{ fmtDay(h.end_date) }}</span>
              </span>
              <span class="bx-pill" :class="h.status === 'active' && h.days_left > 0 ? 'is-mint' : 'is-mute'">
                {{ h.status === 'active' && h.days_left > 0 ? `${h.days_left} 天` : '已结束' }}
              </span>
            </div>
          </template>
        </div>

        <!-- ---------- 订单与设备 ---------- -->
        <div v-else-if="deckTab === 'orders'" class="deck-pane" role="tabpanel" id="deck-pane-orders" aria-labelledby="deck-tab-orders">
          <div class="bx-deck-sub">
            订单 · 累计 ${{ (inspDetail?.orders?.paid_total ?? 0).toFixed(2) }}
          </div>
          <div v-if="inspLoading" class="bx-mini-record"><b>读取中…</b><div>订单与设备随后就到</div></div>
          <div v-else-if="!inspDetail?.orders.subscription.length" class="bx-mini-record">
            <b>暂无订单</b><div>用户充值或订阅后出现在这里</div>
          </div>
          <template v-else>
            <div v-for="o in inspDetail.orders.subscription" :key="o.order_id" class="deck-line">
              <span class="deck-line-main">
                {{ o.item_name }}
                <span class="deck-line-sub">{{ o.order_id }} · {{ fmtDate(o.created_at) }}</span>
              </span>
              <span class="deck-amount">${{ o.amount }}</span>
            </div>
          </template>

          <div class="bx-deck-sub">
            设备 · {{ userDeviceCountText }}
            <button type="button" class="deck-refresh" :disabled="deviceLoading" @click="refreshDetail">刷新</button>
          </div>
          <div v-if="!inspDevices.length" class="bx-mini-record">
            <b>该用户还没有登录设备</b><div>客户端第一次登录后会出现在这里</div>
          </div>
          <div v-else class="deck-devices">
            <div v-for="d in inspDevices" :key="d.device_id" class="deck-device">
              <div class="deck-device-head">
                <b>{{ d.name || d.device_id }}</b>
                <span class="bx-pill" :class="d.is_blocked ? 'is-coral' : 'is-mint'">{{ d.is_blocked ? '已禁用' : '正常' }}</span>
              </div>
              <div class="deck-device-meta">
                {{ d.client || '—' }} · {{ d.ip || '—' }} · {{ relAgo(d.last_seen_at) }}
              </div>
              <div class="deck-device-acts">
                <button
                  type="button"
                  class="bx-btn"
                  :disabled="deviceLoading"
                  @click="toggleUserDevice(d)"
                >{{ d.is_blocked ? '启用' : '禁用' }}</button>
                <button type="button" class="bx-btn is-danger" :disabled="deviceLoading" @click="removeUserDevice(d)">踢下线</button>
              </div>
            </div>
          </div>
        </div>

        <!-- ---------- 安全 ---------- -->
        <div v-else class="deck-pane" role="tabpanel" id="deck-pane-security" aria-labelledby="deck-tab-security">
          <div class="bx-deck-sub">重置密码</div>
          <form v-if="pwdForm.open && pwdForm.userId === selectedUser.id" class="deck-form" @submit.prevent="submitPwd">
            <label class="deck-field">
              <span>新密码（6-64 位）</span>
              <el-input v-model="pwdForm.value" type="password" show-password placeholder="6-64 位" />
            </label>
            <div class="deck-form-acts">
              <el-button size="small" @click="pwdForm.open = false">取消</el-button>
              <el-button size="small" type="primary" :loading="pwdSaving" native-type="submit">确认重置</el-button>
            </div>
          </form>
          <button v-else type="button" class="bx-btn" @click="pwdForm.open = true">
            <KeyRound :size="13" />设置新密码
          </button>

          <div class="bx-deck-sub">管理员权限</div>
          <button type="button" class="bx-btn" :disabled="selectedUser.id === auth.admin?.id" @click="toggleStaff(selectedUser)">
            <ShieldCheck :size="13" />{{ selectedUser.is_staff ? '移除管理员' : '设为管理员' }}
          </button>
          <p v-if="selectedUser.id === auth.admin?.id" class="deck-note">不能修改自己的权限</p>

          <div class="bx-deck-sub">动态验证码</div>
          <UserTotpPanel v-if="deckTab === 'security'" :user-id="selectedUser.id" :username="selectedUser.username" />

          <div class="bx-deck-sub">账号安全凭据</div>
          <UserPasskeyPanel v-if="deckTab === 'security'" :user-id="selectedUser.id" />
        </div>
      </template>
    </BxDeck>
      </div>
</template>

<style scoped>
.w-full { width: 100%; }

/* 授权状态点（只在点上染色，卡片本体不染） */
.grant-dot {
  width: 7px;
  height: 7px;
  border-radius: var(--au-r-full);
  flex-shrink: 0;
  background: var(--au-text-4);
}
.grant-dot.ok { background: var(--bx-mint); }
.grant-dot.warn { background: var(--bx-amber); }

/* ===== 右列面板（2026-12-16：概览 / 会员 / 订单与设备 / 安全） ===== */

/* 分页胶囊：与中心标签条同一枚形状，四个分页一排放下 */
.deck-tabs {
  display: flex;
  gap: 3px;
  margin-top: 12px;
  padding: 3px;
  border: 1px solid var(--bx-line);
  border-radius: 999px;
  background: var(--bx-surface);
}
.deck-tab {
  flex: 1 1 auto;
  min-width: 0;
  padding: 6px 4px;
  border: 0;
  border-radius: 999px;
  background: none;
  color: var(--bx-text-3);
  font-family: inherit;
  font-size: var(--ax-fs-micro);
  font-weight: 700;
  white-space: nowrap;
  cursor: pointer;
  transition: background 160ms ease, color 160ms ease;
}
.deck-tab:hover { color: var(--bx-text-1); }
.deck-tab.on { background: var(--bx-butter); color: var(--bx-butter-ink); }
.deck-tab:focus-visible { outline: 2px solid var(--bx-butter); outline-offset: 2px; }

.deck-pane { margin-top: 10px; }

/* 当前会员：一块实心小卡，套餐名与到期日一眼可见 */
.deck-member {
  padding: 13px 14px;
  border: 1px solid var(--bx-line);
  border-radius: 16px;
  background: var(--bx-card);
}
.deck-member-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  color: var(--bx-text-3);
  font-size: var(--ax-fs-micro);
  font-weight: 700;
}
.deck-member-plan {
  margin-top: 6px;
  font-size: var(--ax-fs-title);
  font-weight: 850;
  letter-spacing: -0.02em;
  color: var(--bx-text-1);
}
.deck-member-sub {
  margin-top: 3px;
  color: var(--bx-text-3);
  font-size: var(--ax-fs-micro);
  line-height: 1.5;
  font-variant-numeric: tabular-nums;
}
.deck-member-acts { display: flex; gap: 8px; margin-top: 11px; }
.deck-member-acts .bx-btn { flex: 1; justify-content: center; }

/* 就地展开的表单卡：面板里长出来的表单，不再弹遮罩 */
.deck-form {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin-top: 10px;
  padding: 13px 14px;
  border: 1px solid var(--au-primary-border);
  border-radius: 16px;
  background: var(--au-primary-soft);
}
.deck-form-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: var(--ax-fs-aux-sm);
  color: var(--bx-text-1);
}
.deck-form-x {
  padding: 2px 8px;
  border: 1px solid var(--bx-line);
  border-radius: 999px;
  background: var(--bx-card);
  color: var(--bx-text-3);
  font-family: inherit;
  font-size: var(--ax-fs-micro);
  cursor: pointer;
}
.deck-form-x:hover { color: var(--bx-text-1); }
.deck-field { display: flex; flex-direction: column; gap: 5px; }
.deck-field > span { color: var(--bx-text-3); font-size: var(--ax-fs-micro); font-weight: 650; }
.deck-field-static {
  padding: 6px 9px;
  border-radius: 10px;
  background: var(--bx-card);
  font-size: var(--ax-fs-aux-sm);
  font-variant-numeric: tabular-nums;
  color: var(--bx-text-1);
}
.deck-form-acts { display: flex; justify-content: flex-end; gap: 8px; margin-top: 2px; }

/* 面板里的一行记录：主线 + 右侧状态 */
.deck-line {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 9px 0;
  border-bottom: 1px solid var(--bx-line-soft);
  font-size: var(--ax-fs-aux-sm);
  color: var(--bx-text-1);
}
.deck-line:last-child { border-bottom: 0; }
.deck-line-main { min-width: 0; display: flex; flex-direction: column; gap: 2px; font-weight: 650; }
.deck-line-sub { color: var(--bx-text-3); font-size: var(--ax-fs-micro); font-weight: 500; font-variant-numeric: tabular-nums; }
.deck-line-side { color: var(--bx-text-3); font-size: var(--ax-fs-micro); font-variant-numeric: tabular-nums; flex-shrink: 0; }
.deck-amount { font-weight: 800; font-variant-numeric: tabular-nums; color: var(--bx-text-1); flex-shrink: 0; }
.deck-note { margin: 8px 0 0; color: var(--bx-text-3); font-size: var(--ax-fs-micro); line-height: 1.6; }
.deck-note.is-warn { color: var(--bx-amber); }

/* 授权汇总：一个服一行，状态点在左、口径在右 */
.deck-grants { display: flex; flex-direction: column; gap: 8px; }
.deck-grant {
  padding: 9px 11px;
  border: 1px solid var(--bx-line);
  border-radius: 13px;
  background: var(--bx-card);
}
.deck-grant-head { display: flex; align-items: center; gap: 7px; font-size: var(--ax-fs-aux-sm); }
.deck-grant-head b { font-weight: 700; color: var(--bx-text-1); }
.deck-grant-head .bx-pill { margin-left: auto; }
.deck-grant-meta { margin-top: 3px; color: var(--bx-text-3); font-size: var(--ax-fs-micro); }

/* 设备行：两块操作按钮在窄列里铺一半 */
.deck-devices { display: flex; flex-direction: column; gap: 8px; }
.deck-device {
  padding: 10px 11px;
  border: 1px solid var(--bx-line);
  border-radius: 13px;
  background: var(--bx-card);
}
.deck-device-head { display: flex; align-items: center; justify-content: space-between; gap: 8px; font-size: var(--ax-fs-aux-sm); }
.deck-device-head b { font-weight: 700; color: var(--bx-text-1); min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.deck-device-meta { margin-top: 3px; color: var(--bx-text-3); font-size: var(--ax-fs-micro); }
.deck-device-acts { display: flex; gap: 6px; margin-top: 8px; }
.deck-device-acts .bx-btn { flex: 1; justify-content: center; padding: 5px 10px; }

.deck-refresh {
  margin-left: 8px;
  padding: 1px 8px;
  border: 1px solid var(--bx-line);
  border-radius: 999px;
  background: var(--bx-card);
  color: var(--bx-text-3);
  font-family: inherit;
  font-size: var(--ax-fs-micro);
  cursor: pointer;
}
.deck-refresh:hover { color: var(--bx-text-1); }
.deck-refresh:disabled { opacity: 0.5; cursor: not-allowed; }

/* 面板里的按钮补齐两种语气（全局只有 .bx-btn / .bx-btn--primary） */


@media (max-width: 1024px) {
  /* 面板在手机上变成整宽一列：标题、分页、内容都铺满 */
  .deck-tabs { overflow-x: auto; }
}
</style>
