<script setup lang="ts">
/**
 * AxNavPill —— 悬浮胶囊导航（说明书 2.1，深色营销面/片库面顶栏）
 * 居中悬浮、吸顶；高 46px、圆角 23px；半透明深灰毛玻璃 + 1px 浅边框；
 * Logo 在胶囊外左侧、CTA 在胶囊外右侧；带 children 的项展开毛玻璃下拉卡
 * （约 280px 宽、圆角 16–20px，行内左 icon + 右外链箭头）。
 * 片库面变体：brand + 分类项 + 右侧可放搜索胶囊（search 插槽，替代 CTA）。
 *
 * 手机端收拢（≤900px，2026-12-14 定价页真机撞车修复）：390px 一行放不下
 * 字标＋胶囊＋CTA（实测胶囊 114–276 压住字标、CTA 267–362 又压住胶囊右缘），
 * 改为「左字标＋右玻璃 chip 汉堡」，导航项与 CTA 进底部玻璃抽屉——与
 * LandingView 手机端顶栏/抽屉同一体验（那页自绘 m-nav，此处由组件自己收拢，
 * 页面侧不用再写第二套菜单）。抽屉内容两阶段入场：壳上滑后内容再淡入。
 */
import { nextTick, onMounted, onUnmounted, ref } from 'vue'
import { Menu, X } from 'lucide-vue-next'
import AxButton from './AxButton.vue'
import BrandMark from '@/components/BrandMark.vue'
import { engageModalIsolation, lockModalOverflow, trapTabKey, unlockModalOverflow } from '@/composables/useModalIsolation'

export interface AxNavChild {
  label: string
  desc?: string
}
export interface AxNavItem {
  key: string
  label: string
  children?: AxNavChild[]
}

const props = withDefaults(
  defineProps<{
    items: AxNavItem[]
    activeKey?: string
    brand?: string
    brandSub?: string
    ctaText?: string
    /** 跟随用户主题：浅色主题下整条转浅色玻璃（定价页用）；缺省锁深色玻璃（落地页/片库面） */
    themeFollow?: boolean
    /** 滚动收窄（D1-11，原站实测）：开启后整条容器 max-width 1360，滚动 >40px 收窄到 760（.5s ease-sheet）；缺省关，现有消费者零影响 */
    shrinkOnScroll?: boolean
    /** 品牌标彩虹旋转（友站 prism-icon 6s 口径）：缺省关，仅落地页首屏开启，透传给 BrandMark 的 spin */
    brandSpin?: boolean
  }>(),
  { activeKey: '', brand: 'Aetrix', brandSub: 'SERVICE', ctaText: '', themeFollow: false, shrinkOnScroll: false, brandSpin: false },
)

const emit = defineEmits<{ select: [key: string]; cta: [] }>()

const scrolled = ref(false)
/* 滚过 40px：shrinkOnScroll 时整条收窄，手机端时顶栏浮起成玻璃 pill
   （两件事共用一个滚动阈值，滚动监听常驻，页面开销只是一次比较） */
function onScrollShrink() {
  scrolled.value = window.scrollY > 40
}

/* ---------- 手机端底部抽屉（≤900px） ---------- */
const menuOpen = ref(false)
const menuClosing = ref(false)
const burgerBtn = ref<HTMLButtonElement | null>(null)
const sheetRoot = ref<HTMLElement | null>(null)
const sheetEl = ref<HTMLElement | null>(null)
let menuLocked = false
let closeTimer = 0
let releaseIsolation: (() => void) | null = null
let mobileQuery: MediaQueryList | null = null

