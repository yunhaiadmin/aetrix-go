/**
 * 管理端五大工作中心（Hub）导航真源（2026-12-13 架构重构）
 *
 * 背景：上一版把 46 个页面平铺在侧栏里分五组，还是要在一列长菜单里找东西。
 * 这一版回到「控制台原型」的信息架构：
 *   - 侧栏只有 5 个顶级中心（总览 / 用户 / 商业 / 媒体 / 系统），没有 46 项长列表；
 *   - 每个中心的子页面放在页面顶部的标签条里（HubWorkspace.vue），一屏内可横向滑完；
 *   - 路径一律不变——子页面仍是各自的路由，深链、收藏、⌘K 与路由契约检查
 *     全部照旧。标签条只负责「同一中心里换页」，不新增任何嵌套路由。
 *
 * 本文件是唯一真源：Layout（侧栏 + 命令面板）、HubWorkspace（标签条）都从这里取，
 * 不再各维护一份页面清单。权限标记（superOnly）与宿主页标签（tab）语义与旧侧栏一致。
 */
import { ref } from 'vue'
import {
  LayoutDashboard, Clock, Activity, ListChecks, Gauge, Sparkles,
  Users, Heart, Smartphone, ScrollText, Ticket, MessageSquareDashed, Flag,
  ShieldAlert, Ban, MonitorOff,
  CreditCard, Crown, Package, Receipt, Wallet, KeySquare, TicketPercent, UserPlus,
  Clapperboard, Library, Image as ImageIcon, Eye, Database, Captions, Copy,
  MonitorPlay, Flame,
  Cpu, Server, HardDrive, UserCog, KeyRound, Puzzle, Megaphone,
  MonitorSmartphone, MonitorCog, Settings,
} from 'lucide-vue-next'
import { fetchPluginStates } from '@/api/admin'

export type HubId = 'pulse' | 'users' | 'commerce' | 'media' | 'system'

/** 侧栏角标取哪一路真实待办计数（取不到就不显示，不编数） */
export type HubCountKey = 'tickets' | 'orders' | 'media'

export interface HubItem {
  /** 路由 path（与 router/index.ts 的声明一致，标签不计） */
  path: string
  label: string
  icon: unknown
  /** 实际跳转目标（缺省 = path）；宿主页标签入口带 ?tab= */
  to?: string
  /** 宿主页标签入口的 tab 值：高亮判定按 query 对齐，不与同 path 的正页互抢 */
  tab?: string
  /** 仅超级管理员可写：入口上标锁，进去也能看 */
  superOnly?: boolean
}

export interface AdminHub {
  id: HubId
  /** 侧栏 / 标签条上的中心名（原型：总览 / 用户 / 商业 / 媒体 / 系统） */
  title: string
  /** 英文短名（标签条眉题用，和原型一致） */
  en: string
  /** 一句话说明这个中心在管什么（标签条副题） */
  subtitle: string
  icon: unknown
  items: HubItem[]
}

/**
 * 五个中心与全部子页面（46 个入口一个不少，路径一个不改）。
 * 归属原则沿用上一版分组：同一个人要连着看的页面在同一个中心里。
 */
