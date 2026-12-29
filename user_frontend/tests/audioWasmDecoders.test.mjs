// Phase 2 按需音频 WASM 解码扩展：音轨决策（decideRemuxAudio）、按需加载门控、
// 加载失败回落契约、许可/分包/首屏纪律单测。
// 运行：cd user_frontend && node --experimental-strip-types tests/audioWasmDecoders.test.mjs
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync, existsSync, readdirSync } from 'node:fs'

register('./remuxSupport.hooks.mjs', import.meta.url)

const {
  decideRemuxAudio,
  loadAudioWasmDecoder,
  __setAudioWasmLoadersForTest,
  __resetRemuxAudioEncoderProbeCacheForTest,
  REMUX_TRANSCODE_NUMBER_OF_CHANNELS,
  REMUX_TRANSCODE_SAMPLE_RATE,
} = await import('../src/utils/audioWasmDecoders.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
async function checkRejects(name, promise, pattern) {
  let err = null
  try {
    await promise
  } catch (e) {
    err = e
  }
  assert.ok(err instanceof Error, `${name}: expected rejection, got ${err}`)
  if (pattern) {
    assert.match(err.message, pattern, `${name}: message=${err.message}`)
  }
  passed += 1
  console.log(`PASS ${name}`)
}

const V = 'avc1.640028'
const AAC_PARAM = 'mp4a.40.2'

// 音频参数串匹配：必须匹配 mime 里 codecs="…" 的音频项（不能拿视频串整段 includes）
function mseAudio(okAudio) {
  return (mime) => mime.includes(V) && okAudio.some((a) => mime.includes(a))
}

// ---- 1) 原生可拷贝：绝不加载扩展、不调用编码器 ----
{
  const loaded = []
  const encoded = []
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam: AAC_PARAM,
    audioCodecName: 'aac',
    isTypeSupported: mseAudio([AAC_PARAM]),
    canEncodeAudio: async (codec) => {
      encoded.push(codec)
      return true
    },
    loadDecoder: async (ext) => {
      loaded.push(ext)
    },
  })
  check('native aac: mime', d.mime, `video/mp4; codecs="${V}, ${AAC_PARAM}"`)
  check('native aac: no transcode plan', d.transcode, null)
  check('native aac: no extension loaded', loaded, [])
  check('native aac: no encoder probe', encoded, [])
}

// Safari 原生认 AC-3/E-AC-3（copy），同样不加载 @mediabunny/ac3
{
  const loaded = []
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam: 'ec-3',
    audioCodecName: 'eac3',
    isTypeSupported: mseAudio([AAC_PARAM, 'ac-3', 'ec-3']),
    canEncodeAudio: async () => true,
    loadDecoder: async (ext) => {
      loaded.push(ext)
    },
  })
  check('safari eac3 copy: mime', d.mime, `video/mp4; codecs="${V}, ec-3"`)
  check('safari eac3 copy: transcode null', d.transcode, null)
  check('safari eac3 copy: no extension loaded', loaded, [])
}

// 平台没有静态 isTypeSupported（个别 ManagedMediaSource）：按支持处理，不加载扩展
{
  const loaded = []
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam: 'ac-3',
    audioCodecName: 'ac3',
    isTypeSupported: null,
    canEncodeAudio: async () => true,
    loadDecoder: async (ext) => {
      loaded.push(ext)
    },
  })
  check('no isTypeSupported: copy assumes supported', d.transcode, null)
  check('no isTypeSupported: no extension loaded', loaded, [])
}

// 无音轨：视频单轨 mime；MSE 不认视频 mime 时抛错
{
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam: null,
    audioCodecName: '',
    isTypeSupported: (mime) => mime === `video/mp4; codecs="${V}"`,
    canEncodeAudio: async () => true,
  })
  check('video only: mime', d.mime, `video/mp4; codecs="${V}"`)
  check('video only: transcode null', d.transcode, null)

  await checkRejects(
    'video only unsupported mse rejects',
    decideRemuxAudio({
      videoCodecParam: 'hvc1.2.4.L150.B0',
      audioCodecParam: null,
      audioCodecName: '',
      isTypeSupported: (mime) => mime === `video/mp4; codecs="${V}"`,
      canEncodeAudio: async () => true,
    }),
    /浏览器 MSE 不支持/,
  )
}

