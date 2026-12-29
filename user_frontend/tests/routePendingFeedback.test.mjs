// 弱网导航等待反馈契约回归（2026-12-29 晚「点海报 / 点底栏没反应」排查）：
// 生产只读日志实证真因不是转场锁死/遮罩/JS 异常，而是移动网络卡住期间懒加载
// 路由 chunk 的 import 挂起、界面没有任何等待反馈（点按事件照样进了 click）。
// 本测试锁住补上的等待反馈，不许被后来者删掉：
// 1) utils/routePending：150ms 才 slow、8s 才 stuck；成功/失败/报错收掉；
//    被新导航顶掉的旧导航 afterEach(failure) 不许误清当前导航；重试整页跳目标；
// 2) router/index.ts：在其它 beforeEach 之前装 installRoutePending；
// 3) App.vue：只读消费 useRoutePending，渲染细进度条（pointer-events:none）与
//    慢网重试胶囊（z-index 950，底栏上方 +84px），并且不是骨架屏/转圈屏；
// 4) 既有转场/底栏契约未被动到（routeScrollMemory 符号仍在）。
// 运行：cd user_frontend && node --experimental-strip-types tests/routePendingFeedback.test.mjs
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')
const stripComments = (src) =>
  src.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

/* ---------- 1) 运行时行为：utils/routePending.ts ---------- */
const mod = await import('../src/utils/routePending.ts')
const {
  installRoutePending,
  retryPendingNavigation,
  useRoutePending,
  NAV_PENDING_DELAY_MS,
  NAV_STUCK_DELAY_MS,
} = mod

check('默认阈值：挂起 150ms 出细进度条、8s 出慢网重试胶囊', NAV_PENDING_DELAY_MS === 150 && NAV_STUCK_DELAY_MS === 8000)

function makeFakeRouter() {
  return {
    beforeGuards: [],
    afterGuards: [],
    errorGuards: [],
    beforeEach(fn) {
      this.beforeGuards.push(fn)
    },
    afterEach(fn) {
      this.afterGuards.push(fn)
    },
    onError(fn) {
      this.errorGuards.push(fn)
    },
    begin(to) {
      this.beforeGuards.forEach((f) => f(to, { fullPath: '/' }))
    },
    end(to, failure) {
      this.afterGuards.forEach((f) => f(to, { fullPath: '/' }, failure))
    },
    fail(err, to) {
      this.errorGuards.forEach((f) => f(err, to, { fullPath: '/' }))
    },
  }
}

const fake = makeFakeRouter()
installRoutePending(fake, { pendingDelayMs: 25, stuckDelayMs: 80 })
const pending = useRoutePending()

check('初始：无等待态、目标为空', pending.slow === false && pending.stuck === false && pending.targetFullPath === '')
check('useRoutePending 是只读快照（写不进）', (() => {
  try {
    pending.slow = true
    return pending.slow === false
  } catch {
    return true
  }
})())

/* 1.1 快速导航（<150ms 档）：整个过程中什么都不显示 */
{
  const to = { fullPath: '/library/movies' }
  fake.begin(to)
  check('导航开始立即记下目标 fullPath（重试用）', pending.targetFullPath === '/library/movies')
  check('未到阈值前不显示进度条（不闪）', pending.slow === false && pending.stuck === false)
  await sleep(5)
  fake.end(to)
  check('快速导航落定后清空', pending.slow === false && pending.stuck === false && pending.targetFullPath === '')
}

/* 1.2 慢导航：slow → stuck 逐级升级，落定后收掉 */
{
  const to = { fullPath: '/media/750fe' }
  fake.begin(to)
  await sleep(35)
  check('挂起超过 pendingDelay 显示细进度条、未到 stuckDelayed 不显示重试胶囊', pending.slow === true && pending.stuck === false)
  await sleep(70)
  check('挂起超过 stuckDelay 升级为慢网重试胶囊', pending.slow === true && pending.stuck === true && pending.targetFullPath === '/media/750fe')
  fake.end(to)
  check('导航落定后进度条与慢网胶囊全收', pending.slow === false && pending.stuck === false && pending.targetFullPath === '')
}

/* 1.3 导航失败（chunk 错误走 onError）也收掉提示 */
{
  const to = { fullPath: '/media/bad' }
  fake.begin(to)
  await sleep(35)
  check('失败前已显示进度条', pending.slow === true)
  fake.fail(new Error('Failed to fetch dynamically imported module'), to)
  check('onError 后收掉等待态', pending.slow === false && pending.stuck === false && pending.targetFullPath === '')
  fake.end(to, new Error('x'))
  check('随后 afterEach(failure) 不炸状态', pending.slow === false && pending.stuck === false && pending.targetFullPath === '')
}

/* 1.4 用户连点：新导航顶掉旧导航，旧导航迟到的 afterEach(failure) 不许清掉新导航 */
{
  const a = { fullPath: '/library/calendar' }
  const b = { fullPath: '/library/movies' }
  fake.begin(a)
  fake.begin(b)
  check('新导航接管目标', pending.targetFullPath === '/library/movies')
  fake.end(a, new Error('cancelled'))
  check('被顶掉的旧导航 afterEach(failure) 不清新导航', pending.targetFullPath === '/library/movies')
  await sleep(35)
  check('新导航挂起照样升级显示进度条', pending.slow === true && pending.stuck === false)
  fake.end(b)
  check('新导航落定才收', pending.slow === false && pending.targetFullPath === '')
}

