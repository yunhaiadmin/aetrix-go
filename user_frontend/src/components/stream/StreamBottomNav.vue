<script setup lang="ts">
/**
 * StreamBottomNav —— 手机版底部导航（批 3，存档末节源码实证）
 * 只在 <768px 出现；悬浮：左右留 12px、底部 = 安全区 + 10px。
 * 两个胶囊（批 A Check 2026-12-08：参考站为白色胶囊，玻璃深色底改白）：
 * ①主胶囊 4 页签（首页/追新/片库/收藏，2026-12-12 用户点选改四页签；电影/剧集降为片库页内分类），图标 22px 在上、文字在下，
 *   激活 = 文字转强色 + 图标 strokeWidth 2.2（未激活 1.8）+ 背后浅灰滑块跟随；
 * ②独立搜索块 56×56，点开白色搜索弹窗（遮罩 + 顶部白卡，批 C 参考站
 *   形态，仅手机版）；搜索框 55 高 +「取消」文字钮，空输入时卡内嵌
 *   「猜你想看」（与桌面顶栏共用 useGuessRecommendations 的同一份 5 条，
 *   点卡进详情）。
 * 页签集合是片库面自己的导航（与全局 PanelTabbar 的五项主导航不是同一套，
 * 片库面路由下 App.vue 不再渲染 PanelTabbar，避免双坞并存）。
 */
