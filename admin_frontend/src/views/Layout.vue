<script setup lang="ts">
/**
 * 管理后台外壳（Bento 悬浮总览版，2026-12-13 定版）
 *
 * 结构对着 work/design-real-data.html 的定稿：
 *   - 左侧 66px 悬浮图标坞：顶部品牌球（A / 站点 Logo）、中间圆角胶囊坞里
 *     五个中心图标（带真实待办角标）、底部管理员胶囊（点开是账号菜单）；
 *   - 主舞台是一块 28px 圆角的 #0F1118 壳，里面由 HubWorkspace 画
 *     「顶部胶囊标签条 + 当前子页」，右列（待办 / 360° 画像）由页面自己贴
 *     壳的右缘渲染；
 *   - ≤900px 图标坞变成底部悬浮胶囊，舞台与分栏收成单列。
 *
 * 导航仍只有 5 个顶级中心：46 个页面一个不少、路径一个不改，全部收进各中心
 * 的页内标签条（HubWorkspace.vue 按 src/composables/adminNav.ts 的真源渲染）。
 * 功能与上一版一一对应：⌘K 命令面板（页面命令按中心分组）、修改密码、
 * 免登录链接、管理员菜单、工单插件入口显隐、服信息预载、待办计数角标。
 * 外观切换：标签条右侧的太阳 / 月亮按钮，三档偏好存 localStorage('aetrix-theme')。
 *
 * 壳的全部样式在 styles/ax-admin.css 的 Bento 一节（bx- 前缀），本文件不写
 * 字号字面量（契约脚本规则 6）。
 */
import { computed, onMounted, onUnmounted, reactive, ref, watch, provide } from 'vue'
import { formatServerTime } from '@/utils/serverTime'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { toAdminError } from '@/utils/errorMessage'
import {
  LogOut, KeyRound, ExternalLink, Link2,
  TriangleAlert, Clock, Ticket, MessageSquareDashed, Wallet, Crown, RefreshCw, Sun,
  UserRound, Receipt,
} from 'lucide-vue-next'
import {
  changePassword,
  disableMagicLink,
  fetchIdentifyReviewTasks,
  fetchMagicLinkStatus,
  fetchOverview,
  fetchTickets,
  fetchUsers,
  generateMagicLink,
  type MagicLinkStatus,
} from '@/api/admin'
import { fetchEconomyOrders, fetchEconomyStats } from '@/api/economy'
import { useAuthStore } from '@/stores/auth'
import { useRealmStore } from '@/stores/realm'
import { useAdminTheme } from '@/composables/useTheme'
import {
  ADMIN_HUBS, benchItems, canonicalPath, ensureTicketsPluginState, hubBenches,
  hubHome, hubOf, ticketsPluginEnabled, type AdminHub,
} from '@/composables/adminNav'
import CommandPalette, { type PaletteItem } from '@/components/CommandPalette.vue'
import HubWorkspace from '@/views/HubWorkspace.vue'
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
/** 账号菜单里的角色名（来自后端 /auth/me）：以前写死「超级管理员」，有角色后就不再真实了 */
const roleLabel = computed(() => auth.admin?.role_label || '超级管理员')

// ==================== 外观切换（深色 obsidian / 浅色 alabaster） ====================
// 口径与用户端同一套：三档偏好（system / light / dark）存 localStorage，
// 实际生效只有深浅两档，切换只改 html[data-theme]（令牌层自己跟着换）。
const { resolved: themeResolved, setPreference: setThemePreference } = useAdminTheme()
const isDarkTheme = computed(() => themeResolved.value !== 'light')
function toggleTheme() {
  setThemePreference(isDarkTheme.value ? 'light' : 'dark')
}

// ==================== 当前中心 ====================

/** 当前路由的「规范路径」：别名按命中的路由记录取声明的 path */
const currentPath = computed(() => {
  const rec = route.matched[route.matched.length - 1]
  return canonicalPath(rec?.path || route.path)
})
const currentTab = computed(() => route.query.tab as string | undefined)
/** 当前所属中心：图标坞高亮与标签条都从这里取，不维护第二份 */
const activeHub = computed(() => hubOf(currentPath.value, currentTab.value))

