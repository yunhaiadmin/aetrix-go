import { readonly, ref } from 'vue'
import { createRouter, createWebHistory, type RouteLocationNormalizedLoaded } from 'vue-router'
import { useUserStore } from '@/stores/user'
// 外观缺省/解析与 useTheme、index.html 预套用脚本共用同一口径（缺省 light）
import { readStoredThemePreference, resolveThemePreference } from '@/composables/useTheme'
// 标题里的站名来自「站点与品牌」能力（未配置时用默认值）
import { pageTitle } from '@/composables/useBranding'
// v4 面板特性开关（VITE_PANEL_V4_ENABLED=0 时回退老首页）
import { isPanelV4Enabled } from '@/composables/usePanelApi'
// chunk 加载失败恢复：判定 / 计数 / 重试横条的唯一实现在 utils/chunkRecovery，
// 路由错误、vite 预加载事件（main.ts）、视图内异步组件（RootView）三处共用。
import { handleChunkLoadError, resetChunkRecoveryState } from '@/utils/chunkRecovery'
import { installRoutePending } from '@/utils/routePending'
// 片库访问态（账号卡 view_permission.granted）：空闲预取只对已开通用户跑
// （stores/user 与 App.vue 早已静态引入本模块，不新增首屏依赖）
import { getEmbyAccessState } from '@/api/emby'

const panelV4 = isPanelV4Enabled()

/* ===== 导航方向与列表滚动记忆（2026-12-29 App 质感线 1）=====
   方向（供 App.vue 转场加前进/后退水平位移）：
   - vue-router 4 把每条历史记录的位置写在 history.state.position：
     Push 时 +1，popstate 时浏览器已把 state 换成目标条目；
   - popstate 监听器先于导航守卫记下目标 position，beforeEach 里与上一页
     position（lastHistoryPosition）比较即得 back / forward；
   - 非 pop 的常规跳转（Push）为 forward；冷启动首跳（from 未匹配路由）为 none。
   滚动记忆：
   - 离场时在 beforeEach 记 from.fullPath -> window.scrollY（上限 60 条 FIFO，
     防长会话无限增长）；
   - 返回导航（back）若 vue-router 没给 savedPosition，用该记录兜底恢复；
   - out-in 转场期间旧页还在（或新页尚未挂上），立即滚动会被夹回 0——
     统一等离场空档结束（与 App.vue 的离场时长同步）再滚。 */
export type NavDirection = 'forward' | 'back' | 'none'
const navDirection = ref<NavDirection>('none')
/** 轻量响应方向：App.vue 消费它给页面转场分前进/后退 */
export function useNavDirection() {
  return readonly(navDirection)
}

const SCROLL_MEMORY_MAX = 60
const scrollMemory = new Map<string, number>()

/* 与 App.vue 的 .page-leave-active 时长同步：普通页离场 0.12s、账号区 blur
   离场 0.3s（不拉长）；再多留一点等 Vue 卸下旧页、挂上新页。 */
const PAGE_LEAVE_MS = 120
const ACCOUNT_LEAVE_MS = 300
const LEAVE_SETTLE_BUFFER_MS = 48

let lastHistoryPosition: number | null = null
let pendingPop = false
let pendingPopPosition: number | null = null

if (typeof window !== 'undefined') {
  window.addEventListener('popstate', () => {
    pendingPop = true
    pendingPopPosition = readHistoryPosition()
  })
}

function readHistoryPosition(): number | null {
  const state = window.history.state as { position?: number } | null
  return typeof state?.position === 'number' ? state.position : null
}

function rememberScroll(fullPath: string, y: number) {
  if (!fullPath) return
  scrollMemory.delete(fullPath)
  scrollMemory.set(fullPath, Math.max(0, Math.round(y)))
  while (scrollMemory.size > SCROLL_MEMORY_MAX) {
    const oldest = scrollMemory.keys().next().value
    if (oldest === undefined) break
    scrollMemory.delete(oldest)
  }
}

/* 与 App.vue 的 isAccountArea 同口径：账号区离场走 0.3s blur，其余 0.12s */
function isAccountAreaPath(path: string): boolean {
  return path.startsWith('/game') || path === '/wallet' || path === '/user/events'
}

function waitMs(ms: number): Promise<void> {
  if (ms <= 0) return Promise.resolve()
  return new Promise((resolve) => {
    window.setTimeout(resolve, ms)
  })
}

