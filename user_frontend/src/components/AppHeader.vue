<script setup lang="ts">
import { RouterLink, useRouter } from 'vue-router'
import { useUserStore } from '@/stores/user'
import { ref, computed, watch, onMounted, onBeforeUnmount } from 'vue'
import {
  LogOut, Crown,
  ChevronRight, ShieldCheck,
  Globe, MessageSquare, Receipt, Settings,
} from 'lucide-vue-next'
import AxWatchPill from '@/components/ax/AxWatchPill.vue'
import BrandMark from '@/components/BrandMark.vue'
import { isExpiringSoon, subscriptionApi } from '@/api'
import type { MySubscription } from '@/api'
import { pickActiveSubscription } from '@/utils/subscriptionExpired'
/** 头像菜单「快捷入口」：清单一数据源（src/config/game.ts 的 enabled 项） */
import { gameFacilities } from '@/config/game'
// 站名与 Logo 来自「站点与品牌」能力（没配就用默认值，不会出现空标题）
import { branding } from '@/composables/useBranding'

/** 头像菜单设施图标：Lucide，不读 game.ts 的地图针表情。 */
function facilityMenuIcon(key: string) {
  switch (key) {
    case 'requests': return MessageSquare
    case 'supply': return Receipt
    case 'account': return Settings
    default: return Globe
  }
}

const userStore = useUserStore()
const router = useRouter()

const userMenuOpen = ref(false)
const userMenuRef = ref<HTMLElement | null>(null)
/** 头像按钮：Esc 关闭用户菜单后把焦点还给它，键盘用户不迷路 */
const userBtnRef = ref<HTMLElement | null>(null)

/**
 * 会员状态（v2.42.8 起只留在头像菜单里）：顶栏那两颗常驻 pill（能量 / 会员生效中）
 * 已按设计稿删除——能量由首页「我的资产」与钱包承接，会员状态由菜单头部承接。
 * 与轮询同频刷新：购买 / 续费后回到任何页面都能立刻看到新状态。
 */
const activeSub = ref<MySubscription | null>(null)

const subPillExpiring = computed(() => (activeSub.value ? isExpiringSoon(activeSub.value) : false))
/** 剩余天数文案：days_left 是 floor 值，最后 24 小时为 0，不写「剩 0 天」（#3） */
const subDaysText = computed(() => {
  const n = Number(activeSub.value?.days_left ?? 0)
  return Number.isFinite(n) && n > 0 ? `剩 ${n} 天` : '不足 1 天'
})

/** 菜单头部的状态徽章：会员金，与资产卡同一套色彩编码 */
const menuBadge = computed(() => {
  if (activeSub.value) {
    return {
      icon: Crown,
      text: subPillExpiring.value ? subDaysText.value : '会员生效中',
      cls: 'gold',
    }
  }
  return { icon: Crown, text: '未开通会员', cls: 'muted' }
})

/** v4.1：头像菜单改为「探险设施直达」——直接列出 @/config/game.ts 的
 *  游戏设施（图标+名称+描述），点卡片直达对应 /game/xxx 页面。
 *  只显示 enabled 的设施，按注册表 order 排序——与大本营地图顺序、名字一字不差。
 *  设施开关状态由各游戏页自己处理（如报到未开启时页内提示）。
 *  退出登录独立成红色分区，不混在列表里 */
const menuFacilities = computed(() =>
  gameFacilities.filter((f) => f.enabled).sort((a, b) => a.order - b.order),
)

/** 昵称展示：登录名可能是一长串邮箱，头像旁只取 @ 前段；@ 后跟公开 ID
 * （2026-11-15：不再露数字 id；公开 ID 缺失时整段不显示） */
const displayName = computed(() => {
  const raw = userStore.user?.username || ''
  const at = raw.indexOf('@')
  return at > 0 ? raw.slice(0, at) : raw || '用户'
})

const userIdLabel = computed(() => (userStore.user?.public_id ? `@${userStore.user.public_id}` : ''))

