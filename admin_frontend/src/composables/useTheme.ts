import { ref, computed, onMounted, onBeforeUnmount } from 'vue'

/**
 * 管理后台外观切换（v2.42.4，与用户端 useTheme 同一套口径）：
 * 三档（跟随系统 / 白日 / 黑暗）持久化在 localStorage('aetrix-theme')，
 * 实际生效只有 dark / light 两档，切换只改 html[data-theme] ——
 * 浅色令牌定义在 aurora.css 的 html[data-theme='light'] 规则里（tokens.css 只是别名层），
 * Element Plus 变量在 element-plus-theme.css 的浅色块里同步分叉。
 *
 * 默认档（2026-12-13 用户评审决策）：浅色为主，深色可选——没存过偏好时
 * 落 alabaster 浅色；显式选过深色 / 跟随系统的照旧。口径与 index.html 的
 * 预套用脚本一致，改这里必须同步改那段。
 */

type ThemePreference = 'system' | 'light' | 'dark'

const STORAGE_KEY = 'aetrix-theme'

// 顶栏 meta theme-color 跟随主题（移动端浏览器工具栏不再固定深色，与用户端同口径）
const metaTheme: HTMLMetaElement | null =
  typeof document !== 'undefined'
    ? document.querySelector('meta[name="theme-color"]')
    : null
// 原生控件（滚动条 / 下拉 / 日期盘）的 color-scheme 与主题同步
const metaScheme: HTMLMetaElement | null =
  typeof document !== 'undefined'
    ? document.querySelector('meta[name="color-scheme"]')
    : null

const preference = ref<ThemePreference>('light')
const systemLight = ref(false)

function readStored(): ThemePreference {
  try {
    const stored = localStorage.getItem(STORAGE_KEY)
    return stored === 'light' || stored === 'dark' || stored === 'system' ? stored : 'light'
  } catch {
    return 'light'
  }
}

function writeStored(value: ThemePreference) {
  try {
    localStorage.setItem(STORAGE_KEY, value)
  } catch {
    /* 存不了就只本次会话生效 */
  }
}

/** 实际生效的主题：三档折叠成两档 */
const resolved = computed(() => {
  if (preference.value === 'system') return systemLight.value ? 'light' : 'dark'
  return preference.value
})

function applyTheme() {
  const html = document.documentElement
  const light = resolved.value === 'light'
  // 深浅两档都写显式属性：:root 是深色令牌，html[data-theme='light'] 是浅色令牌，
  // 写 'dark' 只是让属性与加载屏 / 预套用脚本口径一致（CSS 结果不变）。
  html.setAttribute('data-theme', light ? 'light' : 'dark')
  // 浏览器工具栏跟画布色（ax-admin.css 的 --au-bg：obsidian #06070b / alabaster #f8f7f4）
  metaTheme?.setAttribute('content', light ? '#f8f7f4' : '#06070b')
  metaScheme?.setAttribute('content', light ? 'light' : 'dark')
}

function setPreference(value: ThemePreference) {
  preference.value = value
  writeStored(value)
  applyTheme()
}

let mql: MediaQueryList | null = null
let onSystemChange: ((e: MediaQueryListEvent) => void) | null = null

function initTheme() {
  preference.value = readStored()
  if (typeof window === 'undefined' || !window.matchMedia) {
    applyTheme()
    return
  }
  mql = window.matchMedia('(prefers-color-scheme: light)')
  systemLight.value = mql.matches
  onSystemChange = (e) => {
    systemLight.value = e.matches
    applyTheme()
  }
  if (mql.addEventListener) mql.addEventListener('change', onSystemChange)
  else if (mql.addListener) mql.addListener(onSystemChange)
  applyTheme()
}

function disposeTheme() {
  if (mql && onSystemChange) {
    if (mql.removeEventListener) mql.removeEventListener('change', onSystemChange)
    else if (mql.removeListener) mql.removeListener(onSystemChange)
  }
  mql = null
  onSystemChange = null
}

export function useAdminTheme() {
  onMounted(() => {
    disposeTheme()
    initTheme()
  })
  onBeforeUnmount(disposeTheme)
  return { preference, resolved, setPreference }
}
