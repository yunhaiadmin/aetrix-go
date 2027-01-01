/**
 * 管理端导航真源：5 中心 → 15 工作台 → 47 入口（2026-12-16 菜单归并）
 *
 * 背景：五个中心内页签条平铺 46 个入口，进中心后还要在一长条里找页。
 * 这一版按运营任务把入口归并成 15 个工作台，仍挂在现有 5 个中心下：
 *   - 侧栏仍是 5 个顶级中心（总览 / 用户 / 商业 / 媒体 / 系统）；
 *   - 中心内标签条两层：上层工作台、下层当前台的段（HubWorkspace.vue）；
 *   - 路径一律不变——入口仍是各自的路由（含 /logs?tab=audit 这类宿主页
 *     标签入口），深链、收藏、⌘K 与路由契约检查全部照旧。工作台只是
 *     组织层，不新增任何嵌套路由。双盘审计随归并从媒体中心移到系统
 *     中心审计台（与操作日志同台），入口本身一字不改。
 *
 * 本文件是唯一真源：Layout（侧栏 + 命令面板）、HubWorkspace（两层标签条）
 * 都从这里取，不再各维护一份页面清单。权限标记（superOnly，共 6 个）与
 * 宿主页标签（tab）语义与归并前一致，锁标落在段级。
 * 结构计数由 scripts/check_admin_bento_guards.py 守卫（5/15/47/锁 6）。
 */