/** 管理员判定：后端 AuthUser.is_staff（注释写明了就是为用户端「管理后台」入口准备的）。
 *  头像菜单里的管理后台行仅管理员渲染，普通用户看不见。 */
const isStaff = computed(() => !!userStore.user?.is_staff)

/**
 * 下拉锚点（≥769px）：下拉 Teleport 到 body 之后，原来的 `position:absolute; top:100%`
 * 相对的是整页（初始包含块）而不是按钮——桌面上菜单落在首屏之外（y≈视口高度），点了像没反应。
 * 打开时按按钮位置算一次 fixed 坐标；≤768px 仍由 CSS 锚在底部坞之上，不加内联样式。
 */
const dropStyle = ref<Record<string, string>>({})
function anchorDropdown(el: HTMLElement | null) {
  if (!el || window.innerWidth <= 768) {
    dropStyle.value = {}
    return
  }
  const r = el.getBoundingClientRect()
  dropStyle.value = {
    position: 'fixed',
    top: `${Math.round(r.bottom + 8)}px`,
    right: `${Math.max(8, Math.round(document.documentElement.clientWidth - r.right))}px`,
  }
}

function toggleUserMenu() {
  userMenuOpen.value = !userMenuOpen.value
  if (userMenuOpen.value) {
    anchorDropdown(userMenuRef.value)
  }
}

/**
 * 顶栏不再放任何文字导航（2026-12-31 用户拍板：彻底去掉「客户端 · 我的」两个文字链接，
 * 顶栏只留「▸ Aetrix」品牌 + 右侧前往流媒体/头像，跟个人中心 AxTopBar 完全一致）。
 * 回个人中心走头像菜单顶部用户卡（直达 /game/account），设施入口见 src/config/game.ts。
 */

function closeMenus() {
  userMenuOpen.value = false
}

/** Esc 关闭用户菜单：焦点被困在菜单里时，一键出来并回到头像按钮 */
function onDocKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape' && userMenuOpen.value) {
    userMenuOpen.value = false
    userBtnRef.value?.focus()
  }
}

/** 跨断点 resize / 转屏：开着菜单时锚点会错乱，直接关掉最稳 */
function onViewportChange() {
  if (userMenuOpen.value) closeMenus()
}

async function handleLogout() {
  closeMenus()
  await userStore.logout()
  router.push('/login')
}

function onDocClick(e: MouseEvent) {
  const target = e.target as Node
  // 下拉已 Teleport 到 body：判断「点在不在菜单里」时把传送出去的面板也算自己人，
  // 否则菜单内任何一次点击都会被当成外部点击而立刻关闭
  const el = target instanceof Element ? target : null
  if (
    userMenuRef.value &&
    !userMenuRef.value.contains(target) &&
    !el?.closest('.user-dropdown')
  ) {
    userMenuOpen.value = false
  }
}

async function refreshSubscription() {
  if (!userStore.isLoggedIn) return
  try {
    const subs = await subscriptionApi.getMine()
    // #3/#14：只看 status === 'active'（最后 24 小时 days_left=0 仍生效中），
    // 多条 active 按 end_date 最新取，陈旧 active 行由 end_date 兜底排除。
    activeSub.value = pickActiveSubscription(subs) || null
  } catch {
    /* 静默：订阅态拿不到就不显示 pill，不为此报错打扰 */
  }
}

async function poll() {
  if (!userStore.isLoggedIn) return
  refreshSubscription()
}

watch(() => userStore.isLoggedIn, (loggedIn) => {
  if (loggedIn) {
    poll()
  } else {
    activeSub.value = null
    userMenuOpen.value = false
  }
})

/** 未读轮询定时器句柄：SPA 内组件反复挂载时不清会累积泄漏，卸载时统一清掉 */
let pollTimer = 0

