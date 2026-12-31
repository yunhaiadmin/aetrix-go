<script setup lang="ts">
/**
 * StreamTopbar —— 片库面双胶囊顶栏（批 3，说明书 2.1 片库面变体）
 * 实测数值（参考站逆向存档 第 1/9 节）：
 * 左胶囊高 46/圆角 23 毛玻璃，内含标志 + 首页/追新/片库/收藏（2026-12-12 四页签口径，电影/剧集为片库页内分类），
 * 激活项为内嵌胶囊高 34/圆角 17；右胶囊高 46，含搜索/外观/头像 28。
 * 媒体库设置入口（学习规格）：settingsEntry 为真时（仅片库首页由
 * StreamShell 传入）右胶囊在外观钮前多一颗同尺寸齿轮钮，进设置页。
 * 搜索：点放大镜向左展开宽约 560、高 46 的搜索条；下拉面板 480×490、
 * 圆角 20、结果行高 72（缩略图 40×60）。数据走现行 Emby 协议搜索口，
 * 与搜索结果页同一口径，不新造接口。
 * 空输入时面板换「猜你想看」（友站口径 5 条）：信号全部取现行只读口——
 * 门户续看（在播优先，与片库首页同一口）→ 协议口 Latest（最近添加）→
 * 协议口 Items 按 CommunityRating 降序（高分补齐），按序去重取满 5 条；
 * 某一路拉不到就用其余路补，不新建行为追踪、不造假数据。
 */
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { Clapperboard, Search, Settings, X } from 'lucide-vue-next'
import AxThemeIcon from '@/components/ax/AxThemeIcon.vue'
import BrandMark from '@/components/BrandMark.vue'
import { embyApi as embyProtocol, imageUrl, type EmbyItem } from '@/api/emby'
import StreamGuessRow from './StreamGuessRow.vue'
import { useGuessRecommendations } from '@/composables/useGuessRecommendations'
import { useUserStore } from '@/stores/user'
import { branding } from '@/composables/useBranding'

const props = withDefaults(
  defineProps<{
    pref: 'system' | 'light' | 'dark'
    resolved: 'light' | 'dark'
    /** 媒体库设置入口（齿轮钮，与工具胶囊内其余钮同尺寸）：仅片库首页传 true */
    settingsEntry?: boolean
  }>(),
  { settingsEntry: false },
)
const emit = defineEmits<{ 'cycle-theme': [] }>()

const route = useRoute()
const router = useRouter()
const userStore = useUserStore()

/* 四页签口径与手机底栏一致：片库落分类页，电影/剧集页内切换；
   片库项在电影/剧集两个分类页都高亮（match 列全量判定路径）。 */
const NAV = [
  { label: '首页', to: '/library', match: ['/library'] },
  { label: '追新', to: '/library/calendar', match: ['/library/calendar'] },
  { label: '片库', to: '/library/movies', match: ['/library/movies', '/library/series'] },
  { label: '收藏', to: '/favorites', match: ['/favorites'] },
] as const

function isActive(item: (typeof NAV)[number]): boolean {
  return item.match.some((m) => route.path === m)
}

const themeLabel = computed(
  () => `外观：${props.pref === 'system' ? '跟随系统' : props.pref === 'light' ? '浅色' : '深色'}（点击切换）`,
)

const avatarText = computed(() => {
  const raw = userStore.user?.username || '用'
  return raw.charAt(0).toUpperCase()
})

/* ---------- 展开式搜索 + 下拉面板 ---------- */
const searchOpen = ref(false)
const query = ref('')
const results = ref<EmbyItem[]>([])
const searching = ref(false)
let debounce = 0
let seq = 0

function openSearch() {
  searchOpen.value = true
  void loadGuess()
}
function closeSearch() {
  searchOpen.value = false
  query.value = ''
  results.value = []
}

watch(query, (q) => {
  window.clearTimeout(debounce)
  const term = q.trim()
  if (!term) {
    results.value = []
    searching.value = false
    return
  }
  searching.value = true
  debounce = window.setTimeout(() => {
    void runSearch(term)
  }, 280)
})