function cancelCloseTimer() {
  if (!closeTimer) return
  window.clearTimeout(closeTimer)
  closeTimer = 0
}
function lockMenu() {
  if (menuLocked) return
  lockModalOverflow()
  menuLocked = true
  nextTick(() => {
    if (sheetRoot.value) releaseIsolation = engageModalIsolation(sheetRoot.value)
    sheetEl.value?.querySelector<HTMLElement>('button, a')?.focus()
  })
}
function unlockMenu() {
  releaseIsolation?.()
  releaseIsolation = null
  if (!menuLocked) return
  unlockModalOverflow()
  menuLocked = false
}
function setMenu(open: boolean) {
  cancelCloseTimer()
  menuOpen.value = open
  menuClosing.value = false
  if (open) lockMenu()
  else unlockMenu()
}
function closeMenuAnimated() {
  if (!menuOpen.value || menuClosing.value) return
  menuClosing.value = true
  unlockMenu()
  cancelCloseTimer()
  closeTimer = window.setTimeout(() => {
    closeTimer = 0
    menuOpen.value = false
    menuClosing.value = false
    burgerBtn.value?.focus()
  }, 300)
}
function toggleMenu() {
  if (menuClosing.value) setMenu(true)
  else if (menuOpen.value) closeMenuAnimated()
  else setMenu(true)
}
/* 抽屉里点了导航项 / CTA：先转发事件，再收抽屉（与顶栏胶囊同一出口） */
function onSheetItem(key: string) {
  openKey.value = ''
  emit('select', key)
  closeMenuAnimated()
}
function onSheetCta() {
  emit('cta')
  closeMenuAnimated()
}
/* 视口跨过 900px（转屏、桌面拉窄）：抽屉立刻收起，避免桌面留着手机菜单 */
function onMobileQuery(event: MediaQueryListEvent) {
  if (!event.matches) {
    cancelCloseTimer()
    menuOpen.value = false
    menuClosing.value = false
    unlockMenu()
  }
}

onMounted(() => {
  window.addEventListener('keydown', onNavKey)
  window.addEventListener('scroll', onScrollShrink, { passive: true })
  onScrollShrink()
  mobileQuery = window.matchMedia('(max-width: 900px)')
  mobileQuery.addEventListener('change', onMobileQuery)
})
onUnmounted(() => {
  window.removeEventListener('keydown', onNavKey)
  window.removeEventListener('scroll', onScrollShrink)
  mobileQuery?.removeEventListener('change', onMobileQuery)
  cancelCloseTimer()
  unlockMenu()
})

const openKey = ref('')
function onItem(item: AxNavItem) {
  if (item.children?.length) {
    openKey.value = openKey.value === item.key ? '' : item.key
  } else {
    openKey.value = ''
    emit('select', item.key)
  }
}
function onNavKey(event: KeyboardEvent) {
  if (event.key === 'Escape' && menuOpen.value) {
    event.preventDefault()
    closeMenuAnimated()
    return
  }
  if (event.key === 'Escape' && openKey.value) {
    event.preventDefault()
    openKey.value = ''
    return
  }
  if (menuOpen.value) trapTabKey(event, sheetEl.value)
}
</script>