// ---- 2) Chrome：AC-3 / E-AC-3 / DTS / TrueHD → 各自扩展 + AAC 转码计划 ----
const chromeMse = mseAudio([AAC_PARAM, 'opus']) // 不认 ac-3/ec-3/dts/truehd
for (const [audioCodecParam, audioCodecName, ext] of [
  ['ac-3', 'ac3', 'ac3'],
  ['ec-3', 'eac3', 'ac3'],
  ['dts', 'dts', 'dts'],
  ['truehd', 'truehd', 'truehd'],
]) {
  __resetRemuxAudioEncoderProbeCacheForTest()
  const loaded = []
  const encodedCalls = []
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam,
    audioCodecName,
    isTypeSupported: chromeMse,
    canEncodeAudio: async (codec, cfg) => {
      encodedCalls.push({ codec, cfg })
      return true
    },
    loadDecoder: async (e) => {
      loaded.push(e)
    },
  })
  check(`chrome ${audioCodecName}: loads only @mediabunny/${ext}`, loaded, [ext])
  check(`chrome ${audioCodecName}: mime aac`, d.mime, `video/mp4; codecs="${V}, ${AAC_PARAM}"`)
  check(`chrome ${audioCodecName}: codec aac`, d.transcode?.codec, 'aac')
  check(`chrome ${audioCodecName}: codecParam`, d.transcode?.codecParam, AAC_PARAM)
  check(`chrome ${audioCodecName}: bitrate 192k`, d.transcode?.bitrate, 192000)
  check(`chrome ${audioCodecName}: 2ch downmix`, d.transcode?.numberOfChannels, 2)
  check(`chrome ${audioCodecName}: 48kHz resample`, d.transcode?.sampleRate, 48000)
  check(`chrome ${audioCodecName}: encoder probe is aac 2ch/48k`, encodedCalls, [
    { codec: 'aac', cfg: { numberOfChannels: 2, sampleRate: 48000, bitrate: 192000 } },
  ])
}

// ---- 3) 编码器选择：无 AAC 编码器（Chrome 桌面 Linux）→ 退到 MP4 内 Opus ----
{
  __resetRemuxAudioEncoderProbeCacheForTest()
  const loaded = []
  const encodedCalls = []
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam: 'ac-3',
    audioCodecName: 'ac3',
    isTypeSupported: chromeMse,
    canEncodeAudio: async (codec, cfg) => {
      encodedCalls.push({ codec, cfg })
      return codec === 'opus' // Linux Chrome：AAC 编码器 unsupported，Opus 可用
    },
    loadDecoder: async (ext) => {
      loaded.push(ext)
    },
  })
  check('linux chrome: ac3 extension loaded', loaded, ['ac3'])
  check('linux chrome: falls back to opus target', d.transcode?.codec, 'opus')
  check('linux chrome: opus codecParam', d.transcode?.codecParam, 'opus')
  check('linux chrome: opus bitrate 128k', d.transcode?.bitrate, 128000)
  check('linux chrome: mime opus', d.mime, `video/mp4; codecs="${V}, opus"`)
  check('linux chrome: probes aac then opus', encodedCalls.map((c) => c.codec), ['aac', 'opus'])
}

// MSE 不认 AAC 目标 mime（只认 opus）：直接跳过 aac 的编码探测，选 opus
{
  __resetRemuxAudioEncoderProbeCacheForTest()
  const encodedCalls = []
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam: 'dts',
    audioCodecName: 'dts',
    isTypeSupported: mseAudio(['opus']),
    canEncodeAudio: async (codec) => {
      encodedCalls.push(codec)
      return true
    },
    loadDecoder: async () => {},
  })
  check('mse no aac target: picks opus', d.transcode?.codec, 'opus')
  check('mse no aac target: never probes aac encoder', encodedCalls, ['opus'])
}

// 两个编码器都不可用：先探到无编码器 → 在加载 WASM 扩展之前就抛错→ 调用方回落，绝不白下分片
{
  __resetRemuxAudioEncoderProbeCacheForTest()
  const loaded = []
  let err = null
  try {
    await decideRemuxAudio({
      videoCodecParam: V,
      audioCodecParam: 'truehd',
      audioCodecName: 'truehd',
      isTypeSupported: chromeMse,
      canEncodeAudio: async () => {
        throw new Error('NotSupportedError')
      },
      loadDecoder: async (ext) => {
        loaded.push(ext)
      },
    })
  } catch (e) {
    err = e
  }
  assert.ok(err instanceof Error, 'no encoder available rejects')
  assert.match(err.message, /没有可用的音频转码编码器/, `message=${err.message}`)
  assert.match(err.message, /aac:encoder, opus:encoder/, `message=${err.message}`)
  passed += 1
  console.log('PASS no encoder available rejects before loading decoder')
  check('no encoder: truehd decoder never loaded (no wasted WASM chunk)', loaded, [])
}