const router = createRouter({
  history: createWebHistory(import.meta.env.BASE_URL),
  /* R28：处理站内 hash 跳转（锚点滚动）
     2026-12-29 质感线 1：
     - 锚点：维持平滑滚动；
     - popstate 的 savedPosition：等 out-in 离场空档结束、新页挂上后再恢复；
     - 返回（back）且滚动记忆里有 to.fullPath：同样等转场落定后恢复；
     - 其余 Push 跳转：显式置顶 { left: 0, top: 0 }（同样等离场落定，旧页
       不会在淡出半途被拽回顶部）。 */
  scrollBehavior(to, from, savedPosition) {
    // 同 path 仅 query 变化（如追新日历手机端中部点日期页签 router.replace）
    // 不置顶：保持当前滚动位置，避免整页被弹回顶部
    if (from.path === to.path && !to.hash) return false
    // 冷启动首跳或同 path 仅 query 变化不跑页面转场，无需等待
    const runsTransition = from.matched.length > 0 && from.path !== to.path
    const reduce = window.matchMedia('(prefers-reduced-motion: reduce)').matches
    const gap = !runsTransition || reduce
      ? 0
      : (isAccountAreaPath(to.path) ? ACCOUNT_LEAVE_MS : PAGE_LEAVE_MS) + LEAVE_SETTLE_BUFFER_MS
    if (to.hash) {
      // R28：站内锚点维持平滑滚动；跨页 hash 也等新页挂上再滚（out-in 期间元素还不在 DOM）
      // 2026-12-31 顶栏统一化：vue-router 的 { el } 直接用 getBoundingClientRect 置顶，
      // 不认 html { scroll-padding-top }（顶栏高度）与目标元素的 scroll-margin-top，
      // 跳锚点后标题会被吸顶顶栏盖住。这里自己量位置：元素绝对纵坐标 − 滚动内边距 − 外边距。
      return waitMs(gap).then(async () => {
        const behavior = reduce ? ('auto' as const) : ('smooth' as const)
        const find = () => {
          try { return document.querySelector(to.hash) } catch { return null }
        }
        // 冷启动带 hash 时 gap 为 0，但新页入场仍有短暂的 translate(0 6px) 位移——
        // 等入场落定再量位置，锚点才不会被带偏 6px（顶部多留的 12px 呼吸距足够兑付）
        if (!gap) {
          if (document.querySelector('.page-enter-active')) {
            await new Promise((r) => setTimeout(r, 240))
          }
        }
        const target = find()
        if (!target) return { el: to.hash, behavior }
        const padTop = parseFloat(getComputedStyle(document.documentElement).scrollPaddingTop) || 0
        const marginTop = parseFloat(getComputedStyle(target).scrollMarginTop) || 0
        const top = target.getBoundingClientRect().top + window.scrollY - padTop - marginTop
        return { top: Math.max(0, top), left: 0, behavior }
      })
    }
    const restore = (top: number, left = 0) => waitMs(gap).then(() => ({ left, top }))
    // popstate 的 savedPosition：等 out-in 离场空档结束、新页挂上后再恢复（避免旧页移出时被夹回 0）
    if (savedPosition) {
      return waitMs(gap).then(() => ({ left: savedPosition.left ?? 0, top: savedPosition.top ?? 0 }))
    }
    // 返回（back）且滚动记忆里有 to.fullPath：同样等转场落定后恢复
    if (navDirection.value === 'back') {
      const remembered = scrollMemory.get(to.fullPath)
      if (remembered !== undefined) return restore(remembered)
    }
    // 其余 Push 跳转：显式置顶 { left: 0, top: 0 }
    return restore(0)
  },
  routes: [
    {
      path: '/',
      name: 'home',
      // 根路径由 RootView 渲染官网 LandingView（URL 保持 '/'）；
      // 已登录用户直接打开根路径同样停在这里（友站既定设计，
      // 2026-11-13 分场景定版：进站停宣传页、不跳转；「落概览」只对
      // 登录动作与已登录访问 /login 生效，见下方守卫与 LoginView）。
      // 旧发现页 DiscoveryView 已于 2026-11-13 连根删除。
      component: () => import('@/views/RootView.vue'),
      meta: { title: '欢迎' },
    },
    // v4 面板：客户端已并入新人指南（2026-12-31 用户拍板：/server 页连根删除，
    // 「支持的客户端 + 配置步骤」统一放 /game/guide；旧 /server 地址只留重定向）。
    // 收藏家页（/collector）已于 2026-11-15 随馆灵功能整页删除（用户亲点）。
    ...(panelV4
      ? [
          // 我的收藏：收藏列表页（老 /favorites 地址复活承接；入口在账号设置，底栏不占位）
          {
            path: '/favorites',
            name: 'favorites',
            component: () => import('@/views/panel/FavoritesView.vue'),
            meta: { title: '我的收藏', requiresAuth: true },
          },
          // ax 换皮批 3（片库面）：/library 片库首页 + 电影/剧集分类页 + 搜索结果页。
          // 2026-11-13 登录落点修复：旧 '/' 发现页（DiscoveryView）已删除；
          // 登录默认落点为用户中心概览 /game/account（同日用户改定），
          // 本页经底坞/顶栏「首页」进入。页面自带双胶囊顶栏与手机玻璃底坞，
          // App.vue 在这些路由下不渲染全局顶栏/PanelTabbar。数据全走现行
          // Emby 协议口与门户口径，不新造接口；海报卡只进详情、不挂播放入口。
          {
            path: '/library',
            name: 'library',
            component: () => import('@/views/panel/StreamHomeView.vue'),
            meta: { title: '片库', requiresAuth: true },
          },
          {
            path: '/library/movies',
            name: 'library-movies',
            component: () => import('@/views/panel/LibraryBrowseView.vue'),
            meta: { title: '电影', requiresAuth: true },
          },
          {
            path: '/library/series',
            name: 'library-series',
            component: () => import('@/views/panel/LibraryBrowseView.vue'),
            meta: { title: '剧集', requiresAuth: true },
          },
          // 追新日历（2026-11-15 接线）：后端 /api/user/emby/calendar 早已实现，
          // 此前前端无入口；入口在电影/剧集分类页页头右上。
          {
            path: '/library/calendar',
            name: 'library-calendar',
            component: () => import('@/views/panel/ChaseCalendarView.vue'),
            meta: { title: '追新日历', requiresAuth: true },
          },
          // 媒体库设置：集合显隐/排序；
          // 入口只在片库首页顶栏（桌面双胶囊 / 手机右上胶囊），数据走
          // /api/user/media-library/settings（GET 读整包、PUT 存整包）。
          {
            path: '/library/settings',
            name: 'library-settings',
            component: () => import('@/views/panel/LibrarySettingsView.vue'),
            meta: { title: '媒体库设置', requiresAuth: true },
          },
          {
            path: '/search',
            name: 'search',
            component: () => import('@/views/panel/SearchView.vue'),
            meta: { title: '搜索', requiresAuth: true },
          },
          // 条目详情：只做信息 + 季集齐全度 + 缺集求补（播放仍走第三方
          // 播放器，不放播放入口）；入口在我的收藏的剧集卡片
          {
            path: '/media/:id',
            name: 'media-detail',
            component: () => import('@/views/panel/MediaDetailView.vue'),
            meta: { title: '详情', requiresAuth: true },
          },
          // 演职人员页：详情页演职横排与收藏页「演职人员」页签的去向；
          // :key 是人员键（tmdb:<id> 或 name:<归一化姓名>，后端负责解析升级）
          {
            path: '/person/:key',
            name: 'person-detail',
            component: () => import('@/views/panel/PersonView.vue'),
            meta: { title: '演职人员', requiresAuth: true },
          },
          // 旧「客户端」页地址（2026-12-31 起不再有独立 /server 页）：平滑重定向到
          // 新人指南，原样带过 #supported-clients / #client-setup 等 hash 与 query，
          // 旧书签与外链不 404；目标页走账号区统一 AxTopBar，不再有特立独行顶栏。
          // 不设 requiresAuth：由目标路由 /game/guide 的登录守卫接手（回跳地址同样带 hash）。
          {
            path: '/server',
            redirect: (to: RouteLocationNormalizedLoaded) => ({
              path: '/game/guide',
              hash: to.hash,
              query: to.query,
            }),
          },
          // v4 游戏化第一批：营地设施（需要登录）
          // 求片反馈（2026-11-13 合并页）：许愿池＋求救信号合并为一页，
          // 三页签（发起请求/我的请求/请求广场）×五类型（影片求片/电影追新/剧集追新/修正信息/其他反馈）；
          // 新页跟随用户外观，不进 V4_PATHS。
          {
            path: '/game/requests',
            name: 'game-requests',
            component: () => import('@/views/game/RequestFeedbackView.vue'),
            meta: { title: '求片反馈', requiresAuth: true },
          },
          // 标题详情（2026-11-14）：单片媒体卡＋该片全部请求，从搜索结果/广场进入
          {
            path: '/game/requests/media',
            name: 'game-request-media',
            component: () => import('@/views/game/RequestMediaDetailView.vue'),
            meta: { title: '求片反馈', requiresAuth: true },
          },
          // 旧地址重定向：/game/wishlist → 新页（透传 query；带 ?q= 时新页
          // 接住预填搜索）；/game/signal → 新页「我的请求」页签。
          {
            path: '/game/wishlist',
            redirect: (to: RouteLocationNormalizedLoaded) => ({ path: '/game/requests', query: to.query }),
          },
          {
            path: '/game/signal',
            redirect: (to: RouteLocationNormalizedLoaded) => ({ path: '/game/requests', query: { ...to.query, tab: 'mine' } }),
          },
          // v4 游戏化：「我的」个人中心（身份卡 / 状态总览 / 分组入口行）；
          // 设置类功能在子页 /game/account/settings（「我的订阅」页已随 2026-11-14 删除单整页删除）
          {
            path: '/game/account',
            name: 'game-account',
            component: () => import('@/views/game/PersonalCenterView.vue'),
            meta: { title: '我的', requiresAuth: true },
          },
          {
            path: '/game/account/settings',
            name: 'game-account-settings',
            component: () => import('@/views/game/AccountSettingsView.vue'),
            meta: { title: '账号设置', requiresAuth: true },
          },
          // 活动中心（2026-12-25 跨年年卡季）：/user/events 不在 /game 前缀下，
          // App.vue 的账号区口径同步纳入（统一顶栏子页返回头＋玻璃底坞）。
          // 页面数据全读真实接口（promo 态 / 套餐目录 / 我的订阅 / 邀请 / 钱包），
          // 活动未开启或窗口外自动切「常驻福利中心」。
          {
            path: '/user/events',
            name: 'user-events',
            component: () => import('@/views/game/EventsCenterView.vue'),
            meta: { title: '活动中心', requiresAuth: true },
          },
          // 订阅服务：按 参考站 订阅逻辑重做的购买页（深色 app 单列流＋吸底结算条）
          {
            path: '/game/account/subscribe',
            name: 'game-account-subscribe',
            component: () => import('@/views/game/SubscriptionPlansView.vue'),
            meta: { title: '订阅服务', requiresAuth: true },
          },
          // 订阅记录（2026-11-13 对齐友站「我的 · 订阅与财务」）：购买订单＋
          // 无订单发放的合并时间线，订单行展示 item_name 快照原文
          {
            path: '/game/account/subscription-records',
            name: 'game-account-subscription-records',
            component: () => import('@/views/game/SubscriptionRecordsView.vue'),
            meta: { title: '订阅记录', requiresAuth: true },
          },
          // 钱包（2026-11-15 照友站整页重做）：余额＋充值钮＋分段页签
          // （我的兑换码：兑换入账/生成礼品卡/我生成的码；资金明细）；
          // 同时是易支付 return_url 落点
          // （/wallet?paid=1），进页即刷新余额并提示到账结果。
          // 不进保活名单：每次进页都重新拉余额，不拿旧数吓人。
          {
            path: '/wallet',
            name: 'wallet',
            component: () => import('@/views/game/WalletView.vue'),
            meta: { title: '我的钱包', requiresAuth: true },
          },
          // 邀请好友（2026-11-13 对齐友站「我的 · 账户」）：邀请码/链接＋
          // 返利规则（比例读后端配置）＋邀请记录（累计返利为台账口径）
          {
            path: '/game/account/invite',
            name: 'game-account-invite',
            component: () => import('@/views/game/InviteFriendsView.vue'),
            meta: { title: '邀请好友', requiresAuth: true },
          },
          // 团队管理（2026-11-18 重建批 2，照友站 /user/team 形态）：
          // 介绍卡＋成员账号区＋两步购买弹窗；成员为团长创建的子账号，
          // 数据走批 1 后端 /api/user/teams。入口在侧栏「我的」组与
          // 手机「我的」菜单账户组（紧随邀请好友），另有订阅页底部提示条。
          {
            path: '/game/account/team',
            name: 'game-account-team',
            component: () => import('@/views/game/TeamView.vue'),
            meta: { title: '团队管理', requiresAuth: true },
          },
          // 「我的」菜单页：用户中心底坞双页签之一（全部功能列表行，一个不丢）
          {
            path: '/game/account/menu',
            name: 'game-account-menu',
            component: () => import('@/views/game/AccountMenuView.vue'),
            meta: { title: '我的', requiresAuth: true },
          },
          // 安装应用整页（2026-11-13）：服务器地址卡＋6 平台客户端下载＋
          // 分步教程；入口在「我的 · 日常与帮助」组，PWA 安装动作在页内保留
          {
            path: '/game/install',
            name: 'game-install',
            component: () => import('@/views/game/InstallAppView.vue'),
            meta: { title: '安装应用', requiresAuth: true },
          },
          // 线路测速（用户中心 · 帮助组）：线路清单只读现行配置下发
          // （账号卡 realms 地址），浏览器直连各入口计时。
          // 不进 V4_PATHS——新页跟随用户外观三态，不钉浅色。
          {
            path: '/game/speedtest',
            name: 'game-speedtest',
            component: () => import('@/views/game/LineSpeedtestView.vue'),
            meta: { title: '线路测速', requiresAuth: true },
          },
          // 新人指南（2026-11-27 用户亲令）：静态上手说明，只放站内
          // 登录后可见，不发外部渠道；入口在「我的 · 帮助」组与侧栏
          // 「帮助」组首位。内容写死在页面组件里，不走后端接口。
          {
            path: '/game/guide',
            name: 'game-guide',
            component: () => import('@/views/game/NewbieGuideView.vue'),
            meta: { title: '新人指南', requiresAuth: true },
          },
        ]
      : []),
    {
      path: '/login',
      name: 'login',
      component: () => import('@/views/LoginView.vue'),
      meta: { title: '登录' },
    },
    // TG 一键登录：后端 tg_bot/login_token.py 生成 {site_base_url}/tg-login?token=xxx，
    // 路由缺失会导致 404（2026-10-10 审计发现）
    {
      path: '/tg-login',
      name: 'tg-login',
      component: () => import('@/views/TgLoginView.vue'),
      meta: { title: 'Telegram 快捷登录' },
    },

    // 探险日志 Hub（/game）整页已删（2026-11-13 页面删减）：旧书签/外链落首页，
    // 不留死链；各设施子页保留不动，入口走头像菜单/左栏/地图针。
    {
      path: '/game',
      redirect: '/',
    },
    // 注册后 TG 绑定引导页：仅注册流程进入，未绑定且管理员开启时展示
    {
      path: '/tg-bind',
      name: 'tg-bind-guide',
      component: () => import('@/views/TgBindGuideView.vue'),
      meta: { title: '绑定 Telegram', requiresAuth: true },
    },
    // 想看：已合并进求片反馈（/game/requests）——库内片「想看」动作在
    // 求片表单的已在库候选卡上。旧地址/收藏带 query 跳过去，
    // 不留重复页（求片反馈页接住 ?q= 预填搜索）。
    {
      path: '/want',
      redirect: (to) => ({ path: '/game/requests', query: to.query }),
    },
    // 求片登记旧地址：功能已并入求片反馈，旧链接/收藏跳过去（带上 query），
    // 不留重复旧页。
    {
      path: '/store-requests',
      redirect: (to) => ({ path: '/game/requests', query: to.query }),
    },
    // 隐私政策：公开页（Google OAuth 验证要求挂在本站域名下），
    // 不带 requiresAuth，路由守卫只拦 requiresAuth 路由，未登录也能直接打开。
    {
      path: '/privacy',
      name: 'privacy',
      component: () => import('@/views/PrivacyView.vue'),
      meta: { title: '隐私政策' },
    },
    // 开源许可：公开页（站内软解用的自编 LGPL 解码器许可说明），
    // 不带 requiresAuth，未登录也能直接打开；管理端软解卡片链到这里。
    {
      path: '/licenses',
      name: 'licenses',
      component: () => import('@/views/LicensesView.vue'),
      meta: { title: '开源许可' },
    },
    // ax 换皮批 1（营销面）：官网定价，公开页不带 requiresAuth，自带悬浮胶囊导航，
    // App.vue 按路由名（pricing）不渲染全局顶栏/底坞。
    // 官网首页已按 2026-11-13 定版绑到根路径 '/'（RootView 未登录分支渲染
    // LandingView），/welcome 只留旧链接/书签重定向，不再单独渲染。
    {
      path: '/welcome',
      redirect: '/',
    },
    {
      path: '/pricing',
      name: 'pricing',
      component: () => import('@/views/marketing/PricingView.vue'),
      meta: { title: '定价' },
    },
    // ==================== 媒体详情与播放（v2.42.5：媒体库/搜索浏览页已删；
    // 2026-10-13 旧页面清理：/profile、/media/:id 两路由已删） ====================
    // 老地址 /profile、/media、/history 的书签与外部链接：
    // 这些入口不再有对应页面，全部落到兜底 404 页（页面里会给「回首页」的出口）。
    // 例外：/media/:id 已按新口径复活为条目详情页（见上 panelV4 路由：
    // 只做信息 + 季集 + 缺集求补，不恢复浏览/播放）；
    // /library 与 /search 已由 ax 换皮批 3 按片库面口径复活为真实页面
    // （见上 panelV4 路由：海报墙 + 顶栏搜索，只浏览、不做网页播放）。
    // 注意：/profile 的承接入口是 /game/account（账号设置设施）。
    // 网页播放器（2026-11-13 用户改规矩立项）：全屏播放页，自带覆盖层，
    // 不挂 panel 布局。契约：/play/:id?ms=<MediaSourceId>&at=<起始秒数>，
    // ms/at 均可选，批 3 播放前弹层的「开始播放」按此契约跳转。
    {
      path: '/play/:id',
      name: 'web-player',
      component: () => import('@/views/WebPlayerView.vue'),
      meta: { title: '播放', requiresAuth: true },
    },
    // 4K MSE 探针（一次性真机诊断，2026-11-17）：隐藏页，不进任何
    // 导航/菜单；页面只对 staff 渲染、回传端点只对 staff 放行。
    // 路线定音后本路由与探针页一并退役。
    {
      path: '/probe-4k',
      name: 'probe-4k',
      component: () => import('@/views/Probe4kView.vue'),
      meta: { title: '4K 探针', requiresAuth: true },
    },
    {
      path: '/:pathMatch(.*)*',
      name: 'not-found',
      component: () => import('@/views/NotFoundView.vue'),
      meta: { title: '页面未找到' },
    },
  ],
})