onMounted(() => {
  document.addEventListener('click', onDocClick)
  document.addEventListener('keydown', onDocKeydown)
  window.addEventListener('resize', onViewportChange)
  window.addEventListener('orientationchange', onViewportChange)
  poll()
  pollTimer = window.setInterval(poll, 60_000)
})
onBeforeUnmount(() => {
  document.removeEventListener('click', onDocClick)
  document.removeEventListener('keydown', onDocKeydown)
  window.removeEventListener('resize', onViewportChange)
  window.removeEventListener('orientationchange', onViewportChange)
  window.clearInterval(pollTimer)
})
</script>

<template>
  <!-- 顶栏与全站统一（2026-12-31 用户真机截图反馈「跟别处不一样」）：
       外观 / 底板 / 安全区 / 高度全部对齐账户区统一顶栏 AxTopBar（同一套 --utb-* 令牌）。
       外层 .app-header 只带 plain background-color（iOS 26 Safari 状态栏只从贴顶
       sticky 元素的 background-color 取色，本体带 backdrop-filter 会被跳过），
       磨砂 blur 放在内层 .header-frost 上。
       2026-12-31 用户拍板：顶栏不带任何文字导航（去掉「客户端 · 我的」），
       只留左侧品牌与右侧「前往流媒体 + 头像」，与个人中心 AxTopBar 完全一致。 -->
  <header class="app-header">
    <div class="header-frost" aria-hidden="true"></div>
    <div class="header-container">
      <RouterLink to="/" class="header-logo" @click="closeMenus">
        <span class="logo-mark">
          <img decoding="async" fetchpriority="high" v-if="branding.logo_url" :src="branding.logo_url" :alt="branding.site_name" />
          <span v-else class="logo-mark__fallback"><BrandMark /></span>
        </span>
        <span class="logo-text">{{ branding.site_name }}</span>
      </RouterLink>

      <!-- 右侧用户区：与个人中心 AxTopBar 同形——「前往流媒体」+ 头像（未登录为登录钮）。
           顶栏不再放外观钮与文字导航（2026-12-31 用户拍板：完全跟个人中心一样）。 -->
      <div class="user-section">
        <template v-if="userStore.isLoggedIn">
          <!-- 「前往流媒体」常驻胶囊：与账户区/片库面同一颗组件（顶栏统一单，
               2026-11-14），落点片库 /library；本栏已有的 sticky 玻璃形态不动 -->
          <AxWatchPill />
          <div ref="userMenuRef" class="user-menu">
            <button
              ref="userBtnRef"
              class="user-btn round-btn"
              :aria-expanded="userMenuOpen"
              aria-haspopup="menu"
              :aria-label="`${displayName} · 账号菜单`"
              :title="displayName"
              @click="toggleUserMenu"
            >
              <span class="avatar">{{ displayName.charAt(0).toUpperCase() }}</span>
            </button>

            <Teleport to="body">
            <Transition name="dd">
              <!-- 用户菜单（2026-12-31 起改为清爽的「快捷入口」文字；原「营地设施」命名退役）。
                   Teleport 到 body 后 fixed 定位真正相对视口：≤768px 底边贴近底部安全区、内部滚动；
                   z-index 60（锚在顶栏下方/底部，不压顶栏本体），低于 Toast（120）与弹窗（80 不冲突：
                   弹窗打开时应盖住菜单）。点击外部关闭的判定见 onDocClick 的 closest 兼容 -->
              <div v-if="userMenuOpen" class="user-dropdown" role="menu" :style="dropStyle">
                <!-- ① 顶部用户卡：头像 + 昵称 + @id + 状态徽章，整张卡直达个人中心 /game/account。
                     2026-12-31 顶栏去掉「客户端 · 我的」文字导航后，这里就是回「我的」的入口；
                     右侧箭头提示可点，点击后关菜单。 -->
                <RouterLink
                  to="/game/account"
                  class="dropdown-head dropdown-head--link"
                  role="menuitem"
                  aria-label="前往个人中心"
                  @click="closeMenus"
                >
                  <span class="avatar dropdown-avatar">{{ displayName.charAt(0).toUpperCase() }}</span>
                  <span class="dropdown-id">
                    <span class="dropdown-username">{{ displayName }}</span>
                    <span v-if="userIdLabel" class="dropdown-uid">{{ userIdLabel }}</span>
                  </span>
                  <span v-if="menuBadge" class="dropdown-status" :class="menuBadge.cls">
                    <component :is="menuBadge.icon" :size="11" />
                    {{ menuBadge.text }}
                  </span>
                  <ChevronRight class="dropdown-chevron" :size="16" aria-hidden="true" />
                </RouterLink>

                <!-- ② 快捷入口（2026-12-31 现代苹果风玻璃卡片；原「营地设施」旧文案已退役）：
                     数据源 @/config/game.ts 的启用项，图标+名称+描述，点卡片直达。
                     设施清单来自 @/config/game.ts，这里不 hardcode。
                     设施为空时整个分区（含标题）不渲染，不留裸奔标题。
                     原 12 个通用菜单项（探险预告/探险日志/我的订单/能量账本/
                     每日报到/邀请返利/许愿池中心/AI 助手/求救信号支持/信鸽/
                     外观/管理后台）已从头像菜单移除，对应页面路由保留；
                     头像菜单不得再出现信鸽/外观行（用户铁律：已删条目不许加回，
                     scripts/check_avatar_menu_guards.py 在 CI 拦住；窄屏外观切换走后续专项决策）。
                     管理后台例外：2026-10-13 用户拍板恢复，仅管理员可见（见下面 ②.6） -->
                <template v-if="menuFacilities.length > 0">
                <div class="dropdown-sec-title">快捷入口</div>
                <RouterLink
                  v-for="f in menuFacilities"
                  :key="f.key"
                  :to="f.path"
                  class="dropdown-facility"
                  role="menuitem"
                  @click="closeMenus"
                >
                  <span class="facility-icon" aria-hidden="true"><component :is="facilityMenuIcon(f.key)" :size="18" :stroke-width="1.75" /></span>
                  <span class="facility-body">
                    <span class="facility-name">{{ f.name }}</span>
                    <span class="facility-desc">{{ f.desc }}</span>
                  </span>
                  <span class="facility-go" aria-hidden="true">›</span>
                </RouterLink>
                </template>

                <!-- ②.6 管理后台（2026-10-13 用户拍板恢复）：仅管理员账号（is_staff）渲染，
                     同源同 JWT 直达 /admin/，免二次登录；普通用户完全看不见。
                     注意用 <a> 不用 RouterLink：/admin/ 是另一个前端应用。 -->
                <a
                  v-if="isStaff"
                  href="/admin/"
                  class="dropdown-item"
                  role="menuitem"
                >
                  <ShieldCheck :size="15" /> 管理后台
                </a>

                <!-- ③ 退出登录：独立红色分区（border-t 分隔） -->
                <button class="dropdown-item dropdown-logout" role="menuitem" @click="handleLogout">
                  <LogOut :size="15" /> 退出登录
                </button>
              </div>
            </Transition>
            </Teleport>
          </div>
        </template>

        <template v-else>
          <RouterLink to="/login" class="login-btn">登录</RouterLink>
        </template>
      </div>
    </div>
  </header>