// 编码器先探后载：探测在 loadDecoder 之前；探测结果（可用/不可用）按目标编码缓存
{
  __resetRemuxAudioEncoderProbeCacheForTest()
  const order = []
  const probes = []
  const loaded = []
  const run = (ok) =>
    decideRemuxAudio({
      videoCodecParam: V,
      audioCodecParam: 'ac-3',
      audioCodecName: 'ac3',
      isTypeSupported: chromeMse,
      canEncodeAudio: async (codec) => {
        probes.push(codec)
        order.push(`probe:${codec}`)
        return ok
      },
      loadDecoder: async (ext) => {
        loaded.push(ext)
        order.push(`load:${ext}`)
      },
    })

  // 可用：先 probe aac 再 load ac3；第二次同目标直接命中缓存不再 probe
  const d1 = await run(true)
  check('order: probe before load', order, ['probe:aac', 'load:ac3'])
  check('cache: aac selected', d1.transcode?.codec, 'aac')
  await run(true)
  check('cache: positive probe cached (no second probe)', probes, ['aac'])
  check('cache: decoder load still requested per decision', loaded, ['ac3', 'ac3'])

  // 不可用：aac 探测 false 也被缓存，第二次不再 probe aac；两者都失败且不加载扩展
  __resetRemuxAudioEncoderProbeCacheForTest()
  const probes2 = []
  const loaded2 = []
  const runFail = () =>
    decideRemuxAudio({
      videoCodecParam: V,
      audioCodecParam: 'ac-3',
      audioCodecName: 'ac3',
      isTypeSupported: chromeMse,
      canEncodeAudio: async (codec) => {
        probes2.push(codec)
        return false
      },
      loadDecoder: async (ext) => {
        loaded2.push(ext)
      },
    })
  await checkRejects('cache: no encoder rejects (1st)', runFail(), /没有可用的音频转码编码器/)
  check('cache: probes aac then opus', probes2, ['aac', 'opus'])
  check('cache: no decoder loaded when no encoder', loaded2, [])
  await checkRejects('cache: no encoder rejects (2nd)', runFail(), /没有可用的音频转码编码器/)
  check('cache: negative probes cached (no extra probe calls)', probes2, ['aac', 'opus'])
}

// ---- 4) 安全回落：扩展加载失败 / 未登记编码 / MSE 抛异常 ----
{
  __resetRemuxAudioEncoderProbeCacheForTest()
  let encProbed = false
  await checkRejects(
    'decoder load failure propagates',
    decideRemuxAudio({
      videoCodecParam: V,
      audioCodecParam: 'ac-3',
      audioCodecName: 'ac3',
      isTypeSupported: chromeMse,
      canEncodeAudio: async () => {
        encProbed = true
        return true
      },
      loadDecoder: async (ext) => {
        throw new Error(`@mediabunny/${ext} chunk 404`)
      },
    }),
    /chunk 404/,
  )
  check('decoder load failure: encoder probed first (then decoder load fails)', encProbed, true)

  const loaded = []
  await checkRejects(
    'unsupported codec (flac) rejects without loading any decoder',
    decideRemuxAudio({
      videoCodecParam: V,
      audioCodecParam: 'fLaC',
      audioCodecName: 'flac',
      isTypeSupported: chromeMse,
      canEncodeAudio: async () => true,
      loadDecoder: async (ext) => {
        loaded.push(ext)
      },
    }),
    /浏览器 MSE 不支持/,
  )
  check('unsupported codec: no decoder loaded', loaded, [])

  // isTypeSupported 抛异常 → 视为不支持 → 走可转码扩展
  __resetRemuxAudioEncoderProbeCacheForTest()
  let threw = 0
  const d = await decideRemuxAudio({
    videoCodecParam: V,
    audioCodecParam: 'ac-3',
    audioCodecName: 'ac3',
    isTypeSupported: (mime) => {
      if (mime.includes('ac-3')) {
        threw += 1
        throw new Error('boom')
      }
      return mime.includes('avc1') || mime.includes(AAC_PARAM)
    },
    canEncodeAudio: async () => true,
    loadDecoder: async () => {},
  })
  check('isTypeSupported throws → still transcodes ac3', d.transcode?.codec, 'aac')
  check('isTypeSupported throw was exercised', threw > 0, true)
}

