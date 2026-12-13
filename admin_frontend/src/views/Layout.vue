<script setup lang="ts">
/**
 * 管理后台外壳（视觉重构，2026-12-13）
 *
 * 结构：左侧栏 248px（品牌区 + 两直达 + 五个可折叠分区 + 管理员卡贴底，
 * ≤940px 收窄 212px、≤650px 变抽屉 + 遮罩）+ 顶栏 60px（面包屑 +
 * ⌘K 命令搜索 + 外观切换）+ 内容区 max-width 1240px。壳的全部样式在
 * styles/ax-admin.css 的 sd- 一节，本文件不写字号字面量（契约脚本规则 6）。
 *
 * 导航按五个域分组（总览与监控 / 用户与风控 / 商业与运营 / 媒体与内容 /
 * 系统与节点），46 个入口一个不少、路径不变：分组只是「找得到」的组织方式，
 * 页面本身的搜索与深链照旧。无独立路由的页面挂宿主页标签：
 * 云盘账号 = 服务器页 ?tab=storage、双盘审计 = 操作日志页 ?tab=audit、
 * 会员码已并入码管理页（Codes 本页即会员卡码）。
 *
 * 功能与旧壳一一对应、一个不少：⌘K 命令面板（页面命令由导航生成）、
 * 修改密码、免登录链接、管理员菜单、工单插件入口显隐、服信息预载、
 * 抽屉焦点陷阱 / 滚动锁 / Esc 关闭、超管限定项锁标记。
 * 外观切换恢复（默认深色不变）：顶栏太阳 / 月亮按钮，口径与用户端一致，
 * 三档偏好存 localStorage('aetrix-theme')（composables/useTheme.ts）。
 */
