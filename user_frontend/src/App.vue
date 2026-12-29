<script setup lang="ts">
/* 光学材质批（2026-12-14）：受光边/透镜模糊/噪点三件令牌与两条入场关键帧。
   由人不在 main.ts 里全量引入（U0 冻结：新增全量引入须改脚本登记表），
   改由始终在场的 App.vue 引入，与 modal-glass.css 同口径。 */
import './styles/ax-optics.css'
/* 共享弹窗面令牌（--modal-*）：只见于各弹窗外壳的样式表，而官网 LandingView
   与 AxNavPill 的遮罩也在引这些令牌；弹窗外壳改为异步后样式表会随之挪进
   异步 chunk，故由始终在场的 App.vue 显式兜住，保证落地页首帧仍有定义。 */
import './styles/modal-glass.css'
import { RouterView, useRoute, useRouter } from 'vue-router'
import { computed, h, onMounted, onUnmounted, ref, watch, type Component } from 'vue'
import { defineAsyncComponentWithChunkRecovery } from '@/utils/chunkRecovery'
import Toast from '@/components/Toast.vue'
import { useToast } from '@/composables/useToast'
import { useUserStore } from '@/stores/user'
import { usePanelStore } from '@/stores/panel'
import { refreshEmbyBaseUrl, getEmbyAccessState, useEmbyAccessEpoch } from '@/api/emby'
// 导航方向（2026-12-29 App 质感线 1）：push=forward / popstate=back / 冷启动=none，
// 由 router/index.ts 在导航落定前写好，这里只读来做方向转场
import { useNavDirection } from '@/router'
// 弱网导航等待反馈（2026-12-29 晚排查）：懒加载路由 chunk 在弱网/断网瞬间挂起时，
// 旧页还在、界面全无反馈会像「点了没反应」；超过阈值才显示顶部细进度条与慢网重试
import { retryPendingNavigation, useRoutePending } from '@/utils/routePending'

/* ===== 全局壳按需异步（首屏轻量化）=====
   AppHeader / AxTopBar / PanelTabbar / AxAccountDock / TgBindModal 此前随入口
   同步打包：落地页 '/'、片库 /library*、播放页 /play* 这些路由一个全局壳都不渲染，
   却要先下载全部壳代码（AppHeader 993 行、TgBindModal 673 行连带 Modal 427 行…）、
   全局样式和它们依赖的接口模块。改为 defineAsyncComponent 后，只有 v-if 真正命中的
   壳才会去取对应 chunk；外壳互斥（任一路由最多命中一种导航壳），不会叠加请求。
   顶栏两类（AppHeader、AxTopBar）是 sticky 占文档流的，给等高空位（loadingComponent）
   撑住高度，避免真实顶栏后到时把首屏内容顶下去造成 CLS；底部坞与账号坞是 fixed 浮层，
   不占文档流，无需占位。 */
const HeaderSlot: Component = {
  name: 'HeaderSlot',
  render: () =>
    h('div', {
      class: 'shell-slot shell-slot--header',
      'aria-hidden': 'true',
    }),
}
const TopBarSlot: Component = {
  name: 'TopBarSlot',
  render: () =>
    h('div', {
      // 带 ax-topbar 类：订阅页手机端 App.vue 的 :deep(.ax-topbar) 隐藏规则把占位一并收起
      class: 'ax-topbar shell-slot shell-slot--topbar',
      'aria-hidden': 'true',
    }),
}
// 五个壳一律走 chunk 恢复 helper（onError 先 retry 一次、仍失败统一恢复）：
// 裸 defineAsyncComponent 失败静默渲染空，部署换包后旧标签页壳会无声消失。
const AppHeader = defineAsyncComponentWithChunkRecovery(
  () => import('@/components/AppHeader.vue'),
  { loadingComponent: HeaderSlot, delay: 0 },
)
const AxTopBar = defineAsyncComponentWithChunkRecovery(
  () => import('@/components/ax/AxTopBar.vue'),
  { loadingComponent: TopBarSlot, delay: 0 },
)
const PanelTabbar = defineAsyncComponentWithChunkRecovery(() => import('@/components/panel/PanelTabbar.vue'))
const AxAccountDock = defineAsyncComponentWithChunkRecovery(() => import('@/components/ax/AxAccountDock.vue'))
const TgBindModal = defineAsyncComponentWithChunkRecovery(() => import('@/components/TgBindModal.vue'))

