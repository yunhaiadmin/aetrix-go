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
//   5. 旧 v4 底栏已按用户拍板移除、不许复活；AppHeader 顶栏 2026-12-31 起也彻底去掉
//      「客户端 · 我的」文字导航（不再有 .main-nav / .nav-link），回「我的」走头像菜单用户卡。
//   6. AxTopBar 返回链接要有克制的 :active 反馈。
//   7. StreamPosterCard / StreamGuessRow 只补 -webkit-touch-callout: none，
//      严禁出现 :active 缩放/禁选字（user-select: none）。
//   8. 9 个横滑容器（10 条规则）必须补 overscroll-behavior-x: contain。
import assert from 'node:assert/strict'
import { existsSync, readFileSync } from 'node:fs'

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
    /\.sp-card/.test(l) && /\.sg__card/.test(l) && /\.sbn-tab/.test(l)))
check('M9b 顶栏文字导航移除后，全局 a:active 排除名单不再留死类 .main-nav .nav-link',
  !/\.main-nav/.test(mobile))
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

/* ---------- 5. 旧 v4 底栏已移除；AppHeader 文字导航（客户端 · 我的）2026-12-31 彻底移除 ---------- */
const paper = stripCssComments(read('../src/styles/v4-paper.css'))
const appSrc = read('../src/App.vue')
check('P1 旧 v4-tabbar 底栏样式与挂载已随 PanelTabbar 彻底移除',
  !/\.v4-tabbar\b/.test(paper) && !/PanelTabbar\.vue/.test(appSrc) && !/<PanelTabbar/.test(appSrc))
const headerCss = stripCssComments(read('../src/components/AppHeader.vue'))
const headerMobile = headerCss.slice(headerCss.indexOf('@media (max-width: 768px)'))
check('P2 AppHeader 彻底去掉「客户端 · 我的」文字导航（无 .main-nav / .nav-link / primaryNav）',
  !/\.main-nav\b/.test(headerCss) && !/\.nav-link\b/.test(headerCss) && !/primaryNav/.test(headerCss) &&
  !/<nav\b/.test(headerCss.slice(headerCss.indexOf('<template>'), headerCss.indexOf('</template>'))))
check('P2b 导航数据源 navigation.ts 已删除（无残留引用）',
  !existsSync(new URL('../src/config/navigation.ts', import.meta.url)) &&
  !appSrc.includes('config/navigation') && !headerCss.includes('config/navigation'))
check('P3 顶栏只留品牌 + 前往流媒体 + 头像：AppHeader 不再带外观钮 / AxThemeIcon',
  /<AxWatchPill\s*\/>/.test(headerCss) && /class="header-logo"/.test(headerCss) &&
  !/theme-btn/.test(headerCss) && !/AxThemeIcon/.test(headerCss) && !/wide-only|narrow-only/.test(headerCss))
check('P3b 回「我的」入口：头像菜单顶部用户卡直达个人中心 /game/account（可点 + 箭头）',
  /class="dropdown-head dropdown-head--link"[\s\S]*?to="\/game\/account"|to="\/game\/account"[\s\S]*?class="dropdown-head dropdown-head--link"/.test(headerCss) &&
  /dropdown-chevron/.test(headerCss))
// 2026-12-31 用户真机反馈「跟别处不一样」：客户端页顶栏不再另起一枚浮空毛玻璃分段胶囊，
// 底板/毛玻璃/安全区与账户区 AxTopBar 完全同一套 --utb-* 令牌（plain background-color 外层 +
// 内层 .header-frost 只做 backdrop-filter，供 iOS 26 Safari 状态栏取色）。
const headerRoot = headerCss.match(/\.app-header\s*\{([^}]*)\}/)?.[1] || ''
const frostRule = headerCss.match(/\.header-frost\s*\{([^}]*)\}/)?.[1] || ''
check('P4 顶栏底板与 AxTopBar 同源：外层 plain var(--utb-bg)、内层 .header-frost 用 --utb-glass-filter',
  /background-color:\s*var\(--utb-bg\)/.test(headerRoot) &&
  /backdrop-filter:\s*var\(--utb-glass-filter\)/.test(frostRule) &&
  /-webkit-backdrop-filter:\s*var\(--utb-glass-filter\)/.test(frostRule))
check('P4b 外层 .app-header 本体不挂 backdrop-filter（iOS 26 Safari 状态栏取色会被跳过）',
  !/backdrop-filter/.test(headerRoot))
check('P4c 手机端不再有独立毛玻璃分段胶囊（移动块无 backdrop-filter / 不再 is-scrolled 透明切换）',
  !/backdrop-filter/.test(headerMobile) && !/is-scrolled/.test(headerCss))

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