import { computed, nextTick, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { formatServerTime } from '@/utils/serverTime'
import { RouterView, RouterLink, useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { toAdminError } from '@/utils/errorMessage'
import {
  LayoutDashboard, Clock, Users, Package, Ticket, Settings, Server,
  Menu, X, RefreshCw, LogOut, KeyRound, ExternalLink,
  Lock, Wallet, Crown, MessageSquareDashed, Link2,
  TriangleAlert, ScrollText, Smartphone, MonitorCog, MonitorOff, ShieldAlert, Ban, Library, Eye,
  Image as ImageIcon,
  Database, Megaphone, Receipt, TicketPercent, UserPlus, KeySquare,
  UserCog, Activity,
  MonitorSmartphone, ListChecks, Flag, Gauge, Heart, Clapperboard, Flame, Captions,
  MonitorPlay, Copy, Puzzle, HardDrive, Search, Sun, Moon, ChevronDown } from 'lucide-vue-next'
import {
  changePassword,
  disableMagicLink,
  fetchIdentifyReviewTasks,
  fetchMagicLinkStatus,
  fetchOverview,
  fetchPluginStates,
  generateMagicLink,
  type MagicLinkStatus,
} from '@/api/admin'
import { fetchEconomyStats } from '@/api/economy'
import { useAuthStore } from '@/stores/auth'
import { useRealmStore } from '@/stores/realm'
import { useFocusTrap } from '@/composables/useFocusTrap'
import { useAdminTheme } from '@/composables/useTheme'
import CommandPalette, { type PaletteItem } from '@/components/CommandPalette.vue'
// 站名 / Logo 来自「站点与品牌」能力（改完刷新即生效，不用重新构建）
import { branding, siteName } from '@/composables/branding'

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const realm = useRealmStore()

/** 当前账号是不是超级管理员（角色见 backend/admin_roles.py）：只影响导航上的标记 */
const isSuper = computed(() => auth.admin?.is_super !== false)
/** 为什么有些入口标着锁：不是 super 时那些页面只能看、不能改 */
const SUPER_ONLY_HINT = '需要超级管理员角色：可以查看，保存会被服务端拒绝'
/** 侧边栏里的角色名（来自后端 /auth/me）：以前写死「超级管理员」，有角色后就不再真实了 */
const roleLabel = computed(() => auth.admin?.role_label || '超级管理员')

const drawerOpen = ref(false)

// ==================== 外观切换（深色 obsidian / 浅色 alabaster） ====================
// 口径与用户端同一套：三档偏好（system / light / dark）存 localStorage，
// 实际生效只有深浅两档，切换只改 html[data-theme]（令牌层自己跟着换）。
const { resolved: themeResolved, setPreference: setThemePreference } = useAdminTheme()
const isDarkTheme = computed(() => themeResolved.value !== 'light')
const themeToggleHint = computed(() =>
  isDarkTheme.value ? '切换到浅色外观' : '切换到深色外观',
)
function toggleTheme() {
  setThemePreference(isDarkTheme.value ? 'light' : 'dark')
}

/** 抽屉断点与设计稿一致（≤650px）：CSS 管形态，这里管焦点陷阱与滚动锁的启停 */
const isDrawerWidth = ref(false)
let drawerMql: MediaQueryList | null = null
function onDrawerMqlChange(e: MediaQueryListEvent) {
  isDrawerWidth.value = e.matches
}

/** 移动端抽屉模式下的 focus trap：窄屏侧边栏是覆盖层抽屉，Tab 不能跑到背后去 */
const sidebarRef = ref<HTMLElement | null>(null)
const sidebarTrapActive = computed(() => drawerOpen.value && isDrawerWidth.value)
useFocusTrap(sidebarRef, sidebarTrapActive)

interface NavItem {
  /** 路由 path（带标签的入口另有 to/tab） */
  path: string
  label: string
  /** 侧边栏 / 命令面板里这一项的图标 */
  icon: unknown
  /** 实际跳转目标（缺省 = path）；宿主页标签入口带 ?tab= */
  to?: string
  /** 宿主页标签入口的 tab 值：高亮判定按 query 对齐，不与同 path 的正页互抢 */
  tab?: string
  /** 仅超级管理员可写（v2.26.0）：其他角色能看，改不了——入口上直接标出来 */
  superOnly?: boolean
  /** 待处理队列角标（四队列计数合计，取不到数不显示） */
  badge?: boolean
}

interface NavGroup {
  title: string
  items: NavItem[]
}

/** 顶部两直达：运营总览 + 待处理队列（属于「总览与监控」域，常看所以提到分区之上） */
const directItems: NavItem[] = [
  { path: '/', label: '运营总览', icon: LayoutDashboard },
  { path: '/queue', label: '待处理队列', icon: Clock, badge: true },
]

/**
 * 导航分区（五个域，2026-12-13 重组）：
 *   总览与监控 · 用户与风控 · 商业与运营 · 媒体与内容 · 系统与节点
 *
 * 原则：按「你在管什么」分组，不按实现分层——同一个人要连着看的页面在
 * 同一组里。路径与权限标记与旧壳一致，46 个入口一个不少，只换归属。
 * 每组的条目数在组头右侧标出来，收起时也知道里面有多少东西。
 */
const navGroups: NavGroup[] = [
  {
    title: '总览与监控',
    items: [
      // 系统健康：服务健康＋健康总览合并为一页，导航只留一个入口
      { path: '/health', label: '系统健康', icon: Activity },
      // 任务总览：所有后台任务一页看完（状态/进度/开关）
      { path: '/tasks', label: '后台任务', icon: ListChecks },
      // 4K 探针结果：真机探针回传记录只读查看
      { path: '/probe-4k', label: '4K 探针结果', icon: Gauge },
    ],
  },
  {
    title: '用户与风控',
    items: [
      { path: '/users', label: '用户', icon: Users },
      // 用户收藏查看（二期缺口项 6）：按用户只读查看收藏
      { path: '/user-favorites', label: '用户收藏', icon: Heart },
      { path: '/devices', label: '设备与安全', icon: Smartphone },
      { path: '/login-logs', label: '登录日志', icon: ScrollText },
      { path: '/tickets', label: '工单', icon: Ticket },
      { path: '/media-seek', label: '求片管理', icon: MessageSquareDashed },
      // 等级治理：举报终审队列 + 治理停权（冻结/举报/停权/可见性四个子页在本页标签里）
      { path: '/governance', label: '举报与停权', icon: Flag },
      // 防共享：跨城市轨迹 + 同播检测；「处置」档会停用账号 → 仅超管可改
      { path: '/share-guard', label: '防共享', icon: ShieldAlert, superOnly: true },
      // 访问拦截：UA 关键词 + IP 归属地；一旦打开直接影响所有人能否访问 → 仅超管可改
      { path: '/access-guard', label: '访问拦截', icon: Ban, superOnly: true },
      // 播放器登录黑名单：命中的播放器在客户端登录环节被拒。后端未收超管名单，运营可改
      { path: '/player-blacklist', label: '播放器黑名单', icon: MonitorOff },
      // 弹幕治理：弹幕列表/删除＋用户禁言
      { path: '/danmaku-admin', label: '弹幕治理', icon: Ban },
    ],
  },
  {
    title: '商业与运营',
    items: [
      { path: '/subscriptions', label: '订阅权益', icon: Crown },
      { path: '/goods', label: '订阅套餐', icon: Package },
      // 团队管理（2026-11-18 重建批 3）：购买制团队列表＋开通＋配置
      { path: '/teams', label: '团队管理', icon: Users },
      { path: '/orders', label: '订单与退款', icon: Receipt },
      { path: '/wallet', label: '钱包管理', icon: Wallet },
      // 码管理本页即会员卡码（Codes.vue 只剩会员码分区），会员码不另设入口
      { path: '/codes', label: '码管理', icon: KeySquare },
      { path: '/coupons', label: '优惠券', icon: TicketPercent },
      { path: '/invitations', label: '邀请管理', icon: UserPlus },
    ],
  },
  {
    title: '媒体与内容',
    items: [
      { path: '/emby', label: '媒体库', icon: Library },
      // 图片与顺序：媒体库页的支线（海报墙顺序与图片），新架构里回到导航
      { path: '/media-library', label: '图片与顺序', icon: ImageIcon },
      // 谁能看到哪些库（服务器默认范围 + 指定用户覆盖）：默认关闭，不改现有行为
      { path: '/library-scope', label: '可见范围', icon: Eye },
      // 人物条目管理：同一个人被刮成两份时在这里改名 / 合并
      { path: '/people', label: '人物管理', icon: Users },
      // 条目级的元数据（重刮 / 绑定 TMDB / 补全进度）
      { path: '/metadata-sources', label: '元数据来源', icon: Database },
      // 识别审查：自动刮削认不准（有候选没过置信线）的条目带证据排队
      { path: '/identify-review', label: '识别审查', icon: ListChecks },
      // 缺集清单：哪部剧缺哪几集、缺了多久、几个人在求补
      { path: '/missing-episodes', label: '缺集清单', icon: ListChecks },
      // 字幕管理：已入库字幕轨（内嵌＋外挂）的只读盘点
      { path: '/subtitles', label: '字幕管理', icon: Captions },
      // 转存变体：转存副本登记/任务观测＋条目级手动转存与解绑
      { path: '/transfer-variants', label: '转存变体', icon: Copy },
      // 追剧订阅管理：全站追剧订阅列表＋管理员代取消
      { path: '/series-follows', label: '追剧订阅', icon: Clapperboard },
      // 一起看管理：活房间观测 + 强制关房（写审计）
      { path: '/watch-together', label: '一起看管理', icon: MonitorPlay },
      // 热搜管理：热搜榜置顶/下榜/删词
      { path: '/search-hot', label: '热搜管理', icon: Flame },
      // 双盘审计台账在操作日志页的双盘审计标签（旧 /admin/audit 也跳到该标签）
      { path: '/logs', label: '双盘审计', icon: ScrollText, to: '/logs?tab=audit', tab: 'audit' },
    ],
  },
  {
    title: '系统与节点',
    items: [
      { path: '/servers', label: '服务器', icon: Server },
      // 云盘账号（115 / GDrive）是服务器页的「存储账号」标签，不另占路由
      { path: '/servers', label: '云盘账号', icon: HardDrive, to: '/servers?tab=storage', tab: 'storage' },
      // 线路管理（2026-11-19）：播放线路的配额/用量按大类一页管完
      { path: '/lines', label: '线路管理', icon: Gauge },
      // 操作日志：页内含「双盘审计」标签（双盘审计入口在媒体与内容组）
      { path: '/logs', label: '操作日志', icon: ScrollText },
      { path: '/settings', label: '系统设置', icon: Settings, superOnly: true },
      { path: '/admins', label: '管理员与权限', icon: UserCog, superOnly: true },
      { path: '/api-keys', label: 'API Key', icon: KeyRound, superOnly: true },
      { path: '/plugins', label: '插件管理', icon: Puzzle },
      { path: '/announcements', label: '公告管理', icon: Megaphone },
      // 官网内容：落地页整页文案编辑（首屏/合作方/卖点）
      { path: '/landing-content', label: '官网内容', icon: MonitorSmartphone },
      // 客户端能做什么（转码 / 清晰度 / 准入 / 下载与设备）
      { path: '/client-policy', label: '客户端策略', icon: MonitorCog, superOnly: true },
    ],
  },
]

/** 全部导航项（直达 + 各组）：高亮让位判定与命令面板共用这一份 */
const allItems: NavItem[] = [...directItems, ...navGroups.flatMap((g) => g.items)]

/** 插件入口显隐（G4）：工单插件禁用/卸载时菜单里不留入口；
 * 状态未回前按启用处理（与后端 /api/site/plugins 回落口径一致） */
const ticketsPluginEnabled = ref(true)

function navItems(items: NavItem[]): NavItem[] {
  if (ticketsPluginEnabled.value) return items
  return items.filter((i) => i.path !== '/tickets')
}

// ==================== 分组折叠（设计稿：默认全展开，+/− 切换，记 localStorage） ====================

const NAV_CLOSED_GROUPS_KEY = 'aetrix.admin.sd_closed_groups'
const closedGroups = ref<Set<string>>(new Set())
try {
  const raw = localStorage.getItem(NAV_CLOSED_GROUPS_KEY)
  if (raw) {
    const arr = JSON.parse(raw)
    if (Array.isArray(arr)) {
      closedGroups.value = new Set(arr.filter((x): x is string => typeof x === 'string'))
    }
  }
} catch {
  /* 存取不可用时不拦使用，本次会话内仍可折叠 */
}

function isGroupOpen(group: NavGroup): boolean {
  return !closedGroups.value.has(group.title)
}

function toggleGroup(group: NavGroup) {
  const next = new Set(closedGroups.value)
  if (next.has(group.title)) next.delete(group.title)
  else next.add(group.title)
  closedGroups.value = next
  try {
    localStorage.setItem(NAV_CLOSED_GROUPS_KEY, JSON.stringify([...next]))
  } catch {
    /* 写不进去不影响本次切换 */
  }
}

// ==================== 待处理队列角标（四队列计数合计） ====================

/** 四项计数全部取到才显示角标；任一接口失败就不显示（不拿半截数字误导） */
const queueCount = ref<number | null>(null)

async function loadQueueCount() {
  try {
    const [overview, economy, identify] = await Promise.all([
      fetchOverview(),
      fetchEconomyStats(),
      fetchIdentifyReviewTasks('pending', 1, 1),
    ])
    queueCount.value =
      overview.tickets.open + overview.media_seeks.pending + economy.orders.pending + identify.total
  } catch {
    queueCount.value = null
  }
}

// ==================== 当前页与面包屑 ====================

const pageTitle = computed(() => (route.meta.title as string) || '管理后台')

/** 当前页所属分区（面包屑的上一级）：与侧栏、命令面板同源，不维护第二份 */
const activeGroupTitle = computed(() => {
  if (navItems(directItems).some(isItemActive)) return navGroups[0]?.title || ''
  return navGroups.find((g) => navItems(g.items).some(isItemActive))?.title || ''
})

/**
 * 当前路由的「规范路径」：别名按命中的路由记录取声明的 path，
 * 否则走别名进来的页面在侧边栏里没有高亮、也找不到所属分组。
 */
const canonicalPath = computed(() => {
  const rec = route.matched[route.matched.length - 1]
  const p = rec?.path || route.path
  return p.startsWith('/') ? p : `/${p}`
})

/** 当前页判定：总览只认精确的 /，其它入口认自己及子路径；
 * 带 tab 的入口只认自己那个标签，同 path 的正页在落在兄弟标签时让位 */
function isItemActive(item: NavItem): boolean {
  const cur = canonicalPath.value
  if (item.path === '/') return cur === '/'
  if (cur !== item.path && !cur.startsWith(`${item.path}/`)) return false
  const tab = route.query.tab as string | undefined
  if (item.tab) return tab === item.tab
  const siblings = allItems.filter((i) => i.path === item.path && i.tab)
  if (siblings.length && siblings.some((s) => tab === s.tab)) return false
  return true
}

// ==================== 抽屉 ====================

function closeDrawer() {
  drawerOpen.value = false
}

watch([drawerOpen, isDrawerWidth], ([open, drawer]) => {
  // 抽屉打开时锁住背景滚动（否则手机上滚的是底下的内容）
  document.body.style.overflow = open && drawer ? 'hidden' : ''
})

// 窗口从窄屏拉宽到桌面：侧边栏变回常驻，抽屉状态（与背景滚动锁）一并复位
watch(isDrawerWidth, (drawer) => {
  if (!drawer) closeDrawer()
})

function onKeydown(e: KeyboardEvent) {
  // ⌘K / Ctrl+K：全局命令搜索。面板自己会处理 Esc / 方向键 / Enter，
  // 这里只管开关（开着的时候按一下是收起来）
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
    e.preventDefault()
    paletteOpen.value = !paletteOpen.value
    // 命令面板与侧边栏抽屉都是浮层：开着抽屉时开面板，先把抽屉收掉，不叠两层遮罩
    if (paletteOpen.value) closeDrawer()
    return
  }
  if (e.key === 'Escape' && !paletteOpen.value) closeDrawer()
}

// ==================== 全局命令搜索（Phase 5） ====================

const paletteOpen = ref(false)

/** 命令面板里的「常用定位」：与总览待办用同一套深链，落地页筛选口径一致 */
const QUICK_JUMPS: PaletteItem[] = [
  { id: 'jump-queue', label: '待处理队列', group: '常用定位', to: '/queue', icon: Clock, hint: '四队列计数与最近条目' },
  { id: 'jump-tickets', label: '待处理工单', group: '常用定位', to: '/tickets?status=open', icon: Ticket, hint: '只看进行中的工单' },
  { id: 'jump-seeks', label: '待审求片', group: '常用定位', to: '/media-seek?status=pending', icon: MessageSquareDashed, hint: '只看待审核的求片' },
  { id: 'jump-orders', label: '待支付订单', group: '常用定位', to: '/orders?status=pending', icon: Wallet, hint: '只看待支付的订单' },
  { id: 'jump-expiring', label: '7 天内到期订阅', group: '常用定位', to: '/subscriptions?status=expiring', icon: Crown, hint: '续费窗口里的会员' },
]

/** 侧边栏的页面清单——命令面板不维护第二份 */
const pageCommands = computed<PaletteItem[]>(() => {
  const items: PaletteItem[] = []
  const push = (item: NavItem, groupTitle: string) => {
    // 超级管理员限定的页与侧边栏同一个口径：
    // 不藏起来（藏了就找不到了），但在提示里说清「进去也没用」
    const locked = Boolean(item.superOnly) && !isSuper.value
    items.push({
      id: `page-${item.to ?? item.path}`,
      label: item.label,
      group: groupTitle,
      to: item.to ?? item.path,
      icon: item.icon,
      hint: locked ? SUPER_ONLY_HINT : (item.to ?? item.path),
      keywords: locked ? '仅超级管理员' : undefined,
    })
  }
  for (const item of navItems(directItems)) push(item, '直达')
  for (const group of navGroups) {
    for (const item of navItems(group.items)) push(item, group.title)
  }
  return items
})

const actionCommands = computed<PaletteItem[]>(() => [
  { id: 'act-refresh', label: '刷新当前页', group: '操作', icon: RefreshCw, hint: '重新加载整页' },
  { id: 'act-theme', label: '切换外观', group: '操作', icon: Sun, hint: isDarkTheme.value ? '深色 → 浅色' : '浅色 → 深色' },
  { id: 'act-password', label: '修改密码', group: '操作', icon: KeyRound, hint: '当前管理员账号' },
  { id: 'act-magic', label: '免登录链接', group: '操作', icon: Link2, hint: '当前管理员账号' },
  { id: 'act-logout', label: '退出登录', group: '操作', icon: LogOut, hint: '清掉本地会话', danger: true },
  { id: 'act-danger', label: '危险操作', group: '操作', icon: TriangleAlert, hint: '熔断器 / 缓存 / 日志', keywords: '清理 清空 删除' },
].map((item) => ({ ...item, run: actionRun(item.id) })))

/** 动作命令统一走一张表 → 实际执行；`act-danger` 走深链（给 useQueryFilter 接住） */
function actionRun(id: string): () => void {
  if (id === 'act-refresh') return refreshPage
  if (id === 'act-theme') return toggleTheme
  if (id === 'act-password') return openPwdDialog
  if (id === 'act-magic') return openMagicDialog
  if (id === 'act-danger') return () => router.push({ name: 'Settings', query: { tab: 'danger' } })
  return logout
}

const paletteItems = computed<PaletteItem[]>(() => [
  ...(ticketsPluginEnabled.value
    ? QUICK_JUMPS
    : QUICK_JUMPS.filter((j) => j.id !== 'jump-tickets')),
  ...pageCommands.value,
  ...actionCommands.value,
])

function onPaletteRun(item: PaletteItem) {
  if (item.to) {
    // 同一页只改 query 时 vue-router 不会重建组件，所以关面板 + 让目标页自己 watch query
    router.push(item.to)
    return
  }
  item.run?.()
}

// 切路由就收起抽屉（窄屏）
watch(
  () => route.path,
  () => closeDrawer(),
)

function refreshPage() {
  router.go(0)
}

function logout() {
  auth.logout()
  router.push('/login')
}

// ==================== 修改密码 ====================

const pwdVisible = ref(false)
const pwdLoading = ref(false)
const pwdForm = reactive({ old_password: '', new_password: '', confirm: '' })

function openPwdDialog() {
  pwdForm.old_password = ''
  pwdForm.new_password = ''
  pwdForm.confirm = ''
  pwdVisible.value = true
}

async function submitPwd() {
  if (pwdForm.new_password.length < 6) {
    ElMessage.warning('新密码至少 6 位')
    return
  }
  if (pwdForm.new_password !== pwdForm.confirm) {
    ElMessage.warning('两次输入的新密码不一致')
    return
  }
  pwdLoading.value = true
  try {
    await changePassword({ old_password: pwdForm.old_password, new_password: pwdForm.new_password })
    ElMessage.success('密码已修改，请重新登录')
    pwdVisible.value = false
    auth.logout()
    router.push('/login')
  } catch (e) {
    ElMessage.error(toAdminError(e, '修改失败'))
  } finally {
    pwdLoading.value = false
  }
}

function onAdminCommand(cmd: string) {
  if (cmd === 'password') openPwdDialog()
  else if (cmd === 'magic') openMagicDialog()
  else if (cmd === 'logout') logout()
}

// ==================== 免登录链接 ====================

const magicVisible = ref(false)
const magicLoading = ref(false)
const magicStatus = ref<MagicLinkStatus | null>(null)
/** 生成那一刻的明文链接：只活在本弹窗打开期间，关掉即清，平时页面不回显 */
const magicFreshUrl = ref('')
/** 生成/停用是「给自己发凭据」，服务端只给超管；界面先置灰，免得点了才吃 403 */
const magicCanManage = computed(() => !!auth.admin?.is_super)

function fmtMagicTime(raw: string | null | undefined): string {
  if (!raw) return '从未'
  return formatServerTime(raw, true) || '从未'
}

async function loadMagicStatus() {
  magicLoading.value = true
  try {
    magicStatus.value = await fetchMagicLinkStatus()
  } catch (e) {
    ElMessage.error(toAdminError(e, '读取免登录链接状态失败'))
  } finally {
    magicLoading.value = false
  }
}

function openMagicDialog() {
  magicFreshUrl.value = ''
  magicVisible.value = true
  void loadMagicStatus()
}

async function submitGenerateMagic() {
  if (magicStatus.value?.state === 'active') {
    // 重新生成会让旧链接立即失效：二次确认，防手滑把已存好的链接作废
    try {
      await ElMessageBox.confirm(
        '重新生成后，旧链接会立即失效，只有新链接能用。确定要重新生成吗？',
        '重新生成免登录链接',
        { confirmButtonText: '重新生成', cancelButtonText: '取消', type: 'warning' },
      )
    } catch {
      return
    }
  }
  magicLoading.value = true
  try {
    const res = await generateMagicLink()
    // 后端按 site_url 拼绝对地址；站点地址未配置时回的是相对路径，按当前源补全
    magicFreshUrl.value = res.url.startsWith('http')
      ? res.url
      : `${window.location.origin}${res.url}`
    ElMessage.success('免登录链接已生成，只显示这一次，请妥善保存')
    await loadMagicStatus()
  } catch (e) {
    ElMessage.error(toAdminError(e, '生成免登录链接失败'))
  } finally {
    magicLoading.value = false
  }
}

async function submitDisableMagic() {
  try {
    await ElMessageBox.confirm(
      '停用后，这条免登录链接将不能再进入后台（之后可以重新生成）。确定停用吗？',
      '停用免登录链接',
      { confirmButtonText: '停用', cancelButtonText: '取消', type: 'warning' },
    )
  } catch {
    return
  }
  magicLoading.value = true
  try {
    await disableMagicLink()
    magicFreshUrl.value = ''
    ElMessage.success('免登录链接已停用')
    await loadMagicStatus()
  } catch (e) {
    ElMessage.error(toAdminError(e, '停用免登录链接失败'))
  } finally {
    magicLoading.value = false
  }
}

async function copyMagicUrl() {
  try {
    await navigator.clipboard.writeText(magicFreshUrl.value)
    ElMessage.success('链接已复制')
  } catch {
    ElMessage.warning('复制失败，请手动选中链接复制')
  }
}

const initial = computed(() => (auth.admin?.username || 'A').charAt(0).toUpperCase())
/** 品牌标：站点名首字（设计稿的字母块形态）；有 Logo 时用 Logo 图 */
const brandInitial = computed(() => (siteName() || 'A').charAt(0).toUpperCase())

/**
 * 当前项滚入视野：侧栏分组多、当前页可能在可视区之下；只在必要时滚
 * （block: 'nearest'），本来就看得见的项不动。
 */
function scrollActiveIntoView() {
  nextTick(() => {
    document.querySelector('.sd-navlink.active')?.scrollIntoView({ block: 'nearest' })
  })
}

onMounted(() => {
  window.addEventListener('keydown', onKeydown)
  if (typeof window !== 'undefined' && window.matchMedia) {
    drawerMql = window.matchMedia('(max-width: 650px)')
    isDrawerWidth.value = drawerMql.matches
    drawerMql.addEventListener('change', onDrawerMqlChange)
  }
  // 插件入口显隐（工单）：状态接口失败时 fetchPluginStates 回落空表、
  // 缺失即按启用处理，不会误藏
  void fetchPluginStates().then((states) => {
    const s = states['aetrix.tickets']
    if (s) ticketsPluginEnabled.value = s.enabled
  })
  // 队列角标：四项计数合计，取不到就不显示
  void loadQueueCount()
  // 服信息（单服：各页作用域都取这唯一一个服）；失败不阻断后台
  realm.load().catch(() => undefined)
  // 管理员身份已由路由守卫里的 auth.ensureSession() 向 /auth/me 核对过（一次页面加载一次），
  // 这里不再重复请求一遍
  scrollActiveIntoView()
})

watch(() => route.path, () => scrollActiveIntoView())

onUnmounted(() => {
  window.removeEventListener('keydown', onKeydown)
  drawerMql?.removeEventListener('change', onDrawerMqlChange)
  document.body.style.overflow = ''
})
</script>

<template>
  <div class="sd-shell admin-layout" :class="{ 'menu-open': drawerOpen }">
    <!-- 侧边栏：宽屏常驻，≤650px 变抽屉 -->
    <aside
      ref="sidebarRef"
      class="sd-aside"
      :role="isDrawerWidth ? 'dialog' : undefined"
      :aria-modal="isDrawerWidth ? 'true' : undefined"
      aria-label="管理导航"
    >
      <!-- 品牌区：字母块 / Logo + 站名 + OPERATIONS CONSOLE -->
      <div class="sd-brand">
        <RouterLink to="/" class="sd-brand" style="padding: 0; text-decoration: none" @click="closeDrawer">
          <span class="sd-brandmark">
            <img v-if="branding.logo_url" :src="branding.logo_url" :alt="branding.site_name" />
            <template v-else>{{ brandInitial }}</template>
          </span>
          <span class="sd-brand-text">
            <span class="sd-brandname">{{ siteName() }}</span>
            <span class="sd-brandmeta" style="display: block">OPERATIONS CONSOLE</span>
          </span>
        </RouterLink>
        <button class="sd-close-nav" aria-label="关闭导航" @click="closeDrawer">
          <X :size="16" />
        </button>
      </div>

      <nav aria-label="后台页面">
        <!-- 顶部两直达 -->
        <div class="sd-nav">
          <RouterLink
            v-for="item in navItems(directItems)"
            :key="item.path"
            :to="item.to ?? item.path"
            class="sd-navlink"
            :class="{ active: isItemActive(item) }"
            :aria-current="isItemActive(item) ? 'page' : undefined"
            @click="closeDrawer"
          >
            <span class="sd-ico"><component :is="item.icon" /></span>
            <span class="sd-navlabel">{{ item.label }}</span>
            <span v-if="item.badge && queueCount != null" class="sd-badge-num">{{ queueCount }}</span>
          </RouterLink>
        </div>

        <!-- 可折叠分区（默认展开，+/− 切换，组头标出条目数） -->
        <section v-for="group in navGroups" :key="group.title" class="sd-group">
          <button
            type="button"
            class="sd-group-head"
            :aria-expanded="isGroupOpen(group)"
            :aria-label="`${group.title}（${navItems(group.items).length} 个页面）`"
            @click="toggleGroup(group)"
          >
            <span class="sd-group-name">{{ group.title }}</span>
            <span class="sd-group-count">{{ navItems(group.items).length }}</span>
            <span class="sd-group-sign" :class="{ 'is-closed': !isGroupOpen(group) }" aria-hidden="true">
              <ChevronDown :size="13" />
            </span>
          </button>
          <div v-show="isGroupOpen(group)" class="sd-nav">
            <RouterLink
              v-for="item in navItems(group.items)"
              :key="item.to ?? item.path"
              :to="item.to ?? item.path"
              class="sd-navlink"
              :class="{ active: isItemActive(item) }"
              :aria-current="isItemActive(item) ? 'page' : undefined"
              @click="closeDrawer"
            >
              <span class="sd-ico"><component :is="item.icon" /></span>
              <span class="sd-navlabel">{{ item.label }}</span>
              <span v-if="item.superOnly && !isSuper" class="sd-super-lock" :title="SUPER_ONLY_HINT">
                <Lock />
              </span>
            </RouterLink>
          </div>
        </section>
      </nav>

      <!-- 管理员卡贴底：点开是账号菜单（改密 / 免登 / 回前台 / 退出）。
           贴底的 margin-top:auto 挂在下拉包裹层上（.sd-admin-dropdown）：
           aside 是 flex 列，真正的 flex 子元素是包裹层而非卡片本身 -->
      <el-dropdown class="sd-admin-dropdown" trigger="click" @command="onAdminCommand">
        <div class="sd-admin-card" role="button" tabindex="0" :title="`${auth.admin?.username || '管理员'} · 账号菜单`">
          <span class="sd-avatar">{{ initial }}</span>
          <span style="min-width: 0">
            <span class="sd-admin-name" style="display: block">{{ auth.admin?.username || '管理员' }}</span>
            <span class="sd-admin-role" style="display: block">{{ roleLabel }}</span>
          </span>
        </div>
        <template #dropdown>
          <el-dropdown-menu>
            <el-dropdown-item command="password">
              <KeyRound :size="15" style="margin-right: 8px" />修改密码
            </el-dropdown-item>
            <el-dropdown-item command="magic">
              <Link2 :size="15" style="margin-right: 8px" />免登录链接
            </el-dropdown-item>
            <!-- 回到前台是浏览器级跳转（用户端在根路径），用原生链接不用 router -->
            <li class="el-dropdown-menu__item">
              <a href="/" style="display: inline-flex; align-items: center; color: inherit; text-decoration: none">
                <ExternalLink :size="15" style="margin-right: 8px" />回到前台
              </a>
            </li>
            <el-dropdown-item command="logout" divided>
              <LogOut :size="15" style="margin-right: 8px" />退出登录
            </el-dropdown-item>
          </el-dropdown-menu>
        </template>
      </el-dropdown>
    </aside>

    <!-- 抽屉遮罩（≤650px 点它关闭） -->
    <button v-if="drawerOpen" class="sd-shade" aria-label="关闭菜单" @click="closeDrawer" />

    <!-- 主区域 -->
    <div class="sd-main">
      <header class="sd-topbar">
        <div class="sd-crumb">
          <button class="sd-iconbtn sd-mobile-toggle" aria-label="打开导航菜单" @click="drawerOpen = true">
            <Menu />
          </button>
          <template v-if="activeGroupTitle">
            <span class="sd-crumb-group">{{ activeGroupTitle }}</span>
            <span class="sd-crumb-sep" aria-hidden="true">/</span>
          </template>
          <strong>{{ pageTitle }}</strong>
        </div>
        <div class="sd-top-actions">
          <!-- 命令搜索：点开既有命令面板（⌘K / Ctrl+K 同效） -->
          <button
            class="sd-kbd"
            title="命令搜索（⌘K / Ctrl+K）"
            aria-label="命令搜索"
            @click="paletteOpen = true; closeDrawer()"
          >
            <span class="sd-kbd-icon"><Search /></span>
            <span class="sd-kbd-label">搜索页面或操作</span>
            <kbd class="sd-kbd-keys">⌘K</kbd>
          </button>
          <!-- 外观切换：深色 obsidian ↔ 浅色 alabaster（默认深色不变） -->
          <button
            class="sd-iconbtn"
            :title="themeToggleHint"
            :aria-label="themeToggleHint"
            @click="toggleTheme"
          >
            <Sun v-if="isDarkTheme" />
            <Moon v-else />
          </button>
        </div>
      </header>

      <main class="sd-content admin-content">
        <div class="sd-wrap">
          <RouterView />
        </div>
      </main>
    </div>

    <CommandPalette
      v-model="paletteOpen"
      :items="paletteItems"
      @run="onPaletteRun"
    />

    <el-dialog v-model="pwdVisible" title="修改密码" width="min(420px, 92vw)">
      <el-form label-position="top" @submit.prevent>
        <el-form-item label="当前密码">
          <el-input v-model="pwdForm.old_password" type="password" show-password placeholder="请输入当前密码" />
        </el-form-item>
        <el-form-item label="新密码">
          <el-input v-model="pwdForm.new_password" type="password" show-password placeholder="至少 6 位" />
        </el-form-item>
        <el-form-item label="确认新密码">
          <el-input v-model="pwdForm.confirm" type="password" show-password placeholder="再次输入新密码" />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="pwdVisible = false">取消</el-button>
        <el-button type="primary" :loading="pwdLoading" @click="submitPwd">确认修改</el-button>
      </template>
    </el-dialog>

    <el-dialog
      v-model="magicVisible"
      title="免登录链接"
      width="min(480px, 92vw)"
      @closed="magicFreshUrl = ''"
    >
      <div v-loading="magicLoading">
        <p style="margin: 0 0 16px; line-height: 1.6">
          凭这条链接可以直接进入管理后台（进入的是你当前这个账号），不用输账号密码。
          请像密码一样保管，不要发给任何人；怀疑泄露时重新生成，旧链接会立即失效。
        </p>
        <el-form label-position="top" @submit.prevent>
          <el-form-item label="当前状态">
            <span v-if="magicStatus?.state === 'active'">
              已启用 · 绑定账号 {{ magicStatus.username }} · 生成于
              {{ fmtMagicTime(magicStatus.created_at) }} · 上次使用
              {{ fmtMagicTime(magicStatus.last_used_at) }}
            </span>
            <span v-else-if="magicStatus?.state === 'disabled'">已停用</span>
            <span v-else>未生成</span>
          </el-form-item>
          <el-form-item v-if="magicFreshUrl" label="你的免登录链接（只显示这一次）">
            <el-input v-model="magicFreshUrl" readonly>
              <template #append>
                <el-button @click="copyMagicUrl">复制</el-button>
              </template>
            </el-input>
          </el-form-item>
          <p v-if="!magicCanManage" style="margin: 0; line-height: 1.6">
            生成 / 停用免登录链接需要「超级管理员」角色，当前账号只能查看状态。
          </p>
        </el-form>
      </div>
      <template #footer>
        <el-button
          v-if="magicStatus?.state === 'active'"
          type="danger"
          plain
          :disabled="!magicCanManage"
          @click="submitDisableMagic"
        >
          停用
        </el-button>
        <el-button
          type="primary"
          :loading="magicLoading"
          :disabled="!magicCanManage"
          @click="submitGenerateMagic"
        >
          {{ magicStatus?.state === 'active' ? '重新生成' : '生成链接' }}
        </el-button>
      </template>
    </el-dialog>
  </div>
</template>