const { messages, remove, warning } = useToast()
const userStore = useUserStore()
const panelStore = usePanelStore()

/* 账号切换（含退出变 null）时清空面板缓存：新账号不许看到上一个账号的面板数据。
   watch 默认非 immediate，挂载时不触发；id 未变时回调内再跳过一次，双保险。 */
watch(
  () => userStore.user?.id ?? null,
  (id, prevId) => {
    if (id === prevId) return
    panelStore.reset()
    // 切号后按路由重载，避免面板卡空态
    if (route.path.startsWith('/server')) {
      void panelStore.loadServer(true)
    }
    // 旧发现页（loadHome 的今日/包裹/脉搏/信件面）已删除，不再预载。
  },
)
const route = useRoute()

/**
 * 全局导航壳：同一份导航定义（src/config/navigation.ts），两种断点形态：
 *
 *   ≥769px  顶栏：品牌 + 主导航（≥900px 横排、769~900px 顶栏第二行滑动选项卡）
 *   ≤768px  底部坞（PanelTabbar，纸色）：拇指区常驻 Tab 栏是移动端的肌肉记忆，
 *           条目与顶栏完全同源、不增不减；桌面 ≥769px 由 CSS 隐藏。
 *
 * 页面底部留白用 --au-dock-space 跟着坞的高度走：≥769px 为 0，≤768px 给坞让位。
 */
const showChrome = computed(
  // 登录页、ax 营销面（官网/定价，自带悬浮胶囊导航）与 404 页为独立全幅版式，
  // 不渲染全局顶栏/底坞；其余页面照旧。
  // 根路径恒为官网宣传页（RootView 分发，自带导航）：未登录与已登录
  // 进站都停这里（分场景定版），一律不叠全局壳，否则宣传页会出现
  // 双导航。
  () =>
    !['login', 'landing', 'pricing', 'not-found'].includes(route.name as string) &&
    route.path !== '/',
)

/**
 * ax 换皮批 2：办事面（/game/* 与 /shop）走 AxAccountLayout 左栏框架，
 * 全局顶栏在这些路由下不再渲染（导航由左栏承担）。
 *
 * ax 订阅/用户中心单（2026-11-13）：手机底部坞按路由区域分两套——
 * 用户中心区域渲染玻璃双页签 AxAccountDock（概览/我的），不再渲染
 * PanelTabbar；片库区域（批 3 的 isStreamArea）渲染它自己的双玻璃块，
 * 两区域路径不重叠、条件互斥，不会并存。订阅页自身有吸底结算条占底，
 * 双页签在该页隐藏（isSubscribePage）。
 * 变基对齐批 3 后，PanelTabbar 的条件应为 showChrome && !isAccountArea && !isStreamArea。
 */
/* 钱包页路径是顶层 /wallet（易支付 return_url 落点，路径不能挪），但
   形态属账号区：视图自带 AxAccountLayout，若按非账号区再叠全局顶栏与
   PanelTabbar 就是三层壳（2026-11-15 用户真机亲指），故一并算账号区。 */
const isAccountArea = computed(
  () => route.path.startsWith('/game') || route.path === '/wallet' || route.path === '/user/events',
)
const isSubscribePage = computed(() => route.name === 'game-account-subscribe')

/**
 * ax 换皮批 3：片库面（/library*、/search、/media/*、/person/*、/favorites）自带
 * 双胶囊顶栏与手机液态玻璃底部导航（StreamShell），全局顶栏与
 * PanelTabbar 在这些路由下都不再渲染，避免双导航并存。
 * 变基 2026-11-13：/play 也计入片库面（播放页隐藏全局顶栏/底坞，
 * 与 #85 web-player 全屏覆盖一致）。
 */
