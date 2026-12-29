// Phase 1 L1 无损 remux 能力判定 / 灰度开关单测。
// 运行：cd user_frontend && node --experimental-strip-types tests/remuxSupport.test.mjs
import { register } from 'node:module'
import assert from 'node:assert'

register('./remuxSupport.hooks.mjs', import.meta.url)

const {
  detectRemuxCaps,
  canRemuxLossless,
  videoRemuxable,
  audioRemuxable,
  defaultAudioStreamOf,
  withRemuxMarker,
  fetchRemuxEnabled,
  __resetRemuxEnabledCache,
  REMUX_CONTAINERS,
} = await import('../src/utils/remuxSupport.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// ---- 平台能力桩 ----
function capsFrom(isTypeSupported, mseApi = 'MediaSource') {
  return { mseApi, isTypeSupported: (mime) => !!isTypeSupported(mime) }
}
// Safari（iOS 17.1+ ManagedMediaSource）：H.264/HEVC + AAC/AC-3/E-AC-3，MP4 内 MP3 不支持
const safariTypes = (mime) => {
  if (mime.includes('avc1')) return true
  if (mime.includes('hvc1') || mime.includes('hev1')) return true
  if (mime.includes('mp4a.40')) return true
  if (mime.includes('ac-3') || mime.includes('ec-3')) return true
  return false
}
const safariCaps = capsFrom(safariTypes, 'ManagedMediaSource')
// Chrome：H.264/AAC/MP3；HEVC 无硬解、AC-3/E-AC-3 不支持
const chromeTypes = (mime) => {
  if (mime.includes('avc1')) return true
  if (mime.includes('hvc1') || mime.includes('hev1')) return false
  if (mime.includes('mp4a.40')) return true
  if (mime.includes('mp3')) return true
  if (mime.includes('ac-3') || mime.includes('ec-3')) return false
  return false
}
const chromeCaps = capsFrom(chromeTypes, 'MediaSource')

function src(over = {}) {
  return {
    Id: 's1',
    Container: 'mkv',
    MediaStreams: [
      { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
      { Index: 1, Type: 'Audio', Codec: 'aac' },
    ],
    ...over,
  }
}

// 1) detectRemuxCaps：ManagedMediaSource 优先；无 MSE 时 isTypeSupported 恒 false；异常静默
{
  const env = {
    ManagedMediaSource: { isTypeSupported: (m) => m.includes('avc1') },
    MediaSource: { isTypeSupported: () => true },
  }
  const caps = detectRemuxCaps(env)
  check('caps: ManagedMediaSource preferred', caps.mseApi, 'ManagedMediaSource')
  check('caps: uses ManagedMediaSource.isTypeSupported', caps.isTypeSupported('video/mp4; codecs="avc1.640028"'), true)
  check('caps: delegated answer false', caps.isTypeSupported('audio/mp4; codecs="ac-3"'), false)

  const caps2 = detectRemuxCaps({ MediaSource: { isTypeSupported: () => true } })
  check('caps: falls back to MediaSource', caps2.mseApi, 'MediaSource')

  const none = detectRemuxCaps({})
  check('caps: no MSE api', none.mseApi, '')
  check('caps: no MSE isTypeSupported false', none.isTypeSupported('video/mp4'), false)

  const throwing = detectRemuxCaps({
    MediaSource: { isTypeSupported: () => { throw new Error('boom') } },
  })
  check('caps: isTypeSupported throw → false', throwing.isTypeSupported('video/mp4'), false)

  // ManagedMediaSource 缺静态 isTypeSupported 时退回 MediaSource 的问询，接口名仍记 ManagedMediaSource
  const mixed = detectRemuxCaps({
    ManagedMediaSource: {},
    MediaSource: { isTypeSupported: (m) => m.includes('avc1') },
  })
  check('caps: ManagedMediaSource api kept', mixed.mseApi, 'ManagedMediaSource')
  check('caps: fallback checker via MediaSource', mixed.isTypeSupported('video/mp4; codecs="avc1.640028"'), true)
}

// 2) 白名单容器与编码
{
  check('containers: mkv/ts/m2ts', ['mkv', 'ts', 'm2ts'].every((c) => REMUX_CONTAINERS.has(c)), true)
  check('containers: mp4 not remux container', REMUX_CONTAINERS.has('mp4'), false)

  check(
    'video: h264 Safari ok',
    videoRemuxable({ Type: 'Video', Codec: 'h264' }, safariCaps),
    true,
  )
  check(
    'video: hevc Safari ok',
    videoRemuxable({ Type: 'Video', Codec: 'hevc', Profile: 'Main 10', BitDepth: 10, Level: 150 }, safariCaps),
    true,
  )
  check(
    'video: hevc Chrome unsupported',
    videoRemuxable({ Type: 'Video', Codec: 'hevc', Profile: 'Main 10', BitDepth: 10 }, chromeCaps),
    false,
  )
  check(
    'video: Dolby Vision hevc rejected even on Safari',
    videoRemuxable({ Type: 'Video', Codec: 'hevc', Profile: 'DOVI' }, safariCaps),
    false,
  )
  check(
    'video: av1 out of L1 whitelist',
    videoRemuxable({ Type: 'Video', Codec: 'av1' }, safariCaps),
    false,
  )

  check('audio: none allowed (video-only)', audioRemuxable(undefined, chromeCaps), true)
  check('audio: aac Chrome ok', audioRemuxable({ Type: 'Audio', Codec: 'aac' }, chromeCaps), true)
  check('audio: mp3 Chrome ok', audioRemuxable({ Type: 'Audio', Codec: 'mp3' }, chromeCaps), true)
  check('audio: ac3 Safari ok', audioRemuxable({ Type: 'Audio', Codec: 'ac3' }, safariCaps), true)
  check('audio: eac3 Safari ok', audioRemuxable({ Type: 'Audio', Codec: 'eac3' }, safariCaps), true)
  check('audio: ac3 Chrome → fallback libmedia', audioRemuxable({ Type: 'Audio', Codec: 'ac3' }, chromeCaps), false)
  check('audio: eac3 Chrome → fallback libmedia', audioRemuxable({ Type: 'Audio', Codec: 'eac3' }, chromeCaps), false)

  // FLAC：即使 MSE/WebCodecs 声称支持也不进 L1 白名单（Safari AudioDecoder 误报 true）
  const lyingCaps = capsFrom(() => true, 'ManagedMediaSource')
  check('audio: flac never in L1 whitelist', audioRemuxable({ Type: 'Audio', Codec: 'flac' }, lyingCaps), false)
  check('audio: dts never in L1 whitelist', audioRemuxable({ Type: 'Audio', Codec: 'dts' }, lyingCaps), false)
  check('audio: truehd never in L1 whitelist', audioRemuxable({ Type: 'Audio', Codec: 'truehd' }, lyingCaps), false)
  check('audio: opus never in L1 whitelist', audioRemuxable({ Type: 'Audio', Codec: 'opus' }, lyingCaps), false)
}

// 3) canRemuxLossless 路由矩阵（Safari vs Chrome、不支持音频回落）
{
  const mk = (over) => canRemuxLossless(src(over), safariCaps)
  check('mkv h264 aac Safari capable', mk().capable, true)
  check('mkv h264 aac Safari reason empty', mk().reason, '')

  const ts = canRemuxLossless(src({ Container: 'ts' }), chromeCaps)
  check('ts h264 aac Chrome capable', ts.capable, true)
  check('ts h264 aac reason', ts.reason, '')

  const safariEac3 = canRemuxLossless(
    src({
      MediaStreams: [
        { Index: 0, Type: 'Video', Codec: 'h264' },
        { Index: 1, Type: 'Audio', Codec: 'eac3' },
      ],
    }),
    safariCaps,
  )
  check('mkv h264 eac3 Safari capable', safariEac3.capable, true)

  const chromeEac3 = canRemuxLossless(
    src({
      MediaStreams: [
        { Index: 0, Type: 'Video', Codec: 'h264' },
        { Index: 1, Type: 'Audio', Codec: 'eac3' },
      ],
    }),
    chromeCaps,
  )
  check('mkv h264 eac3 Chrome fallback', chromeEac3.capable, false)
  check('mkv h264 eac3 Chrome reason', chromeEac3.reason, 'audio-unsupported')
  check('mkv h264 eac3 Chrome audio codec', chromeEac3.audioCodec, 'eac3')

  const hevcChrome = canRemuxLossless(
    src({
      MediaStreams: [
        { Index: 0, Type: 'Video', Codec: 'hevc', Profile: 'Main 10', BitDepth: 10 },
        { Index: 1, Type: 'Audio', Codec: 'aac' },
      ],
    }),
    chromeCaps,
  )
  check('mkv hevc aac Chrome fallback', hevcChrome.capable, false)
  check('mkv hevc aac Chrome reason', hevcChrome.reason, 'video-unsupported')

  const hevcSafari = canRemuxLossless(
    src({
      MediaStreams: [
        { Index: 0, Type: 'Video', Codec: 'hevc', Profile: 'Main 10', BitDepth: 10 },
        { Index: 1, Type: 'Audio', Codec: 'aac' },
      ],
    }),
    safariCaps,
  )
  check('mkv hevc aac Safari capable', hevcSafari.capable, true)

  check('mp4 container fallback', mk({ Container: 'mp4' }).reason, 'container')
  check('empty streams fallback', canRemuxLossless(src({ MediaStreams: [] }), safariCaps).reason, 'no-streams')
  check(
    'no video stream fallback',
    canRemuxLossless(
      src({ MediaStreams: [{ Index: 1, Type: 'Audio', Codec: 'aac' }] }),
      safariCaps,
    ).reason,
    'no-video',
  )
  check(
    'old codec video (mpeg4) fallback',
    canRemuxLossless(
      src({
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'mpeg4' },
          { Index: 1, Type: 'Audio', Codec: 'aac' },
        ],
      }),
      safariCaps,
    ).reason,
    'video-codec',
  )
  check(
    'flac audio fallback on Safari too',
    canRemuxLossless(
      src({
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'flac' },
        ],
      }),
      safariCaps,
    ).reason,
    'audio-unsupported',
  )
  check('no MSE api fallback', canRemuxLossless(src(), detectRemuxCaps({})).reason, 'no-mse-api')
}