// ==================== 中心角标（真实待办计数） ====================

/**
 * 角标只看真实计数：工单待回复 → 用户中心；待支付订单 → 商业中心；
 * 待审求片 + 识别审查 → 媒体中心。任一来源取不到就把那一路置空，
 * 不拿半截数字误导（媒体中心要两路都拿到才显示）。
 */
const hubCounts = reactive<{ tickets: number | null; orders: number | null; media: number | null }>({
  tickets: null,
  orders: null,
  media: null,
})

async function loadHubCounts() {
  const [overview, economy, identify] = await Promise.allSettled([
    fetchOverview(),
    fetchEconomyStats(),
    fetchIdentifyReviewTasks('pending', 1, 1),
  ])
  if (overview.status === 'fulfilled') {
    hubCounts.tickets = overview.value.tickets.open
    hubCounts.media =
      identify.status === 'fulfilled'
        ? overview.value.media_seeks.pending + identify.value.total
        : null
  } else {
    hubCounts.tickets = null
    hubCounts.media = null
  }
  hubCounts.orders = economy.status === 'fulfilled' ? economy.value.orders.pending : null
}

/** 某个中心角标的数字（没有就返回 null，模板里不渲染） */
function badgeOf(hub: AdminHub): number | null {
  if (hub.id === 'users') return ticketsPluginEnabled.value ? hubCounts.tickets : null
  if (hub.id === 'commerce') return hubCounts.orders
  if (hub.id === 'media') return hubCounts.media
  return null
}

/** 角标配色：工单珊瑚红 / 待支付按钮黄油 / 媒体天蓝（与定稿一致，一眼分得清来源） */
function badgeTone(hub: AdminHub): string {
  if (hub.id === 'commerce') return 'is-butter'
  if (hub.id === 'media') return 'is-sky'
  return ''
}

function badgeText(n: number): string {
  return n > 99 ? '99+' : String(n)
}

/** 侧栏 / 标签条共用：进入中心落到它的第一个子页 */
function defaultRouteOf(hub: AdminHub): string {
  return hubHome(hub)
}

// ==================== 全局键盘 ====================

function onKeydown(e: KeyboardEvent) {
  // ⌘K / Ctrl+K：全局命令搜索。面板自己会处理 Esc / 方向键 / Enter，
  // 这里只管开关（开着的时候按一下是收起来）
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
    e.preventDefault()
    paletteOpen.value = !paletteOpen.value
  }
}

// ==================== 全局命令搜索 ====================

const paletteOpen = ref(false)

function openPalette() {
  paletteOpen.value = true
}

/** 命令面板里的「常用定位」：与总览待办用同一套深链，落地页筛选口径一致 */
const QUICK_JUMPS: PaletteItem[] = [
  { id: 'jump-queue', label: '待处理队列', group: '常用定位', to: '/queue', icon: Clock, hint: '四队列计数与最近条目' },
  { id: 'jump-tickets', label: '待处理工单', group: '常用定位', to: '/tickets?status=open', icon: Ticket, hint: '只看进行中的工单' },
  { id: 'jump-seeks', label: '待审求片', group: '常用定位', to: '/media-seek?status=pending', icon: MessageSquareDashed, hint: '只看待审核的求片' },
  { id: 'jump-orders', label: '待支付订单', group: '常用定位', to: '/orders?status=pending', icon: Wallet, hint: '只看待支付的订单' },
  { id: 'jump-expiring', label: '7 天内到期订阅', group: '常用定位', to: '/subscriptions?status=expiring', icon: Crown, hint: '续费窗口里的会员' },
]

/**
 * 页面命令：按「中心 · 工作台」分组，每个入口一条（含宿主页标签入口），
 * 46 条一个不少。选中的目标就是该入口自己的路由地址，落地后两层标签条
 * 会自己亮到对应的台与段；搜工作台名也能命中台内全部入口。
 */
