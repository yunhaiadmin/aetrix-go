// 流畅度守卫（2027-01-01）：防布局动画 / 同步布局读取 / 同步图片解码复发。
// 1) 进度填充与开关旋钮只许 transform（scaleX/translateX），不许 transition width/left；
// 2) will-change 不许带 width（不可合成，只占内存）；
// 3) ChaseCalendar 横滑渐隐必须 rAF 合并，不许 scroll 事件里直读 scrollWidth；
// 4) 收藏/人物长网格必须挂 content-visibility；
// 5) 模板 <img> 必须 decoding="async"（注释里的 <img> 不算）。
// 运行：cd user_frontend && node tests/perfSmooth20270101.test.mjs
import assert from 'node:assert'
import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join } from 'node:path'

const SRC = new URL('../src/', import.meta.url).pathname
const read = (p) => readFileSync(join(SRC, p), 'utf8')
let passed = 0
function ok(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* 1) 进度填充 scaleX */
for (const [file, cls] of [
  ['components/panel/PlayStatusBar.vue', 'psb-fill'],
  ['views/game/PersonalCenterView.vue', 'ov-bar__fill'],
]) {
  const s = read(file)
  ok(`${cls} 走 scaleX`, s.includes('scaleX(') && s.includes('transform-origin: left'))
  ok(`${cls} 无 transition width`, !new RegExp(`\\.${cls}[^}]*transition:\\s*width`).test(s))
}

/* 2) 开关旋钮 translateX */
for (const [file, cls] of [
  ['views/game/AccountSettingsView.vue', 'set-switch'],
  ['views/panel/LibrarySettingsView.vue', 'ls-switch'],
  ['components/player/PlayerSettingsSheet.vue', 'wp-switch'],
]) {
  const s = read(file)
  ok(`${cls} 旋钮走 translateX`, new RegExp(`\\.${cls}\\.is-on::after \\{[^}]*transform: translateX\\(`).test(s))
  ok(`${cls} 无 transition left`, !/transition:\s*left/.test(s))
}

/* 3) will-change 不带 width（全仓） */
function walk(dir) {
  return readdirSync(dir).flatMap((n) => {
    const p = join(dir, n)
    return statSync(p).isDirectory() ? walk(p) : [p]
  })
}
const vueFiles = walk(SRC).filter((p) => p.endsWith('.vue'))
const badWillChange = vueFiles.filter((p) => /will-change:[^;]*\bwidth\b/.test(readFileSync(p, 'utf8')))
ok('will-change 无 width', badWillChange.length === 0)

/* 4) ChaseCalendar fade rAF 合并 */
const chase = read('views/panel/ChaseCalendarView.vue')
ok('ChaseCalendar refreshFade 经 rAF', /function refreshFade\(key: TrackKey\) \{\s*if \(fadeRaf\[key\]\) return/.test(chase))
ok('ChaseCalendar 卸载取消 fade rAF', chase.includes('cancelAnimationFrame'))

/* 5) 长网格 content-visibility */
for (const [file, cls] of [
  ['views/panel/FavoritesView.vue', 'fv-card'],
  ['views/panel/PersonView.vue', 'pv-card'],
]) {
  const s = read(file)
  ok(`${cls} 挂 content-visibility`, new RegExp(`\\.${cls} \\{[^}]*content-visibility: auto`).test(s))
  ok(`${cls} 有 contain-intrinsic-size`, s.includes('contain-intrinsic-size: auto 350px') && s.includes('contain-intrinsic-size: auto 225px'))
}

/* 6) 所有模板 img 都有 decoding="async"（剥注释后数） */
const offenders = []
for (const p of vueFiles) {
  const s = readFileSync(p, 'utf8')
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/\/\*[\s\S]*?\*\//g, '')
  for (const m of s.matchAll(/<img\b[^>]*?\/?>/gs)) {
    if (!m[0].includes('decoding="async"')) offenders.push(`${p.split('/src/')[1]}: ${m[0].slice(0, 80)}`)
  }
}
ok(`全部 img decoding=async（违例 ${offenders.length}）`, offenders.length === 0)
if (offenders.length) console.log(offenders.join('\n'))

/* 7) 页面转场合成层提示随转场类挂卸 */
const app = read('App.vue')
ok('page-enter will-change', /\.page-enter-active \{[^}]*will-change: opacity, translate/.test(app))
ok('page-leave will-change', /\.page-leave-active \{[^}]*will-change: opacity/.test(app))

console.log(`\n${passed} passed`)