async function runSearch(term: string) {
  const my = ++seq
  try {
    const res = await embyProtocol.getItems({
      searchTerm: term,
      includeTypes: ['Movie', 'Series'],
      limit: 12,
      recursive: true,
    })
    if (my !== seq) return
    results.value = res.Items || []
  } catch {
    if (my === seq) results.value = []
  } finally {
    if (my === seq) searching.value = false
  }
}

/* ---------- 猜你想看（空输入浮层）：数据/排序在 composable，与手机层共用 ---------- */
const { guessItems, loadGuess } = useGuessRecommendations()

function goResults() {
  const term = query.value.trim()
  if (!term) return
  closeSearch()
  void router.push({ path: '/search', query: { q: term } })
}

function thumb(item: EmbyItem): string {
  return item.ImageTags?.Primary ? imageUrl(item.Id, 'Primary', 80) : ''
}
/** 下拉拇指失败兜底（FE-23，与海报卡 broken 口径一致）：失败记条目 id，
    模板改走已有的 Clapperboard 占位，不出破图 */
const brokenThumbs = ref<ReadonlySet<string>>(new Set())
function onThumbError(id: string) {
  brokenThumbs.value = new Set(brokenThumbs.value).add(id)
}
function metaLine(item: EmbyItem): string {
  const parts: string[] = []
  if (item.ProductionYear) parts.push(String(item.ProductionYear))
  if (item.Genres?.length) parts.push(item.Genres.slice(0, 2).join(' / '))
  if (item.CommunityRating) parts.push(`★ ${item.CommunityRating.toFixed(1)}`)
  return parts.join(' · ')
}
/** 命中词高亮：把标题按关键词切段（渲染用，非 HTML 注入） */
function segments(name: string): Array<{ text: string; hit: boolean }> {
  const term = query.value.trim()
  if (!term) return [{ text: name, hit: false }]
  const idx = name.toLowerCase().indexOf(term.toLowerCase())
  if (idx < 0) return [{ text: name, hit: false }]
  return [
    { text: name.slice(0, idx), hit: false },
    { text: name.slice(idx, idx + term.length), hit: true },
    { text: name.slice(idx + term.length), hit: false },
  ].filter((s) => s.text)
}

function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape' && searchOpen.value) closeSearch()
}
/* 全局「/」快捷键（隐蔽交互补齐，2026-12-14）：不在输入态时按下就展开
   顶部搜索并聚焦并全选；已在 input/textarea/select/contentEditable 里
   打字时不拦（否则用户打不出斜杠）。与搜索页 /search 的同名快捷键同口径。 */
const searchInput = ref<HTMLInputElement | null>(null)
function isTypingTarget(el: EventTarget | null): boolean {
  const t = el as HTMLElement | null
  if (!t) return false
  return t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT' || t.isContentEditable
}
function onGlobalSlash(e: KeyboardEvent) {
  if (e.key !== '/' || e.metaKey || e.ctrlKey || e.altKey || e.isComposing) return
  /* 搜索页自带同一个「/」监听（聚焦页内搜索胶囊）：那里让给它，
     否则一次按键会同时弹出顶栏搜索条又聚焦页内输入框 */
  if (route.name === 'search') return
  if (isTypingTarget(e.target)) return
  e.preventDefault()
  if (!searchOpen.value) openSearch()
  void nextTick(() => {
    searchInput.value?.focus()
    searchInput.value?.select()
  })
}
document.addEventListener('keydown', onKeydown)
document.addEventListener('keydown', onGlobalSlash)
onBeforeUnmount(() => {
  document.removeEventListener('keydown', onKeydown)
  document.removeEventListener('keydown', onGlobalSlash)
})
</script>