<template>
  <div
    class="ax-nav"
    :class="{
      'ax-nav--follow': props.themeFollow,
      'ax-nav--shrink': props.shrinkOnScroll,
      'is-shrunk': props.shrinkOnScroll && scrolled,
      'is-scrolled': scrolled,
    }"
  >
    <span class="ax-nav__brand">
      <span class="ax-nav__logo"><BrandMark :spin="props.brandSpin" /></span>
      <span class="ax-nav__brand-text">
        <span class="ax-nav__brand-name">{{ props.brand }}</span>
        <span class="ax-nav__brand-sub">{{ props.brandSub }}</span>
      </span>
    </span>

    <nav class="ax-nav__pill" aria-label="主导航">
      <div v-for="item in items" :key="item.key" class="ax-nav__cell">
        <button
          type="button"
          class="ax-nav__item"
          :class="{ 'ax-nav__item--active': item.key === activeKey }"
          :aria-expanded="item.children?.length ? openKey === item.key : undefined"
          @click="onItem(item)"
        >
          {{ item.label }}
          <span v-if="item.children?.length" class="ax-nav__caret" aria-hidden="true">▾</span>
        </button>
        <div v-if="item.children?.length && openKey === item.key" class="ax-nav__dropdown">
          <button
            v-for="child in item.children"
            :key="child.label"
            type="button"
            class="ax-nav__drop-row"
            @click="openKey = ''"
          >
            <span class="ax-nav__drop-icon" aria-hidden="true" />
            <span class="ax-nav__drop-main">
              <span class="ax-nav__drop-label">{{ child.label }}</span>
              <span v-if="child.desc" class="ax-nav__drop-desc">{{ child.desc }}</span>
            </span>
            <span class="ax-nav__drop-arrow" aria-hidden="true">↗</span>
          </button>
        </div>
      </div>
    </nav>

    <span class="ax-nav__right">
      <span class="ax-nav__burger-chip">
        <button
          ref="burgerBtn"
          type="button"
          class="ax-nav__burger"
          :aria-label="menuOpen ? '关闭菜单' : '打开菜单'"
          :aria-expanded="menuOpen"
          aria-controls="ax-nav-sheet"
          @click="toggleMenu"
        >
          <X v-if="menuOpen" :size="19" aria-hidden="true" />
          <Menu v-else :size="19" aria-hidden="true" />
        </button>
      </span>
      <span class="ax-nav__cta">
        <slot name="right">
          <AxButton v-if="ctaText" variant="primary" dark size="sm" @click="emit('cta')">{{ ctaText }}</AxButton>
        </slot>
      </span>
    </span>
  </div>

  <!-- 手机端菜单：底部玻璃抽屉（Teleport 到 body——页面顶栏容器是 fixed + z-index，
       抽屉留在里面会被裁在顶栏高度里）。结构与动效照 LandingView 的 m-sheet：
       壳先上滑、内容晚 90ms 淡入；关闭时内容先退、壳再滑走。 -->
  <Teleport to="body">
    <div
      v-if="menuOpen"
      id="ax-nav-sheet"
      ref="sheetRoot"
      class="ax-navsheet"
      :class="{ 'ax-navsheet--follow': props.themeFollow }"
      data-modal-root
    >
      <div class="ax-navsheet__scrim" :class="{ 'is-out': menuClosing }" @click="closeMenuAnimated" />
      <div
        ref="sheetEl"
        class="ax-navsheet__panel"
        :class="{ 'is-out': menuClosing }"
        role="dialog"
        aria-modal="true"
        aria-label="菜单"
      >
        <div class="ax-navsheet__handle" aria-hidden="true"><span /></div>
        <nav class="ax-navsheet__links" aria-label="主导航">
          <button
            v-for="item in props.items"
            :key="item.key"
            type="button"
            class="ax-navsheet__row"
            :class="{ 'is-active': item.key === props.activeKey }"
            :aria-current="item.key === props.activeKey ? 'page' : undefined"
            @click="onSheetItem(item.key)"
          >
            {{ item.label }}
            <span class="ax-navsheet__row-mark" aria-hidden="true" />
          </button>
        </nav>
        <div v-if="props.ctaText || $slots.right" class="ax-navsheet__cta">
          <AxButton v-if="props.ctaText" variant="primary" dark block @click="onSheetCta">{{ props.ctaText }}</AxButton>
          <slot v-else name="right" />
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.ax-nav {
  position: relative;
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  padding: 18px 28px 0;
  font-family: var(--ax-font-sans);
}
.ax-nav__brand {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  color: var(--ax-d-text);
  z-index: 2;
}
/* Aetrix 品牌标（2026-11-16 定版，BrandMark 组件，A 色随当前文字色） */
.ax-nav__logo {
  width: 26px;
  height: 25px;
  flex: none;
}
.ax-nav__brand-text {
  display: flex;
  flex-direction: column;
  line-height: 1.15;
}
.ax-nav__brand-name {
  font-family: var(--ax-font-display);
  font-size: var(--ax-fs-lead);
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: 0.06em;
}
.ax-nav__brand-sub {
  font-size: var(--ax-fs-micro);
  letter-spacing: var(--ax-ls-eyebrow);
  color: var(--ax-d-text-2);
}
/* 悬浮胶囊本体 */
.ax-nav__pill {
  position: absolute;
  left: 50%;
  top: 14px;
  transform: translateX(-50%);
  display: flex;
  align-items: center;
  height: var(--ax-nav-h);
  padding: 0 8px;
  border: var(--ax-border-w) solid var(--ax-glass-border);
  border-radius: 23px;
  background: var(--ax-glass-d);
  /* 光学材质批（2026-12-14）：玻璃边补亚像素受光——左上 1px 高光、
     右下 -1px 弱光（光在描边内侧半像素上，不会糊成 2px）；外轮廓仍由
     上面 1px 半透描边承担，不另盖 --ax-bevel-ring */
  box-shadow: var(--ax-bevel-in);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
  z-index: 3;
}
.ax-nav__cell { position: relative; }
.ax-nav__item {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  height: 38px;
  padding: 0 16px;
  border: none;
  border-radius: var(--ax-radius-pill);
  background: transparent;
  color: var(--ax-d-text-2);
  font-size: var(--ax-fs-body);
  font-weight: var(--ax-fw-medium);
  cursor: pointer;
  transition:
    background var(--ax-dur-ui) var(--ax-ease-standard),
    color var(--ax-dur-ui) var(--ax-ease-standard);
}
.ax-nav__item:hover {
  background: rgba(255, 255, 255, 0.08);
  color: var(--ax-d-text);
}
.ax-nav__item--active {
  color: var(--ax-d-text);
  font-weight: var(--ax-fw-semibold);
}
.ax-nav__item:focus-visible,
.ax-nav__drop-row:focus-visible {
  outline: 2px solid var(--ax-d-text);
  outline-offset: 2px;
}
.ax-nav__caret { font-size: 10px; }
/* 下拉：深色毛玻璃卡 */
.ax-nav__dropdown {
  position: absolute;
  top: calc(100% + 12px);
  left: 50%;
  transform: translateX(-50%);
  width: 280px;
  padding: 8px;
  border: var(--ax-border-w) solid var(--ax-glass-border);
  /* 质感第二波（2026-11-18）：圆角收 20（友站实测下拉圆角约 20） */
  border-radius: 20px;
  background: var(--ax-glass-d);
  box-shadow: var(--ax-bevel-in);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
  /* 入场：轻弹（Y8＋scale .98，--ax-ease-pop）；原纯淡入 .56s 太长，下拉顿一下 */
  animation: ax-pop-in var(--ax-dur-base) var(--ax-ease-pop);
}
.ax-nav__drop-row {
  display: flex;
  align-items: center;
  gap: 11px;
  width: 100%;
  padding: 10px;
  border: none;
  border-radius: var(--ax-radius-navitem);
  background: transparent;
  color: var(--ax-d-text);
  cursor: pointer;
  text-align: left;
}
.ax-nav__drop-row:hover { background: rgba(255, 255, 255, 0.08); }
.ax-nav__drop-icon {
  /* 质感第二波（2026-11-18）：行图标块收 36（友站实测约 36，行高随之约 56） */
  width: 36px;
  height: 36px;
  flex: none;
  border-radius: 9px;
  background: rgba(255, 255, 255, 0.09);
}
.ax-nav__drop-main {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-width: 0;
}
.ax-nav__drop-label { font-size: var(--ax-fs-caption); font-weight: var(--ax-fw-semibold); }
.ax-nav__drop-desc { font-size: var(--ax-fs-aux-sm); color: var(--ax-d-text-2); }
.ax-nav__drop-arrow { color: var(--ax-d-text-2); font-size: var(--ax-fs-aux); }
.ax-nav__right {
  display: inline-flex;
  align-items: center;
  z-index: 2;
}
.ax-nav__cta {
  display: inline-flex;
  align-items: center;
}
/* 手机端汉堡 chip 与抽屉：桌面不占位（≤900px 的规则在文件末尾） */
.ax-nav__burger-chip { display: none; }
/* 滚动收窄（D1-11，仅 shrinkOnScroll 启用时）：容器居中限宽，滚动后 1360→760 */
.ax-nav--shrink {
  max-width: 1360px;
  margin-left: auto;
  margin-right: auto;
  transition: max-width 0.5s cubic-bezier(0.32, 0.72, 0, 1);
}
/* 滚过首屏后收成一条胶囊：字标、导航、主钮同处一条玻璃条里（顶区仍是字标在外、胶囊居中）。 */
.ax-nav--shrink.is-shrunk {
  display: flex;
  align-items: center;
  justify-content: flex-start;
  gap: 4px;
  width: fit-content;
  max-width: calc(100vw - 32px);
  margin-top: 14px;
  padding: 6px 8px 6px 16px;
  border: var(--ax-border-w) solid var(--ax-glass-border);
  border-radius: 999px;
  background: rgba(10, 10, 14, 0.72);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
}
.ax-nav--shrink.is-shrunk .ax-nav__pill {
  position: static;
  transform: none;
  height: auto;
  flex: 1 1 auto;
  min-width: 0;
  padding: 0;
  border: none;
  background: transparent;
  backdrop-filter: none;
  -webkit-backdrop-filter: none;
}
.ax-nav--shrink.is-shrunk .ax-nav__item {
  height: 36px;
  padding: 0 12px;
}
.ax-nav--shrink.is-shrunk .ax-nav__brand {
  flex: none;
  margin-right: 6px;
}
@media (max-width: 720px) {
  .ax-nav__brand-sub { display: none; }
  .ax-nav__item { padding: 0 10px; font-size: var(--ax-fs-caption); }
}