export const ADMIN_HUBS: AdminHub[] = [
  {
    id: 'pulse',
    title: '总览与监控',
    en: 'PULSE',
    subtitle: '全局实时运行、待办处理与系统健康',
    icon: Sparkles,
    items: [
      { path: '/', label: '运营总览', icon: LayoutDashboard },
      { path: '/queue', label: '待处理队列', icon: Clock },
      { path: '/health', label: '系统健康', icon: Activity },
      { path: '/tasks', label: '后台任务', icon: ListChecks },
      { path: '/probe-4k', label: '4K 探针结果', icon: Gauge },
    ],
  },
  {
    id: 'users',
    title: '用户与风控',
    en: 'USERS',
    subtitle: '用户档案、设备上限与风控处置',
    icon: Users,
    items: [
      { path: '/users', label: '用户', icon: Users },
      { path: '/user-favorites', label: '用户收藏', icon: Heart },
      { path: '/devices', label: '设备与安全', icon: Smartphone },
      { path: '/login-logs', label: '登录日志', icon: ScrollText },
      { path: '/tickets', label: '工单', icon: Ticket },
      { path: '/media-seek', label: '求片管理', icon: MessageSquareDashed },
      { path: '/governance', label: '举报与停权', icon: Flag },
      { path: '/share-guard', label: '防共享', icon: ShieldAlert, superOnly: true },
      { path: '/access-guard', label: '访问拦截', icon: Ban, superOnly: true },
      { path: '/player-blacklist', label: '播放器黑名单', icon: MonitorOff },
      { path: '/danmaku-admin', label: '弹幕治理', icon: Ban },
    ],
  },
  {
    id: 'commerce',
    title: '商业与运营',
    en: 'COMMERCE',
    subtitle: '订单、钱包、卡码与优惠券',
    icon: CreditCard,
    items: [
      { path: '/subscriptions', label: '订阅权益', icon: Crown },
      { path: '/goods', label: '订阅套餐', icon: Package },
      { path: '/teams', label: '团队管理', icon: Users },
      { path: '/orders', label: '订单与退款', icon: Receipt },
      { path: '/wallet', label: '钱包管理', icon: Wallet },
      { path: '/codes', label: '码管理', icon: KeySquare },
      { path: '/coupons', label: '优惠券', icon: TicketPercent },
      { path: '/invitations', label: '邀请管理', icon: UserPlus },
    ],
  },
  {
    id: 'media',
    title: '媒体与内容',
    en: 'MEDIA',
    subtitle: '媒体库、刮削队列、字幕与内容治理',
    icon: Clapperboard,
    items: [
      { path: '/emby', label: '媒体库', icon: Library },
      { path: '/media-library', label: '图片与顺序', icon: ImageIcon },
      { path: '/library-scope', label: '可见范围', icon: Eye },
      { path: '/people', label: '人物管理', icon: Users },
      { path: '/metadata-sources', label: '元数据来源', icon: Database },
      { path: '/identify-review', label: '识别审查', icon: ListChecks },
      { path: '/missing-episodes', label: '缺集清单', icon: ListChecks },
      { path: '/subtitles', label: '字幕管理', icon: Captions },
      { path: '/transfer-variants', label: '转存变体', icon: Copy },
      { path: '/series-follows', label: '追剧订阅', icon: Clapperboard },
      { path: '/watch-together', label: '一起看管理', icon: MonitorPlay },
      { path: '/search-hot', label: '热搜管理', icon: Flame },
      // 双盘审计台账在操作日志页的双盘审计标签（旧 /admin/audit 也跳到该标签）
      { path: '/logs', label: '双盘审计', icon: ScrollText, to: '/logs?tab=audit', tab: 'audit' },
    ],
  },
  {
    id: 'system',
    title: '系统与节点',
    en: 'SYSTEM',
    subtitle: '服务器、线路、设置与审计日志',
    icon: Cpu,
    items: [
      { path: '/servers', label: '服务器', icon: Server },
      // 云盘账号（115 / GDrive）是服务器页的「存储账号」标签，不另占路由
      { path: '/servers', label: '云盘账号', icon: HardDrive, to: '/servers?tab=storage', tab: 'storage' },
      { path: '/lines', label: '线路管理', icon: Gauge },
      { path: '/logs', label: '操作日志', icon: ScrollText },
      { path: '/settings', label: '系统设置', icon: Settings, superOnly: true },
      { path: '/admins', label: '管理员与权限', icon: UserCog, superOnly: true },
      { path: '/api-keys', label: 'API Key', icon: KeyRound, superOnly: true },
      { path: '/plugins', label: '插件管理', icon: Puzzle },
      { path: '/announcements', label: '公告管理', icon: Megaphone },
      { path: '/landing-content', label: '官网内容', icon: MonitorSmartphone },
      { path: '/client-policy', label: '客户端策略', icon: MonitorCog, superOnly: true },
    ],
  },
]

// ==================== 工单插件入口显隐（G4） ====================
// 工单插件禁用/卸载时标签条里不留入口；状态未回前按启用处理
// （与后端 /api/site/plugins 回落口径一致）。模块级单例：Layout 与
// HubWorkspace 共用一次请求，不各拉一遍。
export const ticketsPluginEnabled = ref(true)
let ticketsPluginPromise: Promise<void> | null = null

export function ensureTicketsPluginState(): Promise<void> {
  if (!ticketsPluginPromise) {
    ticketsPluginPromise = fetchPluginStates()
      .then((states) => {
        const s = states['aetrix.tickets']
        if (s) ticketsPluginEnabled.value = s.enabled
      })
      .catch(() => undefined)
  }
  return ticketsPluginPromise
}

/** 某个中心当前可见的子页面（插件入口显隐已折算） */
export function hubItems(hub: AdminHub): HubItem[] {
  if (ticketsPluginEnabled.value) return hub.items
  return hub.items.filter((i) => i.path !== '/tickets')
}

/** 全部可见子页面（命令面板与高亮让位判定共用） */
export function allHubItems(): HubItem[] {
  return ADMIN_HUBS.flatMap((hub) => hubItems(hub))
}

/** 路由记录里的 path 可能是 '' 或 'users'，统一成 '/users' 形态 */
export function canonicalPath(path: string): string {
  if (!path) return '/'
  return path.startsWith('/') ? path : `/${path}`
}

/**
 * 当前页判定：总览只认精确的 /，其它入口认自己及子路径；
 * 带 tab 的入口只认自己那个标签，同 path 的正页在落在兄弟标签时让位。
 */
export function isHubItemActive(item: HubItem, path: string, tab?: string): boolean {
  if (item.path === '/') return path === '/'
  if (path !== item.path && !path.startsWith(`${item.path}/`)) return false
  if (item.tab) return tab === item.tab
  const siblings = allHubItems().filter((i) => i.path === item.path && i.tab)
  if (siblings.length && siblings.some((s) => s.tab === tab)) return false
  return true
}

/** 当前路由属于哪个中心（找不到时回总览，保证标签条永远有内容） */
export function hubOf(path: string, tab?: string): AdminHub {
  for (const hub of ADMIN_HUBS) {
    if (hubItems(hub).some((item) => isHubItemActive(item, path, tab))) return hub
  }
  return ADMIN_HUBS[0]
}

/** 进入中心时落到的默认子页（第一个入口） */
export function hubHome(hub: AdminHub): string {
  const first = hub.items[0]
  return first.to ?? first.path
}