</template>

<style scoped>
.app-header {
  position: sticky;
  top: 0;
  z-index: 80;
  /* 与账户区统一顶栏 AxTopBar 同口径（2026-12-31 用户真机反馈「跟别处不一样」后收口）：
     贴顶 sticky、总高 --utb-h(56px) + 顶部安全区、恒开的高不透明毛玻璃。
     PWA 刘海屏：padding-top 垫进状态栏安全区（普通 Safari 竖屏 env 为 0，状态栏条
     由 Safari 按本栏 background-color 铺满，见下方底色注释）。 */
  padding-top: env(safe-area-inset-top, 0px);
  height: calc(var(--utb-h) + env(safe-area-inset-top, 0px));
  box-sizing: border-box;
  /* 底板 = --utb-bg（深 rgba(9,9,11,.8) / 浅 rgba(248,248,248,.82)，与 AxTopBar 同一令牌）。
     外面这一层必须始终是 plain background-color：
       · iOS 26 Safari 的状态栏条只认真贴顶的 fixed/sticky 元素自身的 background-color；
       · 本体挂 backdrop-filter 会让 Safari 跳过取色（WebKit #319479），状态栏回落成
         页面底色/透出滚动正文——所以 blur 拆到内层 .header-frost，外层只负责颜色。 */
  background-color: var(--utb-bg);
  border-bottom: 1px solid rgba(255, 255, 255, 0.1);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.07);
  color: var(--utb-fg);
}
html[data-theme='light'] .app-header {
  border-bottom-color: rgba(17, 17, 17, 0.08);
}
/* 毛玻璃层：与 AxTopBar 完全同一配方（--utb-glass-filter = blur(18px) saturate(170%)），
   覆盖整个 padding box（含顶部安全区），滚动时正文被柔和托住、不刺眼穿透。
   外层 rgba 底 0.8~0.82 + 本层 blur 合成后与 AxTopBar 单层效果一致。 */