<template>
  <header class="stream-topbar">
    <nav class="st-capsule st-capsule--nav" aria-label="片库导航">
      <RouterLink to="/library" class="st-logo" :aria-label="branding.site_name">
        <span class="st-logo__mark"><BrandMark /></span>
      </RouterLink>
      <RouterLink
        v-for="item in NAV"
        :key="item.to"
        :to="item.to"
        class="st-nav-item"
        :class="{ 'st-nav-item--on': isActive(item) }"
        :aria-current="isActive(item) ? 'page' : undefined"
      >{{ item.label }}</RouterLink>
    </nav>

    <div class="st-right">
      <!-- 展开搜索条（桌面）：宽约 560、高 46 -->
      <div v-if="searchOpen" class="st-searchbar">
        <Search :size="18" class="st-searchbar__icon" aria-hidden="true" />
        <input
          ref="searchInput"
          v-model="query"
          class="st-searchbar__input"
          type="search"
          placeholder="搜索电影、剧集…"
          aria-label="搜索电影、剧集"
          autofocus
          @keydown.enter.prevent="goResults"
        />
        <button type="button" class="st-searchbar__x" aria-label="关闭搜索" @click="closeSearch">
          <X :size="16" />
        </button>
        <!-- 下拉面板：480×490、圆角 20、结果行 72 -->
        <div v-if="query.trim()" class="st-panel" role="listbox" aria-label="搜索建议">
          <button type="button" class="st-panel__more" @click="goResults">查看更多相关结果 →</button>
          <p class="st-panel__count">{{ searching ? '正在搜索…' : `前 ${results.length} 条相关结果` }}</p>
          <div class="st-panel__list">
            <RouterLink
              v-for="item in results"
              :key="item.Id"
              class="st-panel__row"
              :to="{ name: 'media-detail', params: { id: item.Id } }"
              @click="closeSearch"
            >
              <span class="st-panel__thumb">
                <img v-if="thumb(item) && !brokenThumbs.has(item.Id)" :src="thumb(item)" alt="" loading="lazy" decoding="async" @error="onThumbError(item.Id)" />
                <Clapperboard v-else :size="16" aria-hidden="true" />
              </span>
              <span class="st-panel__body">
                <span class="st-panel__title">
                  <template v-for="(seg, i) in segments(item.Name)" :key="i"><mark v-if="seg.hit" class="st-hit">{{ seg.text }}</mark><template v-else>{{ seg.text }}</template></template>
                </span>
                <span class="st-panel__meta">{{ metaLine(item) }}</span>
              </span>
              <span class="st-panel__type">{{ item.Type === 'Series' ? '剧集' : '电影' }}</span>
            </RouterLink>
            <p v-if="!searching && results.length === 0" class="st-panel__empty">没有找到相关结果</p>
          </div>
        </div>
        <!-- 空输入：猜你想看（海报卡横排，点卡进详情） -->
        <div v-if="!query.trim() && guessItems.length" class="st-panel st-panel--guess">
          <StreamGuessRow :items="guessItems" @select="closeSearch" />
        </div>
      </div>

      <div class="st-capsule st-capsule--tools">
        <button
          v-if="!searchOpen"
          type="button"
          class="st-tool st-tool--search"
          aria-label="搜索（按 / 快速搜索）"
          title="搜索（/）"
          @click="openSearch"
        >
          <Search :size="18" />
          <!-- 极简「/」键提示角标（手机不显示，触屏没有键盘） -->
          <kbd class="st-tool__kbd" aria-hidden="true">/</kbd>
        </button>
        <RouterLink
          v-if="settingsEntry"
          :to="{ name: 'library-settings' }"
          class="st-tool"
          aria-label="媒体库设置"
        >
          <Settings :size="18" />
        </RouterLink>
        <button
          type="button"
          class="st-tool"
          :title="themeLabel"
          :aria-label="themeLabel"
          @click="emit('cycle-theme')"
        >
          <!-- 微动效线 A：太阳↔月亮平滑形变（按当前生效主题），跟随系统档带自动标记点 -->
          <AxThemeIcon :dark="resolved === 'dark'" :system="pref === 'system'" :size="18" />
        </button>
        <RouterLink to="/game/account" class="st-avatar" :aria-label="'我的'">{{ avatarText }}</RouterLink>
      </div>
    </div>
  </header>
</template>