import { ref } from 'vue'
import {
  LayoutDashboard, Clock, Activity, ListChecks, Gauge, Sparkles,
  Users, Heart, Smartphone, ScrollText, Ticket, MessageSquareDashed, Flag,
  ShieldAlert, Ban, MonitorOff,
  CreditCard, Crown, Package, Receipt, Wallet, KeySquare, TicketPercent, UserPlus,
  Clapperboard, Library, Image as ImageIcon, Eye, Database, Captions,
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

/** 工作台：中心内按运营任务归并的一组入口（标签条上层） */
export interface AdminBench {
  id: string
  /** 工作台名（标签条上层 pill / ⌘K 分组用） */
  title: string
  /**
   * 点台落到的默认段（入口的 to ?? path）。缺省 = 本台第一个可见段；
   * 只有待办优先的台才写死（元数据台 → 识别审查）。
   */
  home?: string
  items: HubItem[]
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
  benches: AdminBench[]
  /** 本中心全部入口（由 benches 摊平派生，顺序 = 台序 × 段序） */
  items: HubItem[]
}

type AdminHubDef = Omit<AdminHub, 'items'>

/**
 * 五个中心、十五个工作台与全部入口（47 个，2027-01-01 播放统计入健康与任务台；旧路径一个不改）。
 * 归属原则：同一次运营任务要连着看的页面在同一个台里。
 */
const HUB_DEFS: AdminHubDef[] = [
  {
    id: 'pulse',
    title: '总览与监控',
    en: 'PULSE',
    subtitle: '全局实时运行、待办处理与系统健康',
    icon: Sparkles,
    benches: [
      {
        id: 'pulse-overview',
        title: '运营总览台',
        items: [
          { path: '/', label: '运营总览', icon: LayoutDashboard },
          { path: '/queue', label: '待处理队列', icon: Clock },
        ],
      },
      {
        id: 'pulse-health',
        title: '健康与任务台',
        items: [
          { path: '/health', label: '系统健康', icon: Activity },
          { path: '/playback-stats', label: '播放统计', icon: Gauge },
          { path: '/tasks', label: '后台任务', icon: ListChecks },
        ],
      },
    ],
  },
  {
    id: 'users',
    title: '用户与风控',
    en: 'USERS',
    subtitle: '用户档案、设备上限与风控处置',
    icon: Users,
    benches: [
      {
        id: 'users-profile',
        title: '用户档案台',
        items: [
          { path: '/users', label: '用户', icon: Users },
          { path: '/user-favorites', label: '用户收藏', icon: Heart },
          { path: '/devices', label: '设备与安全', icon: Smartphone },
          { path: '/login-logs', label: '登录日志', icon: ScrollText },
        ],
      },
      {
        id: 'users-service',
        title: '客服与求片台',
        items: [
          { path: '/tickets', label: '工单', icon: Ticket },
          { path: '/media-seek', label: '求片管理', icon: MessageSquareDashed },
        ],
      },
      {
        id: 'users-risk',
        title: '风控处置台',
        items: [
          { path: '/governance', label: '举报与停权', icon: Flag },
          { path: '/share-guard', label: '防共享', icon: ShieldAlert, superOnly: true },
          { path: '/access-guard', label: '访问拦截', icon: Ban, superOnly: true },
          { path: '/player-blacklist', label: '播放器黑名单', icon: MonitorOff },
          { path: '/danmaku-admin', label: '弹幕治理', icon: Ban },
        ],
      },
    ],
  },
  {
    id: 'commerce',
    title: '商业与运营',
    en: 'COMMERCE',
    subtitle: '订单、钱包、卡码与优惠券',
    icon: CreditCard,
    benches: [
      {
        id: 'commerce-subscription',
        title: '订阅与团队台',
        items: [
          { path: '/subscriptions', label: '订阅权益', icon: Crown },
          { path: '/goods', label: '订阅套餐', icon: Package },
          { path: '/teams', label: '团队管理', icon: Users },
        ],
      },
      {
        id: 'commerce-trade',
        title: '交易与钱包台',
        items: [
          { path: '/orders', label: '订单与退款', icon: Receipt },
          { path: '/wallet', label: '钱包管理', icon: Wallet },
        ],
      },
      {
        id: 'commerce-growth',
        title: '增长工具台',
        items: [
          { path: '/codes', label: '码管理', icon: KeySquare },
          { path: '/coupons', label: '优惠券', icon: TicketPercent },
          { path: '/invitations', label: '邀请管理', icon: UserPlus },
        ],
      },
    ],
  },
  {
    id: 'media',
    title: '媒体与内容',
    en: 'MEDIA',
    subtitle: '媒体库、刮削队列、字幕与内容治理',
    icon: Clapperboard,
    benches: [
      {
        id: 'media-library',
        title: '媒体库台',
        items: [
          { path: '/emby', label: '媒体库', icon: Library },
          { path: '/media-library', label: '图片与顺序', icon: ImageIcon },
          { path: '/library-scope', label: '可见范围', icon: Eye },
        ],
      },
      {
        id: 'media-metadata',
        title: '元数据台',
        // 待办优先：点台直接落识别审查，不落首段人物管理
        home: '/identify-review',
        items: [
          { path: '/people', label: '人物管理', icon: Users },
          { path: '/metadata-sources', label: '元数据来源', icon: Database },
          { path: '/identify-review', label: '识别审查', icon: ListChecks },
          { path: '/missing-episodes', label: '缺集清单', icon: ListChecks },
          { path: '/subtitles', label: '字幕管理', icon: Captions },
        ],
      },
      {
        id: 'media-content',
        title: '内容运营台',
        items: [
          { path: '/series-follows', label: '追剧订阅', icon: Clapperboard },
          { path: '/watch-together', label: '一起看管理', icon: MonitorPlay },
          { path: '/search-hot', label: '热搜管理', icon: Flame },
        ],
      },
    ],
  },
  {
    id: 'system',
    title: '系统与节点',
    en: 'SYSTEM',
    subtitle: '服务器、线路、设置与审计日志',
    icon: Cpu,
    benches: [
      {
        id: 'system-node',
        title: '节点与存储台',
        items: [
          { path: '/servers', label: '服务器', icon: Server },
          // 云盘账号（115 / GDrive）是服务器页的「存储账号」标签，不另占路由
          { path: '/servers', label: '云盘账号', icon: HardDrive, to: '/servers?tab=storage', tab: 'storage' },
          { path: '/lines', label: '线路管理', icon: Gauge },
        ],
      },
      {
        id: 'system-audit',
        title: '审计台',
        items: [
          { path: '/logs', label: '操作日志', icon: ScrollText },
          // 双盘审计台账在操作日志页的双盘审计标签（旧 /admin/audit 也跳到该标签）
          { path: '/logs', label: '双盘审计', icon: ScrollText, to: '/logs?tab=audit', tab: 'audit' },
        ],
      },
      {
        id: 'system-config',
        title: '系统配置台',
        items: [
          { path: '/settings', label: '系统设置', icon: Settings, superOnly: true },
          { path: '/client-policy', label: '客户端策略', icon: MonitorCog, superOnly: true },
          { path: '/plugins', label: '插件管理', icon: Puzzle },
        ],
      },
      {
        id: 'system-access',
        title: '权限与对外台',
        items: [
          { path: '/admins', label: '管理员与权限', icon: UserCog, superOnly: true },
          { path: '/api-keys', label: 'API Key', icon: KeyRound, superOnly: true },
          { path: '/announcements', label: '公告管理', icon: Megaphone },
          { path: '/landing-content', label: '官网内容', icon: MonitorSmartphone },
        ],
      },
    ],
  },
]

export const ADMIN_HUBS: AdminHub[] = HUB_DEFS.map((hub) => ({
  ...hub,
  items: hub.benches.flatMap((bench) => bench.items),
}))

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

/** 某个台当前可见的段（插件入口显隐已折算） */
export function benchItems(bench: AdminBench): HubItem[] {
  if (ticketsPluginEnabled.value) return bench.items
  return bench.items.filter((i) => i.path !== '/tickets')
}

/**
 * 某个中心当前可见的工作台（插件入口显隐已折算）。
 * 台内段被插件显隐抽空时整台消失，不留空台；客服台工单插件关时
 * 只剩求片一段，台保留、段条只剩求片。
 */
export function hubBenches(hub: AdminHub): AdminBench[] {
  return hub.benches.filter((bench) => benchItems(bench).length > 0)
}

/** 某个中心当前可见的全部入口（插件入口显隐已折算） */
export function hubItems(hub: AdminHub): HubItem[] {
  return hubBenches(hub).flatMap((bench) => benchItems(bench))
}

/** 全部可见入口（命令面板与高亮让位判定共用） */
export function allHubItems(): HubItem[] {
  return ADMIN_HUBS.flatMap((hub) => hubItems(hub))
}

/**
 * 点台落到的默认段：台声明了 home 且该段当前可见就落 home，
 * 否则落第一个可见段（客服台工单插件关时落求片）。
 */
export function benchHome(bench: AdminBench): string {
  const visible = benchItems(bench)
  const home = bench.home
    ? visible.find((i) => (i.to ?? i.path) === bench.home)
    : undefined
  const target = home ?? visible[0]
  return target.to ?? target.path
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

/**
 * 当前路由在中心内属于哪个台（找不到时回第一个可见台，
 * 保证两层标签条永远有内容；与 hubOf 的回落口径一致）。
 */
export function benchOf(hub: AdminHub, path: string, tab?: string): AdminBench {
  const benches = hubBenches(hub)
  for (const bench of benches) {
    if (benchItems(bench).some((item) => isHubItemActive(item, path, tab))) return bench
  }
  return benches[0]
}

/** 进入中心时落到的默认子页（首台首段，与归并前一致：用户/媒体库等高频仍一级直达） */
export function hubHome(hub: AdminHub): string {
  const first = hub.items[0]
  return first.to ?? first.path
}