.header-frost {
  position: absolute;
  inset: 0;
  z-index: 0;
  pointer-events: none;
  -webkit-backdrop-filter: var(--utb-glass-filter);
  backdrop-filter: var(--utb-glass-filter);
}

.header-container {
  position: relative;
  z-index: 1;
  max-width: 1080px;
  height: 100%;
  margin: 0 auto;
  /* 横屏刘海侧安全区（竖屏左右恒为 0，无副作用） */
  padding: 0 max(1.25rem, env(safe-area-inset-right, 0px)) 0 max(1.25rem, env(safe-area-inset-left, 0px));
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 1rem;
}

/* 品牌区：与 AxTopBar 完全同尺寸同字重（24px 标志 + 9px 间距 + 18px/800 站名，--utb-fg 墨色） */
.header-logo {
  position: relative;
  display: flex;
  align-items: center;
  gap: 9px;
  text-decoration: none;
  flex-shrink: 0;
}

/* 触点 44px：::after 透明扩展，品牌行视觉不变 */
.header-logo::after { content: ""; position: absolute; top: -10px; right: -8px; bottom: -10px; left: -8px; }

.logo-mark {
  width: 24px;
  height: 24px;
  display: flex;
  align-items: center;
  justify-content: center;
  flex: none;
}

.logo-mark img {
  width: 100%;
  height: 100%;
  object-fit: contain;
  border-radius: inherit;
}

.logo-mark__fallback {
  width: 24px;
  height: 24px;
  flex: none;
  display: block;
}

/* 站名：与 AxTopBar 的 .ax-topbar__title 同值（18px / 800 / -0.01em / --utb-fg） */
.logo-text {
  font-family: var(--ax-font-sans);
  font-size: 18px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  white-space: nowrap;
  color: var(--utb-fg);
}

.user-section {
  display: flex;
  align-items: center;
  gap: 0.625rem;
  flex: none;
  min-width: 0;
}

/* ==================== 右侧圆形图标按钮（v2.42.8） ====================
   与管理后台顶栏同一形态：一枚圆形按钮（浅色表面 + 1px 描边 + 居中的图标），
   hover 时描边与底色各抬一档。顶栏因此只剩「品牌 · 消息 · 头像」三件事——
   原常驻的能量 pill 与「会员生效中」pill 已删（图 4 圈出的两颗），
   能量仍在首页「我的资产」/ 钱包、会员状态仍在头像菜单头部各有入口。 */
.round-btn {
  position: relative;
  width: 44px;
  height: 44px;
  flex-shrink: 0;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 0;
  border: 1px solid var(--paper-line);
  border-radius: var(--paper-r-full);
  background: var(--paper-card);
  color: var(--paper-ink-2);
  cursor: pointer;
  transition: background var(--paper-fast) var(--paper-ease),
    border-color var(--paper-fast) var(--paper-ease),
    color var(--paper-fast) var(--paper-ease),
    transform var(--ax-press-dur) var(--ax-ease-spring);
}

