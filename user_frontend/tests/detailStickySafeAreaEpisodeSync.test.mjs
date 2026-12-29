// 前端线 D 契约（2026-12-30）：
//   #5 详情页手机端吸顶播放条安全区与右上胶囊避让：
//      .md-actions 顶边 = safe-area + 68px（胶囊 top = safe+20、高 40 → 底 = safe+60，
//      贴在胶囊之下不压状态栏、不被胶囊拦截点击）；剧集集数条 .ep-strip 同步垫到
//      播放行之下；P1-1 的 .md-hero__fade z2 / .md-back z3 不许被改坏。
//   #9 详情页剧集列表与页头播放主钮双向同步：
//      SeriesEpisodeList 在 togglePlayed / confirmRemoveEpisode / confirmRemoveSeason
//      成功后 emit('watched-change', { delta })；MediaDetailView 监听后用
//      nextUnplayedCount 更新 UnplayedItemCount / Played → 主钮三态与 canRemoveRecord；
//      父页「移除观看记录」成功后经 episodeListRef.resetWatched() 复位每行已看状态。
// 运行：cd user_frontend && node --experimental-strip-types --no-warnings tests/detailStickySafeAreaEpisodeSync.test.mjs
import assert from 'node:assert/strict'
import { readFileSync, writeFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')
const stripCssComments = (s) => s.replace(/\/\*[\s\S]*?\*\//g, '')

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

const mdv = read('src/views/panel/MediaDetailView.vue')
const sel = read('src/components/panel/SeriesEpisodeList.vue')
const pillow = read('src/components/panel/DetailTopPill.vue')
const mdvCss = stripCssComments(mdv.slice(mdv.indexOf('<style scoped>')))
const selCss = stripCssComments(sel.slice(sel.indexOf('<style scoped>')))
const mdvScript = mdv.slice(mdv.indexOf('<script'), mdv.indexOf('</script>'))
const selScript = sel.slice(sel.indexOf('<script'), sel.indexOf('</script>'))
const stripComments = (s) =>
  s.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')
const mdvTpl = stripComments(mdv.slice(mdv.indexOf('<template>'), mdv.indexOf('<style scoped>')))

/** 取匹配 selector 的所有规则块体（含 @media 内的同名覆盖规则） */
function ruleBodies(src, selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const re = new RegExp(`(?:^|[}\\s,])${escaped}\\s*\\{([^{}]*)\\}`, 'g')
  const out = []
  for (const m of src.matchAll(re)) out.push(m[1])
  return out
}
const safeTopOffset = (body, prop) => {
  const m = body.match(
    new RegExp(`${prop}:\\s*calc\\(env\\(safe-area-inset-top,\\s*0px\\)\\s*\\+\\s*(\\d+)px\\)`),
  )
  return m ? Number(m[1]) : null
}

/* ---------------- #5 吸顶播放条：安全区 + 胶囊避让 ---------------- */

// 右上胶囊几何取自 DetailTopPill 真源（不许写死）：
// top = safe + 20；高 = 上下 padding 3×2 + 内钮 32 + 上下边框 1×2 = 40 → 底 = safe + 60
const pillTopOff = Number((pillow.match(/top:\s*calc\(env\(safe-area-inset-top,\s*0px\)\s*\+\s*(\d+)px\)/) || [])[1])
const pillPadY = Number((pillow.match(/\.dtp\s*\{[^}]*padding:\s*(\d+)px/) || [])[1])
const pillBtnH = Number((pillow.match(/\.dtp__btn\s*\{[^}]*height:\s*(\d+)px/) || [])[1])
check('P0 胶囊几何可解析（top 20 / padding 3 / 钮高 32）', pillTopOff === 20 && pillPadY === 3 && pillBtnH === 32)
const pillBottomOff = pillTopOff + pillPadY * 2 + pillBtnH + 2

const actionBodies = ruleBodies(mdvCss, '.md-actions')
const stickyBar = actionBodies.find((b) => /position:\s*sticky/.test(b))
check('A1 手机端 .md-actions 仍为 sticky', !!stickyBar)
const barTopOff = stickyBar ? safeTopOffset(stickyBar, 'top') : null
check(
  `A2 吸顶条 top 走安全区 = calc(env(safe-area-inset-top, 0px) + Npx)（N=${barTopOff}）`,
  barTopOff !== null && !/[^a-z-]top:\s*8px/.test(stickyBar),
)
check(
  `A3 吸顶条贴胶囊之下不与胶囊重叠（顶 ${barTopOff} ≥ 胶囊底 ${pillBottomOff} + 4px）`,
  barTopOff !== null && barTopOff >= pillBottomOff + 4 && barTopOff - pillBottomOff <= 24,
)
check(
  'A4 吸顶条顶边仍留出安全区余量（N ≥ 胶囊底，涵盖 safe-area=47 与 0 两档）',
  barTopOff !== null && barTopOff === pillBottomOff + 8,
)

// 三个钮可点的几何前提：条高度 = 上下 padding + 钮高；集数条垫在条之下
const playMobileBody = ruleBodies(mdvCss, '.md-actions .md-btn--play').find((b) => /height:\s*35px/.test(b))
const barPad = stickyBar ? (stickyBar.match(/padding:\s*(\d+)px/) || [])[1] : null
const barBtnH = playMobileBody ? 35 : null
check('A5 播放行内距 8px、手机主钮高 35px 可解析', barPad === '8' && barBtnH === 35)
const barBottomOff = barTopOff + Number(barPad) * 2 + barBtnH
const epStripMobile = ruleBodies(selCss, '.ep-strip').find((b) => /safe-area-inset-top/.test(b))
const epStripTopOff = epStripMobile ? safeTopOffset(epStripMobile, 'top') : null
check(
  `A6 剧集集数条吸顶让开播放行（safe + ${epStripTopOff} ≥ 播放行底 safe + ${barBottomOff}）`,
  epStripTopOff !== null && epStripTopOff >= barBottomOff && epStripTopOff - barBottomOff <= 20,
)
const epRowMobile = ruleBodies(selCss, '.ep-row').find((b) => /scroll-margin-top:\s*calc\(env\(safe-area-inset-top/.test(b))
check(
  'A7 手机集行跳转留白 scroll-margin-top 走安全区（让开播放行＋集数条）',
  !!epRowMobile && /scroll-margin-top:\s*calc\(env\(safe-area-inset-top,\s*0px\)\s*\+/.test(epRowMobile),
)

// P1-1 不回归：渐隐层 z2、返回钮 z3
const fade = ruleBodies(mdvCss, '.md-hero__fade').find((b) => /z-index/.test(b))
const back = ruleBodies(mdvCss, '.md-back').find((b) => /z-index/.test(b))
check('A8 P1-1 保留：.md-hero__fade z-index: 2', !!fade && /z-index:\s*2\b/.test(fade))
check('A9 P1-1 保留：.md-back z-index: 3', !!back && /z-index:\s*3\b/.test(back))

/* ---------------- #9 剧集列表 ↔ 页头主钮双向同步 ---------------- */

check(
  'S1 SeriesEpisodeList 声明 watched-change emit（携带 delta 与 reason）',
  /defineEmits<\{[\s\S]*?'watched-change'[\s\S]*?delta:\s*number/.test(selScript),
)
const fnBody = (src, sig, nextSigs) => {
  const start = src.indexOf(sig)
  assert.ok(start !== -1, `找不到 ${sig}`)
  let end = src.length
  for (const m of nextSigs) {
    const i = src.indexOf(m, start + sig.length)
    if (i !== -1) end = Math.min(end, i)
  }
  return src.slice(start, end)
}
const toggleBody = fnBody(selScript, 'async function togglePlayed(', ['\n/* ---------- 垃圾桶语义族'])
const removeEpBody = fnBody(selScript, 'async function confirmRemoveEpisode(', ['\n/** 本季留有记录的已有集'])
const removeSeasonBody = fnBody(selScript, 'async function confirmRemoveSeason(', ['\nfunction seasonTitle('])
check(
  'S2 togglePlayed 成功后 emit delta ±1（按 next 方向）',
  toggleBody.includes('await embyProtocol.setPlayed(row.item.Id, next)') &&
    toggleBody.includes("emit('watched-change', { delta: next ? 1 : -1, reason: 'toggle' })") &&
    toggleBody.indexOf("emit('watched-change'") > toggleBody.indexOf('await embyProtocol.setPlayed'),
)
check(
  'S3 confirmRemoveEpisode 成功后 emit（原已看才 −1）',
  removeEpBody.includes("emit('watched-change', { delta: wasPlayed ? -1 : 0, reason: 'remove-episode' })") &&
    removeEpBody.indexOf("emit('watched-change'") >
      removeEpBody.indexOf('await embyProtocol.setPlayed(row.item.Id, false)'),
)
check(
  'S4 confirmRemoveSeason 成功后按成功集 emit 净变化（失败集不计入）',
  removeSeasonBody.includes("emit('watched-change', { delta, reason: 'remove-season' })") &&
    removeSeasonBody.includes('if (row.played) delta -= 1') &&
    removeSeasonBody.includes('if (succeeded > 0) emit('),
)
check(
  'S5 反向同步通道：defineExpose resetWatched，把全部集行已看/断点复位',
  /defineExpose\(\{\s*resetWatched\s*\}\)/.test(selScript) &&
    /function resetWatched\(\)\s*\{[\s\S]*?episodes\.value[\s\S]*?Played:\s*false,\s*PlaybackPositionTicks:\s*0/.test(selScript),
)
check(
  'S6 父页模板挂 ref + @watched-change 到 SeriesEpisodeList',
  /<SeriesEpisodeList\s+ref="episodeListRef"[\s\S]*?@watched-change="onEpisodeWatchedChange"[\s\S]*?\/>/.test(mdvTpl),
)
check(
  'S7 父页移除观看记录成功后调 episodeListRef.resetWatched()',
  /const mergedUd = \{[\s\S]*?if \(isSeries\.value\) episodeListRef\.value\?\.resetWatched\(\)/.test(mdvScript),
)
check(
  'S8 父页 onEpisodeWatchedChange 更新 UnplayedItemCount / Played 并刷新续看点',
  /function onEpisodeWatchedChange\(payload: \{ delta: number \}\)[\s\S]*?nextUnplayedCount\([\s\S]*?UnplayedItemCount:\s*unplayed[\s\S]*?Played:\s*total > 0 \? unplayed === 0[\s\S]*?loadResume\(loadSeq, true\)/.test(
    mdvScript,
  ),
)
check(
  'S9 loadResume 支持 keepUntilLoad（不先闪空续看点，回包再落）',
  /async function loadResume\(my: number, keepUntilLoad = false\)\s*\{\s*if \(!keepUntilLoad\) resumeEntry\.value = null/.test(
    mdvScript,
  ),
)

/* ---------------- 抽取纯函数真执行 ---------------- */
function extractBlock(src, startMark, endMark) {
  const s = src.indexOf(startMark)
  const e = src.indexOf(endMark)
  assert.ok(s !== -1 && e > s, `找不到标记段 ${startMark}`)
  return src.slice(s + startMark.length, e)
}
const countBlock = extractBlock(mdvScript, '// === D-9 nextUnplayedCount 开始 ===', '// === D-9 nextUnplayedCount 结束 ===')
const g99Block = extractBlock(mdvScript, '// === G-99 playButtonKindOf 开始 ===', '// === G-99 playButtonKindOf 结束 ===')
const tmpFile = join(tmpdir(), `lineD-nextUnplayed-${process.pid}.ts`)
writeFileSync(
  tmpFile,
  `${countBlock}\n${g99Block}\nexport { nextUnplayedCount, playButtonKindOf }\n`,
)
let mod
try {
  mod = await import(pathToFileURL(tmpFile).href)
} finally {
  rmSync(tmpFile, { force: true })
}
const { nextUnplayedCount, playButtonKindOf } = mod
check('T0 纯函数段可执行导出', typeof nextUnplayedCount === 'function' && typeof playButtonKindOf === 'function')

checkEq(
  'T1 标记一集已看：unplayed 5 → 4',
  nextUnplayedCount({ unplayed: 5, played: false, total: 10, delta: 1 }),
  4,
)
checkEq(
  'T2 移除一集记录：unplayed 5 → 6',
  nextUnplayedCount({ unplayed: 5, played: false, total: 10, delta: -1 }),
  6,
)
checkEq('T3 下限 0：全看完再 +1 仍为 0', nextUnplayedCount({ unplayed: 0, played: false, total: 10, delta: 1 }), 0)
checkEq('T4 上限 total：全未看再 −1 仍为 total', nextUnplayedCount({ unplayed: 10, played: false, total: 10, delta: -1 }), 10)
checkEq(
  'T5 后端没给 unplayed 且 Played=true → 基准 0，−1 变 1（不再显示已看完）',
  nextUnplayedCount({ unplayed: undefined, played: true, total: 8, delta: -1 }),
  1,
)
checkEq(
  'T6 后端没给 unplayed 且 Played=false → 基准 total，+1 变 total−1',
  nextUnplayedCount({ unplayed: null, played: false, total: 8, delta: 1 }),
  7,
)
checkEq('T7 总集数未知（0）时只保底 ≥0：3 +1 → 2', nextUnplayedCount({ unplayed: 3, played: false, total: 0, delta: 1 }), 2)
checkEq('T8 delta=0（只清进度未清已看）计数不动', nextUnplayedCount({ unplayed: 4, played: false, total: 10, delta: 0 }), 4)

// 串联主钮三态：初始 unplayed=2 / total=4（已看 2 集、无续播点）→「播放下一集」
const kindAt = (unplayed) =>
  playButtonKindOf({
    isSeries: true,
    hasResumePoint: false,
    watchedCount: 4 - unplayed,
    totalCount: 4,
  })
let u = 2
checkEq('T9 已看 2/4 → 播放下一集', kindAt(u), 'next')
u = nextUnplayedCount({ unplayed: u, played: false, total: 4, delta: 1 })
checkEq('T10 标记一集已看后 unplayed=1', u, 1)
checkEq('T11 已看 3/4 → 仍是「播放下一集」', kindAt(u), 'next')
u = nextUnplayedCount({ unplayed: u, played: false, total: 4, delta: 1 })
checkEq('T12 全部标看完后 unplayed=0', u, 0)
checkEq('T13 全看完 → 主钮回落「立即播放」', kindAt(u), 'immediate')
u = nextUnplayedCount({ unplayed: u, played: false, total: 4, delta: -1 })
checkEq('T14 移除一集记录后 unplayed=1', u, 1)
checkEq('T15 又回到「播放下一集」', kindAt(u), 'next')

console.log(`\nALL PASS (${passed} checks)`)