// 弱网导航等待反馈（2026-12-29 晚「点了没反应」排查）：必须在其它 beforeEach
// 之前注册，计时才覆盖得住守卫与懒加载路由组件解析的整段等待（见 utils/routePending）
installRoutePending(router)

// 路由守卫
let initialized = false

router.beforeEach(async (to, from) => {
  const userStore = useUserStore()

  // 离场滚动记忆：只记已匹配过路由的旧页（冷启动首跳的 from 是空壳）
  if (from.matched.length > 0) {
    rememberScroll(from.fullPath, window.scrollY)
  }

  // 本次导航方向（App.vue 转场与 scrollBehavior 共用；必须在导航落定前写好）
  if (from.matched.length === 0) {
    navDirection.value = 'none'
  } else if (pendingPop) {
    pendingPop = false
    const target = pendingPopPosition
    pendingPopPosition = null
    navDirection.value =
      target !== null && lastHistoryPosition !== null && target !== lastHistoryPosition
        ? target < lastHistoryPosition
          ? 'back'
          : 'forward'
        : 'none'
  } else {
    navDirection.value = 'forward'
  }

  if (!initialized) {
    userStore.init()
    initialized = true
  }

  // 落点分场景（2026-11-13 21:22 用户亲定最终版，照友站）：
  // ① 登录动作成功 → 概览 /game/account（由 LoginView 的 postAuthTarget
  //    在提交成功时直落，不经本守卫转发）；
  // ② 已登录直接打开 '/'（含冷启动）→ 停官网宣传页，本守卫不跳转
  //    （RootView 无条件渲染 LandingView，页内「进入后台」钮进概览）；
  // ③ 已登录访问 /login → 下方守卫直落概览。
  // 根路径只剩官网一面，标题恒为「欢迎」
  const metaTitle = to.name === 'home' ? '欢迎' : to.meta.title
  if (metaTitle) {
    document.title = pageTitle(metaTitle as string | undefined)
  }

  // 未登录访问受保护页面 → 跳转登录页并记录回跳地址
  if (to.meta.requiresAuth) {
    const hasToken = localStorage.getItem('access_token')
    if (!hasToken && !userStore.isLoggedIn) {
      return { name: 'login', query: { redirect: to.fullPath } }
    }
    // 有 token 但没有用户信息（刷新页面），拉取一次
    if (!userStore.user) {
      try {
        await userStore.fetchUser()
      } catch {
        return { name: 'login', query: { redirect: to.fullPath } }
      }
    }
  }

  // 已登录访问登录页 → 直落概览 /game/account（不绕根路径转发：
  // 根路径已按分场景口径停宣传页，不再承接落点中转）。
  // panelV4 关闭时 /game/account 路由不存在，回退 home 降级。
  if (to.name === 'login' && userStore.isLoggedIn) {
    return panelV4 ? { path: '/game/account', replace: true } : { name: 'home' }
  }

  return true
})

