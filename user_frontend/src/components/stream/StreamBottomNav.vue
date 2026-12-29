<script lang="ts">
/* 跨页重挂滑块 FLIP 的模块级状态（2026-12-29 App 质感线 1）：
   <script setup> 顶层是 per-instance 的，必须放在普通 <script> 里才是
   真正的模块级——记录上一次真正展示的页签索引，供新挂载/重激活的底栏读作 FLIP 起点。 */
let lastActiveIndex: number | null = null
</script>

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
import { computed, defineComponent, h, nextTick, onActivated, onBeforeUnmount, onDeactivated, onMounted, ref, watch } from 'vue'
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

/* ===== 跨页重挂滑块 FLIP（2026-12-29 App 质感线 1）=====
   底栏挂在各页自己的 StreamShell 内，切页时整条底栏随页重挂/激活，
   滑块此前每次都是直接落位。模块级 lastActiveIndex 记上一次真正展示的页签：
   组件挂载 / keep-alive 激活时先把滑块渲染在旧位，强制一次布局后下一帧
   再切到当前 activeIndex，让 .sbn-slider 的 transform 0.6s 过渡把这段差演成
   丝滑「滑过去」；离开时记下本页最后展示的页签。 === */
/* 本实例所属页面路径（keep-alive 缓存实例只认自己的页） */
const ownPath = route.path
const sliderEl = ref<HTMLElement | null>(null)
/* 滑块实际位置（可能与 activeIndex 不同：FLIP 起始帧先落在上一页签） */
const initialFrom = lastActiveIndex
const hasFlipStart = initialFrom !== null && initialFrom !== activeIndex.value
const sliderIndex = ref(hasFlipStart ? initialFrom : activeIndex.value)
/* FLIP 起始帧禁用过渡（.sbn-slider--instant）：先把滑块瞬时摆到上一页签位，
   等它真正上屏后再移除本类、切到当前页签，让 0.6s transform 过渡演成滑动 */
const sliderInstant = ref(hasFlipStart)
/* 本实例是否处于激活展示态（keep-alive 停用后为 false） */
let isActive = true
/* keep-alive 首次挂载时 onMounted 与 onActivated 会连续触发两次：
   只在「曾被停用后再激活」时重新起 FLIP，避免第二次调用把起始帧直接抹掉 */
let wasDeactivated = false
/* 本实例最后一次真正展示的页签索引（离开时写回 lastActiveIndex） */
let displayedIndex = activeIndex.value

function startSliderFlip() {
  const target = activeIndex.value
  const from = lastActiveIndex
  displayedIndex = target
  lastActiveIndex = target
  if (from === null || from === target) {
    sliderInstant.value = false
    sliderIndex.value = target
    return
  }
  sliderInstant.value = true
  sliderIndex.value = from
  /* nextTick 等 DOM 落到旧位；读一次布局强制落定，再用双 rAF 保证旧位真正
     上屏（离场 transitionend 与 rAF 同帧时单 rAF 会在首绘前就改掉
     transform，过渡不会触发）后才开过渡切向当前页签。 */
  void nextTick(() => {
    void sliderEl.value?.getBoundingClientRect()
    requestAnimationFrame(() => {
      requestAnimationFrame(() => {
        sliderInstant.value = false
        sliderIndex.value = target
      })
    })
  })
}

/* 停留本页期间的页签变化（同页内链接等）直接跟随；其他页的变动不碰本实例 */
watch(activeIndex, (i) => {
  if (!isActive || route.path !== ownPath) return
  displayedIndex = i
  sliderInstant.value = false
  sliderIndex.value = i
  lastActiveIndex = i
})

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
/* 滚动监听成对管理（2026-12-29 App 质感线 A）：KeepAlive 停用页面后底栏实例
   还在、DOM 离树，但此前的 scroll 监听会一直在后台跟着页面滚动跑；停用时摘掉，
   激活时用幂等的 bindScroll 重新挂上（首次挂载 onMounted + onActivated 双触发
   也只挂一份），并同步 lastY 避免把停用期间的滚动量算成一次积量。 */
let scrollBound = false
function bindScroll() {
  if (scrollBound) return
  lastY = window.scrollY
  window.addEventListener('scroll', onScroll, { passive: true })
  scrollBound = true
}
function unbindScroll() {
  if (!scrollBound) return
  window.removeEventListener('scroll', onScroll)
  scrollBound = false
}
onMounted(() => {
  bindScroll()
  startSliderFlip()
})
onActivated(() => {
  isActive = true
  bindScroll()
  if (wasDeactivated) {
    wasDeactivated = false
    startSliderFlip()
  }
})
onDeactivated(() => {
  isActive = false
  wasDeactivated = true
  unbindScroll()
  lastActiveIndex = displayedIndex
})
onBeforeUnmount(() => {
  unbindScroll()
  isActive = false
  lastActiveIndex = displayedIndex
})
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
        ref="sliderEl"
        class="sbn-slider"
        :class="{ 'sbn-slider--instant': sliderInstant }"
        :style="{ transform: `translateX(${sliderIndex * 100}%)` }"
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
/* 跨页重挂 FLIP 的起始帧：瞬时落位不带动画（随后移除本类触发 0.6s 过渡） */
.sbn-slider--instant {
  transition: none;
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
