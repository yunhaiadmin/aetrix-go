// 转场与滚动手感契约回归（2026-12-29 App 质感线 1）：
// 1) router/index.ts：导航方向（history.state.position → forward/back/none）+
//    列表滚动记忆（Map<fullPath, scrollY>，上限 60 条 FIFO）+ scrollBehavior
//    （hash 平滑 / popstate savedPosition 等转场落定后恢复 / back 用记忆兜底 /
//    Push 显式置顶）；
// 2) App.vue：Transition 仍在 KeepAlive 外层（既有教训）、离场 0.12s + 入场 0.2s、
//    前进 +8px / 后退 -8px 水平位移（只动 translate/opacity）、/play 只淡入不位移、
//    账号区 0.3s blur 离场不拉长、prefers-reduced-motion 降级保留；
// 3) StreamBottomNav.vue：模块级 lastActiveIndex 的跨页重挂滑块 FLIP；
// 4) 避坑守卫：不加全站左边缘右滑返回；不改既有测试锁定的 App.vue 符号。
// 运行：cd user_frontend && node tests/routeScrollMemory.test.mjs
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')
/** 去注释后的代码：契约断言只认实际代码，不被注释里的说明字样误触发 */
const stripComments = (src) =>
  src.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 1) router/index.ts ---------- */
const routerRaw = read('src/router/index.ts')
const router = stripComments(routerRaw)

check(
  'router 维护模块级滚动记忆 Map<string, number> 且上限 60 条 FIFO',
  /const scrollMemory\s*=\s*new Map<string,\s*number>\(\)/.test(router) &&
    /const SCROLL_MEMORY_MAX\s*=\s*60\b/.test(router) &&
    /scrollMemory\.size\s*>\s*SCROLL_MEMORY_MAX/.test(router) &&
    /scrollMemory\.delete\(oldest\)/.test(router),
)

check(
  'router 暴露响应方向 useNavDirection（forward / back / none）',
  /export type NavDirection\s*=\s*'forward'\s*\|\s*'back'\s*\|\s*'none'/.test(router) &&
    /export function useNavDirection\(\)/.test(router) &&
    /return readonly\(navDirection\)/.test(router),
)

check(
  '方向判定读 history.state.position 并监听 popstate 比较前后位置',
  /window\.history\.state as \{ position\?: number \}/.test(router) &&
    /addEventListener\('popstate'/.test(router) &&
    /target < lastHistoryPosition\s*\?\s*'back'\s*:\s*'forward'/.test(router) &&
    /navDirection\.value = 'forward'/.test(router) &&
    /navDirection\.value = 'none'/.test(router),
)

check(
  'beforeEach 离场记 from.fullPath -> window.scrollY',
  /rememberScroll\(from\.fullPath,\s*window\.scrollY\)/.test(router) &&
    /if \(from\.matched\.length > 0\)/.test(router),
)

check(
  'afterEach 成功后更新 lastHistoryPosition',
  /const pos = readHistoryPosition\(\)/.test(router) && /lastHistoryPosition = pos/.test(router),
)

/* scrollBehavior 主体：取出函数体 */
const sbStart = router.indexOf('scrollBehavior(to, from, savedPosition)')
const sbEnd = router.indexOf('\n  },', sbStart)
const sb = router.slice(sbStart, sbEnd)
check(
  'scrollBehavior：to.hash 维持锚点平滑滚动（跨页 hash 等待转场落定）',
  /if \(to\.hash\)/.test(sb) &&
    /el: to\.hash/.test(sb) &&
    /'auto' as const\) : \('smooth' as const\)/.test(sb) &&
    /if \(to\.hash\) \{[\s\S]{0,220}return waitMs\(gap\)\.then/.test(sb),
)
check(
  'scrollBehavior：savedPosition 等转场空档（异步 wait）后恢复',
  /if \(savedPosition\)/.test(sb) && /return waitMs\(gap\)\.then\(\(\) =>/.test(sb),
)
check(
  'scrollBehavior：back 且 Map 有记录时同样等落定后恢复',
  /navDirection\.value === 'back'/.test(sb) &&
    /scrollMemory\.get\(to\.fullPath\)/.test(sb) &&
    /if \(remembered !== undefined\) return restore\(remembered\)/.test(sb),
)
check(
  'scrollBehavior：其余 Push 显式置顶 { left: 0, top: 0 }（同样等离场落定）',
  /const restore = \(top: number, left = 0\) => waitMs\(gap\)\.then\(\(\) => \(\{ left, top \}\)\)/.test(sb) &&
    /return restore\(0\)/.test(sb),
)
check(
  '滚动恢复等待时长与 App.vue 离场时长同步（120ms / 账号区 300ms + 缓冲）',
  /const PAGE_LEAVE_MS = 120\b/.test(router) &&
    /const ACCOUNT_LEAVE_MS = 300\b/.test(router) &&
    /isAccountAreaPath\(to\.path\) \? ACCOUNT_LEAVE_MS : PAGE_LEAVE_MS/.test(sb),
)
check('scrollBehavior 不再对 Push 返回 undefined（放行滚动）', !/return undefined/.test(sb))
check(
  'scrollBehavior：同 path 仅 query 变化（无 hash）直接 return false 保持滚动（且在 hash 分支之前）',
  /if \(from\.path === to\.path && !to\.hash\) return false/.test(sb) &&
    sb.indexOf('from.path === to.path && !to.hash') > -1 &&
    sb.indexOf('from.path === to.path && !to.hash') < sb.indexOf('if (to.hash)'),
)

check(
  'WalletView 不进保活名单的现有注释与口径保持不动',
  /不进保活名单/.test(routerRaw) && routerRaw.includes('/wallet') && routerRaw.includes("name: 'wallet'"),
)

/* ---------- 2) App.vue ---------- */
const app = stripComments(read('src/App.vue'))
const appStyle = app.slice(app.indexOf('<style scoped>'))

const transitionAt = app.indexOf('<Transition name="page" mode="out-in">')
const keepAliveAt = app.indexOf('<KeepAlive :include="KEEP_ALIVE_VIEWS" :max="12">')
check('模板：<Transition name="page" mode="out-in"> 仍在 <KeepAlive> 外层（顺序不可反）', transitionAt > -1 && keepAliveAt > transitionAt)

check(
  'App.vue 引入 useNavDirection 并把方向挂到 .app-shell data-nav-dir（/play 为 fade）',
  /import \{ useNavDirection \} from '@\/router'/.test(app) &&
    /:data-nav-dir="isPlayRoute \? 'fade' : navDirection"/.test(app) &&
    /const isPlayRoute = computed\(\(\) => route\.name === 'web-player'\)/.test(app),
)

check(
  '入场保持 0.2s（--ax-dur-base）且只动 opacity + translate',
  /\.page-enter-active\s*\{[^}]*opacity var\(--ax-dur-base\) var\(--ax-ease-standard\)[^}]*translate var\(--ax-dur-base\) var\(--ax-ease-standard\)/.test(appStyle) &&
    /\.page-enter-from\s*\{[^}]*opacity:\s*0;[^}]*translate:\s*0 6px;/.test(appStyle),
)