const isStreamArea = computed(
  () =>
    route.path === '/library' ||
    route.path.startsWith('/library/') ||
    route.path === '/search' ||
    route.path.startsWith('/media/') ||
    route.path.startsWith('/person/') ||
    route.path === '/favorites' ||
    route.path === '/play' ||
    route.path.startsWith('/play/'),
)
const showHeader = computed(() => showChrome.value && !isAccountArea.value && !isStreamArea.value)

/**
 * 统一顶栏（2026-11-14 用户亲点「没固定，没统一」）：账户区在此一处
 * 挂 AxTopBar（sticky 玻璃条 + 右上「前往流媒体」常驻胶囊），各页不再
 * 自带页头品牌行——概览/我的原先各写一份（一处有彩虹边框、一处没有、
 * 都不固定）已删。标题口径照友站两页：概览用站名、「我的」页用
 * 「我的」，其余账户页一律站名（页内自有 H1，不在顶栏重复）。
 * 例外（2026-11-18）：邀请页照友站子页头形态，手机端顶栏换成
 * 「‹ 邀请好友」返回头（见下方 accountBarBackTo），桌面仍站名。
 * 账号设置页同款（2026-11-18 用户中心自查 S-1）：手机端顶栏换成
 * 「‹ 账号安全」返回头，桌面仍站名。
 * 钱包页同款（2026-12-08 移动端全量 pass 第一批 P2，用户 20:34 追加）：
 * 友站钱包页顶栏有返回箭头＋“钱包”导航标题，本站只有站标行、无返回
 * 入口；手机端顶栏换成「‹ 钱包」返回头，回概览（/game/account），桌面仍站名。
 * 片库面由 StreamShell 内挂同一组件（手机端），AppHeader 区由
 * AppHeader 在右侧复用同一颗胶囊，三区同形态。
 */
const accountBarTitle = computed(() =>
  route.name === 'game-account-menu'
    ? '我的'
    : route.name === 'game-account-invite'
      ? '邀请好友'
      : route.name === 'game-account-settings'
        ? '账号安全'
        : route.name === 'wallet'
          ? '钱包'
          : route.name === 'user-events'
            ? '活动中心'
            : '',
)
/* 子页返回头（2026-11-18 邀请页对齐友站）：邀请页手机端顶栏出
   「‹ 邀请好友」返回头（AxTopBar 子页模式），页内原返回行随之摘除；
   桌面端顶栏维持站标口径（子页模式只在 ≤768px 生效）。
   账号设置页同款（S-1）：手机端出「‹ 账号安全」返回头，回「我的」
   菜单页（/game/account/menu）。
   钱包页同款（2026-12-08 P2 追加）：手机端出「‹ 钱包」返回头，回概览
   （/game/account，侧栏口径“我的概览”、底坞“概览”页签）；返回用站内
   现有 AxTopBar backTo 口径（固定回父页），不另造返回行、不动底栏。 */
const accountBarBackTo = computed(() =>
  route.name === 'wallet'
    ? '/game/account'
    : route.name === 'user-events'
      ? '/game/account'
      : route.name === 'game-account-invite' || route.name === 'game-account-settings'
        ? '/game/account/menu'
        : '',
)

/**
 * 底部坞改走 App.vue 全局常驻（PanelTabbar，≤768px 唯一一套）：
 * 各视图不再自带 <PanelTabbar/>，非 v4 路由（/tg-bind 等）也认同一套，
 * 桌面 ≥769px 由 CSS 隐藏（DESIGN.md v1.1：桌面导航只留顶栏）。
 */

