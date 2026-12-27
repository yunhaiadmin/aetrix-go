import { ref, computed, onMounted, onBeforeUnmount } from 'vue'

/**
 * 三档外观切换（v2.42.2）：黑暗 / 白日 / 跟随系统。
 *
 * 实际生效的主题（resolved）只有两个：light（默认）与 dark
 *（html[data-theme="light"]，独立调色的暖调纸白）。「跟随系统」是可选档——
 * resolved 由 prefers-color-scheme 实时决定，系统切换时无刷新跟随（监听 change 事件）。
 *
 * 缺省值（批 A Check 2026-12-08，改自 v2.53.x 用户决策 2026-10-11 的默认 dark）：
 * 新用户首次进站默认 light，不跟随系统；
 * localStorage('aetrix-theme') 有存值（light/dark/system）时以存的值为准，
 * 老用户已保存的偏好不受影响。
 *
 * 口径与 index.html 里的主题预套用脚本一致：localStorage('aetrix-theme')，
 * 提前写好 data-theme 避免首屏闪烁（FOUC）；这里负责后续切换与系统联动。
 *
 * 顶栏的 meta theme-color 跟随 resolved 切换：移动端浏览器工具栏不再固定深色。
 */

export type ThemePreference = 'system' | 'light' | 'dark'
export type ResolvedTheme = 'light' | 'dark'

const STORAGE_KEY = 'aetrix-theme'

const preference = ref<ThemePreference>('light')
const systemLight = ref(false)
const metaTheme: HTMLMetaElement | null =
  typeof document !== 'undefined'
    ? document.querySelector('meta[name="theme-color"]')
    : null

/**
 * 读已存外观偏好（缺省 light）。与 index.html 预套用脚本、router 的
 * restoreUserTheme 共用同一口径——此前 router 自己在缺省时落回 dark，
 * 与 useTheme 的缺省 light 不一致：没存过偏好的用户切页时 html 被摘掉
 * data-theme，依赖 html[data-theme='light'] 的页面（活动中心 / 钱包 /
 * 概览）变黑，而调用 useTheme 的页面又自己改回浅色 → 深浅割裂。
 */
export function readStoredThemePreference(): ThemePreference {
  try {
    const stored = localStorage.getItem(STORAGE_KEY)
    // 缺省 light（批 A Check 2026-12-08，参考站默认浅色）；'system' 仍是合法显式选项，老用户存的值继续有效
    return stored === 'light' || stored === 'dark' || stored === 'system' ? stored : 'light'
  } catch {
    return 'light'
  }
}

/** 三档偏好 → 实际生效主题（系统档按 prefers-color-scheme: light 折两档） */
export function resolveThemePreference(pref: ThemePreference, systemLight: boolean): ResolvedTheme {
  if (pref === 'system') return systemLight ? 'light' : 'dark'
  return pref
}

function writeStored(value: ThemePreference) {
  try {
    localStorage.setItem(STORAGE_KEY, value)
  } catch {
    /* 隐私模式等存不了就算了：本次会话内仍生效 */
  }
}

/** 实际生效的主题：三档折叠成两档 */
const resolved = computed<ResolvedTheme>(() => resolveThemePreference(preference.value, systemLight.value))

function applyTheme() {
  const html = document.documentElement
  if (resolved.value === 'light') html.setAttribute('data-theme', 'light')
  else html.removeAttribute('data-theme')
  // 浏览器工具栏跟底色（与 --au-bg 一致）：浅色影院大厅 #f5f1ea，深色暗房 #0c0a09
  metaTheme?.setAttribute('content', resolved.value === 'light' ? '#f5f1ea' : '#0c0a09')
}

/* ---------- 主题切换的扩散波纹（2026-12-14 学习规格） ----------
   参考站 theme-reveal-vt 的做法：切主题时不直接换色，而是把“新主题”这一帧
   交给 View Transition 快照，再用以点击点为圆心的径向遮罩把新画面扩散出来
   （旧画面直接退场）。@property 注册的 --reveal-r 让半径能逐帧插值，不是
   跳变；圆心取用户最近一次按下处（下拉菜单里点“浅色/深色”时正好是那一下），
   没有指针记录时退回屏底中央。
   降级口径：浏览器不支持 View Transition（Safari 17 以前 / Firefox）或系统
   开了「减少动态效果」时，照旧瞬时切换，不多做任何事。 */
type ViewTransitionDocument = Document & {
  startViewTransition?: (callback: () => void) => { finished: Promise<void> }
}

