// App 质感 · Line 2 触控细节与减弱动效 bug 修复契约（2026-12-29）
// 运行：cd user_frontend && node --experimental-strip-types --no-warnings tests/appfeelTouchDetails.test.mjs
//
// 钉死这批修复，防止回退：
//   1. mobile.css @media (prefers-reduced-motion: reduce) 不许再清空 transform
//      （全站 33 处 translateX(-50%) 居中浮层会被拽偏，底栏滑块停在第一位）。
//   2. mobile.css 不许再把 -webkit-tap-highlight-color 覆写成半透明品牌高亮。
//   3. 全局 a:active / button:active 必须排除禁缩放海报卡（2026-12-04 口径：
//      按压无缩放无亮度变化）与自带独立 scale 按压反馈的底栏页签，防双重缩小。
//   4. 不许再给 input/select/textarea:focus 挂 scale(0.99) 晃动。
//   5. v4-tabbar 页签要有柔和按压态（ax 按压令牌），指示点要有淡入/缩放过渡。
//   6. AxTopBar 返回链接要有克制的 :active 反馈。
//   7. StreamPosterCard / StreamGuessRow 只补 -webkit-touch-callout: none，
//      严禁出现 :active 缩放/禁选字（user-select: none）。
//   8. 9 个横滑容器（10 条规则）必须补 overscroll-behavior-x: contain。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const read = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')
/** 去掉 CSS 注释，避免注释里的示例文本误击断言 */
const stripCssComments = (s) => s.replace(/\/\*[\s\S]*?\*\//g, '')
/** 取一条简单类选择器规则的声明体（返回全部匹配的 body） */
function ruleBodies(css, selectorRe) {
  const out = []
  const re = new RegExp(`(?:^|[}\\s])${selectorRe}\\s*\\{([^}]*)\\}`, 'g')
  let m
  while ((m = re.exec(css))) out.push(m[1])
  return out
}

/* ---------- 1~4. mobile.css 四处真 bug ---------- */
const mobileRaw = read('../src/styles/mobile.css')
const mobile = stripCssComments(mobileRaw)

const reducedBlock = mobile.match(/@media\s*\(prefers-reduced-motion:\s*reduce\)\s*\{([\s\S]*?)\n\}/)
check('M1 mobile.css 保留 prefers-reduced-motion: reduce 块（压时长）', !!reducedBlock)
check('M2 reduced-motion 块保留 0.01ms 压时长兜底',
  /animation-duration:\s*0\.01ms\s*!important/.test(reducedBlock[1]) &&
  /transition-duration:\s*0\.01ms\s*!important/.test(reducedBlock[1]))
check('M3 reduced-motion 块不再有 transform: none !important（居中浮层不再被拽偏）',
  !/transform\s*:\s*none\s*!important/.test(reducedBlock[1]))
check('M4 mobile.css 全文件不再有 transform: none !important', !/transform\s*:\s*none\s*!important/.test(mobile))

check('M5 mobile.css 不再覆写 -webkit-tap-highlight-color（统一由 index/aurora 设透明）',
  !/tap-highlight-color/.test(mobile))
check('M6 mobile.css 不再设置 --au-primary-mid 半透明高亮', !/--au-primary-mid/.test(mobile))

check('M7 不再给输入框聚焦挂 scale(0.99) 晃动', !/scale\(\s*0\.99\s*\)/.test(mobile))
check('M8 不再有 input/select/textarea:focus 规则',
  !/(?:input|select|textarea):focus\s*[,{]/.test(mobile))

const aActiveLines = mobile.split('\n').filter((l) => /(^|[\s,])a:active/.test(l))
check('M9 所有全局 a:active 规则都收窄为排除禁缩放卡片与底栏页签',
  aActiveLines.length >= 3 && aActiveLines.every((l) =>
    /:not\(:where\((?:[^)]*)\)\)/.test(l) &&
    /\.sp-card/.test(l) && /\.sg__card/.test(l) && /\.sbn-tab/.test(l) && /\.v4-tabbar a/.test(l)))
check('M10 排除名单还覆盖其余禁缩放海报卡（.sl-ccard / .md-cast__person / .fv-link）',
  aActiveLines.every((l) => /\.sl-ccard/.test(l) && /\.md-cast__person/.test(l) && /\.fv-link/.test(l)))
const btnActiveLines = mobile.split('\n').filter((l) => /(^|[\s,])button:active/.test(l) && !/:disabled/.test(l))
check('M11 全局 button:active 排除自带独立 scale 的 .sbn-search-btn / .ls-move / .ax-hold',
  btnActiveLines.length >= 2 && btnActiveLines.every((l) =>
    /:not\(:where\([^)]*\.sbn-search-btn[^)]*\)\)/.test(l) &&
    /\.ls-move/.test(l) && /\.ax-hold/.test(l)))