const pageCommands = computed<PaletteItem[]>(() => {
  const items: PaletteItem[] = []
  for (const hub of ADMIN_HUBS) {
    for (const bench of hubBenches(hub)) {
      for (const item of benchItems(bench)) {
        // 超级管理员限定的页与图标坞同一个口径：
        // 不藏起来（藏了就找不到了），但在提示里说清「进去也没用」
        const locked = Boolean(item.superOnly) && !isSuper.value
        items.push({
          id: `page-${hub.id}-${item.to ?? item.path}`,
          label: item.label,
          group: `${hub.title} · ${bench.title}`,
          to: item.to ?? item.path,
          icon: item.icon,
          hint: locked ? SUPER_ONLY_HINT : `${hub.en} · ${item.to ?? item.path}`,
          keywords: `${hub.title} ${bench.title} ${hub.en}${locked ? ' 仅超级管理员' : ''}`,
        })
      }
    }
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

// ==================== ⌘K 真实实体检索（2026-12-14 全能指挥台） ====================

/** 订单状态中文名（与 Orders.vue 的筛选口径一致；未知状态原样显示，不吞数据） */
const ORDER_STATUS_LABELS: Record<string, string> = {
  pending: '待支付',
  paid: '已支付',
  refunded: '已退款',
  closed: '已关闭',
}

/** 工单状态中文名（与 Tickets.vue 的状态标签一致） */
const TICKET_STATUS_LABELS: Record<string, string> = {
  open: '进行中',
  pending: '待处理',
  closed: '已关闭',
}

/**
 * 输入关键词 → 现有管理端接口的真实结果（全部是 GET，不新增写口）：
 *   - 用户：按用户名 / 邮箱搜（/users?search=），选中落到用户页并打开 360° 画像；
 *   - 订单：按订单号搜（/economy/orders?search=），选中落到订单页并带着同一个关键词；
 *   - 工单：按标题 / 正文关键词搜（插件工单列表的 keyword），落到工单页同词筛选。
 * 三路互不拖累：任一路失败只是少一类结果，其余照常显示。
 */
async function paletteSearch(q: string): Promise<PaletteItem[]> {
  const [users, orders, tickets] = await Promise.allSettled([
    fetchUsers({ search: q, limit: 5 }),
    fetchEconomyOrders({ search: q, limit: 4 }),
    ticketsPluginEnabled.value
      ? fetchTickets({ keyword: q, limit: 4 })
      : Promise.resolve(null),
  ])
  const out: PaletteItem[] = []

  if (users.status === 'fulfilled') {
    for (const row of users.value.users ?? []) {
      out.push({
        id: `search-user-${row.id}`,
        label: row.username,
        group: '用户 · 搜索结果',
        hint: `${row.email || '未绑定邮箱'} · #${row.id} · 打开 360° 画像`,
        keywords: `${row.email ?? ''} ${row.id}`,
        to: `/users?user=${row.id}`,
        icon: UserRound,
      })
    }
  }

  if (orders.status === 'fulfilled') {
    for (const row of orders.value.orders ?? []) {
      out.push({
        id: `search-order-${row.order_id}`,
        label: row.order_id,
        group: '订单 · 搜索结果',
        hint: `${row.item_name} · $${Number(row.amount ?? 0).toFixed(2)} · ${ORDER_STATUS_LABELS[row.status] || row.status}`,
        keywords: `${row.item_name} ${row.username}`,
        to: `/orders?search=${encodeURIComponent(row.order_id)}`,
        icon: Receipt,
      })
    }
  }

  if (tickets.status === 'fulfilled' && tickets.value) {
    const page = tickets.value
    const rows = Array.isArray(page) ? page : page.tickets
    for (const row of rows ?? []) {
      out.push({
        id: `search-ticket-${row.id}`,
        label: row.title,
        group: '工单 · 搜索结果',
        hint: `${row.user_name} · #${row.id} · ${TICKET_STATUS_LABELS[row.status] ?? row.status} · 打开这条`,
        keywords: `${row.user_name} ${row.category}`,
        // 用这条工单的标题做关键词：落到工单页就是这一条（标题比搜索词更精确）
        to: `/tickets?keyword=${encodeURIComponent(row.title)}`,
        icon: Ticket,
      })
    }
  }

  return out
}

function onPaletteRun(item: PaletteItem) {
  if (item.to) {
    // 同一页只改 query 时 vue-router 不会重建组件，所以关面板 + 让目标页自己 watch query
    router.push(item.to)
    return
  }
  item.run?.()
}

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
/** 品牌球：站点名首字（定稿的字母块形态）；有 Logo 时用 Logo 图 */
const brandInitial = computed(() => (siteName() || 'A').charAt(0).toUpperCase())

// 标签条要用到壳的动作（⌘K / 外观）与真实计数：一处出口，不各写一份
provide('bxShell', {
  openPalette,
  toggleTheme,
  isDarkTheme,
  hubCounts,
  ticketsPluginEnabled,
})

// 切路由就把命令面板收起来（面板自己也会在选中后关，这里兜住深链跳转）
watch(
  () => route.path,
  () => { paletteOpen.value = false },
)

onMounted(() => {
  window.addEventListener('keydown', onKeydown)
  // 插件入口显隐（工单）：状态接口失败时 fetchPluginStates 回落空表、
  // 缺失即按启用处理，不会误藏
  void ensureTicketsPluginState()
  // 中心角标：真实待办计数，取不到就不显示
  void loadHubCounts()
  // 服信息（单服：各页作用域都取这唯一一个服）；失败不阻断后台
  realm.load().catch(() => undefined)
  // 管理员身份已由路由守卫里的 auth.ensureSession() 向 /auth/me 核对过（一次页面加载一次）
})

onUnmounted(() => {
  window.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <div class="bx-app">
    <!-- 左侧悬浮图标坞：品牌球 / 五中心胶囊坞 / 管理员胶囊 -->
    <aside class="bx-dock" aria-label="管理导航">
      <RouterLink to="/" class="bx-orb" :title="siteName()" :aria-label="`${siteName()} 运营总览`">
        <img v-if="branding.logo_url" :src="branding.logo_url" :alt="branding.site_name" />
        <template v-else>{{ brandInitial }}</template>
      </RouterLink>

      <nav class="bx-dock-pill" aria-label="五大工作中心">
        <!-- 五个中心就是全部导航：子页面在页面顶部的标签条里 -->
        <RouterLink
          v-for="hub in ADMIN_HUBS"
          :key="hub.id"
          :to="defaultRouteOf(hub)"
          class="bx-dock-btn"
          :class="{ active: activeHub.id === hub.id }"
          :aria-current="activeHub.id === hub.id ? 'page' : undefined"
          :aria-label="hub.title"
          :title="`${hub.title} · ${hub.en}`"
        >
          <component :is="hub.icon" />
          <span
            v-if="badgeOf(hub) != null"
            class="bx-dock-badge"
            :class="badgeTone(hub)"
          >{{ badgeText(badgeOf(hub) as number) }}</span>
        </RouterLink>
      </nav>

      <!-- 管理员胶囊贴底：点开是账号菜单（改密 / 免登 / 回前台 / 退出） -->
      <el-dropdown trigger="click" placement="top-start" @command="onAdminCommand">
        <button type="button" class="bx-userpill" :title="`${auth.admin?.username || '管理员'} · 账号菜单`">
          {{ initial }}
        </button>
        <template #dropdown>
          <el-dropdown-menu>
            <el-dropdown-item disabled>{{ auth.admin?.username || '管理员' }} · {{ roleLabel }}</el-dropdown-item>
            <el-dropdown-item command="password" divided>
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

    <!-- 主舞台：顶部胶囊标签条 + 当前子页 -->
    <main class="bx-shell">
      <HubWorkspace />
    </main>

    <CommandPalette
      v-model="paletteOpen"
      :items="paletteItems"
      :remote-search="paletteSearch"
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
