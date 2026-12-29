// Phase 1 L1 无损 remux 能力判定 / 灰度开关 + Phase 2 音轨方案（copy/transcode）单测。
// 运行：cd user_frontend && node --experimental-strip-types tests/remuxSupport.test.mjs
import { register } from 'node:module'
import assert from 'node:assert'

register('./remuxSupport.hooks.mjs', import.meta.url)

const {
  detectRemuxCaps,
  canRemuxLossless,
  videoRemuxable,
  audioRemuxable,
  audioRemuxMode,
  hasTranscodableAudioTarget,
  remuxAudioWasmExtension,
  buildRemuxMime,
  defaultAudioStreamOf,
  withRemuxMarker,
  fetchRemuxEnabled,
  __resetRemuxEnabledCache,
  REMUX_CONTAINERS,
  REMUX_AUDIO_WASM_EXTENSIONS,
  REMUX_TRANSCODE_AUDIO_TARGETS,
} = await import('../src/utils/remuxSupport.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// ---- 平台能力桩 ----
function capsFrom(isTypeSupported, mseApi = 'MediaSource', hasAudioEncoder = true) {
  return {
    mseApi,
    isTypeSupported: (mime) => !!isTypeSupported(mime),
    hasAudioEncoder,
  }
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
// Chrome
const chromeNoEncoderCaps = capsFrom(chromeTypes, 'MediaSource', false)
// Chrome 桌面 Linux 实测：MSE 支持 AAC + Opus，但只有 Opus 编码器（AAC 编码器不缺，见 decideRemuxAudio 单测）
const chromeLinuxTypes = (mime) => {
  if (mime.includes('avc1')) return true
  if (mime.includes('mp4a.40')) return true
  if (mime.includes('codecs="opus"') || mime.includes(', opus')) return true
  return false
}
// Safari 18 及以下：有 ManagedMediaSource，但没有 WebCodecs AudioEncoder
const safariNoEncoderCaps = capsFrom(safariTypes, 'ManagedMediaSource', false)
// 平台 MSE 既不会拷 AC-3/E-AC-3、也不认 AAC/Opus（例如极简 WebView）：转码出口全无
const noTranscodeTargetTypes = (mime) => {
  if (mime.includes('avc1')) return true
  return false
}
const noTranscodeTargetCaps = capsFrom(noTranscodeTargetTypes, 'MediaSource')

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
  check('caps: no AudioEncoder in env → false', none.hasAudioEncoder, false)
  const withEnc = detectRemuxCaps({ AudioEncoder: function AudioEncoder() {} })
  check('caps: AudioEncoder function detected', withEnc.hasAudioEncoder, true)
  check('caps: AudioEncoder non-function → false', detectRemuxCaps({ AudioEncoder: {} }).hasAudioEncoder, false)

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
  check('audio: ac3 Chrome not natively copyable', audioRemuxable({ Type: 'Audio', Codec: 'ac3' }, chromeCaps), false)
  check('audio: eac3 Chrome not natively copyable', audioRemuxable({ Type: 'Audio', Codec: 'eac3' }, chromeCaps), false)

  // FLAC：即使 MSE/WebCodecs 声称支持也不进 L1 白名单（Safari AudioDecoder 误报 true）
  const lyingCaps = capsFrom(() => true, 'ManagedMediaSource')
  check('audio: flac never natively copyable', audioRemuxable({ Type: 'Audio', Codec: 'flac' }, lyingCaps), false)
  check('audio: dts never natively copyable', audioRemuxable({ Type: 'Audio', Codec: 'dts' }, lyingCaps), false)
  check('audio: truehd never natively copyable', audioRemuxable({ Type: 'Audio', Codec: 'truehd' }, lyingCaps), false)
  check('audio: opus never natively copyable', audioRemuxable({ Type: 'Audio', Codec: 'opus' }, lyingCaps), false)

  // Phase 2 扩展映射：ac3/eac3→ac3、dts（含 dca/dtshd 归一）→dts、truehd→truehd；其余 ''
  check('wasm ext: ac3', remuxAudioWasmExtension('ac3'), 'ac3')
  check('wasm ext: eac3', remuxAudioWasmExtension('eac3'), 'ac3')
  check('wasm ext: dts', remuxAudioWasmExtension('dts'), 'dts')
  check('wasm ext: dca alias → dts', remuxAudioWasmExtension('dca'), 'dts')
  check('wasm ext: dtshd alias → dts', remuxAudioWasmExtension('dtshd'), 'dts')
  check('wasm ext: truehd', remuxAudioWasmExtension('truehd'), 'truehd')
  check('wasm ext: aac none', remuxAudioWasmExtension('aac'), '')
  check('wasm ext: flac none', remuxAudioWasmExtension('flac'), '')
  check('wasm ext map keys', Object.keys(REMUX_AUDIO_WASM_EXTENSIONS).sort(), ['ac3', 'dts', 'eac3', 'truehd'])

  // 音频方案矩阵：原生可拷 copy；Chrome 上的 ac3/eac3/dts/truehd 走 transcode；flac/opus 仍 unsupported
  check('mode: none → copy', audioRemuxMode(undefined, chromeCaps), 'copy')
  check('mode: aac Chrome → copy', audioRemuxMode({ Type: 'Audio', Codec: 'aac' }, chromeCaps), 'copy')
  check('mode: ac3 Safari → copy', audioRemuxMode({ Type: 'Audio', Codec: 'ac3' }, safariCaps), 'copy')
  check('mode: eac3 Safari → copy', audioRemuxMode({ Type: 'Audio', Codec: 'eac3' }, safariCaps), 'copy')
  check('mode: ac3 Chrome → transcode', audioRemuxMode({ Type: 'Audio', Codec: 'ac3' }, chromeCaps), 'transcode')
  check('mode: eac3 Chrome → transcode', audioRemuxMode({ Type: 'Audio', Codec: 'eac3' }, chromeCaps), 'transcode')
  check('mode: dts Chrome → transcode', audioRemuxMode({ Type: 'Audio', Codec: 'dts' }, chromeCaps), 'transcode')
  check('mode: truehd Chrome → transcode', audioRemuxMode({ Type: 'Audio', Codec: 'truehd' }, chromeCaps), 'transcode')
  check('mode: dts Safari 26 (AudioEncoder) → transcode', audioRemuxMode({ Type: 'Audio', Codec: 'dts' }, safariCaps), 'transcode')
  check('mode: truehd Safari 26 (AudioEncoder) → transcode', audioRemuxMode({ Type: 'Audio', Codec: 'truehd' }, safariCaps), 'transcode')
  check('mode: dts Safari 18 (no AudioEncoder) → unsupported', audioRemuxMode({ Type: 'Audio', Codec: 'dts' }, safariNoEncoderCaps), 'unsupported')
  check('mode: ac3 Chrome no AudioEncoder → unsupported', audioRemuxMode({ Type: 'Audio', Codec: 'ac3' }, chromeNoEncoderCaps), 'unsupported')
  check('mode: ac3 Chrome no transcode target → unsupported', audioRemuxMode({ Type: 'Audio', Codec: 'ac3' }, noTranscodeTargetCaps), 'unsupported')
  check('mode: flac Chrome → unsupported', audioRemuxMode({ Type: 'Audio', Codec: 'flac' }, chromeCaps), 'unsupported')
  check('mode: opus Chrome → unsupported', audioRemuxMode({ Type: 'Audio', Codec: 'opus' }, chromeCaps), 'unsupported')
  check('mode: aac unknown codec → unsupported', audioRemuxMode({ Type: 'Audio', Codec: '' }, chromeCaps), 'unsupported')

  // 转码出口判据：有 AudioEncoder 且 MSE 认 AAC（首选）或 Opus（Chrome Linux）之一
  check('target: chrome has target', hasTranscodableAudioTarget(chromeCaps), true)
  check('target: chrome Linux (aac+opus mse) has target', hasTranscodableAudioTarget(capsFrom(chromeLinuxTypes)), true)
  check('target: safari has target', hasTranscodableAudioTarget(safariCaps), true)
  check('target: no AudioEncoder → false', hasTranscodableAudioTarget(chromeNoEncoderCaps), false)
  check('target: no aac/opus in MSE → false', hasTranscodableAudioTarget(noTranscodeTargetCaps), false)
  check('target: undefined AudioEncoder treated unknown (true)', hasTranscodableAudioTarget({ mseApi: 'MediaSource', isTypeSupported: chromeTypes }), true)
  check('targets: aac first then opus', REMUX_TRANSCODE_AUDIO_TARGETS.map((t) => t.codec), ['aac', 'opus'])

  // mime 拼装（buildRemuxMime 已迁 remuxSupport，mseRemuxPlayer 仍二次导出）
  check('mime: video + audio', buildRemuxMime('avc1.64001F', 'mp4a.40.2'), 'video/mp4; codecs="avc1.64001F, mp4a.40.2"')
  check('mime: video only', buildRemuxMime('hvc1.2.4.L150.B0', null), 'video/mp4; codecs="hvc1.2.4.L150.B0"')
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

  // Phase 2：Chrome 上 eac3 不再回落 → 走按需 @mediabunny/ac3 转码
  const chromeEac3 = canRemuxLossless(
    src({
      MediaStreams: [
        { Index: 0, Type: 'Video', Codec: 'h264' },
        { Index: 1, Type: 'Audio', Codec: 'eac3' },
      ],
    }),
    chromeCaps,
  )
  check('mkv h264 eac3 Chrome capable (transcode)', chromeEac3.capable, true)
  check('mkv h264 eac3 Chrome reason', chromeEac3.reason, '')
  check('mkv h264 eac3 Chrome audio codec', chromeEac3.audioCodec, 'eac3')
  check('mkv h264 eac3 Chrome audioMode', chromeEac3.audioMode, 'transcode')
  check('mkv h264 eac3 Chrome audioExtension', chromeEac3.audioExtension, 'ac3')

  // Safari 原生可拷 AC-3/E-AC-3 → copy，不加载扩展
  check('mkv h264 eac3 Safari audioMode copy', safariEac3.audioMode, 'copy')
  check('mkv h264 eac3 Safari audioExtension empty', safariEac3.audioExtension, '')
  check('mkv h264 aac Safari audioMode copy', mk().audioMode, 'copy')

  const audioOnly = (codec) =>
    src({
      MediaStreams: [
        { Index: 0, Type: 'Video', Codec: 'h264' },
        { Index: 1, Type: 'Audio', Codec: codec },
      ],
    })
  const chromeAc3 = canRemuxLossless(audioOnly('ac3'), chromeCaps)
  check('mkv h264 ac3 Chrome capable (transcode)', chromeAc3.capable, true)
  check('mkv h264 ac3 Chrome audioExtension ac3', chromeAc3.audioExtension, 'ac3')
  const chromeDts = canRemuxLossless(audioOnly('dts'), chromeCaps)
  check('mkv h264 dts Chrome capable (transcode)', chromeDts.capable, true)
  check('mkv h264 dts Chrome audioMode', chromeDts.audioMode, 'transcode')
  check('mkv h264 dts Chrome audioExtension dts', chromeDts.audioExtension, 'dts')
  const chromeTruehd = canRemuxLossless(audioOnly('truehd'), chromeCaps)
  check('mkv h264 truehd Chrome capable (transcode)', chromeTruehd.capable, true)
  check('mkv h264 truehd Chrome audioExtension truehd', chromeTruehd.audioExtension, 'truehd')

  // 旧 Safari（无 AudioEncoder）：dts/truehd 明确回落，AC-3/E-AC-3 仍原生拷贝
  const safariOldDts = canRemuxLossless(audioOnly('dts'), safariNoEncoderCaps)
  check('mkv h264 dts Safari 18 fallback', safariOldDts.capable, false)
  check('mkv h264 dts Safari 18 reason', safariOldDts.reason, 'audio-unsupported')
  check('mkv h264 dts Safari 18 audioExtension cleared', safariOldDts.audioExtension, '')
  check('mkv h264 eac3 Safari 18 still copy', canRemuxLossless(audioOnly('eac3'), safariNoEncoderCaps).capable, true)

  // 无转码出口（无 AAC/Opus）时 ac3 仍 audio-unsupported
  const noTargetAc3 = canRemuxLossless(audioOnly('ac3'), noTranscodeTargetCaps)
  check('mkv h264 ac3 no target fallback', noTargetAc3.capable, false)
  check('mkv h264 ac3 no target reason', noTargetAc3.reason, 'audio-unsupported')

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

  // 默认音轨是 aac 时即使另有一条 dts 也走 L1 拷贝；默认轨是 dts 时：
  // Safari 26+（有 AudioEncoder）走 dts 扩展转码，旧 Safari 无 AudioEncoder 才回落
  const mixed = src({ MediaStreams: streams, DefaultAudioStreamIndex: 1 })
  check('default audio aac → capable', canRemuxLossless(mixed, safariCaps).capable, true)
  check('default audio aac → copy despite other dts', canRemuxLossless(mixed, safariCaps).audioMode, 'copy')
  const dtsDefault = src({ MediaStreams: streams, DefaultAudioStreamIndex: 2 })
  const dtsDefaultSafari = canRemuxLossless(dtsDefault, safariCaps)
  check('default audio dts Safari 26 → transcode dts', dtsDefaultSafari.capable, true)
  check('default audio dts Safari 26 extension', dtsDefaultSafari.audioExtension, 'dts')
  check('default audio dts Safari 18 → fallback', canRemuxLossless(dtsDefault, safariNoEncoderCaps).reason, 'audio-unsupported')
  check('default audio dts Chrome → transcode dts', canRemuxLossless(dtsDefault, chromeCaps).audioExtension, 'dts')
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