// ---- 5) loadAudioWasmDecoder：按扩展独立加载、成功缓存、失败清缓存可重试 ----
{
  await __setAudioWasmLoadersForTest({
    ac3: async () => {
      calls.push('ac3')
    },
    dts: async () => {
      calls.push('dts')
    },
  })
  const calls = []
  await loadAudioWasmDecoder('ac3')
  await loadAudioWasmDecoder('ac3')
  check('loader: ac3 loaded once then cached', calls, ['ac3'])
  await loadAudioWasmDecoder('dts')
  check('loader: dts independent of ac3 cache', calls, ['ac3', 'dts'])

  // 失败清缓存：同扩展下一次可重试；错误信息带扩展名
  await __setAudioWasmLoadersForTest({
    truehd: async () => {
      failCalls += 1
      if (failCalls === 1) throw new Error('chunk load error')
    },
  })
  let failCalls = 0
  await checkRejects(
    'loader: failure rejects with extension name',
    loadAudioWasmDecoder('truehd'),
    /@mediabunny\/truehd 加载失败.*chunk load error/,
  )
  await loadAudioWasmDecoder('truehd')
  check('loader: retry after failure succeeds', failCalls, 2)
  await loadAudioWasmDecoder('truehd')
  check('loader: retry result cached', failCalls, 2)

  __setAudioWasmLoadersForTest(null)
  check('constants: 2ch / 48k', [REMUX_TRANSCODE_NUMBER_OF_CHANNELS, REMUX_TRANSCODE_SAMPLE_RATE], [2, 48000])
}

