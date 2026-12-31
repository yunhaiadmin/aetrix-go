// 微动效线 A 契约回归（2026-12-28）：昼夜切换太阳↔月亮形变 + 收藏爆发粒子。
// 运行：cd user_frontend && node --experimental-strip-types --no-warnings tests/microMotionA.test.mjs
// 源码契约检查（与 tests/detailLoadRace.test.mjs 同型）：断言共享图标接入点、
// 收藏爆发只在「未收藏 → 已收藏」成功时触发、动效可被 prefers-reduced-motion 关闭、
// 无 canvas / 动画循环，且 useTheme 缺省 light 口径未被改坏。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (rel) => readFileSync(join(ROOT, rel), 'utf8')
/** 去注释后的代码：契约断言只认实际代码，不被注释里的说明字样误触发 */
const stripComments = (src) => src.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 1) 共享形变图标 AxThemeIcon ---------- */
const icon = stripComments(read('src/components/ax/AxThemeIcon.vue'))
check('太阳/月亮图标用 SVG mask 切出弯月', /<mask\b/.test(icon) && /ati__cut/.test(icon))
check('光线收缩/旋转形变（transform + opacity 过渡）', /ati__rays/.test(icon) && /rotate\(-55deg\) scale\(0\.42\)/.test(icon))
check('圆盘半径由 CSS r 过渡（太阳→月亮弹性放大）', /transition:\s*r\b/.test(icon) && /is-dark \.ati__disc\s*\{\s*r:\s*6\.1px/.test(icon))
check('形变图标支持 prefers-reduced-motion 降级', /prefers-reduced-motion: reduce/.test(icon))

/* ---------- 2) 所有浅深切换入口统一接入 AxThemeIcon ---------- */
// 2026-12-31：AppHeader 顶栏按用户拍板彻底对齐个人中心 AxTopBar，外观钮已随文字导航一起移除，
// 不再属于浅深切换入口。
const toggles = [
  'src/components/panel/DetailTopPill.vue',
  'src/components/stream/StreamTopbar.vue',
  'src/components/ax/AxTopBar.vue',
  'src/components/ax/AxAccountLayout.vue',
  'src/views/LoginView.vue',
]
for (const f of toggles) {
  const src = stripComments(read(f))
  check(`${f} 接入 AxThemeIcon`, /<AxThemeIcon\b/.test(src) && /AxThemeIcon from/.test(src))
  check(`${f} 不再自带 Sun/Moon 主题图标分支`, !/<Sun\b|<Moon\b/.test(src))
}

/* ---------- 3) 收藏爆发 AxFavBurst ---------- */
const burst = stripComments(read('src/components/ax/AxFavBurst.vue'))
check('爆发粒子 6–8 颗（8 颗配置）', (burst.match(/kind:\s*'(heart|spark)',\s*dx:/g) || []).length === 8)
check('爱心弹跳用 back/spring 曲线关键帧', /fav-heart-pop/.test(burst) && /cubic-bezier\(0\.34,\s*1\.56,\s*0\.64,\s*1\)/.test(burst))
check('粒子只做 transform/opacity 关键帧', /@keyframes fav-p-fly/.test(burst) && /translate\(var\(--fav-dx\), var\(--fav-dy\)\)/.test(burst))
check('粒子动画结束即卸载（720ms 清理定时器 + 卸载清理）', /setTimeout/.test(burst) && /onBeforeUnmount/.test(burst) && /clearTimeout\(clearTimer\)/.test(burst))
check('无 canvas / rAF 循环 / setInterval', !/<canvas|requestAnimationFrame|setInterval/.test(burst))
check('减少动态效果时关闭弹跳与粒子', /prefers-reduced-motion: reduce/.test(burst) && /\.fav-fx__burst\s*\{\s*display:\s*none/.test(burst))

/* ---------- 4) 收藏入口：只在未收藏→已收藏成功时触发 ---------- */
const detail = stripComments(read('src/views/panel/MediaDetailView.vue'))
const toggleStart = detail.indexOf('async function toggleFavorite()')
const toggleEnd = detail.indexOf('const followVisible', toggleStart)
const toggleBody = detail.slice(toggleStart, toggleEnd)
check('toggleFavorite 在接口成功且 next===true 时才递增爆发计数', /if \(next\) favBurstTick\.value \+= 1/.test(toggleBody))
check('递增发生在 setFavorite await 之后', toggleBody.indexOf('await embyProtocol.setFavorite') < toggleBody.indexOf('favBurstTick.value += 1'))
check('详情页收藏钮使用 AxFavBurst', /<AxFavBurst\b/.test(detail) && /:burst="favBurstTick"/.test(detail))

/* ---------- 5) useTheme 缺省 light 与降级口径未被破坏 ---------- */
const theme = stripComments(read('src/composables/useTheme.ts'))
check('缺省主题仍为 light', /return stored === 'light'.*: 'light'/.test(theme) && /preference = ref<ThemePreference>\('light'\)/.test(theme))
check('View Transition 仍以 startViewTransition 可用且非 reduced-motion 为前提', /typeof doc\.startViewTransition !== 'function'/.test(theme) && /prefersReducedMotion\(\)/.test(theme))
check('不支持 View Transition 时挂短暂的 theme-fade 降级类', /function playThemeFade/.test(theme) && /classList\.add\('theme-fade'\)/.test(theme) && /classList\.remove\('theme-fade'\)/.test(theme))

console.log(`\nRESULT: PASS (${passed} 项)`)
