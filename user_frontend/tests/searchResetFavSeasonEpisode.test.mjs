// 前端线 D 契约（2026-12-30）：
//   #10 搜索页换词/换筛选：load(reset=true) 先清空 items / total / hasMore，弱网下
//       新词标题不配旧结果、不闪旧总数；分页「加载更多」(reset=false) 不清，不闪烁。
//   #11 收藏页：season / episode 收藏归入「剧集」（计数与列表同源，统计行「影视作品」
//       一并计入），不再从 Emby/Infuse 收藏来的单集/整季凭空消失。
// 运行：cd user_frontend && node --experimental-strip-types --no-warnings tests/searchResetFavSeasonEpisode.test.mjs
import assert from 'node:assert/strict'
import { readFileSync, writeFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')
const stripComments = (s) =>
  s.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function checkEq(name, actual, expected) {
  assert.strictEqual(actual, expected, `${name}（实际 ${JSON.stringify(actual)}）`)
  passed += 1
  console.log(`PASS ${name}`)
}

const search = read('src/views/panel/SearchView.vue')
const searchScript = stripComments(search.slice(search.indexOf('<script'), search.indexOf('</script>')))
const searchTpl = stripComments(search.slice(search.indexOf('<template>'), search.indexOf('<style scoped>')))
const fav = read('src/views/panel/FavoritesView.vue')
const favScriptRaw = fav.slice(fav.indexOf('<script'), fav.indexOf('</script>'))
const favScript = stripComments(favScriptRaw)
const favTpl = stripComments(fav.slice(fav.indexOf('<template>'), fav.indexOf('<style scoped>')))

/* ---------------- #10 搜索页换词/换筛选清旧结果 ---------------- */

const loadAt = searchScript.indexOf('async function load(reset = true)')
assert.ok(loadAt !== -1, '找不到 load(reset)')
const loadBody = searchScript.slice(loadAt, searchScript.indexOf('\nfunction scrollTop', loadAt))
const resetAt = loadBody.indexOf('if (reset) {')
const elseAt = loadBody.indexOf('} else {', resetAt)
assert.ok(resetAt !== -1 && elseAt > resetAt, 'load() 缺少 reset 分支结构')
const resetBlock = loadBody.slice(resetAt, elseAt)
const moreBlock = loadBody.slice(elseAt, loadBody.indexOf('try {', elseAt))
const tryAt = loadBody.indexOf('try {')

check('Q0 reset 分支位于请求发出（try）之前', resetAt < tryAt)
check(
  'Q1 reset=true 时先清空旧结果 items = []',
  /items\.value\s*=\s*\[\]/.test(resetBlock),
)
check('Q2 reset=true 时清空旧计数 total = 0', /total\.value\s*=\s*0/.test(resetBlock))
check('Q3 reset=true 时清空分页游标 hasMore = false', /hasMore\.value\s*=\s*false/.test(resetBlock))
check(
  'Q4 分页「加载更多」(reset=false) 分支不清结果、只置 loadingMore（不闪烁）',
  !/items\.value\s*=\s*\[\]/.test(moreBlock) &&
    !/total\.value\s*=\s*0/.test(moreBlock) &&
    /loadingMore\.value\s*=\s*true/.test(moreBlock),
)
// 旧结果只会在新请求成功后写入（reset ? page : 拼接）——reset 前已清空，不会出现新词+旧列表
check(
  'Q5 请求成功后按 reset 整体替换或追加',
  /items\.value\s*=\s*reset \? page : \[\.\.\.items\.value, \.\.\.page\]/.test(loadBody),
)
check(
  'Q6 结果计数在 loading 期间不显示旧 total（显示「正在搜索…」）',
  /<p class="sv-count">\{\{\s*loading\s*\?\s*'正在搜索…'\s*:\s*`共找到 \$\{total\} 条结果`\s*\}\}<\/p>/.test(searchTpl),
)
check(
  'Q7 空态仍需等加载落定（!loading && items.length === 0）',
  /v-else-if="!loading && items\.length === 0"/.test(searchTpl),
)
check('Q8 loading 期间不渲染「加载更多 / 回到顶部」行', /<div v-if="!loading" class="sv-more">/.test(searchTpl))
check(
  'Q9 换词/换筛选仍走 watch([term, filter], () => load())（触发 reset 分支）',
  /watch\(\[term, filter\], \(\) => void load\(\), \{ immediate: true \}\)/.test(searchScript),
)

/* ---------------- #11 收藏页 Season / Episode 归入剧集 ---------------- */

const START = '// === D-11 favKindOf 开始 ==='
const END = '// === D-11 favKindOf 结束 ==='
const sIdx = favScriptRaw.indexOf(START)
const eIdx = favScriptRaw.indexOf(END)
assert.ok(sIdx !== -1 && eIdx > sIdx, '找不到 favKindOf 标记段')
const tmpFile = join(tmpdir(), `lineD-favKind-${process.pid}.ts`)
writeFileSync(tmpFile, `${favScriptRaw.slice(sIdx + START.length, eIdx)}\nexport { favKindOf }\n`)
let favKindOf
try {
  ;({ favKindOf } = await import(pathToFileURL(tmpFile).href))
} finally {
  rmSync(tmpFile, { force: true })
}
check('F0 favKindOf 可执行导出', typeof favKindOf === 'function')

checkEq('F1 series → 剧集', favKindOf('series'), 'series')
checkEq('F2 season → 剧集', favKindOf('season'), 'series')
checkEq('F3 episode → 剧集', favKindOf('episode'), 'series')
checkEq('F4 movie → 电影', favKindOf('movie'), 'movie')
checkEq('F5 其他类型不误入（other）', favKindOf('person'), 'other')
checkEq('F6 空类型不误入（other）', favKindOf(''), 'other')

// 模拟真实收藏列表：剧集 1 + 整季 1 + 单集 2 + 电影 2
const items = [
  { id: 's1', type: 'series' },
  { id: 'se1', type: 'season' },
  { id: 'e1', type: 'episode' },
  { id: 'e2', type: 'episode' },
  { id: 'm1', type: 'movie' },
  { id: 'm2', type: 'movie' },
]
const seriesCount = items.filter((x) => favKindOf(x.type) === 'series').length
const movieCount = items.filter((x) => favKindOf(x.type) === 'movie').length
const mediaCount = seriesCount + movieCount
checkEq('F7 剧集页签计数含整季/单集（1+1+2=4）', seriesCount, 4)
checkEq('F8 电影页签计数不变（2）', movieCount, 2)
checkEq('F9 统计行影视作品=剧集+电影（6，一条不丢）', mediaCount, 6)
const seriesTab = items.filter((x) => favKindOf(x.type) === 'series')
const movieTab = items.filter((x) => favKindOf(x.type) === 'movie')
checkEq('F10 剧集页签可见条目数=计数（4）', seriesTab.length, seriesCount)
checkEq('F11 电影页签可见条目数=计数（2）', movieTab.length, movieCount)
checkEq('F12 两页签并集覆盖全部影视收藏（无遗漏）', seriesTab.length + movieTab.length, items.length)

// 源码接线：计数、筛选、统计行都必须走同一 favKindOf，不许再写死 type === 'series'
const seriesCountLine = (favScript.match(/const seriesCount = computed\([^\n]*\)/) || [''])[0]
const movieCountLine = (favScript.match(/const movieCount = computed\([^\n]*\)/) || [''])[0]
const mediaCountLine = (favScript.match(/const mediaCount = computed\([^\n]*\)/) || [''])[0]
check('F13 seriesCount 走 favKindOf', /favKindOf\(x\.type\) === 'series'/.test(seriesCountLine))
check('F14 movieCount 走 favKindOf', /favKindOf\(x\.type\) === 'movie'/.test(movieCountLine))
check('F15 mediaCount 仍为 seriesCount + movieCount（同源）', /seriesCount\.value \+ movieCount\.value/.test(mediaCountLine))
const filteredBody = (favScript.match(/const filteredItems = computed\(\(\) => \{[\s\S]*?\n\}\)/) || [''])[0]
check(
  'F16 filteredItems 剧集/电影页签走 favKindOf（season/episode 在剧集页签可见）',
  /favKindOf\(x\.type\) === want/.test(filteredBody) && /if \(tab\.value === 'people'\) return \[\]/.test(filteredBody),
)
check(
  'F17 旧筛选 filteredItems 不再用 x.type === tab.value 直接比较',
  !/x\.type === tab\.value/.test(favScript),
)
check(
  'F18 模板页签/统计行仍绑定 seriesCount / movieCount / mediaCount（计数与列表同源）',
  /剧集 \{\{ seriesCount \}\}/.test(favTpl) &&
    /电影 \{\{ movieCount \}\}/.test(favTpl) &&
    /共 <strong>\{\{ mediaCount \}\}<\/strong> 部影视作品/.test(favTpl),
)
check(
  'F19 单集/整季的元信息行仍分别标「集」「季」',
  /m\.type === 'season' \? '季' : m\.type === 'episode' \? '集'/.test(favScript),
)

console.log(`\nALL PASS (${passed} checks)`)