/**
 * 常驻缓存视图（个人中心 PersonalCenterView 等）常驻缓存：切 tab 不再销毁重建，
 * 回来秒出上次的数据，各视图在 onActivated 里做静默刷新（不闪骨架屏）。
 *
 * 缓存 key = 路由 path + 用户 id + 登录会话序列：
 * - 同一 tab 内的实例复用，滚动位置、选项卡状态都保留；
 * - 登出 / 换号 / 重新登录后旧实例不再复用，不会看到上一个登录态的数据；
 * - 未列入 include 的页面（登录等）不受影响，照常每次重建。
 *
 * 2026-10-13：钱包页已删，WalletView 移出缓存；旧页面清理，
 * ProfileView（/profile 已删）→ AccountSettingsView（/game/account）。
 * 2026-11-13：商店整店删除，ShopView 移出缓存。
 * 2026-11-06：/game/account 改为个人中心 PersonalCenterView，缓存对象随之更换；
 * 账号设置（/game/account/settings）是子页，不进缓存（「我的订阅」页已删除）。
 */
// RootView 是根路径分发组件（官网面），一并常驻缓存
// 2026-11-14：片库四页签（首页 StreamHomeView、电影/剧集 LibraryBrowseView、
// 收藏 FavoritesView）加入保活——此前切个页签就销毁重建、全量重拉再看一遍
// 骨架。三视图均显式 defineOptions name 与 include 对齐（不靠文件名推断）；
// 电影/剧集同组件不同 path，viewCacheKey 已含 route.path，各占一份缓存。
// 各视图在 onActivated 里按 5 分钟 TTL 静默刷新（不闪骨架）。
const KEEP_ALIVE_VIEWS = [
  'RootView',
  'PersonalCenterView',
  'StreamHomeView',
  'LibraryBrowseView',
  'FavoritesView',
]
const embyAccessEpoch = useEmbyAccessEpoch()
const viewCacheKey = computed(
  () => `${route.path}:${userStore.user?.id ?? 'guest'}#${userStore.sessionSeq}#${embyAccessEpoch.value}`,
)

const router = useRouter()
const navDirection = useNavDirection()
/* /play 沉浸页转场只淡入不位移（黑底播放器整块横滑违和，2026-12-29 质感线 1） */
const isPlayRoute = computed(() => route.name === 'web-player')
const routePending = useRoutePending()

let lastTgNotify = 0
function onTgNotBound(e: Event) {
  // 节流：多接口同时 403 时只处理一次
  const now = Date.now()
  if (now - lastTgNotify < 3000) return
  lastTgNotify = now
  const message = (e as CustomEvent)?.detail?.message || '绑定 Telegram 后才能用这个功能，正在带你去绑定'
  warning(message + '，正在前往绑定')
  setTimeout(() => router.push('/game/account'), 600)
}

// ===== 全局 TG 绑定自动弹窗 =====
// 新用户注册后（或任何未绑定用户进入应用时），自动弹出绑定弹窗。
// 这是 LoginView → /tg-bind 页面跳转之外的第二道保险：即使跳转被绕过，
// 用户依然会看到弹窗。已绑定用户永远不会弹。
const showGlobalTgBind = ref(false)
const TG_GUIDE_SHOWN_KEY = 'tg_bind_guide_shown'

async function checkTgBindGuide() {
  // 未登录不查
  if (!userStore.isLoggedIn) return
  // 登录页、/tg-bind 引导页不打扰（2026-10-13：播放页已删）
  if (route.name === 'login' || route.path === '/tg-bind') return
  // 每个标签页会话只自动弹一次，避免刷新反复打扰
  if (sessionStorage.getItem(TG_GUIDE_SHOWN_KEY)) return
  try {
    // 登录后延迟 1.5s 才跑的状态查询：api/tg 按需取，不进首屏静态闭包
    const { tgApi } = await import('@/api/tg')
    const st = await tgApi.status()
    // 已绑定、或引导被管理员关闭 → 不弹
    if (st.bound || !st.guide_enabled) return
    sessionStorage.setItem(TG_GUIDE_SHOWN_KEY, '1')
    showGlobalTgBind.value = true
  } catch {
    // 状态拉取失败：静默，不锁死用户
  }
}