// v4 面板第一版只做纸色浅色：在 v4 路由下强制 light，离开时恢复
// （v4 视图自带 .v4-scope 纸色变量，这里只处理 html data-theme 与浏览器工具栏色）
// 例外（2026-11-13 ax 1:1 跟进）：/game/account（概览）已自带主题跟随，
// 不再钉 light——本集合摘除该路径后守卫对它走 restoreUserTheme；
// /game/account/menu（我的）本就不在集合内，同样跟随用户外观。
// 例外（2026-11-14 桌面统一壳单）：/game/account/settings
// 已摘掉 .v4-scope 纸面嵌套（页根改挂 .ax-shell-scope 承接壳内令牌），
// 不再是纸面页，一并摘除钉 light，外观跟随用户三态（与概览同口径）。
// 「我的订阅」页（/game/account/member）已随 2026-11-14 删除单整页删除，路由已注销。
// 例外（2026-11-13 二级页重做组 A）：/server 已换 ax 布局，一并摘除——
// 2026-12-31 起 /server 重定向到 /game/guide（账号区，自带主题跟随），
// 不再有独立页面，同样不由守卫钉 light。
// 播放账号页（原 /game/operator）已随 2026-11-18 删除单整页删除，路由已注销。
// 批 1+2 删除后：'/collections'（合集）路由已删，一并摘除。
// #127 能量删除：'/game/ledger'（能量明细）路由已删，一并摘除。
export const V4_PATHS = new Set(['/', '/want', '/store-requests'])
// FE-27 收口（2026-11-17）：/favorites 与 /media/:id、/person/:key 都是
// 片库面（StreamShell）页面，全页只用 .stream-scope 色板 C 令牌
// （--ax-s-*），实际深浅由 data-stream-theme 决定（已并回全站
// aetrix-theme 主口径）。此前把它们钉 light 会让 html data-theme 与
// theme-color 恒为浅色、与深色页面互相打架，故一并摘除钉 light，
// 这三页与其它页面一样走 restoreUserTheme。
// 底部坞由 App.vue 全局常驻渲染（PanelTabbar，≤768px 唯一一套，
// 桌面 ≥769px 由 CSS 隐藏）；各视图模板不再自带 <PanelTabbar/>。
function restoreUserTheme() {
  // 从 useTheme.ts 同 key 读用户偏好（缺省与 useTheme/index.html 一致：light）。
  // 此前这里缺省 fallback 写成 dark：没存过偏好的用户切页时 html 被摘掉
  // data-theme（浅色页瞬间变黑），而调用 useTheme 的页面又自己改回浅色，
  // 同一会话里概览黑 / 片库白来回跳（2026-12-27 用户截图实锤的深浅割裂）。
  const pref = readStoredThemePreference()
  const systemLight =
    typeof window !== 'undefined' &&
    !!window.matchMedia?.('(prefers-color-scheme: light)').matches
  const light = resolveThemePreference(pref, systemLight) === 'light'
  const html = document.documentElement
  if (light) html.setAttribute('data-theme', 'light')
  else html.removeAttribute('data-theme')
  // 浏览器工具栏色跟回用户主题（与 useTheme.ts applyTheme 一致）
  document
    .querySelector('meta[name="theme-color"]')
    ?.setAttribute('content', light ? '#f5f1ea' : '#0c0a09')
}
router.afterEach((to) => {
  if (!panelV4) return
  // 尾斜杠规范化：/game/ 与 /game 是同一页；根路径 '/' 去掉斜杠会变空串，要兜回 '/'
  const v4Path = to.path.replace(/\/+$/, '') || '/'
  // 根路径完成导航的恒为官网宣传页（未登录与已登录进站都停这里，
  // 分场景定版后不再有「已登录被送走」的前提），跟随用户主题，不钉纸色。
  const rootIsLanding = v4Path === '/'
  if (V4_PATHS.has(v4Path) && !rootIsLanding) {
    document.documentElement.setAttribute('data-theme', 'light')
    document.querySelector('meta[name="theme-color"]')?.setAttribute('content', '#f5f1ea')
  } else {
    restoreUserTheme()
  }
})