check('M12 按压规则改用 ax 按压令牌（不再沿用 neo 缩放令牌）',
  /scale\(var\(--ax-press-scale\)\)/.test(mobile) &&
  /var\(--ax-press-dur\)/.test(mobile) &&
  /var\(--ax-ease-spring\)/.test(mobile) &&
  !/--neo-scale-press/.test(mobile))

/* ---------- 5. v4-paper.css：底栏页签按压态 + 指示点过渡 ---------- */
const paper = stripCssComments(read('../src/styles/v4-paper.css'))
const tabLink = ruleBodies(paper, '\\.v4-tabbar a').find((b) => /flex:\s*1/.test(b)) || ''
const tabActive = ruleBodies(paper, '\\.v4-tabbar a:active').join('\n')
const tabDotBase = ruleBodies(paper, '\\.v4-tabbar a::after').join('\n')
const tabDotOn = ruleBodies(paper, '\\.v4-tabbar a\\.on::after').join('\n')
check('P1 .v4-tabbar a 有柔和按压过渡（ax 按压令牌）',
  /transition:\s*scale\s+var\(--ax-press-dur\)\s+var\(--ax-ease-spring\)/.test(tabLink))
check('P2 .v4-tabbar a:active 用独立 scale 属性 + --ax-press-scale',
  /scale:\s*var\(--ax-press-scale\)/.test(tabActive) && !/transform\s*:/.test(tabActive))
check('P3 .v4-tabbar a::after 指示点有淡入/缩放过渡（ax 令牌）',
  /opacity:\s*0\b/.test(tabDotBase) && /transform:\s*scale\(/.test(tabDotBase) &&
  /transition:[\s\S]*opacity\s+var\(--ax-press-dur\)/.test(tabDotBase) &&
  /transition:[\s\S]*transform\s+var\(--ax-press-dur\)\s+var\(--ax-ease-spring\)/.test(tabDotBase))
check('P4 .v4-tabbar a.on::after 激活态完全淡入放大',
  /opacity:\s*1\b/.test(tabDotOn) && /transform:\s*scale\(1\)/.test(tabDotOn))

/* ---------- 6. AxTopBar 返回链接按压反馈 ---------- */
const topbar = stripCssComments(read('../src/components/ax/AxTopBar.vue'))
const backActive = topbar.match(/\.ax-topbar--sub\s+\.ax-topbar__back:active\s*\{([^}]*)\}/)
check('T1 AxTopBar 返回链接 .ax-topbar__back 有克制的 :active 按压反馈',
  !!backActive && /scale\(var\(--ax-press-scale\)\)/.test(backActive[1]) &&
  /opacity:\s*0?\.\d+/.test(backActive[1]))
check('T2 返回链接带过渡与左侧原点（ax 按压令牌）',
  /\.ax-topbar--sub\s+\.ax-topbar__back\s*\{[^}]*transition:[^}]*var\(--ax-press-dur\)\s+var\(--ax-ease-spring\)/.test(topbar) &&
  /transform-origin:\s*left center/.test(topbar))