function handleGlobalTgBound() {
  // 绑定成功后：标记已展示，下次不再自动弹（st.bound=true 也不会再弹，双保险）
  sessionStorage.setItem(TG_GUIDE_SHOWN_KEY, '1')
}

/* 首页首屏预热（2026-12-08 移动端全量 pass P1）：App 启动后空闲时先拉
   首屏四腿写进 SWR 缓存，用户再点进媒体库直接秒画、静默刷新随后替换。
   只在未进媒体库时做（已在 /library 内由 StreamHomeView 自己拉，不重复）；
   预热失败静默（prefetch 内部不抛错），chunk 预加载失败同样静默。
   延迟 2s 发：不与首屏自己的请求抢带宽，TG 引导检查（1.5s）先行。 */
let homePrefetchTimer: number | undefined
function scheduleHomePrefetch() {
  if (!userStore.isLoggedIn) return
  if (route.path.startsWith('/library')) return
  if (homePrefetchTimer !== undefined) return
  homePrefetchTimer = window.setTimeout(() => {
    homePrefetchTimer = undefined
    /* 2s 内用户已进媒体库就不重复拉（视图自己在拉）；未开通/访问态未就绪不预热：
       /emby/* 会全 401（无 Emby token），白白打一堆 401 */
    if (!userStore.isLoggedIn || route.path.startsWith('/library')) return
    if (getEmbyAccessState() !== 'granted') return
    void import('@/views/panel/StreamHomeView.vue').catch(() => {})
    // 预热工具同样按需取（2s 后才用），不进首屏静态闭包；chunk 到手后再发预热请求
    void import('@/api/streamHomeCache')
      .then(({ prefetchStreamHomeFirstScreen }) => {
        if (!userStore.isLoggedIn || route.path.startsWith('/library')) return
        void prefetchStreamHomeFirstScreen(userStore.user?.id ?? 'guest', userStore.sessionSeq)
      })
      .catch(() => {})
  }, 2000)
}

onMounted(() => {
  window.addEventListener('tg-not-bound', onTgNotBound)
  userStore.init()
  // P0#1：后台重新校验 EA 地址（8001→8002 这类变更 1 小时内自动纠正，不阻塞首屏）
  refreshEmbyBaseUrl()
  // 有登录 token 时后台刷新一次用户信息：购买订阅后 localStorage 里缓存的
  // is_vip 会过期，不刷新则媒体库详情页一直显示"没有生效中的订阅"
  //（2026-09-26 线上实测）。401 时拦截器会自动用 refresh token 续期。
  if (userStore.isLoggedIn) {
    userStore.fetchUser().catch(() => {})
  }
  // TG 绑定引导：延迟 1.5s 等首屏稳定后检查，避免与首屏加载抢资源
  setTimeout(() => { checkTgBindGuide() }, 1500)
  // 首页首屏预热（P1）：空闲时先把首屏四腿写进缓存，进媒体库直接秒画
  scheduleHomePrefetch()
})
onUnmounted(() => {
  window.removeEventListener('tg-not-bound', onTgNotBound)
  if (homePrefetchTimer !== undefined) window.clearTimeout(homePrefetchTimer)
})

// 登录状态变化（注册/登录成功）时检查一次：覆盖 LoginView 跳转被绕过的场景
watch(
  () => userStore.isLoggedIn,
  (loggedIn) => {
    if (loggedIn) {
      setTimeout(() => { checkTgBindGuide() }, 1500)
      scheduleHomePrefetch()
    } else {
      // 登出后清除标记，下次登录重新评估
      sessionStorage.removeItem(TG_GUIDE_SHOWN_KEY)
      showGlobalTgBind.value = false
    }
  },
)
// 路由切换时也检查一次（比如注册后直接落在首页的场景）
watch(
  () => route.path,
  () => {
    // 延迟到路由稳定后
    setTimeout(() => { checkTgBindGuide() }, 800)
  },
)
</script>