// SPA 部署竞态兜底：动态 import 失败（chunk 已被新部署替换）时交给
// utils/chunkRecovery 统一恢复（预算内自动刷新、超预算出重试横条）；
// 同一轮失败可能与 main.ts 的 vite:preloadError 重复到达，防重复计数
// 在恢复实现内用闩锁统一处理，这里不另写判定与计数。
router.onError((err: unknown) => {
  handleChunkLoadError(err)
})
router.afterEach((_to, _from, failure) => {
  // 只认成功导航：vue-router 对失败导航同样触发 afterEach，失败时清计数
  // 会把刚累积的刷新预算误清掉（见 utils/chunkRecovery 文件头）。
  if (!failure) {
    // 记下当前历史条目的 position，供下一次 popstate 比较前进/后退
    const pos = readHistoryPosition()
    if (pos !== null) lastHistoryPosition = pos
    resetChunkRecoveryState()
  }
})

/* ===== 路由空闲预取（2026-12-29 App 质感线 A）=====
   iPhone 实机教训：此前只在 requestIdleCallback 里预取 PersonalCenterView，
   iOS Safari 不支持该 API，导致 iPhone 上这段预取从未跑过。
   现改为 setTimeout 为主（首次路由就绪、首屏画完后 1.8s，落在 1.5–2.5s 区间），
   requestIdleCallback 仅在支持的浏览器里当可选加速（先到先跑）；两者共用
   idlePrefetchFinished 闩锁，全程只触发一轮。
   执行时再判条件，不满足就静默跳过：
   - 已登录（userStore.isLoggedIn 或 localStorage.access_token）；
   - 有片库访问权（getEmbyAccessState() === 'granted'；访问态 unknown 时最多再等 3 拍）；
   - 非省流量（connection.saveData）且非 2g/3g/slow-2g（connection.effectiveType）。
   预热的 6 个视图本来就是路由懒加载分包，这里只走运行时 import()，不新增静态依赖，
   首屏预算零增长；加载失败静默（chunkRecovery 只管真实导航的失败恢复）。 */
