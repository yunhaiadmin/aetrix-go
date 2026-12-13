<script setup lang="ts">
/**
 * 管理后台外壳（五中心架构，2026-12-13）
 *
 * 结构：左侧栏 248px（品牌区 + 五个工作中心 + 命令搜索提示 + 管理员卡贴底，
 * ≤940px 收窄 212px、≤650px 变抽屉 + 遮罩）+ 顶栏 60px（中心/页面面包屑 +
 * ⌘K 命令搜索 + 外观切换）+ 内容区。壳的全部样式在 styles/ax-admin.css 的
 * sd- 一节，本文件不写字号字面量（契约脚本规则 6）。
 *
 * 导航回到「控制台原型」的形状：侧栏只有 5 个顶级中心（总览 / 用户 / 商业 /
 * 媒体 / 系统），46 个页面一个不少、路径一个不改，全部收进各中心的页内标签条
 * （HubWorkspace.vue 按 src/composables/adminNav.ts 的真源渲染）。点侧栏进中心
 * 的默认页，页内标签再横着换——不再有一列 40 多项的长菜单。
 *
 * 功能与上一版一一对应、一个不少：⌘K 命令面板（页面命令按中心分组）、
 * 修改密码、免登录链接、管理员菜单、工单插件入口显隐、服信息预载、
 * 抽屉焦点陷阱 / 滚动锁 / Esc 关闭、超管限定项锁标记、待办计数角标。
 * 外观切换不变：顶栏太阳 / 月亮按钮，三档偏好存 localStorage('aetrix-theme')。
 */
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { formatServerTime } from '@/utils/serverTime'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { toAdminError } from '@/utils/errorMessage'
import {
  Menu, X, RefreshCw, LogOut, KeyRound, ExternalLink, Link2,
  TriangleAlert, Clock, Ticket, MessageSquareDashed, Wallet, Crown, Search, Sun, Moon,
} from 'lucide-vue-next'
import {
  changePassword,
  disableMagicLink,
  fetchIdentifyReviewTasks,
  fetchMagicLinkStatus,
  fetchOverview,
  generateMagicLink,
  type MagicLinkStatus,
} from '@/api/admin'
import { fetchEconomyStats } from '@/api/economy'
import { useAuthStore } from '@/stores/auth'
import { useRealmStore } from '@/stores/realm'
import { useFocusTrap } from '@/composables/useFocusTrap'
import { useAdminTheme } from '@/composables/useTheme'
import {
  ADMIN_HUBS, canonicalPath, ensureTicketsPluginState, hubHome, hubItems, hubOf,
  ticketsPluginEnabled, type AdminHub,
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

// ==================== 当前中心与面包屑 ====================

/** 当前路由的「规范路径」：别名按命中的路由记录取声明的 path */
const currentPath = computed(() => {
  const rec = route.matched[route.matched.length - 1]
  return canonicalPath(rec?.path || route.path)
})
const currentTab = computed(() => route.query.tab as string | undefined)
/** 当前所属中心：侧栏高亮与面包屑都从这里取，不维护第二份 */
const activeHub = computed(() => hubOf(currentPath.value, currentTab.value))
const pageTitle = computed(() => (route.meta.title as string) || '管理后台')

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

/** 某个中心侧栏角标的数字（没有就返回 null，模板里不渲染） */
function badgeOf(hub: AdminHub): number | null {
  if (hub.id === 'users') return ticketsPluginEnabled.value ? hubCounts.tickets : null
  if (hub.id === 'commerce') return hubCounts.orders
  if (hub.id === 'media') return hubCounts.media
  return null
}

/** 侧栏 / 标签条共用：进入中心落到它的第一个子页 */
function defaultRouteOf(hub: AdminHub): string {
  return hubHome(hub)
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

function openPalette() {
  paletteOpen.value = true
  closeDrawer()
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
 * 页面命令：按中心分组，每个子页面一条（含宿主页标签入口）。
 * 选中的目标就是该子页面自己的路由地址，落地后标签条会自己亮到对应的标签，
 * 所以这里不需要再带「中心 + 标签」两个参数。
 */
const pageCommands = computed<PaletteItem[]>(() => {
  const items: PaletteItem[] = []
  for (const hub of ADMIN_HUBS) {
    for (const item of hubItems(hub)) {
      // 超级管理员限定的页与侧栏同一个口径：
      // 不藏起来（藏了就找不到了），但在提示里说清「进去也没用」
      const locked = Boolean(item.superOnly) && !isSuper.value
      items.push({
        id: `page-${hub.id}-${item.to ?? item.path}`,
        label: item.label,
        group: hub.title,
        to: item.to ?? item.path,
        icon: item.icon,
        hint: locked ? SUPER_ONLY_HINT : `${hub.en} · ${item.to ?? item.path}`,
        keywords: locked ? '仅超级管理员' : `${hub.title} ${hub.en}`,
      })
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

onMounted(() => {
  window.addEventListener('keydown', onKeydown)
  if (typeof window !== 'undefined' && window.matchMedia) {
    drawerMql = window.matchMedia('(max-width: 650px)')
    isDrawerWidth.value = drawerMql.matches
    drawerMql.addEventListener('change', onDrawerMqlChange)
  }
  // 插件入口显隐（工单）：状态接口失败时 fetchPluginStates 回落空表、
  // 缺失即按启用处理，不会误藏
  void ensureTicketsPluginState()
  // 中心角标：真实待办计数，取不到就不显示
  void loadHubCounts()
  // 服信息（单服：各页作用域都取这唯一一个服）；失败不阻断后台
  realm.load().catch(() => undefined)
  // 管理员身份已由路由守卫里的 auth.ensureSession() 向 /auth/me 核对过（一次页面加载一次），
  // 这里不再重复请求一遍
})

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

      <nav aria-label="五大工作中心">
        <!-- 五个中心就是全部导航：子页面在页面顶部的标签条里 -->
        <div class="sd-nav">
          <RouterLink
            v-for="hub in ADMIN_HUBS"
            :key="hub.id"
            :to="defaultRouteOf(hub)"
            class="sd-navlink sd-navlink--hub"
            :class="{ active: activeHub.id === hub.id }"
            :aria-current="activeHub.id === hub.id ? 'true' : undefined"
            @click="closeDrawer"
          >
            <span class="sd-ico"><component :is="hub.icon" /></span>
            <span class="sd-navlabel">{{ hub.title }}</span>
            <span v-if="badgeOf(hub) != null" class="sd-badge-num">{{ badgeOf(hub) }}</span>
          </RouterLink>
        </div>

        <!-- 命令搜索提示：侧栏里只有 5 个中心，找具体页面靠 ⌘K（点一下也开） -->
        <button type="button" class="sd-nav-hint" title="命令搜索（⌘K / Ctrl+K）" @click="openPalette">
          <span class="sd-nav-hint-ico"><Search /></span>
          <span class="sd-nav-hint-text">搜索任意页面</span>
          <kbd class="sd-kbd-keys">⌘K</kbd>
        </button>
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
          <template v-if="activeHub">
            <span class="sd-crumb-group">{{ activeHub.title }}</span>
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
            @click="openPalette"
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
          <!-- 中心工作区：页内标签条 + 当前子页 -->
          <HubWorkspace />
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
