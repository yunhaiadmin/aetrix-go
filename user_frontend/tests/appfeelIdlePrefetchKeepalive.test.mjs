// App 质感 · 线 A 契约回归（2026-12-29）：
//   ① 路由空闲预取改 setTimeout 为主（修 iPhone / iOS Safari 无 requestIdleCallback
//      导致从不预取的坑），requestIdleCallback 仅作可选加速；已登录 + 有片库访问权 +
//      非 saveData + 非 2g/3g/slow-2g 才跑；六个视图只走运行时 import()，失败静默；
//   ④ StreamHero：KeepAlive 停用停轮播 interval（onActivated / onDeactivated）、
//      visibilitychange 页面隐藏停表、当前张 load / 激活 1s 后用 new Image() 静默
//      预取下一张 backdrop（首页按 1600px 档构造）；StreamBottomNav：停用摘 scroll
//      监听、激活重挂，保留 FLIP；⑤（底栏去毛玻璃）用户拍板撤回——苹果风玻璃原样保留。
// 运行：cd user_frontend && node --experimental-strip-types --no-warnings tests/appfeelIdlePrefetchKeepalive.test.mjs
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const read = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')
/** 去注释后的代码：契约断言只认实际代码，不被注释里的说明字样误触发 */
const stripComments = (src) =>
  src.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')

/* ---------- 1) router/index.ts：① 路由空闲预取 ---------- */
const routerRaw = read('../src/router/index.ts')
const router = stripComments(routerRaw)