/* 跟随主题的浅色形态（themeFollow 时，浅色主题下生效；CTA 主按钮保持深底，
   与原站浅色主题下主按钮口径一致） */
:root[data-theme='light'] .ax-nav--follow .ax-nav__brand { color: var(--ax-l-text); }
:root[data-theme='light'] .ax-nav--follow .ax-nav__brand-sub { color: var(--ax-l-text-2); }
:root[data-theme='light'] .ax-nav--follow .ax-nav__pill {
  background: var(--ax-glass-l);
  border-color: var(--ax-glass-border-l);
}
:root[data-theme='light'] .ax-nav--follow .ax-nav__item { color: var(--ax-l-text-2); }
:root[data-theme='light'] .ax-nav--follow .ax-nav__item:hover {
  background: rgba(17, 17, 17, 0.06);
  color: var(--ax-l-text);
}
:root[data-theme='light'] .ax-nav--follow .ax-nav__item--active { color: var(--ax-l-text); }
:root[data-theme='light'] .ax-nav--follow .ax-nav__dropdown {
  background: var(--ax-glass-l);
  border-color: var(--ax-glass-border-l);
}
:root[data-theme='light'] .ax-nav--follow .ax-nav__drop-row { color: var(--ax-l-text); }
:root[data-theme='light'] .ax-nav--follow .ax-nav__drop-row:hover { background: rgba(17, 17, 17, 0.06); }
:root[data-theme='light'] .ax-nav--follow .ax-nav__drop-icon { background: rgba(17, 17, 17, 0.07); }
:root[data-theme='light'] .ax-nav--follow .ax-nav__drop-desc,
:root[data-theme='light'] .ax-nav--follow .ax-nav__drop-arrow { color: var(--ax-l-text-2); }