<style scoped>
.stream-topbar {
  position: sticky;
  top: 0;
  z-index: 60;
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  /* iPad/横屏 standalone 下让位顶部状态栏与两侧刘海（竖屏/普通浏览器 env 为 0） */
  padding: calc(14px + env(safe-area-inset-top, 0px)) max(clamp(16px, 5vw, 96px), env(safe-area-inset-right, 0px)) 0 max(clamp(16px, 5vw, 96px), env(safe-area-inset-left, 0px));
  pointer-events: none;
}
.stream-topbar > * {
  pointer-events: auto;
}
/* 双胶囊：高 46、圆角 23、毛玻璃 + 柔光阴影 + 细边框
   质感第二波（2026-11-18）：由 12px 单层柔影升 slab 档（blur 24px saturate 160%＋阴影束），
   与友站顶栏透色强度对齐；底/边/选中白胶囊形态沿用 --ax-s-* 片库面令牌，不动。 */
.st-capsule {
  display: flex;
  align-items: center;
  height: 46px;
  border-radius: 23px;
  background: var(--ax-s-pill-bg);
  border: 1px solid var(--ax-s-pill-border);
  /* 光学材质批（2026-12-14）：双胶囊补亚像素受光边（左上高光＋右下弱光），
     压在 slab 玻璃阴影束之上（顶部只叠 1px，不会过亮） */
  box-shadow: var(--ax-bevel-in), var(--ax-glass-slab-shadow);
  backdrop-filter: var(--ax-glass-slab-filter);
  -webkit-backdrop-filter: var(--ax-glass-slab-filter);
}
.st-capsule--nav {
  gap: 2px;
  padding: 0 6px 0 10px;
}
.st-logo {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 34px;
  height: 34px;
  color: var(--ax-s-text);
  text-decoration: none;
  flex: none;
}
.st-logo__mark {
  width: 21px;
  height: 20px;
  flex: none;
}
.st-nav-item {
  display: inline-flex;
  align-items: center;
  height: 34px;
  padding: 0 19px;
  border-radius: 17px;
  font-size: 15px;
  font-weight: var(--ax-fw-medium);
  color: var(--ax-s-text-2);
  text-decoration: none;
  white-space: nowrap;
}
.st-nav-item--on {
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-pill-active-text);
  font-weight: var(--ax-fw-semibold);
  box-shadow: var(--ax-shadow-seg);
}
.st-right {
  display: flex;
  align-items: flex-start;
  gap: 10px;
}
.st-capsule--tools {
  gap: 2px;
  padding: 0 8px;
  flex: none;
}
.st-tool {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 38px;
  height: 38px;
  border: none;
  border-radius: 50%;
  background: transparent;
  color: var(--ax-s-text);
  cursor: pointer;
}
/* 搜索钮：带「/」键提示角标（桌面显、手机隐） */
.st-tool--search {
  position: relative;
}
.st-tool__kbd {
  position: absolute;
  right: 2px;
  bottom: 2px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 13px;
  height: 13px;
  padding: 0 3px;
  border: 1px solid var(--ax-s-border);
  border-radius: 4px;
  background: var(--ax-s-card-soft);
  color: var(--ax-s-text-2);
  font-family: var(--ax-font-mono);
  font-size: 9px;
  line-height: 1;
  pointer-events: none;
}
/* 触屏设备没有键盘：844×390 触摸横屏（宽 > 767px）也不显「/」角标 */
@media (hover: none) and (pointer: coarse) {
  .st-tool__kbd {
    display: none;
  }
}
/* 设置入口是 RouterLink（<a>），去掉锚点默认下划线，形态与同胶囊钮一致 */
a.st-tool {
  text-decoration: none;
}
.st-avatar {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
  margin-left: 4px;
  border-radius: 50%;
  background: var(--ax-s-text);
  color: var(--ax-s-bg);
  font-size: 13px;
  font-weight: var(--ax-fw-bold);
  text-decoration: none;
  flex: none;
  align-self: center;
}
/* 展开搜索条：宽约 560、高 46（窄屏下占满可用宽度） */
.st-searchbar {
  position: relative;
  display: flex;
  align-items: center;
  gap: 8px;
  width: min(560px, calc(100vw - 220px));
  height: 46px;
  padding: 0 8px 0 16px;
  border-radius: 23px;
  background: var(--ax-s-pill-bg);
  border: 1px solid var(--ax-s-pill-border);
  box-shadow: var(--ax-bevel-in), var(--ax-s-shadow-pill);
  backdrop-filter: blur(12px) saturate(160%);
  -webkit-backdrop-filter: blur(12px) saturate(160%);
}
.st-searchbar__icon {
  color: var(--ax-s-text-2);
  flex: none;
}
.st-searchbar__input {
  flex: 1;
  min-width: 0;
  border: none;
  outline: none;
  background: transparent;
  color: var(--ax-s-text);
  font: inherit;
  font-size: 15px;
}
.st-searchbar__input::placeholder {
  color: var(--ax-s-text-2);
}
.st-searchbar__x {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  border: none;
  border-radius: 50%;
  background: transparent;
  color: var(--ax-s-text-2);
  cursor: pointer;
  flex: none;
}
/* 下拉面板：宽 480、高约 490、圆角 20 */
.st-panel {
  position: absolute;
  top: calc(100% + 10px);
  right: 0;
  width: min(480px, calc(100vw - 32px));
  max-height: 490px;
  overflow: hidden auto;
  border-radius: 20px;
  background: var(--ax-s-panel-bg);
  /* 光学材质批（2026-12-14）：下拉面板的实线边退役，改受光边＋极淡外轮廓 */
  border: 1px solid transparent;
  box-shadow: var(--ax-bevel-in), var(--ax-bevel-ring), var(--ax-shadow-modal);
  padding: 10px;
  z-index: 70;
  animation: ax-pop-in var(--ax-dur-base) var(--ax-ease-pop);
}
.st-panel__more {
  display: block;
  width: 100%;
  padding: 8px 10px;
  border: none;
  background: transparent;
  color: var(--ax-s-text);
  font-size: 14px;
  font-weight: var(--ax-fw-semibold);
  text-align: left;
  cursor: pointer;
}
.st-panel__count {
  margin: 0;
  padding: 0 10px 6px;
  font-size: 13px;
  color: var(--ax-s-text-2);
}
.st-panel__row {
  display: flex;
  align-items: center;
  gap: 12px;
  height: 72px;
  padding: 0 10px;
  border-radius: 12px;
  text-decoration: none;
  color: var(--ax-s-text);
}
.st-panel__row:hover {
  background: var(--ax-s-highlight);
}
.st-panel__thumb {
  flex: none;
  width: 40px;
  height: 60px;
  border-radius: 6px;
  overflow: hidden;
  background: var(--ax-s-card-soft);
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--ax-s-text-2);
}
.st-panel__thumb img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}
.st-panel__body {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.st-panel__title {
  font-size: 15px;
  font-weight: var(--ax-fw-semibold);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.st-hit {
  background: var(--ax-s-highlight);
  color: inherit;
  border-radius: 3px;
  padding: 0 1px;
}
.st-panel__meta {
  font-size: 13px;
  color: var(--ax-s-text-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.st-panel__type {
  flex: none;
  padding: 2px 8px;
  border: 1px solid var(--ax-s-border);
  border-radius: 10px;
  font-size: 12px;
  color: var(--ax-s-text-2);
}
.st-panel__empty {
  margin: 0;
  padding: 18px 10px;
  font-size: 14px;
  color: var(--ax-s-text-2);
  text-align: center;
}
/* 猜你想看面板：只留面板内边距，卡片样式在 StreamGuessRow 内 */
.st-panel--guess {
  padding: 12px 10px;
}
@media (max-width: 767px) {
  .stream-topbar {
    padding: calc(10px + env(safe-area-inset-top, 0px)) max(12px, env(safe-area-inset-right, 0px)) 0 max(12px, env(safe-area-inset-left, 0px));
  }
  /* 手机：左胶囊只留标志 + 当前四项压缩（底部玻璃导航承担主导航，顶栏不重复占位） */
  .st-nav-item {
    padding: 0 10px;
    font-size: 14px;
  }
  .st-searchbar {
    width: calc(100vw - 24px);
    position: absolute;
    left: 12px;
    right: 12px;
    top: calc(10px + env(safe-area-inset-top, 0px));
  }
  /* 触屏没有键盘：隐藏「/」角标 */
  .st-tool__kbd {
    display: none;
  }
}
</style>