// 4) 默认音轨选择：DefaultAudioStreamIndex 优先，否则第一条音频轨
{
  const streams = [
    { Index: 0, Type: 'Video', Codec: 'h264' },
    { Index: 1, Type: 'Audio', Codec: 'aac' },
    { Index: 2, Type: 'Audio', Codec: 'dts' },
  ]
  check('default audio: default index wins', defaultAudioStreamOf(streams, 2)?.Index, 2)
  check('default audio: missing default → first', defaultAudioStreamOf(streams, 99)?.Index, 1)
  check('default audio: none → undefined', defaultAudioStreamOf([{ Index: 0, Type: 'Video', Codec: 'h264' }], 1), undefined)

  // 默认音轨是 aac 时即使另有一条 dts 也走 L1；默认轨是 dts 时回落
  const mixed = src({ MediaStreams: streams, DefaultAudioStreamIndex: 1 })
  check('default audio aac → capable', canRemuxLossless(mixed, safariCaps).capable, true)
  const dtsDefault = src({ MediaStreams: streams, DefaultAudioStreamIndex: 2 })
  check('default audio dts → fallback', canRemuxLossless(dtsDefault, safariCaps).reason, 'audio-unsupported')
}

// 5) withRemuxMarker：保留 query/hash、相对地址保持相对、已有 mse 覆盖为 1、幂等
{
  check(
    'marker: relative with query',
    withRemuxMarker('/emby/Videos/1/stream.mkv?MediaSourceId=a&play_sign=x'),
    '/emby/Videos/1/stream.mkv?MediaSourceId=a&play_sign=x&mse=1',
  )
  check('marker: no query', withRemuxMarker('/emby/Videos/1/stream.mkv'), '/emby/Videos/1/stream.mkv?mse=1')
  check(
    'marker: absolute url',
    withRemuxMarker('https://www.aetrix.love/emby/Videos/1/stream.mkv?a=1#t=3'),
    'https://www.aetrix.love/emby/Videos/1/stream.mkv?a=1&mse=1#t=3',
  )
  check(
    'marker: existing mse overwritten',
    withRemuxMarker('/emby/V?mse=0&a=1'),
    '/emby/V?mse=1&a=1',
  )
  check('marker: idempotent', withRemuxMarker(withRemuxMarker('/emby/V?mse=1')), '/emby/V?mse=1')
  check('marker: empty stays empty', withRemuxMarker(''), '')
}

