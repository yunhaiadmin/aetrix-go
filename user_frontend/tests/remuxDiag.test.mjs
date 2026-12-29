// H1 remux 回落可见诊断 + M4 remux 播后停滞看门狗：纯函数单测 + WebPlayerView 源码契约。
//   - utils/remuxDiag：阶段/耗时/已拉取状态/UA 概要 → 精简结构化摘要；
//   - WebPlayerView：data-remux-fail 属性、诊断区行、console.warn 摘要、失败原因跨回落保留；
//   - M4：armStallWatch 不再在 remuxActive 时放弃，remux 停滞 12–15s 判死回落，
//     暂停/销毁/拖动清定时器，seek 落定/起播成功后重新武装。
// 运行：cd user_frontend && node --experimental-strip-types tests/remuxDiag.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const {
  summarizeRemuxFailure,
  remuxUaSummary,
  formatRemuxFetchedState,
  remuxFailDiagLine,
  remuxStageLabel,
} = await import('../src/utils/remuxDiag.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

function ranges(list) {
  return {
    length: list.length,
    start: (i) => list[i][0],
    end: (i) => list[i][1],
  }
}

const IPHONE_SAFARI_UA =
  'Mozilla/5.0 (iPhone; CPU iPhone OS 17_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.2 Mobile/15E148 Safari/604.1'
const CHROME_WIN_UA =
  'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36'

// 1) 阶段标签
check('stage: start', remuxStageLabel('start'), '起播失败')
check('stage: mid', remuxStageLabel('mid'), '播放中失败')
check('stage: stall', remuxStageLabel('stall'), '播放停滞')

// 2) UA 概要：只给系统/浏览器主版本/设备形态，不带 UA 原文
check('ua: iPhone Safari', remuxUaSummary(IPHONE_SAFARI_UA), 'iOS · Safari 17 · mobile')
check('ua: Windows Chrome', remuxUaSummary(CHROME_WIN_UA), 'Windows · Chrome 120 · desktop')
check('ua: empty → 未知 UA', remuxUaSummary(''), '未知 UA')
check('ua: null → 未知 UA', remuxUaSummary(null), '未知 UA')
check('ua: summary never leaks raw UA', remuxUaSummary(IPHONE_SAFARI_UA).includes('Mozilla'), false)

// 3) 已拉取状态：缓冲区间 · 就绪态 · 网络态 · 位置/时长
check(
  'fetched: buffered + ready + network + position',
  formatRemuxFetchedState({
    buffered: ranges([[10.04, 30.06]]),
    readyState: 4,
    networkState: 2,
    currentTime: 12.345,
    duration: 2895,
  }),
  '缓冲 10.0s–30.1s · 就绪 4 能流畅播 · 网络 2 加载中 · 位置 12.3s/2895.0s',
)
check(
  'fetched: missing video → placeholders',
  formatRemuxFetchedState(null),
  '缓冲 — · 就绪 — · 网络 — · 位置 —/—',
)
check(
  'fetched: NaN duration → —',
  formatRemuxFetchedState({ buffered: ranges([]), readyState: 0, networkState: 1, currentTime: NaN, duration: NaN }),
  '缓冲 — · 就绪 0 无数据 · 网络 1 待机 · 位置 —/—',
)

// 4) 精简结构化摘要：阶段、耗时、已拉取状态、UA 概要齐全，字段固定可检索
{
  const s = summarizeRemuxFailure({
    stage: 'stall',
    reason: 'remux 播放停滞超过 15s',
    elapsedMs: 91234,
    video: {
      buffered: ranges([[80, 95]]),
      readyState: 3,
      networkState: 2,
      currentTime: 84.5,
      duration: 240,
    },
    userAgent: IPHONE_SAFARI_UA,
  })
  check('summary: stage carried', s.stage, 'stall')
  check('summary: reason carried', s.reason, 'remux 播放停滞超过 15s')
  check('summary: elapsedMs rounded', s.elapsedMs, 91234)
  check('summary: text has stage label', s.text.includes('remux 播放停滞'), true)
  check('summary: text has reason', s.text.includes('remux 播放停滞超过 15s'), true)
  check('summary: text has elapsed in seconds', s.text.includes('耗时 91.2s'), true)
  check('summary: text has fetched state', s.text.includes('已拉取 {缓冲 80.0s–95.0s · 就绪 3 能播 · 网络 2 加载中 · 位置 84.5s/240.0s}'), true)
  check('summary: text has UA summary', s.text.includes('UA iOS · Safari 17 · mobile'), true)
  check('summary: data object structured', s.data, {
    stage: 'stall',
    reason: 'remux 播放停滞超过 15s',
    elapsedMs: 91234,
    fetched: '缓冲 80.0s–95.0s · 就绪 3 能播 · 网络 2 加载中 · 位置 84.5s/240.0s',
    ua: 'iOS · Safari 17 · mobile',
  })

  // 毫秒级耗时（起播失败常在几秒内）：不足 1s 显示 ms
  const quick = summarizeRemuxFailure({
    stage: 'start',
    reason: '初始化重封装失败：boom',
    elapsedMs: 842,
    video: null,
    userAgent: '',
  })
  check('summary: sub-second elapsed in ms', quick.text.includes('耗时 842ms'), true)
  check('summary: start stage label', quick.text.includes('remux 起播失败'), true)
  // P1-4：结构化字段含 itemId / mediaSourceId（给了才出现，空则不上报）
  const withIds = summarizeRemuxFailure({
    stage: 'start',
    reason: '起播超时（60s）',
    elapsedMs: 60000,
    itemId: 'item-abc',
    mediaSourceId: 'src-1',
    userAgent: CHROME_WIN_UA,
  })
  check('summary ids: data carries itemId', withIds.data.itemId, 'item-abc')
  check('summary ids: data carries mediaSourceId', withIds.data.mediaSourceId, 'src-1')
  check('summary ids: text carries item/source', withIds.text.includes('item item-abc · 源 src-1'), true)
  check('summary ids: empty ids omitted from data', Object.keys(quick.data).includes('itemId'), false)
  check('summary: missing reason → 未知原因', summarizeRemuxFailure({ stage: 'mid', reason: '', elapsedMs: 0 }).reason, '未知原因')
  check('summary: negative elapsed clamped', summarizeRemuxFailure({ stage: 'mid', reason: 'x', elapsedMs: -5 }).elapsedMs, 0)
}

// 5) 诊断区文本行
check('diag line: start', remuxFailDiagLine('浏览器 MSE 不支持', 'start'), 'remux 起播失败：浏览器 MSE 不支持')
check('diag line: stall', remuxFailDiagLine('remux 播放停滞超过 15s', 'stall'), 'remux 播放停滞：remux 播放停滞超过 15s')

// 6) WebPlayerView 源码契约：H1 诊断可见 + M4 看门狗
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')

  check('H1: root binds data-remux-fail', /:data-remux-fail="remuxFailReason"/.test(wpv), true)
  check(
    'H1: diag panel shows remux fail reason',
    /if \(remuxFailReason\.value\) \{\s*lines\.push\(remuxFailDiagLine\(remuxFailReason\.value, remuxFailStage\)\)/.test(wpv),
    true,
  )
  check(
    'H1: fallback summary via summarizeRemuxFailure + structured console.warn',
    /function noteRemuxFallback\(\s*stage: RemuxFailStage,\s*reason: string,\s*source\?: EmbyMediaSource \| null,\s*\): void \{[\s\S]{0,1600}summarizeRemuxFailure\(\{[\s\S]{0,700}console\.warn\(`\[remux\] \$\{summary\.text\}`, summary\.data\)/.test(wpv),
    true,
  )
  // P1-4：结构化诊断日志包含 item/mediaSource/reason/elapsedMs
  check(
    'P1-4: fallback log carries itemId + mediaSourceId',
    /summarizeRemuxFailure\(\{[\s\S]{0,400}itemId: itemId\.value[\s\S]{0,200}mediaSourceId: source\?\.Id/.test(wpv),
    true,
  )
  check('P1-4: start failure records stage start with source', /noteRemuxFallback\('start', reason, source\)/.test(wpv), true)
  check(
    'H1: mid/stall failure passes stage to onRemuxMidError',
    /async function onRemuxMidError\(\s*source: EmbyMediaSource,\s*message: string,\s*stage: RemuxFailStage = 'mid',/.test(wpv) &&
      /noteRemuxFallback\(stage, message, source\)/.test(wpv),
    true,
  )
  // P1-4：4K/高码率场景提示 + 音频转码动态放宽（mseRemuxPlayer）
  check('P1-4: startRemux passes mediaHint', /mediaHint: remuxMediaHintOf\(source\)/.test(wpv), true)
  const remuxSrc = readFileSync(new URL('../src/utils/mseRemuxPlayer.ts', import.meta.url), 'utf8')
  check('P1-4: dynamic widen hook exists', /function widenStartTimeout\(/.test(remuxSrc), true)
  check('P1-4: audio wasm pre-detection before decideRemuxAudio', /const audioNeedsWasm =[\s\S]{0,1500}decideRemuxAudio/.test(remuxSrc), true)
  check(
    'H1: fail reason kept for same failed source when fallback re-enters playSource',
    /if \(remuxFailedFor\.value !== source\.Id\) remuxFailReason\.value = ''/.test(wpv),
    true,
  )
  check('H1: runs start/attempt timestamp for elapsed', /remuxAttemptStartedAt = Date\.now\(\)/.test(wpv), true)
  // 无现成客户端日志上报端点可复用：不新造后端接口
  check(
    'H1: no invented backend report endpoint',
    /\/api\/[a-z/_-]*remux/i.test(wpv) || /fetch\(['"`]\/api\/[^'"`]*remux/i.test(wpv),
    false,
  )

  const stallMs = Number((/const REMUX_STALL_MS = (\d+)/.exec(wpv) || [])[1] || 0)
  check('M4: remux stall threshold within 12–15s', stallMs >= 12000 && stallMs <= 15000, true)
  check(
    'M4: armStallWatch no longer bails out under remuxActive',
    !/if \(!v \|\| softHandle\.value \|\| remuxActive\.value\) return/.test(wpv) &&
      /if \(remuxActive\.value\) \{\s*armRemuxStallWatch\(\)\s*return\s*\}/.test(wpv),
    true,
  )
  check(
    'M4: stall watcher checks paused/ended/phase before judging',
    /phase\.value !== 'playing' \|\|\s*el\.paused \|\|\s*el\.ended/.test(wpv),
    true,
  )
  check(
    'M4: dragging/seeking resets the stall baseline',
    /seeking\.value \|\|\s*seekDragging\.value \|\|\s*remuxSeeking\.value \|\|\s*nativeSeeking\.value \|\|\s*el\.seeking/.test(wpv),
    true,
  )
  check(
    'M4: stall triggers clean onRemuxMidError with clear reason',
    /onRemuxMidError\(source, `remux 播放停滞超过 \$\{stalledSec\}s`, 'stall'\)/.test(wpv),
    true,
  )
  check('M4: watchdog cleared on pause', /function onPauseEvent\(\): void \{[\s\S]{0,300}resetRemuxStallWatch\(\)/.test(wpv), true)
  check('M4: watchdog cleared on remux destroy', /async function destroyRemux\(\): Promise<void> \{\s*resetRemuxStallWatch\(\)/.test(wpv), true)
  check(
    'M4: watchdog cleared on seek grab / input',
    /function onSeekGrab\(\): void \{[\s\S]{0,200}resetRemuxStallWatch\(\)/.test(wpv) &&
      /function onSeekInput\(e: Event\): void \{[\s\S]{0,200}resetRemuxStallWatch\(\)/.test(wpv),
    true,
  )
  check(
    'M4: watchdog re-armed after remux seek settles',
    /void remux\s*\.seek\(target\)\s*\.catch\(\(\) => \{\}\)\s*\.then\(\(\) => \{\s*if \(remuxHandle\.value\) armRemuxStallWatch\(\)\s*\}\)/.test(wpv),
    true,
  )
  check('M4: watchdog armed after remux start succeeds', /armRemuxStallWatch\(\)\s*return true/.test(wpv), true)
  check('M4: watchdog re-armed on play event', /function onPlayEvent\(\): void \{[\s\S]{0,400}if \(remuxActive\.value\) armRemuxStallWatch\(\)/.test(wpv), true)
  check('M4: fullscreen untouched (no unrelated scope creep)', wpv.includes("if (remuxActive.value) return"), true)
}

console.log(`\nremuxDiag: ${passed} passed`)
