// 线 B 契约（2026-12-29 用户全选 6 项流畅度升级 · ②）：
// 1) 长列表内容可见性跳过：五个容器都挂 content-visibility: auto + 贴近真实尺寸的
//    contain-intrinsic-size: auto <N>px（未渲染前的占位估高，渲染一次后由 auto 记住真实高度）；
// 2) 严禁挂在 sticky/fixed 元素上（吸顶后屏外判定失效/表现异常）；
// 3) 搜索页去双份 DOM：按 matchMedia('(max-width: 767px)') 只渲染桌面网格或手机列表其中一份。
// 运行：cd user_frontend && node tests/perfLongListCvDedupDom.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const read = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')
const stripCssComments = (s) => s.replace(/\/\*[\s\S]*?\*\//g, '')
const stripTemplateComments = (s) => s.replace(/<!--[\s\S]*?-->/g, '')

let passed = 0
function ok(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/** 取匹配 selector 的所有规则块体（含 @media 内的同名覆盖规则） */
function ruleBodies(src, selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const re = new RegExp(`(?:^|[}\\s,])${escaped}\\s*\\{([^{}]*)\\}`, 'g')
  const out = []
  for (const m of src.matchAll(re)) out.push(m[1])
  return out
}

function hasCvWithSize(body, px) {
  return (
    /content-visibility\s*:\s*auto\b/.test(body) &&
    new RegExp(`contain-intrinsic-size\\s*:\\s*auto\\s+${px}px\\b`).test(body)
  )
}

/* ---------------- 1. 五个容器都挂 CV + 估高 ---------------- */

const StreamRow = stripCssComments(read('../src/components/stream/StreamRow.vue'))
const StreamHome = stripCssComments(read('../src/views/panel/StreamHomeView.vue'))
const LibraryBrowse = stripCssComments(read('../src/views/panel/LibraryBrowseView.vue'))
const SearchView = read('../src/views/panel/SearchView.vue')
const SeriesEpList = stripCssComments(read('../src/components/panel/SeriesEpisodeList.vue'))

const targets = [
  {
    name: 'StreamRow .sr-row',
    src: StreamRow,
    selector: '.sr-row',
    base: 510,
    mobile: 336,
  },
  {
    name: 'StreamHomeView .sl-continue',
    src: StreamHome,
    selector: '.sl-continue',
    base: 330,
    mobile: 255,
  },
  {
    name: 'LibraryBrowseView .lb-grid > :deep(.sp-card)',
    src: LibraryBrowse,
    selector: '.lb-grid > :deep(.sp-card)',
    base: 350,
    mobile: 225,
  },
  {
    name: 'SearchView .sv-row',
    src: stripCssComments(SearchView),
    selector: '.sv-row',
    base: 71,
    mobile: null,
  },
  {
    name: 'SeriesEpisodeList .ep-row',
    src: SeriesEpList,
    selector: '.ep-row',
    base: 77,
    mobile: 79,
  },
]

for (const t of targets) {
  const bodies = ruleBodies(t.src, t.selector)
  ok(`${t.name} 规则存在`, bodies.length > 0)
  ok(`${t.name} 挂 content-visibility: auto + 估高 ${t.base}px`, bodies.some((b) => hasCvWithSize(b, t.base)))
  if (t.mobile !== null) {
    // 手机档只覆写估高（content-visibility 沿基础规则继承到同一元素）
    ok(
      `${t.name} 手机档估高 ${t.mobile}px`,
      bodies.some((b) => new RegExp(`contain-intrinsic-size\\s*:\\s*auto\\s+${t.mobile}px\\b`).test(b)),
    )
  }
  // 估高必须在合理尺寸区间（既不是 0 也不是离谱的大数，防手滑丢单位）
  for (const b of bodies) {
    const m = b.match(/contain-intrinsic-size\s*:\s*auto\s+(\d+)px/)
    if (m) {
      const px = Number(m[1])
      ok(`${t.name} 估高 ${px}px 在 40–600 区间`, px >= 40 && px <= 600)
    }
  }
}

/* ---------------- 2. 不许挂在 sticky / fixed 元素上 ---------------- */

const cssFiles = [
  ['StreamRow.vue', StreamRow],
  ['StreamHomeView.vue', StreamHome],
  ['LibraryBrowseView.vue', LibraryBrowse],
  ['SearchView.vue', stripCssComments(SearchView)],
  ['SeriesEpisodeList.vue', SeriesEpList],
]
for (const [name, src] of cssFiles) {
  for (const m of src.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const sel = m[1].trim().split('\n').pop().trim()
    const body = m[2]
    if (!/content-visibility\s*:\s*auto\b/.test(body)) continue
    ok(`${name} 的 ${sel} 不是 sticky/fixed`, !/position\s*:\s*(sticky|fixed)\b/.test(body))
    ok(`${name} 的 ${sel} 不是吸顶类名`, !/\.ep-strip\b|\.sr-next\b/.test(sel))
  }
}
// 吸顶条 .ep-strip 自身绝不能挂 CV
for (const b of ruleBodies(SeriesEpList, '.ep-strip')) {
  ok('.ep-strip 吸顶条未挂 content-visibility', !/content-visibility/.test(b))
}

/* ---------------- 3. 搜索页去双份 DOM ---------------- */

const SearchTpl = stripCssComments(stripTemplateComments(SearchView))
ok('SearchView 用 matchMedia 判手机视口', /window\.matchMedia\(\s*(MOBILE_MQ|'\(max-width:\s*767px\)')\s*\)/.test(SearchView))
ok("SearchView 断点常量与 CSS 同口径 (max-width: 767px)", /MOBILE_MQ\s*=\s*'\(max-width:\s*767px\)'/.test(SearchView))
ok('SearchView 有响应式 isMobile ref', /const\s+isMobile\s*=\s*ref\(/.test(SearchView))
ok('SearchView 监听视口 change', /mobileMql\.addEventListener\('change',\s*syncMobile\)/.test(SearchView) || /\.addEventListener\('change',\s*syncMobile\)/.test(SearchView))
ok('SearchView 卸载时移除 change 监听', /removeEventListener\('change',\s*syncMobile\)/.test(SearchView))
ok('桌面网格 v-if="!isMobile"', /<div\s+v-if="!isMobile"\s+class="sv-grid">/.test(SearchTpl))
ok('手机列表 v-else（与网格互斥，只渲染一份）', /<div\s+v-else\s+class="sv-list">/.test(SearchTpl))
ok('网格分支仍用 items', /v-if="!isMobile"[\s\S]*?v-for="item in items"/.test(SearchTpl))
ok('列表分支仍用同一批 items', /v-else[\s\S]*?v-for="item in items"/.test(SearchTpl))
// 两份都不得再各带一个独立可见性开关（防有人顺手改回 display 双渲染）
ok('网格不再无条件渲染（无裸 class="sv-grid"）', !/<div\s+class="sv-grid">/.test(SearchTpl))
ok('列表不再无条件渲染（无裸 class="sv-list"）', !/<div\s+class="sv-list">/.test(SearchTpl))

console.log(`PASS perf long-list content-visibility + search dedup (${passed} checks)`)