// 6) fetchRemuxEnabled：正常 true/false、非 2xx、网络异常、超时、缓存与重置
{
  const realFetch = globalThis.fetch
  const calls = []
  let responder = async () => ({ ok: true, json: async () => ({ enabled: true }) })

  globalThis.fetch = async (url, init) => {
    calls.push({ url, hasSignal: !!init?.signal })
    return responder(url, init)
  }

  __resetRemuxEnabledCache()
  calls.length = 0
  responder = async () => ({ ok: true, json: async () => ({ enabled: true }) })
  check('flag: enabled true', await fetchRemuxEnabled(), true)
  check('flag: endpoint /api/site/web-remux', calls[0].url, '/api/site/web-remux')
  check('flag: abort signal passed', calls[0].hasSignal, true)
  await fetchRemuxEnabled()
  check('flag: cached page-level (single fetch)', calls.length, 1)

  __resetRemuxEnabledCache()
  responder = async () => ({ ok: true, json: async () => ({ enabled: false }) })
  check('flag: enabled false', await fetchRemuxEnabled(), false)

  __resetRemuxEnabledCache()
  responder = async () => ({ ok: true, json: async () => ({ enabled: 'yes' }) })
  check('flag: non-boolean → false', await fetchRemuxEnabled(), false)

  __resetRemuxEnabledCache()
  responder = async () => ({ ok: false, status: 404, json: async () => ({ enabled: true }) })
  check('flag: 404 → false', await fetchRemuxEnabled(), false)

  __resetRemuxEnabledCache()
  responder = async () => { throw new Error('network down') }
  check('flag: network error → false', await fetchRemuxEnabled(), false)

  __resetRemuxEnabledCache()
  responder = async () => ({ ok: true, json: async () => { throw new Error('bad json') } })
  check('flag: bad json → false', await fetchRemuxEnabled(), false)

  __resetRemuxEnabledCache()
  responder = async (_url, init) =>
    await new Promise((_, reject) => {
      init.signal.addEventListener('abort', () => reject(new Error('aborted')))
    })
  const originalSetTimeout = globalThis.setTimeout
  globalThis.setTimeout = (fn) => originalSetTimeout(fn, 5)
  try {
    check('flag: timeout abort → false', await fetchRemuxEnabled(), false)
  } finally {
    globalThis.setTimeout = originalSetTimeout
  }

  globalThis.fetch = realFetch
  __resetRemuxEnabledCache()
}

console.log(`\nremuxSupport: ${passed} passed`)