.round-btn:hover {
  color: var(--paper-ink);
  background: var(--paper-card-2);
  border-color: var(--paper-line-strong);
}

.round-btn:active { transform: scale(var(--ax-press-scale)); }

.round-btn:focus-visible {
  outline: 2px solid var(--paper-border-focus);
  outline-offset: 2px;
}

/* ==================== 顶栏外观按钮已随文字导航一并移除 ====================
   2026-12-31 用户拍板：顶栏完全跟个人中心 AxTopBar 一样（左品牌 + 右前往流媒体/头像），
   外观切换不再常驻本栏。 */

/* user-dropdown 及其内部样式已移至下方全局块（Teleport 到 body 后 scoped 不生效） */

.user-menu { position: relative; }

/* 头像按钮：2026-10-15 顶栏去圈（方案 A）——去掉圆形边框和底色；
   里面 30px 头像由圆形改圆角方（限定 .user-btn 内，下拉菜单头部的
   .dropdown-avatar 保持圆形）；金色底、白色字母、右上小圆点保留。 */
.user-btn {
  padding: 6px;
  border-color: transparent;
  background: transparent;
}
.user-btn:hover {
  border-color: transparent;
  background: transparent;
}
.user-btn .avatar {
  border-radius: 10px;
}

.avatar {
  width: 30px;
  height: 30px;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 50%;
  background: var(--paper-primary);
  color: var(--paper-on-primary);
  font-size: 0.8125rem;
  font-weight: 800;
}

/* ==================== 用户菜单样式已移至全局块（Teleport） ==================== */

.login-btn {
  position: relative;
  display: inline-flex;
  align-items: center;
  height: 36px;
  padding: 0 1.125rem;
  background: var(--paper-primary);
  color: var(--paper-on-primary);
  border-radius: var(--paper-r-md);
  font-size: 0.8125rem;
  font-weight: 700;
  text-decoration: none;
  transition: transform var(--paper-fast);
}

/* 触点 44px：::after 透明扩展，琥珀按钮视觉尺寸不变（R30 先例） */
.login-btn::after { content: ""; position: absolute; top: -4px; right: -8px; bottom: -4px; left: -8px; }

.login-btn:hover { filter: brightness(1.08); }

/* 过渡：柔和上浮淡入（opacity+transform，合成器友好） */
.dd-enter-active, .dd-leave-active { transition: opacity var(--paper-med) var(--paper-ease), transform var(--paper-med) var(--paper-ease); }
.dd-enter-from, .dd-leave-to { opacity: 0; transform: translateY(-6px) scale(0.98); }

@media (prefers-reduced-motion: reduce) {
  .dd-enter-active, .dd-leave-active { transition: none; }
  /* 位移类 :active 缩放动效在减弱动态下关闭 */
  .round-btn:active, .dropdown-facility:active { transform: none; }
}

</style>

<!-- 下拉已 Teleport 到 body，scoped 样式不跨树：用户菜单下拉的完整样式放全局块。
     data-v- 剔除后由类名本身保证作用域（user-dropdown 只在这一处渲染） -->
<style>

.user-dropdown {
  position: absolute;
  right: 0;
  top: calc(100% + 8px);
  width: 236px;
  background: var(--paper-overlay-menu);
  border: 1px solid var(--paper-line-strong);
  border-radius: var(--paper-radius-lg);
  box-shadow: var(--paper-shadow-2);
  overflow-y: auto;
  overscroll-behavior: contain;
  max-height: min(70vh, 480px);
  z-index: 60;
  scrollbar-width: thin;
}

@media (max-width: 768px) {
  /* 下拉菜单不超出屏幕 */
  .theme-dropdown, .user-dropdown {
    max-width: calc(100vw - 32px);
  }
  /* 挂到 body 后 fixed 终于是真视口定位：面板底栏已移除（2026-12-31），
     底边贴住底部安全区留 12px 呼吸边，高过视口时内部滚 */
  .user-dropdown {
    position: fixed;
    top: auto;
    right: 12px;
    bottom: calc(12px + env(safe-area-inset-bottom, 0px));
    width: min(320px, calc(100vw - 24px));
    max-height: calc(100dvh - 140px);
    overflow-y: auto;
  }
}