check(
  '离场压到 0.12s（不再用 --ax-dur-base 0.2s 离场）',
  /\.page-leave-active\s*\{\s*transition:\s*opacity 0\.12s var\(--ax-ease-standard\);/.test(appStyle) &&
    !/\.page-leave-active\s*\{[^}]*--ax-dur-base/.test(appStyle),
)

check(
  '方向位移：forward +8px 0 / back -8px 0，/play fade 无位移（只动独立 translate 属性）',
  /\.app-shell\[data-nav-dir='forward'\] \.page-enter-from\s*\{\s*translate:\s*8px 0;/.test(appStyle) &&
    /\.app-shell\[data-nav-dir='back'\] \.page-enter-from\s*\{\s*translate:\s*-8px 0;/.test(appStyle) &&
    /\.app-shell\[data-nav-dir='fade'\] \.page-enter-from\s*\{\s*translate:\s*none;/.test(appStyle) &&
    !/data-nav-dir[^\n]*transform:/.test(appStyle),
)

check(
  '账号区 blur 离场保持 0.3s + blur(8px) 不拉长',
  /\.app-shell\[data-area='account'\] \.page-leave-active\s*\{[^}]*opacity 0\.3s[^}]*filter 0\.3s/.test(appStyle) &&
    /\.app-shell\[data-area='account'\] \.page-leave-to\s*\{[^}]*filter: blur\(8px\);/.test(appStyle),
)

check(
  '入场规则未带 filter: blur（防重影）',
  !/\.page-enter-(active|from)[^}]*filter:\s*blur/.test(appStyle),
)

check(
  '转场期间关闭滚动锚定（overflow-anchor: none，防 push 置顶后被拽回）',
  /\.page-enter-active\s*\{[^}]*overflow-anchor:\s*none;/.test(appStyle),
)
check(
  '.app-shell 用 overflow-x: clip 截掉前进转场 +8px 横向溢出（不建滚动容器、不破坏 sticky）',
  /\.app-shell\s*\{[^}]*overflow-x:\s*clip;/.test(appStyle) &&
    !/\.app-shell\s*\{[^}]*overflow-x:\s*(?:auto|scroll|hidden);/.test(appStyle),
)

check(
  'prefers-reduced-motion 降级保留（关过渡 + 去位移）',
  /@media \(prefers-reduced-motion: reduce\)\s*\{[\s\S]*?\.page-enter-active,[\s\S]*?\.page-leave-active[\s\S]*?transition:\s*none;/.test(appStyle) &&
    /@media \(prefers-reduced-motion: reduce\)\s*\{[\s\S]*?\.app-shell\[data-nav-dir\] \.page-enter-from\s*\{\s*translate:\s*none;/.test(appStyle),
)

check(
  '既有测试锁定符号未动：embyAccessEpoch / viewCacheKey / <AxTopBar / isAccountArea',
  app.includes('embyAccessEpoch') &&
    app.includes('viewCacheKey') &&
    app.includes('<AxTopBar') &&
    app.includes('isAccountArea'),
)

check(
  'KEEP_ALIVE_VIEWS 未扩（不含 WalletView / MediaDetailView）',
  /const KEEP_ALIVE_VIEWS = \[\s*'RootView',\s*'PersonalCenterView',\s*'StreamHomeView',\s*'LibraryBrowseView',\s*'FavoritesView',\s*\]/.test(app),
)

/* ---------- 3) StreamBottomNav.vue ---------- */
const nav = stripComments(read('src/components/stream/StreamBottomNav.vue'))

check(
  '模块级 lastActiveIndex 记录上一次活跃页签（在普通 <script> 块，不是 script setup 的实例作用域）',
  /^let lastActiveIndex: number \| null = null$/m.test(nav) &&
    /<script lang="ts">[\s\S]*let lastActiveIndex: number \| null = null[\s\S]*<\/script>\s*<script setup lang="ts">/.test(nav),
)
check(
  '滑块渲染用 sliderIndex（FLIP 起始位），模板仍落 .sbn-slider',
  /const initialFrom = lastActiveIndex/.test(nav) &&
    /const hasFlipStart = initialFrom !== null && initialFrom !== activeIndex\.value/.test(nav) &&
    /const sliderIndex = ref\(hasFlipStart \? initialFrom : activeIndex\.value\)/.test(nav) &&
    /ref="sliderEl"[\s\S]{0,200}class="sbn-slider"[\s\S]{0,200}:class="\{ 'sbn-slider--instant': sliderInstant \}"[\s\S]{0,120}translateX\(\$\{sliderIndex \* 100\}%\)/.test(nav),
)
check(
  'startSliderFlip：瞬时落旧位（transition:none）→ 强制布局 → 双 rAF 后开过渡切到当前 activeIndex',
  /function startSliderFlip\(\)/.test(nav) &&
    /const sliderInstant = ref\(hasFlipStart\)/.test(nav) &&
    /sliderInstant\.value = true[\s\S]{0,80}sliderIndex\.value = from/.test(nav) &&
    /nextTick\(\(\) => \{[\s\S]{0,120}getBoundingClientRect\(\)[\s\S]{0,160}requestAnimationFrame\(\(\) => \{\s*requestAnimationFrame\(\(\) => \{\s*sliderInstant\.value = false\s*sliderIndex\.value = target\s*\}\)\s*\}\)/.test(nav) &&
    /\.sbn-slider--instant\s*\{\s*transition:\s*none;/.test(nav),
)
check(
  '挂载与 keep-alive 激活都起 FLIP，停用/卸载写回 lastActiveIndex = displayedIndex',
  /onMounted\(\(\) => \{[\s\S]*?startSliderFlip\(\)/.test(nav) &&
    /onActivated\(\(\) => \{[\s\S]*?if \(wasDeactivated\)[\s\S]*?startSliderFlip\(\)/.test(nav) &&
    /onDeactivated\(\(\) => \{[\s\S]*?lastActiveIndex = displayedIndex/.test(nav) &&
    /onBeforeUnmount\(\(\) => \{[\s\S]*?lastActiveIndex = displayedIndex/.test(nav),
)
check(
  '滑块既有背景与五等分规则、0.6s transform 过渡保留',
  /\.sbn-slider\s*\{[^}]*width:\s*calc\(\(100% - 8px\) \/ 5\)/.test(nav) &&
    /\.sbn-slider\s*\{[^}]*background:\s*rgba\(17, 17, 17, 0\.08\)/.test(nav) &&
    /\.sbn-slider\s*\{[^}]*transition:\s*transform 0\.6s var\(--ax-ease-pop\)/.test(nav),
)

/* ---------- 4) 避坑守卫 ---------- */
check(
  '未新增全站左边缘右滑返回（App.vue / router 无触摸手势监听）',
  !/touchstart|touchmove|pointerdown/.test(app) && !/touchstart|touchmove|pointerdown/.test(router),
)

console.log(`\nRESULT: PASS (${passed} 项)`)