const IDLE_PREFETCH_DELAY_MS = 1800
const IDLE_PREFETCH_RETRY_MS = 1200
const IDLE_PREFETCH_MAX_RETRIES = 3
const IDLE_PREFETCH_SLOW_NETS = ['slow-2g', '2g', '3g']
const IDLE_PREFETCH_ROUTES = [
  () => import('@/views/panel/MediaDetailView.vue'),
  () => import('@/views/panel/LibraryBrowseView.vue'),
  () => import('@/views/panel/SearchView.vue'),
  () => import('@/views/panel/ChaseCalendarView.vue'),
  () => import('@/views/panel/FavoritesView.vue'),
  () => import('@/views/game/PersonalCenterView.vue'),
]

type NetworkConnectionLike = { saveData?: boolean; effectiveType?: string }

let idlePrefetchFinished = false
let idlePrefetchTimer: number | undefined
let idlePrefetchRetries = 0

function isSlowOrSaveDataNetwork(): boolean {
  const nav =
    typeof navigator !== 'undefined'
      ? (navigator as Navigator & { connection?: NetworkConnectionLike })
      : null
  const conn = nav?.connection
  if (!conn) return false
  if (conn.saveData) return true
  return !!conn.effectiveType && IDLE_PREFETCH_SLOW_NETS.includes(conn.effectiveType)
}