/* ---------- 手机端收拢与底部抽屉（≤900px，与 LandingView 手机端同一体验） ----------
   390px 实测（2026-12-14 定价页真机截图）：胶囊 114–276 压住字标（28–112）、
   CTA 267–362 又压住胶囊右缘 9px，一条顶栏三层叠着。手机端不再硬塞：
   字标在左、汉堡在右，导航项与 CTA 进底部玻璃抽屉。
   顶栏滚动口径照 LandingView m-nav：顶端整条透明（只剩字标与汉堡），
   滚过 40px 浮起一条玻璃 pill；汉堡 chip 因此常平，不与玻璃套玻璃。 */
.ax-navsheet {
  position: fixed;
  inset: 0;
  z-index: 120;
}
.ax-navsheet__scrim {
  position: absolute;
  inset: 0;
  background: var(--modal-scrim-dark);
  backdrop-filter: var(--modal-scrim-dark-filter);
  -webkit-backdrop-filter: var(--modal-scrim-dark-filter);
  animation: ax-navsheet-fade 0.3s ease-out;
}
.ax-navsheet__scrim.is-out {
  opacity: 0;
  transition: opacity 0.3s ease-out;
}
.ax-navsheet__panel {
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  max-height: 82vh;
  overflow-y: auto;
  border-top: var(--ax-border-w) solid var(--ax-glass-border);
  border-radius: 28px 28px 0 0;
  background:
    linear-gradient(180deg, rgba(255, 255, 255, 0.08) 0%, rgba(255, 255, 255, 0.03) 32%, rgba(255, 255, 255, 0) 62%),
    rgba(20, 21, 25, 0.88);
  backdrop-filter: blur(20px) saturate(160%);
  -webkit-backdrop-filter: blur(20px) saturate(160%);
  box-shadow: 0 -18px 50px rgba(0, 0, 0, 0.45);
  color: var(--ax-d-text);
  animation: ax-navsheet-in 0.38s var(--ax-ease-sheet);
}
/* 两阶段：壳体上滑后内容再淡入（ax-glass-content-in 纯透明度，不触重影契约） */
.ax-navsheet__panel > * {
  animation: ax-glass-content-in var(--ax-dur-glass-content) var(--ax-ease-standard) 90ms backwards;
}
.ax-navsheet__panel.is-out {
  transform: translateY(100%);
  transition: transform 0.3s var(--ax-ease-sheet);
}
.ax-navsheet__panel.is-out > * {
  opacity: 0;
  transition: opacity var(--ax-dur-glass-content) var(--ax-ease-standard);
}
.ax-navsheet__handle {
  display: flex;
  justify-content: center;
  padding: 12px 0 6px;
}
.ax-navsheet__handle span {
  width: 40px;
  height: 3px;
  border-radius: 9999px;
  background: rgba(255, 255, 255, 0.2);
}
.ax-navsheet__links {
  display: flex;
  flex-direction: column;
  padding: 2px 12px 10px;
}
.ax-navsheet__row {
  display: flex;
  align-items: center;
  width: 100%;
  padding: 14px 18px;
  border: none;
  border-radius: 16px;
  background: transparent;
  color: inherit;
  font-family: var(--ax-font-sans);
  font-size: 18px;
  font-weight: var(--ax-fw-medium);
  text-align: left;
  cursor: pointer;
}
.ax-navsheet__row:active { background: rgba(255, 255, 255, 0.08); }
.ax-navsheet__row:focus-visible {
  outline: 2px solid currentColor;
  outline-offset: 2px;
}
.ax-navsheet__row.is-active { font-weight: var(--ax-fw-semibold); }
.ax-navsheet__row-mark {
  width: 6px;
  height: 6px;
  margin-left: auto;
  border-radius: 50%;
  background: currentColor;
  opacity: 0;
}
.ax-navsheet__row.is-active .ax-navsheet__row-mark { opacity: 0.55; }
.ax-navsheet__cta {
  padding: 10px 16px max(20px, env(safe-area-inset-bottom));
}
.ax-navsheet__cta :deep(.ax-btn) {
  height: 46px;
  font-size: 16px;
}