/* 1.5 重试：直达目标路径整页跳转；无目标时不动 */
{
  let assigned = null
  const origWindow = globalThis.window
  globalThis.window = { location: { assign: (u) => { assigned = u } } }
  retryPendingNavigation()
  check('没有挂起目标时重试是空操作', assigned === null)
  const to = { fullPath: '/media/70873?tab=episodes' }
  fake.begin(to)
  await sleep(90)
  check('卡住后出现重试胶囊', pending.stuck === true)
  retryPendingNavigation()
  check('重试整页跳转目标 fullPath（脱离挂起的动态 import）', assigned === '/media/70873?tab=episodes')
  fake.end(to)
  if (origWindow === undefined) delete globalThis.window
  else globalThis.window = origWindow
}

/* 1.6 重复导航（beforeEach 不跑、只有 afterEach）不影响空闲状态 */
{
  fake.end({ fullPath: '/library' }, { type: 16 })
  check('重复导航 afterEach 不动空闲状态', pending.slow === false && pending.stuck === false && pending.targetFullPath === '')
}

/* ---------- 2) 源码契约 ---------- */
const routerRaw = read('src/router/index.ts')
const router = stripComments(routerRaw)
check('router/index.ts 引用了 installRoutePending', /import \{ installRoutePending \} from '@\/utils\/routePending'/.test(routerRaw))
check(
  'installRoutePending(router) 在 createRouter 之后、其它 beforeEach 之前注册',
  router.indexOf('installRoutePending(router)') > router.indexOf('createRouter({') &&
    router.indexOf('installRoutePending(router)') < router.indexOf("router.beforeEach(async (to, from) =>"),
)
check('router 未引入触摸手势监听（既有避坑守卫保持）', !/touchstart|touchmove|pointerdown/.test(router))

const src = read('src/utils/routePending.ts')
check(
  'routePending：暴露 useRoutePending / retryPendingNavigation / installRoutePending',
  /export function useRoutePending\(\)/.test(src) &&
    /export function retryPendingNavigation\(\)/.test(src) &&
    /export function installRoutePending\(router: Router/.test(src),
)
check(
  'routePending：beforeEach 起计时、afterEach/onError 结算，且只认当前 to',
  /router\.beforeEach\(\(to\) => \{\s*begin\(to\)/.test(src) &&
    /router\.afterEach\(\(to\) => \{\s*settle\(to\)/.test(src) &&
    /router\.onError\(\(_err, to\) => \{\s*settle\(to\)/.test(src) &&
    /if \(pendingTo === null \|\| to !== pendingTo\) return/.test(src),
)
check(
  'routePending：重试走 window.location.assign(目标) 整页跳转',
  /window\.location\.assign\(target\)/.test(src),
)

const appRaw = read('src/App.vue')
const app = stripComments(appRaw)
const appStyle = app.slice(app.indexOf('<style scoped>'))
check(
  'App.vue 只读消费 useRoutePending 并在模板挂进度条 + 慢网重试胶囊',
  /import \{ retryPendingNavigation, useRoutePending \} from '@\/utils\/routePending'/.test(app) &&
    /const routePending = useRoutePending\(\)/.test(app) &&
    /v-if="routePending\.slow" class="nav-pending"/.test(app) &&
    /v-if="routePending\.stuck" class="nav-stuck"/.test(app) &&
    /@click="retryPendingNavigation"/.test(app) &&
    /网络较慢，仍在加载/.test(app),
)
check(
  '顶部细进度条 pointer-events:none（绝不拦点击）、fixed + z-index 950',
  /\.nav-pending\s*\{[^}]*position:\s*fixed;[^}]*z-index:\s*950;[^}]*pointer-events:\s*none;/.test(appStyle),
)
check(
  '慢网胶囊在底栏上方（安全区 +84px）且 z-index 950；重试按钮可点',
  /\.nav-stuck\s*\{[^}]*bottom:\s*calc\(env\(safe-area-inset-bottom, 0px\) \+ 84px\);[^}]*z-index:\s*950;/.test(appStyle) &&
    /\.nav-stuck__retry\s*\{/.test(appStyle),
)
check(
  '不是骨架屏/转圈屏：不出现 skeleton / spinner / 呼吸脉冲类',
  !/skeleton|spinner|sl-pulse/i.test(appRaw) && !/class="[^"]*spinner/.test(app),
)
check(
  '进度条关键帧起始帧不设 opacity:0（不属入场淡入、不碰防重影守卫）',
  /@keyframes nav-pending-slide\s*\{\s*from\s*\{\s*transform:\s*translateX\(-110%\);/.test(appStyle) &&
    !/@keyframes nav-pending-slide[\s\S]*?opacity:\s*0/.test(appStyle),
)
check(
  'prefers-reduced-motion 下进度条停动画、重试按钮去过渡',
  /@media \(prefers-reduced-motion: reduce\)\s*\{[\s\S]*?\.nav-pending__bar\s*\{[\s\S]*?animation:\s*none;/.test(appStyle),
)
check(
  '既有 App.vue 转场契约未动：Transition out-in 仍在 KeepAlive 外层 + data-nav-dir + overflow-x: clip',
  app.indexOf('<Transition name="page" mode="out-in">') > -1 &&
    app.indexOf('<KeepAlive :include="KEEP_ALIVE_VIEWS" :max="12">') > app.indexOf('<Transition name="page" mode="out-in">') &&
    /:data-nav-dir="isPlayRoute \? 'fade' : navDirection"/.test(app) &&
    /\.app-shell\s*\{[^}]*overflow-x:\s*clip;/.test(appStyle),
)
check('App.vue 未引入触摸手势监听（既有避坑守卫保持）', !/touchstart|touchmove|pointerdown/.test(app))

console.log(`\n全部通过：${passed} 项`)