check(
  '不再只有 typeof requestIdleCallback !== undefined 的旧入口（iOS Safari 永不触发）',
  !/if\s*\(\s*typeof\s+requestIdleCallback\s*!==\s*'undefined'\s*\)\s*\{\s*requestIdleCallback\(/.test(router),
)

const delayMatch = router.match(/const IDLE_PREFETCH_DELAY_MS\s*=\s*(\d+)/)
check(
  'setTimeout 为主：延时常量落在 1500–2500ms（首屏画完后 1.5–2.5s）',
  !!delayMatch && Number(delayMatch[1]) >= 1500 && Number(delayMatch[1]) <= 2500,
)

check(
  'scheduleIdlePrefetch 用 window.setTimeout 排期并调 runIdlePrefetch',
  /function scheduleIdlePrefetch\(\)/.test(router) &&
    /idlePrefetchTimer\s*=\s*window\.setTimeout\(\(\)\s*=>\s*\{[\s\S]{0,120}runIdlePrefetch\(\)/.test(router),
)

check(
  'requestIdleCallback 仅作可选加速（typeof ric === function 才挂，同样只走 runIdlePrefetch）',
  /typeof ric === 'function'/.test(router) &&
    /ric\(\(\) => \{[\s\S]{0,260}runIdlePrefetch\(\)/.test(router),
)

check(
  '首次路由就绪后才排期（router.isReady().then）',
  /router\.isReady\(\)\.then\(\(\) => \{\s*scheduleIdlePrefetch\(\)/.test(router),
)

const PREFETCH_VIEWS = [
  ['panel', 'MediaDetailView'],
  ['panel', 'LibraryBrowseView'],
  ['panel', 'SearchView'],
  ['panel', 'ChaseCalendarView'],
  ['panel', 'FavoritesView'],
  ['game', 'PersonalCenterView'],
]
check(
  '六张视图全在预热名单，且全部是运行时 import()（动态分包）',
  PREFETCH_VIEWS.every(([dir, name]) =>
    new RegExp(`\\(\\)\\s*=>\\s*import\\('@\\/views\\/${dir}\\/${name}\\.vue'\\)`).test(router),
  ),
)
check(
  '六个视图没有任何静态 import（首屏预算零增长）',
  PREFETCH_VIEWS.every(([, name]) => !new RegExp(`^import\\s+[^\\n]*${name}`, 'm').test(router)),
)

check(
  '条件：已登录（isLoggedIn 或 access_token）+ 片库访问权（getEmbyAccessState() === granted）',
  /useUserStore\(\)\.isLoggedIn\s*\|\|\s*!!localStorage\.getItem\('access_token'\)/.test(router) &&
    /import \{ getEmbyAccessState \} from '@\/api\/emby'/.test(router) &&
    /access === 'denied'/.test(router) &&
    /access !== 'granted'/.test(router),
)

check(
  '条件：!saveData 且排除 slow-2g / 2g / 3g',
  /conn\.saveData/.test(router) &&
    /\['slow-2g', '2g', '3g'\]/.test(router) &&
    /IDLE_PREFETCH_SLOW_NETS\.includes\(conn\.effectiveType\)/.test(router),
)

check(
  '六个 import 的失败静默（load().catch(() => {})）',
  /void load\(\)\.catch\(\(\) => \{\}\)/.test(router),
)

check(
  '访问态 unknown 时有限次重试，不会无限轮询',
  /IDLE_PREFETCH_MAX_RETRIES = 3/.test(router) &&
    /idlePrefetchRetries < IDLE_PREFETCH_MAX_RETRIES/.test(router),
)

check(
  '未登录不占闩锁：后续路由落定（afterEach）可补排一次',
  /if \(!loggedIn\) return/.test(router) &&
    /router\.afterEach\(\(_to, _from, failure\) => \{\s*if \(!failure\) scheduleIdlePrefetch\(\)/.test(router),
)

/* ---------- 2) StreamHero.vue：④ 保活停表 + visibilitychange + 预取下一张 backdrop ---------- */
const heroRaw = read('../src/components/stream/StreamHero.vue')
const hero = stripComments(heroRaw)
const heroScript = hero.slice(0, hero.indexOf('</script>'))

check(
  'StreamHero 引入并接线 onActivated / onDeactivated',
  /import \{[^}]*onActivated[^}]*onDeactivated[^}]*\} from 'vue'/.test(heroScript) &&
    /onActivated\(\(\) => \{/.test(heroScript) &&
    /onDeactivated\(\(\) => \{/.test(heroScript),
)

check(
  'onDeactivated 停表（stopTimer → clearInterval），onActivated 重新起表（restart）',
  /onDeactivated\(\(\) => \{[^}]*stopTimer\(\)/.test(heroScript) &&
    /onActivated\(\(\) => \{[^}]*restart\(\)/.test(heroScript) &&
    /function stopTimer\(\)\s*\{\s*window\.clearInterval\(timer\)/.test(heroScript),
)

check(
  'restart 在非激活 / 页面隐藏 / 单张时不建 interval，6s 轮播间隔保留',
  /!heroActive \|\| !pageVisible \|\| props\.items\.length <= 1/.test(heroScript) &&
    /window\.setInterval\([\s\S]{0,140}6000\)/.test(heroScript),
)

check(
  'visibilitychange：挂载 add、卸载 remove，handler 按 document.hidden 停 / 续',
  /document\.addEventListener\('visibilitychange', onVisibilityChange\)/.test(heroScript) &&
    /document\.removeEventListener\('visibilitychange', onVisibilityChange\)/.test(heroScript) &&
    /function onVisibilityChange\(\)\s*\{[^}]*document\.hidden/.test(heroScript) &&
    /if \(pageVisible\) restart\(\)\s*else stopTimer\(\)/.test(heroScript),
)

check(
  '预取下一张用 new Image()，取 (index + 1) % n 的 backdrop，静默加载',
  /new Image\(\)/.test(heroScript) &&
    /props\.items\[\(index\.value \+ 1\) % n\]/.test(heroScript) &&
    /const src = next\?\.backdrop/.test(heroScript),
)

check(
  '当前张 img @load 触发预取，激活 / 挂载 1s 后也触发',
  /<img[\s\S]{0,400}@load="prefetchNextBackdrop"/.test(heroRaw) &&
    /scheduleNextPrefetch\(1000\)/.test(heroScript) &&
    /function scheduleNextPrefetch\(delay = 1000\)/.test(heroScript),
)

check(
  '停用 / 卸载清掉预取延时定时器（clearTimeout）',
  /function clearPrefetchTimer\(\)\s*\{[\s\S]{0,100}window\.clearTimeout\(prefetchTimer\)/.test(heroScript) &&
    /onDeactivated\(\(\) => \{[^}]*clearPrefetchTimer\(\)/.test(heroScript) &&
    /onBeforeUnmount\(\(\) => \{[^}]*clearPrefetchTimer\(\)/.test(heroScript),
)

/* ---------- 3) StreamBottomNav.vue：④ 停用摘 scroll 监听 + ⑤ 撤回（保留苹果玻璃） ---------- */
const navRaw = read('../src/components/stream/StreamBottomNav.vue')
const nav = stripComments(navRaw)

check(
  'StreamBottomNav 幂等 bindScroll / unbindScroll（成对 add / removeEventListener scroll）',
  /function bindScroll\(\)\s*\{[\s\S]{0,180}window\.addEventListener\('scroll', onScroll, \{ passive: true \}\)/.test(nav) &&
    /function unbindScroll\(\)\s*\{[\s\S]{0,140}window\.removeEventListener\('scroll', onScroll\)/.test(nav),
)

check(
  'onMounted 与 onActivated 挂 scroll 监听，onDeactivated 与 onBeforeUnmount 摘监听',
  /onMounted\(\(\) => \{\s*bindScroll\(\)/.test(nav) &&
    /onActivated\(\(\) => \{[\s\S]{0,140}bindScroll\(\)/.test(nav) &&
    /onDeactivated\(\(\) => \{[\s\S]{0,180}unbindScroll\(\)/.test(nav) &&
    /onBeforeUnmount\(\(\) => \{\s*unbindScroll\(\)/.test(nav),
)

check(
  '既有 FLIP 逻辑保留（wasDeactivated / startSliderFlip / lastActiveIndex = displayedIndex）',
  /if \(wasDeactivated\)[\s\S]{0,90}wasDeactivated = false[\s\S]{0,70}startSliderFlip\(\)/.test(nav) &&
    /lastActiveIndex = displayedIndex/.test(nav),
)

check(
  '⑤ 已撤回：底栏常驻毛玻璃原样保留（浅色白胶囊 backdrop-filter blur(24px) saturate(160%)）',
  /backdrop-filter:\s*blur\(24px\)\s*saturate\(160%\)/.test(nav) &&
    /-webkit-backdrop-filter:\s*blur\(24px\)\s*saturate\(160%\)/.test(nav) &&
    /background:\s*rgba\(255, 255, 255, 0\.97\)/.test(nav),
)

check(
  '⑤ 已撤回：深色态玻璃渐变与顶缘高光保留（未被改成实色底）',
  /linear-gradient\(180deg, rgba\(52, 54, 60, 0\.72\), rgba\(18, 19, 24, 0\.88\)\)/.test(nav) &&
    /inset 0 1px 0 rgba\(255, 255, 255, 0\.25\)/.test(nav),
)

console.log(`\nRESULT: PASS (${passed} 项)`)