let lastPointer: { x: number; y: number } | null = null
let lastPointerAt = 0
function onPointerOrigin(event: PointerEvent) {
  lastPointer = { x: event.clientX, y: event.clientY }
  lastPointerAt = Date.now()
}

function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined' && !!window.matchMedia
    ? window.matchMedia('(prefers-reduced-motion: reduce)').matches
    : false
}

/** 切换后的实际主题（三档折叠成两档），用于判断是否需要波纹 */
function resolvePreference(value: ThemePreference): ResolvedTheme {
  if (value === 'system') return systemLight.value ? 'light' : 'dark'
  return value
}

function setPreference(value: ThemePreference) {
  const apply = () => {
    preference.value = value
    writeStored(value)
    applyTheme()
  }
  const doc = document as ViewTransitionDocument
  const changed = resolvePreference(value) !== resolved.value
  // 主题实际没变（例如「跟随系统」与当前主题同色）就不播波纹
  if (
    typeof doc.startViewTransition !== 'function' ||
    prefersReducedMotion() ||
    !changed
  ) {
    apply()
    // 不支持 View Transition 时优雅降级：短暂挂 .theme-fade 让底色/文字色平滑过渡
    //（index.css 里的颜色过渡只在这 420ms 内生效，不改变主题口径与存储逻辑）
    if (changed && !prefersReducedMotion()) playThemeFade()
    return
  }
  const point =
    lastPointer && Date.now() - lastPointerAt < 1500
      ? lastPointer
      : { x: window.innerWidth / 2, y: window.innerHeight - 96 }
  const html = document.documentElement
  // 终止半径：圆心到最远屏幕角，保证扩散盖满整屏
  const end = Math.hypot(
    Math.max(point.x, window.innerWidth - point.x),
    Math.max(point.y, window.innerHeight - point.y),
  )
  html.style.setProperty('--reveal-x', `${Math.round(point.x)}px`)
  html.style.setProperty('--reveal-y', `${Math.round(point.y)}px`)
  html.style.setProperty('--reveal-end', `${Math.round(end)}px`)
  html.classList.add('theme-reveal-vt')
  const transition = doc.startViewTransition(apply)
  void transition.finished.finally(() => {
    html.classList.remove('theme-reveal-vt')
    html.style.removeProperty('--reveal-x')
    html.style.removeProperty('--reveal-y')
    html.style.removeProperty('--reveal-end')
  })
}

let fadeTimer = 0
/** 降级用的平滑颜色过渡标记：只挂一会儿就摘，定时器在卸载时清掉 */
function playThemeFade() {
  const html = document.documentElement
  html.classList.add('theme-fade')
  window.clearTimeout(fadeTimer)
  fadeTimer = window.setTimeout(() => html.classList.remove('theme-fade'), 420)
}

let mql: MediaQueryList | null = null
let onSystemChange: ((e: MediaQueryListEvent) => void) | null = null

function initTheme() {
  preference.value = readStoredThemePreference()
  if (typeof window === 'undefined' || !window.matchMedia) {
    applyTheme()
    return
  }
  // 记指针落点：主题切换波纹以它为圆心（见 setPreference）
  document.addEventListener('pointerdown', onPointerOrigin, { passive: true })
  mql = window.matchMedia('(prefers-color-scheme: light)')
  systemLight.value = mql.matches
  // Safari < 14 只有 addListener，补上兜底
  onSystemChange = (e) => {
    systemLight.value = e.matches
    applyTheme()
  }
  if (mql.addEventListener) mql.addEventListener('change', onSystemChange)
  else if (mql.addListener) mql.addListener(onSystemChange)
  applyTheme()
}

function disposeTheme() {
  document.removeEventListener('pointerdown', onPointerOrigin)
  window.clearTimeout(fadeTimer)
  document.documentElement.classList.remove('theme-fade')
  if (mql && onSystemChange) {
    if (mql.removeEventListener) mql.removeEventListener('change', onSystemChange)
    else if (mql.removeListener) mql.removeListener(onSystemChange)
  }
  mql = null
  onSystemChange = null
}

/** 首页 / 顶栏各调一次也安全：init 幂等，重复调用只是重复挂同一个监听前的清理 */
export function useTheme() {
  onMounted(() => {
    disposeTheme()
    initTheme()
  })
  onBeforeUnmount(disposeTheme)
  return { preference, resolved, setPreference }
}