/* 浅色主题（themeFollow 时）：抽屉与遮罩转浅（定价页不强制深色） */
:root[data-theme='light'] .ax-navsheet--follow .ax-navsheet__scrim {
  background: var(--modal-scrim-light);
  backdrop-filter: var(--modal-scrim-light-filter);
  -webkit-backdrop-filter: var(--modal-scrim-light-filter);
}
:root[data-theme='light'] .ax-navsheet--follow .ax-navsheet__panel {
  border-top-color: var(--ax-glass-border-l);
  background:
    linear-gradient(180deg, rgba(255, 255, 255, 0.6) 0%, rgba(255, 255, 255, 0.2) 40%, rgba(255, 255, 255, 0) 70%),
    rgba(250, 250, 252, 0.92);
  box-shadow: 0 -18px 50px rgba(17, 17, 20, 0.18);
  color: var(--ax-l-text);
}
:root[data-theme='light'] .ax-navsheet--follow .ax-navsheet__handle span { background: rgba(17, 17, 17, 0.18); }
:root[data-theme='light'] .ax-navsheet--follow .ax-navsheet__row:active { background: rgba(17, 17, 17, 0.06); }

@keyframes ax-navsheet-in {
  from { transform: translateY(100%); }
  to { transform: translateY(0); }
}
@keyframes ax-navsheet-fade {
  from { opacity: 0; }
  to { opacity: 1; }
}