/* user-dropdown 内部 */
.dropdown-head {
  display: flex;
  align-items: center;
  gap: 0.625rem;
  padding: 0.875rem 1rem;
  border-bottom: 1px solid var(--paper-line);
}
/* 顶部用户卡直达个人中心（2026-12-31）：整行可点，悬停轻亮、右侧箭头提示 */
.dropdown-head--link {
  color: inherit;
  text-decoration: none;
  cursor: pointer;
  transition: background-color var(--paper-fast) var(--paper-ease);
}
.dropdown-head--link:hover { background: var(--paper-card-2); }
.dropdown-head--link:active { background: var(--paper-card-3); }
.dropdown-head--link:focus-visible {
  outline: 2px solid var(--paper-border-focus);
  outline-offset: -2px;
}
.dropdown-chevron {
  flex-shrink: 0;
  color: var(--paper-ink-3);
}
.dropdown-avatar {
  width: 38px;
  height: 38px;
  flex-shrink: 0;
  font-size: 0.9375rem;
  box-shadow: 0 0 0 2px var(--paper-primary-soft);
}
.dropdown-id {
  display: flex;
  flex-direction: column;
  gap: 0.0625rem;
  min-width: 0;
  flex: 1;
}
.dropdown-username {
  font-size: 0.875rem;
  font-weight: 700;
  color: var(--paper-ink);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dropdown-uid {
  font-size: 0.8125rem;
  color: var(--paper-ink-3);
  font-variant-numeric: tabular-nums;
}
.dropdown-status {
  flex-shrink: 0;
  display: inline-flex;
  align-items: center;
  gap: 0.1875rem;
  padding: 0.1875rem 0.5rem;
  border-radius: var(--paper-r-full);
  font-size: 0.8125rem;
  font-weight: 700;
}
.dropdown-status.gold {
  background: var(--paper-warning-soft);
  border: 1px solid var(--paper-warning-border);
  color: var(--paper-warning);
}
.dropdown-status.cyan {
  background: var(--paper-primary-soft);
  border: 1px solid var(--paper-primary-border);
  color: var(--paper-primary);
}
.dropdown-status.muted {
  background: var(--paper-card-2);
  border: 1px solid var(--paper-line);
  color: var(--paper-ink-3);
}
/* 外观三段切换器（.theme-seg / .theme-opt）与它的分组标题（.dropdown-group-title）
   已在 v2.42.9 删除；顶栏外观钮亦随 2026-12-31 顶栏去文字导航一并移除 */
.dropdown-item {
  display: flex;
  align-items: center;
  gap: 0.625rem;
  width: 100%;
  min-height: 44px;
  padding: 0.625rem 1rem;
  background: none;
  border: none;
  color: var(--paper-ink-2);
  font-size: 0.8125rem;
  text-decoration: none;
  cursor: pointer;
  transition: background-color var(--paper-fast) var(--paper-ease), color var(--paper-fast) var(--paper-ease);
  text-align: left;
}
.dropdown-item:hover { background: var(--paper-card-2); color: var(--paper-ink); }
.dropdown-item:active { background: var(--paper-card-3); }
.dropdown-item svg { color: var(--paper-ink-3); transition: color var(--paper-fast) var(--paper-ease); }
.dropdown-item:hover svg { color: var(--paper-primary); }
/* 快捷入口（头像菜单，2026-12-31 现代苹果风玻璃卡片）：
   对齐活动中心（EventsCenterView）干净克制的玻璃/卡片质感——薄描边 + 顶部内高光 +
   大柔影，全部走 --paper-* 语义令牌自动适配深浅主题；不再写死旧纸色，
   文案与类名沿用 dropdown-facility（仅样式现代化，结构不动）。 */
.dropdown-sec-title {
  padding: 0.625rem 1rem 0.375rem;
  font-size: 0.6875rem;
  font-weight: 600;
  letter-spacing: 0.08em;
  color: var(--paper-ink-3);
}
.dropdown-facility {
  position: relative;
  display: flex;
  align-items: center;
  gap: 0.75rem;
  margin: 0 0.5rem 0.5rem;
  padding: 0.625rem 0.75rem;
  background:
    radial-gradient(120% 140% at 0% 0%, rgba(255, 255, 255, 0.10) 0%, rgba(255, 255, 255, 0) 60%),
    var(--paper-card);
  border: 1px solid var(--paper-line);
  border-radius: 14px;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08), 0 8px 20px -16px rgba(0, 0, 0, 0.5);
  color: var(--paper-ink);
  text-decoration: none;
  transition:
    transform var(--ax-press-dur) var(--ax-ease-spring),
    border-color var(--ax-press-dur) var(--ax-ease-standard),
    background-color var(--ax-press-dur) var(--ax-ease-standard);
}
.dropdown-facility:hover {
  border-color: var(--paper-line-strong);
  background:
    radial-gradient(120% 140% at 0% 0%, rgba(255, 255, 255, 0.14) 0%, rgba(255, 255, 255, 0) 60%),
    var(--paper-card-2);
}
.dropdown-facility:active { transform: scale(var(--ax-press-scale)); }
/* 键盘焦点环：与顶栏其余可聚焦元素同配方 */
.dropdown-facility:focus-visible,
.dropdown-logout:focus-visible {
  outline: 2px solid var(--paper-border-focus);
  outline-offset: 2px;
}
.facility-icon {
  flex-shrink: 0;
  width: 38px;
  height: 38px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: var(--paper-ink);
  background: var(--paper-card-2);
  border: 1px solid var(--paper-line);
  border-radius: 12px;
}
.facility-body {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.facility-name {
  font-size: 0.875rem;
  font-weight: 600;
  color: var(--paper-ink);
  white-space: nowrap;
}
.facility-desc {
  font-size: 0.75rem;
  color: var(--paper-ink-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.facility-go {
  flex-shrink: 0;
  font-size: 1.125rem;
  color: var(--paper-ink-3);
}
.dropdown-logout {
  color: var(--paper-danger);
  border-top: 1px solid var(--paper-line);
}
.dropdown-logout svg { color: var(--paper-danger); }
.dropdown-logout:hover { background: var(--paper-danger-soft); color: var(--paper-danger); }
.dropdown-logout:hover svg { color: var(--paper-danger); }
</style>

<style scoped>
/* ≤768px：与 AxTopBar 完全同形的单行顶栏——同高 56px + 安全区、同毛玻璃底板、
   同品牌区，顶栏无文字导航；用户菜单仍挂 body（fixed）：底边贴底部安全区，z-index 60。 */
@media (max-width: 768px) {
  .header-container {
    padding: 0 max(1rem, env(safe-area-inset-right, 0px)) 0 max(1rem, env(safe-area-inset-left, 0px));
    max-width: none;
    gap: 0.5rem;
  }
}

/* 超窄屏（≤400px，含 iPhone SE（375））：两侧再各收 4px；圆形按钮保持桌面口径不缩水 */
@media (max-width: 400px) {
  .header-container { padding: 0 0.75rem; gap: 0.5rem; }
  .user-section { gap: 0.5rem; }
}

/* 极窄屏（≤350px，含 320px）：品牌与操作都收一点间距，保证整条顶栏仍单行不换行 */
@media (max-width: 350px) {
  .header-container { gap: 0.375rem; }
  /* 「前往流媒体」收成圆形图标钮（保留彩虹三角与玻璃环，读屏仍读 aria-label），
     省出 ~80px 让 320px 下依然从容 */
  .user-section :deep(.utb-pill) {
    width: 36px;
    padding: 0;
    justify-content: center;
    gap: 0;
  }
  .user-section :deep(.utb-pill span) { display: none; }
}
</style>