/* ---------- 7. 海报卡：只补 -webkit-touch-callout，不加缩放/禁选字 ---------- */
const posterCard = stripCssComments(read('../src/components/stream/StreamPosterCard.vue'))
const guessRow = stripCssComments(read('../src/components/stream/StreamGuessRow.vue'))
check('S1 StreamPosterCard .sp-card 补了 -webkit-touch-callout: none',
  ruleBodies(posterCard, '\\.sp-card')[0]?.includes('-webkit-touch-callout: none'))
check('S2 StreamGuessRow .sg__card 补了 -webkit-touch-callout: none',
  ruleBodies(guessRow, '\\.sg__card')[0]?.includes('-webkit-touch-callout: none'))
check('S3 两张海报卡都没有 :active 缩放规则（2026-12-04 口径）',
  !/\.sp-card[^{,]*:active/.test(posterCard) &&
  !/\.sg__card[^{,]*:active/.test(guessRow))
check('S4 两个组件都没有 user-select: none（保留选字）',
  !/user-select\s*:\s*none/.test(posterCard) &&
  !/user-select\s*:\s*none/.test(guessRow))

/* ---------- 8. 横滑容器 overscroll-behavior-x: contain ---------- */
const scrollers = [
  ['StreamHomeView.vue', '../src/views/panel/StreamHomeView.vue', '.sl-continue__track'],
  ['ChaseCalendarView.vue（横滑行）', '../src/views/panel/ChaseCalendarView.vue', '.cal-hscroll'],
  ['ChaseCalendarView.vue（一周影历页签）', '../src/views/panel/ChaseCalendarView.vue', '.cal-tabs'],
  ['MediaDetailView.vue（演职人员）', '../src/views/panel/MediaDetailView.vue', '.md-cast__track'],
  ['SeriesEpisodeList.vue（集数条）', '../src/components/panel/SeriesEpisodeList.vue', '.ep-strip__nums'],
  ['RequestFeedbackView.vue（状态筛选条）', '../src/views/game/RequestFeedbackView.vue', '.rf-statchips'],
  ['SubscriptionPlansView.vue（线路分段）', '../src/views/game/SubscriptionPlansView.vue', '.sub-seg'],
  ['TeamView.vue（成员表格）', '../src/views/game/TeamView.vue', '.tm-table-wrap'],
  ['ActiveSessionsPanel.vue（筛选胶囊）', '../src/components/profile/ActiveSessionsPanel.vue', '.as-filters'],
  ['StreamGuessRow.vue（猜你想看）', '../src/components/stream/StreamGuessRow.vue', '.sg__row'],
]
scrollers.forEach(([name, path, sel], i) => {
  const css = stripCssComments(read(path))
  const bodies = ruleBodies(css, sel.replace(/^\./, '\\.'))
  check(`O${i + 1} ${name} ${sel} 补了 overscroll-behavior-x: contain`,
    bodies.length > 0 && bodies.some((b) => /overscroll-behavior-x:\s*contain/.test(b)))
})

/* ---------- 9. StreamTopbar：触屏横屏隐藏「/」快捷键角标 ---------- */
const streamTopbar = stripCssComments(read('../src/components/stream/StreamTopbar.vue'))
const kbdTouch = streamTopbar.match(/@media\s*\(hover:\s*none\)\s*and\s*\(pointer:\s*coarse\)\s*\{([\s\S]*?)\n\}/)
check('K1 StreamTopbar (hover: none) and (pointer: coarse) 下 .st-tool__kbd display: none（触摸横屏不显 / 角标）',
  !!kbdTouch && /\.st-tool__kbd\s*\{[^}]*display:\s*none/.test(kbdTouch[1]) &&
    ruleBodies(streamTopbar, '\\.st-tool__kbd').some((b) => /display:\s*inline-flex/.test(b)))

console.log(`\nALL PASS (${passed} checks)`)