@media (max-width: 900px) {
  /* 顶栏：左字标 + 右汉堡，胶囊与 CTA 不再进一行 */
  .ax-nav {
    align-items: center;
    padding: 12px 20px;
  }
  .ax-nav::before {
    content: '';
    position: absolute;
    inset: 6px 10px;
    border: var(--ax-border-w) solid var(--ax-glass-border);
    border-radius: 9999px;
    /* 与桌面滚动收窄后的胶囊同档底色（is-shrunk 的 0.72）：手机顶栏下方可能是
       白卡、浅图任何东西，0.55 的玻璃会被透成浅灰、白字丢失对比 */
    background: rgba(10, 10, 14, 0.72);
    backdrop-filter: var(--ax-glass-filter);
    -webkit-backdrop-filter: var(--ax-glass-filter);
    opacity: 0;
    transition: opacity 0.5s var(--ax-ease-sheet);
    pointer-events: none;
  }
  .ax-nav.is-scrolled::before { opacity: 1; }
  .ax-nav__pill { display: none; }
  .ax-nav__cta { display: none; }
  .ax-nav__brand,
  .ax-nav__right { position: relative; }
  /* 字标尺寸照 LandingView 手机端顶栏（站名 21/800 字距 .05em、SERVICE 11/.38em） */
  .ax-nav__brand-name {
    font-size: 21px;
    letter-spacing: 0.05em;
  }
  .ax-nav__brand-sub {
    display: block;
    margin-top: 5px;
    font-size: 11px;
    letter-spacing: 0.38em;
  }
  .ax-nav__burger-chip {
    display: inline-flex;
    padding: 3px;
    border: var(--ax-border-w) solid transparent;
    border-radius: 9999px;
    background: transparent;
  }
  .ax-nav__burger {
    display: grid;
    place-items: center;
    width: 40px;
    height: 40px;
    padding: 0;
    border: none;
    border-radius: 50%;
    background: transparent;
    color: var(--ax-d-text);
    cursor: pointer;
  }
  .ax-nav__burger:focus-visible {
    outline: 2px solid currentColor;
    outline-offset: 2px;
  }
}
:root[data-theme='light'] .ax-nav--follow .ax-nav__burger { color: var(--ax-l-text); }
:root[data-theme='light'] .ax-nav--follow.ax-nav::before {
  border-color: var(--ax-glass-border-l);
  background: rgba(255, 255, 255, 0.82);
}

@media (prefers-reduced-motion: reduce) {
  .ax-navsheet__panel,
  .ax-navsheet__panel > *,
  .ax-navsheet__scrim { animation: none; }
  .ax-nav::before { transition: none; }
}
</style>
