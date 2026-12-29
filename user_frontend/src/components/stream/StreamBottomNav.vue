<script setup lang="ts">
/**
 * StreamBottomNav —— 手机版底部导航（批 3，存档末节源码实证）
 * 只在 <768px 出现；悬浮：左右留 12px、底部 = 安全区 + 10px。
 * 两个胶囊（2026-12-14 用户亲点换回现行五页签形态，深浅两态同形）：
 * ①主胶囊 5 页签（首页/电影/剧集/日历/收藏），图标 24px 在上、文字在下，
 *   激活 = 背后灰色 pill 滑块跟随（浅色浅灰、深色半透明白）；
 * ②独立搜索圆 56×56，点开白色搜索弹窗（遮罩 + 顶部白卡，批 C 参考站
 *   形态，仅手机版）；搜索框 55 高 +「取消」文字钮，空输入时卡内嵌
 *   「猜你想看」（与桌面顶栏共用 useGuessRecommendations 的同一份 5 条，
 *   点卡进详情）。
 * 页签集合是片库面自己的导航（与全局 PanelTabbar 的五项主导航不是同一套，
 * 片库面路由下 App.vue 不再渲染 PanelTabbar，避免双坞并存）。
 */
import { computed, defineComponent, h, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { CalendarDays, Clapperboard, Heart, Search, Tv } from 'lucide-vue-next'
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

/* 五页签（2026-12-14 用户亲点换回）：首页/电影/剧集/日历/收藏，
   落点均为现有路由。 */
const TABS = [
  { label: '首页', to: '/library', icon: AetrixMark },
  { label: '电影', to: '/library/movies', icon: Clapperboard },
  { label: '剧集', to: '/library/series', icon: Tv },
  { label: '日历', to: '/library/calendar', icon: CalendarDays },
  { label: '收藏', to: '/favorites', icon: Heart },
] as const

const activeIndex = computed(() => {
  const p = route.path
  if (p === '/library/movies') return 1
  if (p === '/library/series') return 2
  if (p === '/library/calendar') return 3
  if (p === '/favorites') return 4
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
        <component :is="tab.icon" :size="24" :stroke-width="i === activeIndex ? 2 : 1.8" />
        <span class="sbn-tab__label">{{ tab.label }}</span>
      </RouterLink>
    </div>
    <div class="sbn-search-block">
      <button type="button" class="sbn-search-btn" aria-label="搜索" @click="openSearch">
        <Search :size="20" />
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
    gap: 10px; /* 2026-12-14 截图量：胶囊与搜索圆间距约 10px */
    position: fixed;
    /* 横屏刘海侧安全区（竖屏恒为 0，无副作用） */
    left: calc(12px + env(safe-area-inset-left, 0px));
    right: calc(12px + env(safe-area-inset-right, 0px));
    bottom: calc(env(safe-area-inset-bottom) + 10px);
    z-index: 65;
  }
}
/* 胶囊（2026-12-14 截图量：393 宽下胶囊约 303×58、搜索圆 56，
   底对齐；浅色白胶囊、深色玻璃见下方覆盖） */
.sbn-main,
.sbn-search-block {
  border-radius: 29px;
  height: 58px;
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
/* 收起态：主胶囊缩成站标圆（58px，与胶囊同高），只留首页站标，搜索圆留在右侧 */
.sbn--collapsed {
  justify-content: space-between;
}
.sbn--collapsed .sbn-main {
  flex: 0 0 58px;
  border-radius: 50%;
}
.sbn--collapsed .sbn-slider,
.sbn--collapsed .sbn-tab:not(:first-of-type),
.sbn--collapsed .sbn-tab__label {
  display: none;
}
/* 激活滑块：宽 1/5（5 页签）、滑动跟随；选中为灰色 pill
   （浅色浅灰、深色半透明白，截图采样选中底 rgb(54,55,59)） */
.sbn-slider {
  position: absolute;
  top: 4px;
  bottom: 4px;
  left: 4px;
  width: calc((100% - 8px) / 5);
  border-radius: 25px;
  background: rgba(17, 17, 17, 0.08);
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
  gap: 1px;
  padding: 3px 0;
  /* 白胶囊上的文字：未激活深灰、激活近黑（批 A Check，底改白后原主题文字色不可见） */
  color: #3f3d46; /* 友站未选中近黑（非中灰） */
  text-decoration: none;
  font-size: 12px; /* 截图标签字形高约 10px，反推字号约 12 */
  line-height: 14px;
  font-weight: var(--ax-fw-medium);
  /* 按压微反馈（2026-12-04 学习规格）：全站按压令牌 0.97 / micro
     0.15s；用独立 scale 属性，不干扰滑块 transform */
  transition: scale var(--ax-press-dur) var(--ax-ease-spring);
}
.sbn-tab:active {
  scale: var(--ax-press-scale);
}
.sbn-tab--on {
  color: #111111;
}
/* 深色态（2026-12-14 截图采样：胶囊底 rgb(14,15,20) 顶部渐亮、
   顶缘高光线、选中灰 pill rgb(54,55,59)、全页签白字） */
.stream-scope[data-stream-theme="dark"] .sbn-main,
.stream-scope[data-stream-theme="dark"] .sbn-search-block {
  background: linear-gradient(180deg, rgba(52, 54, 60, 0.72), rgba(18, 19, 24, 0.88));
  border-color: rgba(255, 255, 255, 0.18);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.25),
    var(--ax-s-navdock-shadow);
}
.stream-scope[data-stream-theme="dark"] .sbn-slider {
  background: rgba(255, 255, 255, 0.16);
}
.stream-scope[data-stream-theme="dark"] .sbn-tab {
  color: #ffffff;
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
  /* 搜索圆直径 56（截图量），与 58 高胶囊底对齐 */
  width: 56px;
  height: 56px;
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
