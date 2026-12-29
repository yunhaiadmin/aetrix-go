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
  REMUX_EVICT_KEEP_BEHIND_S,
  REMUX_EVICT_KEEP_AHEAD_S,
  evictRangeFor,
  outputVideoTracksCopied,
  loadMediabunny,
  REMUX_START_TIMEOUT_MS,
  REMUX_START_TIMEOUT_SLOW_MS,
  resolveRemuxStartTimeoutMs,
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

// 0) P1-4 起播超时按场景放宽：普通直通 30s；WASM 音频转码 / 4K / 高码率 → 60s
{
  check('start timeout: base 30s', REMUX_START_TIMEOUT_MS, 30000)
  check('start timeout: slow 60s', REMUX_START_TIMEOUT_SLOW_MS, 60000)
  check('timeout: empty scenario keeps 30s', resolveRemuxStartTimeoutMs(), 30000)
  check(
    'timeout: 1080p low bitrate direct stream keeps 30s',
    resolveRemuxStartTimeoutMs({ width: 1920, height: 1080, bitrate: 8_000_000 }),
    30000,
  )
  check(
    'timeout: 4K height widens to 60s',
    resolveRemuxStartTimeoutMs({ width: 3840, height: 2160, bitrate: 15_000_000 }),
    60000,
  )
  check(
    'timeout: 4K scope 3840x1600 (long edge) widens to 60s',
    resolveRemuxStartTimeoutMs({ width: 3840, height: 1600, bitrate: 15_000_000 }),
    60000,
  )
  check(
    'timeout: high bitrate 1080p (>=20Mbps) widens to 60s',
    resolveRemuxStartTimeoutMs({ width: 1920, height: 1080, bitrate: 20_000_000 }),
    60000,
  )
  check(
    'timeout: just under 20Mbps stays 30s',
    resolveRemuxStartTimeoutMs({ width: 1920, height: 1080, bitrate: 19_999_999 }),
    30000,
  )
  check(
    'timeout: WASM audio transcode widens even 1080p low bitrate',
    resolveRemuxStartTimeoutMs({ audioTranscode: true, width: 1920, height: 1080, bitrate: 5_000_000 }),
    60000,
  )
  check(
    'timeout: missing dims (null) stay 30s',
    resolveRemuxStartTimeoutMs({ width: null, height: null, bitrate: null }),
    30000,
  )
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

// 2b) evictBehind 安全区间（低优先级稳健修复）：
//   优先删已播落后区间；落后区间不足时只删远离当前播放点的尾部；绝不删正在播的区间
{
  check('evict window constants', [REMUX_EVICT_KEEP_BEHIND_S, REMUX_EVICT_KEEP_AHEAD_S], [2, 10])
  // 有落后区间：只删 [缓冲起点, 当前播放点 - 2s]
  check('evict: behind range first', evictRangeFor(ranges([[0, 60]]), 30), {
    start: 0,
    end: 28,
  })
  // 多段缓冲：仍从首段起点删到 当前 - 2s
  check(
    'evict: behind range spans earlier ranges',
    evictRangeFor(ranges([[0, 10], [50, 80]]), 55),
    { start: 0, end: 53 },
  )
  // 播放点就在缓冲开头（无落后区间）：只删尾部 [当前 + 10s, 末尾]
  check('evict: tail only when at buffer start', evictRangeFor(ranges([[0, 60]]), 1), {
    start: 11,
    end: 60,
  })
  // 缓冲太小、前后都没有可安全移除的区间：返回 null（旧的 else 分支会 remove(0, end-1)）
  check('evict: too small → null', evictRangeFor(ranges([[0, 12]]), 1), null)
  check('evict: empty → null', evictRangeFor(ranges([]), 10), null)
  // 播放点为 0：按缓冲起点锚定，尾部仍只删远离起点的部分
  check('evict: zero currentTime anchors at buffer start', evictRangeFor(ranges([[0, 20]]), 0), {
    start: 10,
    end: 20,
  })
  // 定位后的时间轴（缓冲从 300s 开始），currentTime 尚未生效为 0：不能把 300s 起的内容删光
  check(
    'evict: out-of-range currentTime anchors at first buffered start',
    evictRangeFor(ranges([[300, 320]]), 0),
    { start: 310, end: 320 },
  )
}

// 2c) 视频拷贝断言（copy='preferred' 时确认视频轨是无损拷贝而不是被悄悄转码）
{
  class EncodedVideoPacketSource {}
  class VideoSampleSource {
    constructor() {
      this._encoder = {}
    }
  }
  check(
    'copy assert: EncodedVideoPacketSource → copied',
    outputVideoTracksCopied({
      tracks: [{ type: 'video', source: new EncodedVideoPacketSource() }],
    }),
    true,
  )
  check(
    'copy assert: VideoSampleSource → transcoded (false)',
    outputVideoTracksCopied({
      tracks: [
        { type: 'video', source: new EncodedVideoPacketSource() },
        { type: 'audio', source: {} },
        { type: 'video', source: new VideoSampleSource() },
      ],
    }),
    false,
  )
  check(
    'copy assert: source with _encoder → transcoded (false)',
    outputVideoTracksCopied({ tracks: [{ type: 'video', source: { _encoder: {} } }] }),
    false,
  )
  check(
    'copy assert: no video output tracks → false',
    outputVideoTracksCopied({ tracks: [{ type: 'audio', source: {} }] }),
    false,
  )
  check(
    'copy assert: unknown source class → null (tolerated)',
    outputVideoTracksCopied({ tracks: [{ type: 'video', source: {} }] }),
    null,
  )
  check('copy assert: missing tracks → null', outputVideoTracksCopied({}), null)
  check('copy assert: null output → null', outputVideoTracksCopied(null), null)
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

// 3b) 源码契约（M3 廉价 seek / 暂停保持、stale dispose、视频拷贝断言、安全腾挪）
{
  const src = readFileSync(new URL('../src/utils/mseRemuxPlayer.ts', import.meta.url), 'utf8')
  check(
    'M3: cheap seek inside buffered has no 0.25s proximity limit',
    /if \(started && !seekPending && isTimeBuffered\(video\.buffered, target\)\)/.test(src) &&
      !/Math\.abs\(target - \(video\.currentTime \|\| 0\)\) < 0\.25/.test(src),
    true,
  )
  check(
    'M3: paused state captured before rebuild',
    src.includes('if (!seekPending) wasPausedBeforeRebuild = !!video.paused'),
    true,
  )
  check(
    'M3: rebuild keeps pause instead of conditional play',
    /const keepPaused = forSeek && wasPausedBeforeRebuild/.test(src) &&
      /if \(keepPaused\) \{[\s\S]{0,200}video\.pause\(\)[\s\S]{0,160}\} else \{[\s\S]{0,120}video\.play\(\)/.test(
        src,
      ),
    true,
  )
  check(
    'stale: createPipeline disposes its own Input after every await',
    /const bailIfStale = \(\): void => \{[\s\S]{0,220}inp\.dispose\(\)/.test(src) &&
      (src.match(/bailIfStale\(\)/g) || []).length >= 5,
    true,
  )
  check(
    'video copy assertion: preferred must be real lossless video copy',
    /audioDecision\.transcode && outputVideoTracksCopied\(conv\.output\) === false/.test(src) &&
      src.includes('视频轨被转为重编码'),
    true,
  )
  check(
    'evictBehind: uses safe evictRangeFor',
    src.includes('evictRangeFor(sb.buffered, video.currentTime, trimStart)'),
    true,
  )
  check(
    'evictBehind: no unsafe remove(0, end - 1) fallback',
    /sb\.remove\(\s*0\s*,\s*Math\.max\(0,\s*end\s*-\s*1\)\)/.test(src),
    false,
  )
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