import { computed, defineComponent, h, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { CalendarDays, Heart, LayoutGrid, Search } from 'lucide-vue-next'
import StreamGuessRow from './StreamGuessRow.vue'
import { useGuessRecommendations } from '@/composables/useGuessRecommendations'

const route = useRoute()
const router = useRouter()

/* D2-09：原站首页页签用站标作图标（非房子图形）——这里用 Aetrix 的 A 形标，
   描边风格与 lucide 图标同口径（size/stroke-width 由页签渲染处传）。 */
const AetrixMark = defineComponent({
  props: {
    size: { type: [Number, String], default: 24 },
    strokeWidth: { type: [Number, String], default: 2 },
  },
  setup(props) {
    return () =>
      h(
        'svg',
        {
          width: props.size,
          height: props.size,
          viewBox: '0 0 24 24',
          fill: 'none',
          stroke: 'currentColor',
          'stroke-width': props.strokeWidth,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
          'aria-hidden': 'true',
        },
        [
          h('path', { d: 'M4.5 19.5 12 4l7.5 15.5' }),
          h('path', { d: 'M7.6 14.5h8.8' }),
          /* 站标点缀三角（借鉴友站站标右上品红小三角形态，图形自有） */
          h('path', { d: 'M16.8 3.2l4.4 2.6-4.4 2.6z', fill: '#e91e63', stroke: 'none' }),
        ],
      )
  },
})

/* 四页签（2026-12-12 用户点选）：首页/追新/片库/收藏。
   片库页签落 /library/movies（片库分类页，页内电影/剧集切换）；
   旧深链 /library/movies、/library/series 路由原样保留可达。 */
const TABS = [
  { label: '首页', to: '/library', icon: AetrixMark },
  { label: '追新', to: '/library/calendar', icon: CalendarDays },
  { label: '片库', to: '/library/movies', icon: LayoutGrid },
  { label: '收藏', to: '/favorites', icon: Heart },
] as const

const activeIndex = computed(() => {
  const p = route.path
  if (p === '/library/calendar') return 1
  /* 片库内分类页（电影/剧集）都高亮片库 */
  if (p === '/library/movies' || p === '/library/series') return 2
  if (p === '/favorites') return 3
  return 0
})

/* 详情/搜索页不属于任何页签时滑块回首页位（与顶栏口径一致） */

/* 滚动收起（友站录屏 f111–f116：下滚底栏收成站标圆钮＋搜索圆钮，
   回滚恢复；停留是否自动恢复录屏未演清，推定只靠回滚/点按恢复） */
const collapsed = ref(false)
let lastY = 0
let accum = 0
function onScroll() {
  const y = window.scrollY
  const dy = y - lastY
  lastY = y
  if (y < 80) { collapsed.value = false; accum = 0; return }
  accum = Math.sign(dy) === Math.sign(accum) ? accum + dy : dy
  if (accum > 60) collapsed.value = true
  else if (accum < -24) collapsed.value = false
}
onMounted(() => {
  lastY = window.scrollY
  window.addEventListener('scroll', onScroll, { passive: true })
})
onBeforeUnmount(() => window.removeEventListener('scroll', onScroll))
watch(() => route.path, () => { collapsed.value = false; accum = 0 })
function onTabClick(e: MouseEvent) {
  if (collapsed.value) { e.preventDefault(); collapsed.value = false; accum = 0 }
}

/* ---------- 白色搜索弹窗（仅手机版，批 C 参考站形态） ---------- */
const searchOpen = ref(false)
const q = ref('')
const { guessItems, loadGuess } = useGuessRecommendations()
function openSearch() {
  searchOpen.value = true
  void loadGuess()
}
function submitSearch() {
  const term = q.value.trim()
  if (!term) return
  searchOpen.value = false
  void router.push({ path: '/search', query: { q: term } })
}
</script>

<template>
  <nav class="sbn" :class="{ 'sbn--collapsed': collapsed }" aria-label="片库导航（手机）">
    <div class="sbn-main">
      <span
        class="sbn-slider"
        :style="{ transform: `translateX(${activeIndex * 100}%)` }"
        aria-hidden="true"
      ></span>
      <RouterLink
        v-for="(tab, i) in TABS"
        :key="tab.to"
        :to="tab.to"
        class="sbn-tab"
        :class="{ 'sbn-tab--on': i === activeIndex }"
        :aria-current="i === activeIndex ? 'page' : undefined"
        @click="onTabClick"
      >
        <component :is="tab.icon" :size="22" :stroke-width="i === activeIndex ? 2.2 : 2" />
        <span class="sbn-tab__label">{{ tab.label }}</span>
      </RouterLink>
    </div>
    <div class="sbn-search-block">
      <button type="button" class="sbn-search-btn" aria-label="搜索" @click="openSearch">
        <Search :size="22" />
      </button>
    </div>

    <!-- 白色搜索弹窗：仅手机版（桌面走顶栏展开搜索）——遮罩 + 顶部白卡：
         55 高搜索框＋「取消」文字钮；空输入时卡内嵌「猜你想看」。
         卡内用浅色令牌覆盖，保证猜你想看的深色文字在白底可读 -->
    <div v-if="searchOpen" class="sbn-overlay" @click.self="searchOpen = false">
      <div class="sbn-overlay__sheet">
        <div class="sbn-overlay__bar">
          <Search :size="20" aria-hidden="true" />
          <input
            v-model="q"
            class="sbn-overlay__input"
            type="search"
            placeholder="搜索电影、剧集…"
            aria-label="搜索电影、剧集"
            autofocus
            @keydown.enter.prevent="submitSearch"
          />
          <button type="button" class="sbn-overlay__cancel" @click="searchOpen = false">
            取消
          </button>
        </div>
        <!-- 空输入：猜你想看（与桌面顶栏同一份 5 条，点卡进详情并收层） -->
        <div v-if="!q.trim() && guessItems.length" class="sbn-overlay__guess">
          <StreamGuessRow :items="guessItems" @select="searchOpen = false" />
        </div>
        <p class="sbn-overlay__hint">输入片名后按回车查看全部结果</p>
      </div>
    </div>
  </nav>
</template>

<style scoped>
/* 容器：fixed、左右 12px、底部安全区 + 10px；桌面（≥768px）不渲染 */
.sbn {
  display: none;
}
@media (max-width: 767px) {
  .sbn {
    display: flex;
    align-items: flex-end;
    gap: 12px; /* 友站帧量：胶囊与搜索圆间距约 12px（不重叠） */
    position: fixed;
    left: 12px;
    right: 12px;
    bottom: calc(env(safe-area-inset-bottom) + 10px);
    z-index: 65;
  }
}
/* 白色胶囊（批 A Check 2026-12-08：参考站底部导航为白色胶囊约 302×60、
   深色半透明玻璃底改白；blur 与柔影保留，文字随之改深色以保对比度） */
.sbn-main,
.sbn-search-block {
  border-radius: 28px;
  height: 56px; /* 友站帧量胶囊/搜索圆高约 55px */
  box-sizing: border-box;
  background: rgba(255, 255, 255, 0.97);
  border: 1px solid rgba(17, 17, 17, 0.08);
  backdrop-filter: blur(24px) saturate(160%);
  -webkit-backdrop-filter: blur(24px) saturate(160%);
  box-shadow: var(--ax-s-navdock-shadow);
}
.sbn-main {
  position: relative;
  flex: 1;
  display: flex;
  padding: 4px; /* 内 p-1 */
  overflow: hidden;
  transition: flex-grow 0.45s var(--ax-ease-pop);
}
/* 收起态：主胶囊缩成站标圆（56px），只留首页站标，搜索圆留在右侧 */
.sbn--collapsed {
  justify-content: space-between;
}
.sbn--collapsed .sbn-main {
  flex: 0 0 56px;
  border-radius: 50%;
}
.sbn--collapsed .sbn-slider,
.sbn--collapsed .sbn-tab:not(:first-of-type),
.sbn--collapsed .sbn-tab__label {
  display: none;
}
/* 激活滑块：宽 25%（4 页签）、滑动跟随；白胶囊上的选中片为浅灰玻璃
   （原浅色 rgba(17,17,17,0.08) 平灰口径），配 --ax-s-slider-shadow 内高光 */
.sbn-slider {
  position: absolute;
  top: 4px;
  bottom: 4px;
  left: 4px;
  width: calc((100% - 8px) / 4);
  border-radius: 24px;
  background: #ffdaef; /* 友站选中粉椭圆，帧采样 #FFDAEF */
  /* 滑动时长（2026-12-04 晚实测对齐）：选中胶囊点按后约 0.63s
     内滑动到位（上界），由 0.28s 收正至 0.6s */
  transition: transform 0.6s var(--ax-ease-pop);
}
.sbn-tab {
  position: relative;
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 2px; /* gap-0.5 */
  padding: 3px 0;
  /* 白胶囊上的文字：未激活深灰、激活近黑（批 A Check，底改白后原主题文字色不可见） */
  color: #3f3d46; /* 友站未选中近黑（非中灰） */
  text-decoration: none;
  font-size: 13px; /* 友站帧量标签约 13px */
  line-height: 16px;
  font-weight: var(--ax-fw-medium);
  /* 按压微反馈（2026-12-04 学习规格）：全站按压令牌 0.97 / micro
     0.15s；用独立 scale 属性，不干扰滑块 transform */
  transition: scale var(--ax-press-dur) var(--ax-ease-spring);
}
.sbn-tab:active {
  scale: var(--ax-press-scale);
}
.sbn-tab--on {
  color: #c2186b; /* 友站选中品红字/图标 */
}
/* 深色态（友站 f001：深紫黑胶囊 #1D182C、选中暗红椭圆、白字） */
.stream-scope[data-stream-theme="dark"] .sbn-main,
.stream-scope[data-stream-theme="dark"] .sbn-search-block {
  background: rgba(29, 24, 44, 0.94);
  border-color: rgba(255, 255, 255, 0.1);
}
.stream-scope[data-stream-theme="dark"] .sbn-slider {
  background: #451a38;
}
.stream-scope[data-stream-theme="dark"] .sbn-tab {
  color: #b8b4c8;
}
.stream-scope[data-stream-theme="dark"] .sbn-tab--on,
.stream-scope[data-stream-theme="dark"] .sbn-search-btn {
  color: #ffffff;
}
.sbn-search-block {
  flex: none;
  display: flex;
  align-items: center;
  justify-content: center;
  /* 块体 = 56×56 按钮 + 1px 边框一圈 = 58×58，不被容器拉伸 */
  width: 56px;
}
.sbn-search-btn {
  width: 54px;
  height: 54px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border: none;
  border-radius: 28px;
  background: transparent;
  color: #111111;
  cursor: pointer;
  /* 按压微反馈（2026-12-04 学习规格）：同 .sbn-tab 口径 */
  transition: scale var(--ax-press-dur) var(--ax-ease-spring);
}
.sbn-search-btn:active {
  scale: var(--ax-press-scale);
}
/* 白色搜索弹窗（批 C 参考站形态）：遮罩 + 顶部白卡 */
.sbn-overlay {
  position: fixed;
  inset: 0;
  z-index: 70;
  padding: calc(env(safe-area-inset-top) + 12px) 12px 16px;
  background: rgba(0, 0, 0, 0.45);
}
/* 白卡：实色白底；卡内令牌覆盖为浅色档，保证「猜你想看」的深色
   文字/海报占位在白底可读（手机片库面本身是深色令牌） */
.sbn-overlay__sheet {
  --ax-s-text: #111111;
  --ax-s-text-2: #6f6a5e;
  --ax-s-card-soft: #f5f5f5;
  background: #ffffff;
  border-radius: 20px;
  padding: 12px 12px 16px;
  box-shadow: 0 16px 40px rgba(0, 0, 0, 0.28);
  color: #111111;
}
.sbn-overlay__bar {
  display: flex;
  align-items: center;
  gap: 10px;
  height: 55px;
  padding: 0 8px 0 16px;
  border-radius: 14px;
  background: #f5f5f5;
  color: #111111;
}
.sbn-overlay__input {
  flex: 1;
  min-width: 0;
  border: none;
  outline: none;
  background: transparent;
  color: #111111;
  font: inherit;
  font-size: 16px;
}
.sbn-overlay__cancel {
  flex: none;
  padding: 0 10px;
  height: 40px;
  border: none;
  background: transparent;
  color: #111111;
  font: inherit;
  font-size: 15px;
  font-weight: 600;
  cursor: pointer;
}
.sbn-overlay__guess {
  margin-top: 16px;
}
.sbn-overlay__hint {
  margin: 14px 4px 0;
  font-size: 13px;
  color: #6f6a5e;
}
@media (prefers-reduced-motion: reduce) {
  .sbn-slider,
  .sbn-main {
    transition: none;
  }
}
</style>