function runIdlePrefetch(): void {
  if (idlePrefetchFinished) return
  let loggedIn = false
  try {
    loggedIn = useUserStore().isLoggedIn || !!localStorage.getItem('access_token')
  } catch {
    loggedIn = false
  }
  // 未登录不占闩锁：本次 SPA 会话里登录后，下一次导航落定会重新排期
  if (!loggedIn) return
  if (isSlowOrSaveDataNetwork()) {
    idlePrefetchFinished = true
    return
  }
  const access = getEmbyAccessState()
  if (access === 'denied') {
    idlePrefetchFinished = true
    return
  }
  if (access !== 'granted') {
    if (idlePrefetchRetries < IDLE_PREFETCH_MAX_RETRIES) {
      idlePrefetchRetries += 1
      idlePrefetchTimer = window.setTimeout(() => {
        idlePrefetchTimer = undefined
        runIdlePrefetch()
      }, IDLE_PREFETCH_RETRY_MS)
    } else {
      idlePrefetchFinished = true
    }
    return
  }
  idlePrefetchFinished = true
  for (const load of IDLE_PREFETCH_ROUTES) {
    void load().catch(() => {})
  }
}

function scheduleIdlePrefetch(): void {
  if (idlePrefetchFinished || idlePrefetchTimer !== undefined) return
  idlePrefetchTimer = window.setTimeout(() => {
    idlePrefetchTimer = undefined
    runIdlePrefetch()
  }, IDLE_PREFETCH_DELAY_MS)
  const ric = (
    window as Window & {
      requestIdleCallback?: (cb: () => void, opts?: { timeout: number }) => number
    }
  ).requestIdleCallback
  if (typeof ric === 'function') {
    ric(() => {
      if (idlePrefetchTimer !== undefined) {
        window.clearTimeout(idlePrefetchTimer)
        idlePrefetchTimer = undefined
      }
      runIdlePrefetch()
    }, { timeout: 3000 })
  }
}

if (typeof window !== 'undefined') {
  void router.isReady().then(() => {
    scheduleIdlePrefetch()
  })
}
// 停在第 1 页未登录、之后在 SPA 内登录成功 / 进到片库面时补排一次
router.afterEach((_to, _from, failure) => {
  if (!failure) scheduleIdlePrefetch()
})

export default router