<template>
  <div
    class="app-shell"
    :class="{ 'is-subscribe': isSubscribePage }"
    :data-area="isAccountArea ? 'account' : isStreamArea ? 'stream' : 'other'"
    :data-nav-dir="isPlayRoute ? 'fade' : navDirection"
  >
    <AppHeader v-if="showHeader" />
    <AxTopBar v-if="showChrome && isAccountArea" :title="accountBarTitle" :back-to="accountBarBackTo" />
    <RouterView v-slot="{ Component }">
      <!-- max=12：key 按登录会话隔离，登出/换号后旧实例不再命中，攒多了自动淘汰最旧的 -->
      <!-- 嵌套顺序必须是 Transition 在外、KeepAlive 在内（Vue 官方组合形态）：
           反过来 KeepAlive 的直接子级是 Transition，include 只会拿去比
           "Transition" 这个名字，名单永远命不中——此前 RootView /
           PersonalCenterView 名义上保活、实际从未缓存（2026-11-14 亲验：
           首页切走再切回 DOM 探针丢失、整页重挂载重拉）。 -->
      <Transition name="page" mode="out-in">
        <KeepAlive :include="KEEP_ALIVE_VIEWS" :max="12">
          <component :is="Component" :key="viewCacheKey" />
        </KeepAlive>
      </Transition>
    </RouterView>
    <PanelTabbar v-if="showChrome && !isAccountArea && !isStreamArea" />
    <AxAccountDock v-if="showChrome && isAccountArea && !isSubscribePage" />
    <Toast :messages="messages" @remove="remove" />
    <!-- 弱网导航等待反馈（utils/routePending）：挂起 >150ms 才出顶部 3px 细条，
         不挡点击（pointer-events:none）；>8s 才出带重试的小胶囊（都是临时候态，
         不是骨架屏 / 转圈屏） -->
    <div v-if="routePending.slow" class="nav-pending" role="progressbar" aria-label="页面加载中">
      <span class="nav-pending__bar" aria-hidden="true"></span>
    </div>
    <div v-if="routePending.stuck" class="nav-stuck" role="alert">
      <span class="nav-stuck__text">网络较慢，仍在加载…</span>
      <button type="button" class="nav-stuck__retry" @click="retryPendingNavigation">重试</button>
    </div>
    <!-- 全局 TG 绑定自动弹窗：新用户注册后自动弹出，已绑定不弹；
         只在真正要弹时才挂载（defineAsyncComponent + v-if），否则连 chunk 都不取 -->
    <TgBindModal v-if="showGlobalTgBind" v-model="showGlobalTgBind" @bound="handleGlobalTgBound" />
  </div>
</template>

<style scoped>
.app-shell {
  min-height: 100vh;
  min-height: 100dvh;   /* 移动端地址栏收放时高度不跳 */
  background: var(--au-bg);
  /* 前进转场 .page-enter-from translate 8px 0 期间宽于视口，clip 掉这 8px
     横向溢出，避免桌面 1440 宽闪出横向滚动条；overflow-x: clip 不建滚动
     容器、不影响 sticky 顶栏 */
  overflow-x: clip;
}

/* 异步壳占位（见 script 顶部 HeaderSlot / TopBarSlot）：高度与真实壳根节点同口径。
   AppHeader：>900px 单行 62px、≤768px 单行 54px、769~900px 两行（约 100px）。
   AxTopBar：height = --utb-h(56px) + 顶部安全区。 */
.shell-slot {
  display: block;
  box-sizing: border-box;
}
.shell-slot--header {
  padding-top: env(safe-area-inset-top, 0px);
  height: 62px;
  box-sizing: content-box;
}
@media (max-width: 900px) {
  .shell-slot--header { height: 100px; }
}
@media (max-width: 768px) {
  .shell-slot--header { height: 54px; }
}
.shell-slot--topbar {
  height: calc(var(--utb-h, 56px) + env(safe-area-inset-top, 0px));
  padding-top: env(safe-area-inset-top, 0px);
}

/* 顶栏是 sticky 的，占文档流；登录页全屏居中、播放页全黑无栏，两者已由 showChrome 排除 */

