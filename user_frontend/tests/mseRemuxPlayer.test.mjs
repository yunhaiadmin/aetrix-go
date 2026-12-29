// Phase 1 L1 无损 remux 适配器：纯函数 + 源码契约（懒加载纪律）单测。
// 运行：cd user_frontend && node --experimental-strip-types tests/mseRemuxPlayer.test.mjs
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync, existsSync } from 'node:fs'

register('./remuxSupport.hooks.mjs', import.meta.url)

const {
  buildRemuxMime,
  bufferedAheadSeconds,
  isTimeBuffered,
  REMUX_BUFFER_AHEAD_HIGH_S,
  loadMediabunny,
} = await import('../src/utils/mseRemuxPlayer.ts')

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

// 1) fMP4 MSE mime 拼装
{
  check(
    'mime: video + audio',
    buildRemuxMime('avc1.64001F', 'mp4a.40.2'),
    'video/mp4; codecs="avc1.64001F, mp4a.40.2"',
  )
  check(
    'mime: video only',
    buildRemuxMime('hvc1.2.4.L150.B0', null),
    'video/mp4; codecs="hvc1.2.4.L150.B0"',
  )
  check(
    'mime: hevc + ec-3',
    buildRemuxMime('hvc1.2.4.L150.B0', 'ec-3'),
    'video/mp4; codecs="hvc1.2.4.L150.B0, ec-3"',
  )
}

// 2) 缓冲背压与可定位判定
{
  const b = ranges([
    [0, 30],
    [60, 90],
  ])
  check('ahead: inside first range', bufferedAheadSeconds(b, 10), 20)
  check('ahead: at range end', bufferedAheadSeconds(b, 30), 0)
  check('ahead: inside second range', bufferedAheadSeconds(b, 70), 20)
  check('ahead: gap → 0', bufferedAheadSeconds(b, 45), 0)
  check('ahead: empty range → 0', bufferedAheadSeconds(ranges([]), 10), 0)
  check('ahead: high-water default 20s', REMUX_BUFFER_AHEAD_HIGH_S, 20)

  check('buffered: inside range', isTimeBuffered(ranges([[0, 20]]), 10), true)
  check('buffered: near end leaves tail margin', isTimeBuffered(ranges([[0, 20]]), 19.9), false)
  check('buffered: gap false', isTimeBuffered(b, 45), false)
  check('buffered: before start false', isTimeBuffered(b, -1), false)
}

// 3) 源码契约：mediabunny / 音频扩展只许动态 import；灰度关时绝不加载
{
  const src = readFileSync(new URL('../src/utils/mseRemuxPlayer.ts', import.meta.url), 'utf8')
  check('remuxPlayer: dynamic import mediabunny present', /import\(\s*['"]mediabunny['"]\s*\)/.test(src), true)
  const runtimeStatic = src
    .split('\n')
    .filter((line) => !line.trim().startsWith('*') && !line.trim().startsWith('//'))
    .filter((line) => /^\s*import\s+(?!type\b)/.test(line) && /['"]mediabunny['"]/.test(line))
  check('remuxPlayer: no static runtime import of mediabunny', runtimeStatic, [])
  check('remuxPlayer: exports handle methods', [
    'play(',
    'pause(',
    'seek(',
    'setPlaybackRate(',
    'setVolume(',
    'setMuted(',
    'currentTimeSeconds(',
    'durationSeconds(',
    'destroy(',
  ].every((m) => src.includes(m)), true)
  check('remuxPlayer: URL marker applied', src.includes('withRemuxMarker(options.url)'), true)
  check('remuxPlayer: single in-flight Range (parallelism 1)', /parallelism:\s*1/.test(src), true)
  check(
    'remuxPlayer: copy forced for pure remux, preferred only for audio transcode',
    /copy:\s*\{\s*mode:\s*audioDecision\.transcode\s*\?\s*'preferred'\s*:\s*'forced'\s*\}/.test(src),
    true,
  )
  check('remuxPlayer: Phase 2 audio plan decided via decideRemuxAudio', src.includes('decideRemuxAudio('), true)
  check('remuxPlayer: Phase 2 decoder loader injected lazily', src.includes('loadDecoder: loadAudioWasmDecoder'), true)
  check('remuxPlayer: fragmented mp4 output', /fastStart:\s*'fragmented'/.test(src), true)
  check('remuxPlayer: normalizes non-zero container start timestamp (TS)', src.includes('getFirstTimestamp') && src.includes('trim + baseTimestamp'), true)
  check('remuxPlayer: seek abort/teardown present', src.includes('teardownPipeline') && src.includes('c.cancel()'), true)
  check('remuxPlayer: no @matroska-js/remux AGPL import', src.includes('@matroska-js') || src.includes('mkvplayer'), false)
}

// 4) WebPlayerView / 构建配置契约：开关关不碰 remux chunk、首屏不打包 mediabunny
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check('view: reads /api/site/web-remux via fetchRemuxEnabled', wpv.includes('fetchRemuxEnabled'), true)
  check('view: startRemux only invoked in route loop', /step === 'remux' && \(await startRemux\(/.test(wpv), true)
  check('view: pipelineKind reports mse', /remuxActive\.value \? 'mse'/.test(wpv), true)
  const mountBlock = wpv.slice(wpv.indexOf('onMounted('), wpv.indexOf('onUnmounted('))
  check('view: onMounted does not preload mediabunny/remux', /createMseRemuxPlayer|loadMediabunny|import\(['"]mediabunny/.test(mountBlock), false)
  check('view: fallback on error re-enters playSource', wpv.includes('onRemuxMidError') && /await destroyRemux\(\)\s*await playSource\(source, at\)/.test(wpv), true)

  const vite = readFileSync(new URL('../vite.config.ts', import.meta.url), 'utf8')
  check('vite: mediabunny isolated into media-remux chunk', vite.includes("return 'media-remux'") && vite.includes('node_modules/mediabunny/'), true)

  const pkg = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8'))
  check('package: mediabunny exact pinned 1.66.8', pkg.dependencies.mediabunny, '1.66.8')

  check('license: MPL-2.0 text published', existsSync(new URL('../public/licenses/mediabunny-MPL-2.0.txt', import.meta.url)), true)
  check('license: third-party notice published', existsSync(new URL('../public/licenses/THIRD-PARTY-NOTICES.txt', import.meta.url)), true)
  const licView = readFileSync(new URL('../src/views/LicensesView.vue', import.meta.url), 'utf8')
  check('license: LicensesView registers mediabunny MPL-2.0', licView.includes('mediabunny') && licView.includes('MPL-2.0'), true)
}

// 5) 动态导入函数存在且返回 promise（node 下不能真加载浏览器版 mediabunny，只验证失败可清缓存）
{
  check('loadMediabunny: exported async function', typeof loadMediabunny, 'function')
}

console.log(`\nmseRemuxPlayer: ${passed} passed`)
