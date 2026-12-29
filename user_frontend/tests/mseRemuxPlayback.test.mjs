// L1 remux 播放器真实流程单测（假 mediabunny + 假 MSE/<video>，node 直接跑）：
// 覆盖 M3 缓冲内廉价 seek（不强拆重建）、缓冲外重建、暂停拖动保持暂停、快速连拖
// stale dispose 不泄漏、preferred 下视频被转码主动报错回落、evictBehind 配额不足
// 安全腾挪（不删当前播放点）。
// 运行：cd user_frontend && node --experimental-strip-types tests/mseRemuxPlayback.test.mjs
import { register } from 'node:module'
import assert from 'node:assert'

register('./fakeMediabunny.hooks.mjs', import.meta.url)

const mb = await import('./stubs/fakeMediabunny.mjs')
const envMod = await import('./stubs/fakeMseEnv.mjs')
const { createMseRemuxPlayer } = await import('../src/utils/mseRemuxPlayer.ts')
const { __setAudioWasmLoadersForTest, __resetRemuxAudioEncoderProbeCacheForTest } =
  await import('../src/utils/audioWasmDecoders.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const delay = (ms) => new Promise((r) => setTimeout(r, ms))
const tick = () => new Promise((r) => setImmediate(r))

function setup(over = {}) {
  mb.__resetState(over)
  __resetRemuxAudioEncoderProbeCacheForTest()
  // 音频扩展加载器桩：不真去 import @mediabunny/* 分包
  __setAudioWasmLoadersForTest({
    ac3: async () => {},
    dts: async () => {},
    truehd: async () => {},
  })
  return envMod.installFakeMseEnv(mb.state)
}

async function start(ctx, opts = {}) {
  const handle = await createMseRemuxPlayer({
    video: ctx.video,
    url: 'http://test.local/emby/Videos/v1/stream.mkv?MediaSourceId=v1',
    startSeconds: 0,
    durationHint: 120,
    ...opts,
  })
  await tick()
  return handle
}

// 1) 起播：首块写入后 resolve 句柄；唯一的在途 Range（parallelism 1）+ mse=1 标记
{
  const ctx = setup()
  const handle = await start(ctx)
  check('start: resolves handle after first chunk', typeof handle.seek, 'function')
  check('start: one pipeline created', mb.state.initCalls, 1)
  check('start: url carries ?mse=1 marker', mb.state.urlSources[0].url.includes('mse=1'), true)
  check('start: single in-flight range (parallelism 1)', mb.state.urlSources[0].options.parallelism, 1)
  check('start: initial start plays the video', ctx.video.playCalls, 1)
  await handle.destroy()
  ctx.restore()
}

// 2) M3 廉价 seek：目标在缓冲内就直接 video.currentTime = target（不再限制 0.25s 内），
//    不重建 pipeline、不发新 UrlSource/Range；缓冲外才重建
{
  const ctx = setup()
  const handle = await start(ctx)
  // 缓冲 0–30s、播放点 5s：目标 24s 距当前 19s —— 旧 0.25s 死限制会强拆重建
  ctx.video.buffered = envMod.makeRanges([[0, 30]])
  ctx.video.currentTime = 5
  await handle.seek(24)
  check('M3 cheap seek: buffered target jumps natively', ctx.video.currentTime, 24)
  check('M3 cheap seek: no pipeline rebuild', mb.state.initCalls, 1)
  check('M3 cheap seek: no new pipeline (UrlSource/Range)', mb.state.urlSources.length, 1)
  check('M3 cheap seek: handle clock follows', handle.currentTimeSeconds(), 24)

  // 向后跳回缓冲内同样是廉价原生跳
  await handle.seek(6)
  check('M3 cheap seek: backward jump inside buffer', ctx.video.currentTime, 6)
  check('M3 cheap seek: backward also no rebuild', mb.state.initCalls, 1)

  // 缓冲外目标仍走重建（原路径），新 pipeline 对齐到目标时间轴
  ctx.video.buffered = envMod.makeRanges([[0, 30]])
  ctx.video.currentTime = 6
  await handle.seek(100)
  check('M3 outside buffer: rebuilds pipeline', mb.state.initCalls, 2)
  check('M3 outside buffer: new pipeline created', mb.state.urlSources.length, 2)
  check(
    'M3 outside buffer: new pipeline aligns to target (timestampOffset)',
    ctx.env.sourceBuffers[1].timestampOffset,
    100,
  )
  check('M3 outside buffer: rebuild is not a cheap jump', ctx.video.currentTime >= 100, true)
  await handle.destroy()
  ctx.restore()
}

// 3) M3 重建前记住暂停态：暂停时拖动重建后保持暂停、不无条件 play()；播放中拖动照常续播
{
  const ctx = setup()
  const handle = await start(ctx)
  await handle.pause()
  check('pause: video paused', ctx.video.paused, true)
  ctx.video.buffered = envMod.makeRanges([[0, 20]])
  ctx.video.currentTime = 5
  const playsBefore = ctx.video.playCalls
  await handle.seek(100)
  check('M3 paused rebuild: pipeline rebuilt', mb.state.initCalls, 2)
  check('M3 paused rebuild: stays paused', ctx.video.paused, true)
  check('M3 paused rebuild: play() not called', ctx.video.playCalls, playsBefore)

  // 播放态拖动：重建后照常继续播放
  await handle.play()
  check('resume: play called', ctx.video.playCalls, playsBefore + 1)
  ctx.video.buffered = envMod.makeRanges([[0, 20]])
  ctx.video.currentTime = 5
  const playsBefore2 = ctx.video.playCalls
  await handle.seek(200)
  check('M3 playing rebuild: rebuilds', mb.state.initCalls, 3)
  check('M3 playing rebuild: resumes playing', ctx.video.paused, false)
  check('M3 playing rebuild: play() called once', ctx.video.playCalls, playsBefore2 + 1)
  await handle.destroy()
  ctx.restore()
}

// 4) 快速连拖：被下一代打断的 createPipeline 在 stale 时 dispose 自己的 Input（不泄漏），
//    最新管线存活；且「播放中连拖」不能被上一笔 teardown 的 load() 误记成暂停意图
{
  const ctx = setup({ trackDelayMs: 25 })
  const handle = await start(ctx)
  check('rapid: initial pipeline ok', mb.state.initCalls, 1)
  ctx.video.buffered = envMod.makeRanges([[0, 10]])
  ctx.video.currentTime = 1
  const p1 = handle.seek(300)
  await delay(5)
  const p2 = handle.seek(600)
  await Promise.all([p1, p2])
  await delay(90)
  const inputs = mb.state.inputs
  check('rapid: 3 Inputs created (initial + 2 drags)', inputs.length, 3)
  check(
    'rapid: superseded Inputs all disposed',
    inputs.slice(0, -1).every((i) => i.disposeCalls >= 1),
    true,
  )
  check('rapid: latest Input kept alive', inputs[inputs.length - 1].disposed, false)
  check('rapid: latest pipeline reached conversion', mb.state.initCalls >= 2, true)
  check(
    'rapid drags while playing: keeps playing (not mis-read as paused)',
    ctx.video.paused,
    false,
  )
  await handle.destroy()
  ctx.restore()
}

// 5) 视频拷贝断言：copy='preferred'（音频转码）下视频轨被悄悄转成重编码 → 主动报错回落
{
  const transcodeOpts = {
    audioCodecParam: 'ac-3',
    audioCodecName: 'ac3',
    mseSupport: (mime) => !mime.includes('ac-3'),
  }
  const ctx = setup({ ...transcodeOpts, videoSourceMode: 'transcode' })
  let err = null
  try {
    await createMseRemuxPlayer({
      video: ctx.video,
      url: 'http://test.local/stream.mkv',
      startSeconds: 0,
      durationHint: 120,
    })
  } catch (e) {
    err = e
  }
  check(
    'video copy assertion: rejects when video track transcoded',
    /视频轨被转为重编码/.test(err?.message || ''),
    true,
  )
  ctx.restore()

  // 同样的音频转码，但视频轨确实是无损拷贝 → 正常起播
  const ctx2 = setup({ ...transcodeOpts, videoSourceMode: 'copy' })
  const h2 = await start(ctx2)
  check('video copy assertion: copy pipeline starts fine', typeof h2.seek, 'function')
  await h2.destroy()
  ctx2.restore()

  // source 形态不认识（mediabunny 升级改名等）→ 不拿它判死
  const ctx3 = setup({ ...transcodeOpts, videoSourceMode: 'unknown' })
  const h3 = await start(ctx3)
  check('video copy assertion: unknown output shape tolerated', typeof h3.seek, 'function')
  await h3.destroy()
  ctx3.restore()
}

// 6) evictBehind 配额不足：安全腾挪 —— 优先删已播落后区间；绝不动当前播放点附近
{
  // 6a：落后区间可用 → 只删 [0, cur-2]
  const ctx = setup({ chunksPerExecute: 2, chunkIntervalMs: 30 })
  const handle = await start(ctx)
  const sb = ctx.env.sourceBuffers[0]
  sb.seedRanges([[0, 48]])
  ctx.video.currentTime = 36 // 超前 12s（< 20s 背压上限），落后 36s
  sb.quotaFailuresLeft = 1
  await delay(120)
  check('evict behind: removes played-behind range only', sb.removes, [[0, 34]])
  check(
    'evict behind: never removes inside 2s behind playback point',
    sb.removes.every(([, e]) => e <= 36 - 2),
    true,
  )
  check('evict behind: retry append succeeded', sb.appends >= 2, true)
  await handle.destroy()
  ctx.restore()
}
{
  // 6b：播放点就在缓冲开头（无落后区间）→ 只删远离当前点的尾部 [cur+10, end]
  const ctx = setup({ chunksPerExecute: 2, chunkIntervalMs: 30 })
  const handle = await start(ctx)
  const sb = ctx.env.sourceBuffers[0]
  sb.seedRanges([[0, 19.5]])
  ctx.video.currentTime = 0.5 // 超前 19s（< 20s 背压上限）
  sb.quotaFailuresLeft = 1
  await delay(120)
  check('evict tail: removes only far tail buffer', sb.removes, [[10.5, 19.5]])
  check(
    'evict tail: keeps playback window intact',
    sb.removes.every(([s]) => s >= 0.5 + 10),
    true,
  )
  await handle.destroy()
  ctx.restore()
}
{
  // 6c：没有可安全移除的区间 → 不删任何东西（绝不 remove(0, end-1)），配额耗尽上报 onError
  const errors = []
  const ctx = setup({ chunksPerExecute: 2, chunkIntervalMs: 30 })
  const handle = await start(ctx, { hooks: { onError: (m) => errors.push(m) } })
  const sb = ctx.env.sourceBuffers[0]
  sb.seedRanges([[0, 8]])
  ctx.video.currentTime = 1
  sb.quotaFailuresLeft = 5
  await delay(150)
  check('evict none: no unsafe remove issued', sb.removes, [])
  check('evict none: quota exhausted surfaces error via onError', errors.length, 1)
  check('evict none: error message', /SourceBuffer 写入失败/.test(errors[0] || ''), true)
  await handle.destroy()
  ctx.restore()
}

// 7) P1-4 起播超时按场景放宽（真实流程：拦截长定时器看武装了多少毫秒）
//    假定时器包装只拦 ≥ 1s 的长定时器（不真等 30/60s），其余照常走。
{
  async function captureLongStartDelays(setupOver, playerOpts) {
    const ctx = setup({ chunksPerExecute: 0, ...setupOver })
    const origSetTimeout = globalThis.setTimeout
    const longDelays = []
    globalThis.setTimeout = (fn, ms, ...args) => {
      // 10000 = MediaSource sourceopen 等待超时（REMUX_SOURCE_OPEN_TIMEOUT_MS），不是起播总预算
      if (typeof ms === 'number' && ms >= 1000 && ms !== 10000) {
        longDelays.push(ms)
        return origSetTimeout(() => {}, 2 ** 30)
      }
      return origSetTimeout(fn, ms, ...args)
    }
    const ac = new AbortController()
    let rejected = null
    try {
      const p = createMseRemuxPlayer({
        video: ctx.video,
        url: 'http://test.local/emby/Videos/v1/stream.mkv?MediaSourceId=v1',
        startSeconds: 0,
        durationHint: 120,
        signal: ac.signal,
        ...playerOpts,
      }).catch((e) => {
        rejected = e
      })
      await tick()
      await tick()
      await delay(40)
      await tick()
      ac.abort()
      await p
    } finally {
      globalThis.setTimeout = origSetTimeout
      ctx.restore()
    }
    return { longDelays, rejected }
  }

  // 7a) 普通 1080p 直通：只武装 30s，不放宽
  {
    const { longDelays } = await captureLongStartDelays(
      {},
      { mediaHint: { width: 1920, height: 1080, bitrate: 8_000_000 } },
    )
    check('P1-4 plain direct: only 30s armed', longDelays, [30000])
  }

  // 7b) 调用方 mediaHint 已是 4K 高码率：开跑前直接武装 60s
  {
    const { longDelays } = await captureLongStartDelays(
      {},
      { mediaHint: { width: 3840, height: 2160, bitrate: 40_000_000 } },
    )
    check('P1-4 4K mediaHint: arms 60s from the start', longDelays, [60000])
  }

  // 7c) 音频需 WASM 转码（ac3 且 MSE 解不了）：探测到后动态从 30s 放宽到 60s（不翻倍）
  {
    const { longDelays } = await captureLongStartDelays(
      {
        audioCodecParam: 'ac-3',
        audioCodecName: 'ac3',
        mseSupport: (mime) => !mime.includes('ac-3'),
      },
      {},
    )
    check('P1-4 audio wasm: initial 30s then widened', longDelays.length >= 2, true)
    check('P1-4 audio wasm: first arm 30s', longDelays[0], 30000)
    check(
      'P1-4 audio wasm: widened to ~60s (total budget, elapsed counted)',
      longDelays[longDelays.length - 1] > 58000 && longDelays[longDelays.length - 1] <= 60000,
      true,
    )
  }

  // 7d) 无 mediaHint，但真实视频轨探到 4K：同样动态放宽到 60s
  {
    const { longDelays } = await captureLongStartDelays(
      { videoDisplayHeight: 2160, videoDisplayWidth: 3840 },
      {},
    )
    check('P1-4 probed 4K track: widened to ~60s', longDelays.length >= 2 && longDelays[longDelays.length - 1] > 58000 && longDelays[longDelays.length - 1] <= 60000, true)
  }

  // 7e) 调用方显式给 startTimeoutMs：固定用它，不自动放宽
  {
    const { longDelays } = await captureLongStartDelays(
      {
        audioCodecParam: 'ac-3',
        audioCodecName: 'ac3',
        mseSupport: (mime) => !mime.includes('ac-3'),
      },
      { mediaHint: { width: 3840, height: 2160, bitrate: 60_000_000 }, startTimeoutMs: 5000 },
    )
    check('P1-4 explicit startTimeoutMs fixed (no auto widen)', longDelays, [5000])
  }
}

console.log(`\nmseRemuxPlayback: ${passed} passed`)