/* ===== 页面转场（2026-12-04 动效第二批，按学习规格补「每页一层淡淡的动态」）：
   旧页先淡出、新页再淡入浮起（out-in，两段不重叠、不并存占位，无版式
   跳动、无白闪——空档期露出的是 .app-shell 底色，与页面底色同系）。
   数值全走 ax 动效手册既有令牌，不新编：时长 --ax-dur-base（0.2s 通用
   过渡档）、缓动 --ax-ease-standard（通用档）、入场位移 6px 取入场库
   ax-pg-pop 的既有小位移值（走独立 translate 属性，不碰各页根元素
   自身的 transform/入场动画）。旧版只入场 180ms 淡入（冻结的 aurora
   令牌 --au-dur-fast）感知近乎硬切，本批一并收编到 ax 口径。
   克制边界：2026-11-13 重影事故的教训是「整块内容 0.45s 淡入会被读成
   鬼影」，故本转场压在 base 档＋6px 以内、不带 blur、不拉长——只给
   一层淡淡的动态，不做整页大动画。壳层（顶栏/底坞）在 RouterView
   之外不参与；片库底坞 StreamBottomNav 在各页自带的 StreamShell 内
   （存量结构），随页同进同出，本批不动其装配。
   闸门页离场（2026-12-04 晚已修）：经 AxAccountShellGate 的 7 个
   账号页（概览/我的/订阅/订阅记录/邀请/团队/安装）此前离场为即时
   移除，现闸门手机分支改 cloneVNode 克隆直出（渲染产物不变），
   离场类正常挂载、双向逐帧实证通过（见 AxAccountShellGate 文件
   头）；账号区离场另按实测形态走 blur＋淡出（见下方专用规则，
   0.45s 长淡入的重影教训仍由 0.3s 上限守住）。
   2026-12-29 App 质感线 1（转场手感）：
   - 离场压到 0.12s（入场仍 0.2s，out-in 空档总额 0.4s → 0.32s），
     router/index.ts 的 PAGE_LEAVE_MS 与此同步；
   - 按导航方向加轻微水平位移（forward +8px 从右入、back -8px 从左入），
     只动独立 translate 属性与 opacity，不碰各页根元素自身的 transform；
   - /play 沉浸页（data-nav-dir='fade'）只淡入不位移；
   - 账号区 0.3s blur 离场保持原样不拉长。 ===== */
.page-enter-active {
  transition:
    opacity var(--ax-dur-base) var(--ax-ease-standard),
    translate var(--ax-dur-base) var(--ax-ease-standard);
  /* 转场期间关闭浏览器的滚动锚定（Chrome overflow-anchor）：push 置顶 /
     返回恢复后新页异步内容插入时，不会被「锚」着把滚动位置拽下去
     （2026-12-29 无头 Chromium 实测：开着锚定时置顶后会被拽回页面底部） */
  overflow-anchor: none;
}
.page-enter-from {
  opacity: 0;
  translate: 0 6px;
}
/* 方向位移：前进从右 +8px 滑入，后退从左 -8px 滑入（无方向/冷启动保留 6px 上浮） */
.app-shell[data-nav-dir='forward'] .page-enter-from {
  translate: 8px 0;
}
.app-shell[data-nav-dir='back'] .page-enter-from {
  translate: -8px 0;
}
/* 沉浸播放页只淡入不位移 */
.app-shell[data-nav-dir='fade'] .page-enter-from {
  translate: none;
}
.page-leave-active {
  /* 离场 0.12s（与 router/index.ts 的 PAGE_LEAVE_MS 同步） */
  transition: opacity 0.12s var(--ax-ease-standard);
}
.page-leave-to {
  opacity: 0;
}
/* 账号区离场（2026-12-04 晚实测对齐）：旧页整体 blur＋淡出（实测
   行为形态；时长 0.3s 与 blur 8px 为行为推定值——实测只确认形态、
   未给数值）。仅账号区（data-area=account，out-in 离场期路由已切
   到目标页，故账号区内互切命中；账号→他区离场仍走通用淡出）。
   2026-11-13 重影事故的教训针对的是 0.45s 整页长淡入，本处离场
   压在 0.3s 且只限账号区，不复活整页大动画。 */