// ---- 6) 源码契约：三个扩展各自动态 import、无静态运行时 import、无 AGPL ----
{
  const decoderSrc = readFileSync(new URL('../src/utils/audioWasmDecoders.ts', import.meta.url), 'utf8')
  for (const pkg of ['@mediabunny/ac3', '@mediabunny/dts', '@mediabunny/truehd']) {
    const re = new RegExp(`import\\(\\s*['"]${pkg.replace('/', '\\/')}['"]\\s*\\)`)
    check(`decoders: dynamic import ${pkg}`, re.test(decoderSrc), true)
  }
  check('decoders: registerAc3Decoder called', /registerAc3Decoder\(\)/.test(decoderSrc), true)
  check('decoders: registerDtsDecoder called', /registerDtsDecoder\(\)/.test(decoderSrc), true)
  check('decoders: registerTrueHdDecoder called', /registerTrueHdDecoder\(\)/.test(decoderSrc), true)
  const staticRuntime = decoderSrc
    .split('\n')
    .filter((line) => !line.trim().startsWith('*') && !line.trim().startsWith('//'))
    .filter(
      (line) =>
        /^\s*import\s+(?!type\b)/.test(line) &&
        /@mediabunny\/|['"]mediabunny['"]/.test(line),
    )
  check('decoders: no static runtime import of mediabunny/audio packages', staticRuntime, [])
  check('decoders: no AGPL packages', /@matroska-js|mkvplayer/.test(decoderSrc), false)

  const playerSrc = readFileSync(new URL('../src/utils/mseRemuxPlayer.ts', import.meta.url), 'utf8')
  check('player: uses decideRemuxAudio', playerSrc.includes('decideRemuxAudio'), true)
  check('player: uses loadAudioWasmDecoder', playerSrc.includes('loadAudioWasmDecoder'), true)
  check(
    'player: does not import @mediabunny/* extensions directly',
    /import\(\s*['"]@mediabunny\//.test(playerSrc),
    false,
  )
  check(
    'player: no static runtime import of audio extension packages',
    playerSrc
      .split('\n')
      .filter((line) => !line.trim().startsWith('*') && !line.trim().startsWith('//'))
      .filter((line) => /^\s*import\s+(?!type\b)/.test(line) && /@mediabunny\//.test(line)),
    [],
  )
  check(
    'player: copy mode preferred only when audio transcode (video stays lossless forced)',
    /copy:\s*\{\s*mode:\s*audioDecision\.transcode\s*\?\s*'preferred'\s*:\s*'forced'\s*\}/.test(playerSrc),
    true,
  )
  check(
    'player: audio transcode options applied only for transcode plan',
    /if \(audioDecision\.transcode\)\s*\{\s*convOptions\.audio = \{[\s\S]*?codec: audioDecision\.transcode\.codec/.test(playerSrc),
    true,
  )
  check(
    'player: encoder probe uses mediabunny canEncodeAudio + Quality',
    playerSrc.includes('mod.canEncodeAudio(codec') && playerSrc.includes('new mod.Quality({ bitrate: cfg.bitrate })'),
    true,
  )

  // 只有 mseRemuxPlayer 引用 audioWasmDecoders（确保不会被打进首屏/入口链）
  const utilsDir = new URL('../src/', import.meta.url)
  const importers = []
  const walk = (dir) => {
    for (const ent of readdirSync(dir, { withFileTypes: true })) {
      const p = new URL(`${ent.name}${ent.isDirectory() ? '/' : ''}`, dir)
      if (ent.isDirectory()) walk(p)
      else if (/\.(ts|vue)$/.test(ent.name)) {
        if (readFileSync(p, 'utf8').includes("from './audioWasmDecoders'") || readFileSync(p, 'utf8').includes("from '@/utils/audioWasmDecoders'")) {
          importers.push(p.pathname.split('/src/')[1])
        }
      }
    }
  }
  walk(utilsDir)
  check('decoders: imported only by mseRemuxPlayer (never entry/first screen)', importers, ['utils/mseRemuxPlayer.ts'])
}

// ---- 7) 构建配置 / 分包契约：三个扩展各自独立懒加载块、首屏不打包 ----
{
  const vite = readFileSync(new URL('../vite.config.ts', import.meta.url), 'utf8')
  check('vite: ac3 isolated chunk', vite.includes("node_modules/@mediabunny/ac3/") && vite.includes("return 'media-audio-ac3'"), true)
  check('vite: dts isolated chunk', vite.includes("node_modules/@mediabunny/dts/") && vite.includes("return 'media-audio-dts'"), true)
  check('vite: truehd isolated chunk', vite.includes("node_modules/@mediabunny/truehd/") && vite.includes("return 'media-audio-truehd'"), true)
  check('vite: mediabunny chunk still isolated', vite.includes("return 'media-remux'"), true)
  check(
    'vite: preload helper pinned into first-screen vue-vendor (prevents audio chunk hoisting)',
    /id\.includes\('vite\/preload-helper'\)[\s\S]{0,120}return 'vue-vendor'/.test(vite),
    true,
  )

  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  const mountBlock = wpv.slice(wpv.indexOf('onMounted('), wpv.indexOf('onUnmounted('))
  check(
    'view: onMounted does not preload audio WASM extensions',
    /audioWasmDecoders|loadAudioWasmDecoder|@mediabunny/.test(mountBlock),
    false,
  )
}

// ---- 8) 依赖 pin / 许可声明 / 第三方通知 ----
{
  const pkg = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8'))
  for (const p of ['@mediabunny/ac3', '@mediabunny/dts', '@mediabunny/truehd', 'mediabunny']) {
    check(`package: ${p} exact pinned 1.66.8`, pkg.dependencies[p], '1.66.8')
    const pj = new URL(`../node_modules/${p}/package.json`, import.meta.url)
    if (existsSync(pj)) {
      const meta = JSON.parse(readFileSync(pj, 'utf8'))
      check(`license: ${p} package.json license MPL-2.0`, meta.license, 'MPL-2.0')
    }
  }
  check('package: no AGPL remux package', /@matroska-js\/remux/.test(JSON.stringify(pkg)), false)

  check('license: mediabunny MPL-2.0 full text published', existsSync(new URL('../public/licenses/mediabunny-MPL-2.0.txt', import.meta.url)), true)
  check('license: FFmpeg LGPL-2.1 text published for audio extensions', existsSync(new URL('../public/licenses/mediabunny-audio-ffmpeg-LGPL-2.1.txt', import.meta.url)), true)
  check('license: FFmpeg notice published for audio extensions', existsSync(new URL('../public/licenses/mediabunny-audio-ffmpeg-LICENSE.md', import.meta.url)), true)

  const notices = readFileSync(new URL('../public/licenses/THIRD-PARTY-NOTICES.txt', import.meta.url), 'utf8')
  for (const [p, chunk] of [
    ['@mediabunny/ac3', 'media-audio-ac3-'],
    ['@mediabunny/dts', 'media-audio-dts-'],
    ['@mediabunny/truehd', 'media-audio-truehd-'],
  ]) {
    check(`notices: ${p} registered MPL-2.0`, notices.includes(p) && notices.includes('MPL-2.0'), true)
    check(`notices: ${p} lazy chunk documented`, notices.includes(chunk), true)
  }
  check('notices: FFmpeg LGPL-2.1+ embedded wasm documented', /LGPL-2\.1/.test(notices), true)

  const licView = readFileSync(new URL('../src/views/LicensesView.vue', import.meta.url), 'utf8')
  for (const p of ['@mediabunny/ac3', '@mediabunny/dts', '@mediabunny/truehd']) {
    check(`LicensesView mentions ${p}`, licView.includes(p), true)
  }
  check('LicensesView links FFmpeg LGPL notice', licView.includes('mediabunny-audio-ffmpeg-LICENSE.md'), true)
  check('LicensesView links FFmpeg LGPL-2.1 text', licView.includes('mediabunny-audio-ffmpeg-LGPL-2.1.txt'), true)
}

console.log(`\naudioWasmDecoders: ${passed} passed`)