.app-shell[data-area='account'] .page-leave-active {
  transition:
    opacity 0.3s var(--ax-ease-standard),
    filter 0.3s var(--ax-ease-standard);
}
.app-shell[data-area='account'] .page-leave-to {
  opacity: 0;
  filter: blur(8px);
}
/* 订阅页手机端（2026-12-08 移动端全量 pass 第一批 P3）：去掉全局 AxTopBar
   标志行（站标＋前往流媒体），只留页内返回＋标题＋前往流媒体钮；
   桌面端顶栏不动（本规则只在 ≤768px 生效）。 */
@media (max-width: 768px) {
  .app-shell.is-subscribe :deep(.ax-topbar) {
    display: none;
  }
}

/* ===== 弱网导航等待反馈（2026-12-29 晚「点了没反应」排查）=====
   导航挂起（懒加载路由 chunk 在弱网/断网瞬间挂起）时给一个不挡手的等待态：
   - .nav-pending：顶部 3px 细条（独立 translate 无限循环，不透明度从 1 起所以
     不属入场淡入、不受防重影守卫限制），pointer-events:none 绝不拦点击；
   - .nav-stuck：超过 8s 才出现的慢网小胶囊，位置与 versionGuard 更新提示
     （底部安全区 +84px）对齐，落在底栏上方，z-index 950 高于更新胶囊（900）。 ===== */
.nav-pending {
  position: fixed;
  top: 0;
  left: 0;
  right: 0;
  z-index: 950;
  height: 3px;
  padding-top: env(safe-area-inset-top, 0px);
  box-sizing: content-box;
  overflow: hidden;
  pointer-events: none;
}
.nav-pending__bar {
  display: block;
  width: 38%;
  height: 3px;
  border-radius: 999px;
  background: var(--au-primary, #e8a84a);
  animation: nav-pending-slide 1.1s var(--ax-ease-standard) infinite;
}
@keyframes nav-pending-slide {
  from {
    transform: translateX(-110%);
  }
  to {
    transform: translateX(280%);
  }
}
.nav-stuck {
  position: fixed;
  left: 50%;
  bottom: calc(env(safe-area-inset-bottom, 0px) + 84px);
  transform: translateX(-50%);
  z-index: 950;
  display: flex;
  align-items: center;
  gap: 10px;
  max-width: calc(100vw - 32px);
  padding: 6px 8px 6px 14px;
  border-radius: 999px;
  background: var(--au-bg-soft, #11100e);
  border: 1px solid var(--au-border, rgba(245, 235, 220, 0.08));
  color: var(--au-text, #f3ede4);
  font-size: 13px;
  line-height: 18px;
  white-space: nowrap;
  box-shadow: 0 8px 32px rgba(0, 0, 0, 0.45);
}
.nav-stuck__text {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
}
.nav-stuck__retry {
  flex: none;
  padding: 5px 14px;
  border: 0;
  border-radius: 999px;
  background: var(--au-primary, #e8a84a);
  color: var(--au-bg-soft, #11100e);
  font: inherit;
  font-weight: 700;
  cursor: pointer;
  transition: scale var(--ax-press-dur, 0.15s) var(--ax-ease-spring, ease-out);
}
.nav-stuck__retry:active {
  scale: var(--ax-press-scale, 0.97);
}
@media (prefers-reduced-motion: reduce) {
  .nav-pending__bar {
    animation: none;
    width: 100%;
  }
  .nav-stuck__retry {
    transition: none;
  }
}
@media (prefers-reduced-motion: reduce) {
  .page-enter-active,
  .page-leave-active,
  .app-shell[data-area='account'] .page-leave-active {
    transition: none;
  }
  .app-shell[data-nav-dir] .page-enter-from {
    translate: none;
  }
}
</style>
