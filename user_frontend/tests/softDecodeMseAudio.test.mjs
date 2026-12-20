// MSE 软解静音恢复回归测试（2026-12-20，用户真机确认的 bug）：
// 运行：cd user_frontend && node tests/softDecodeMseAudio.test.mjs
// 背景：4K HEVC/MKV 走 MSE 原生管线（checkUseMSE: () => true）时，自动
// 起播被浏览器自动播放策略拦截：libmedia 1.3.1 的 avplayer.js 在 useMSE
// 模式把 this.video.muted = true 静音起播并 fire('resume')（Ae.RESUME）；
// 其 player.resume() 会把 this.video.muted = false（暂停中顺手 play()）。
// 旧代码两个缺口：
//   ① createSoftPlayer 从未监听 'resume'——调用方根本不知道被静音了，
//      常驻提示钮不亮；
//   ② handle.unlockAudio() 只走 AudioContext（MSE 模式根本没有
//      AudioContext，softAudioContextState() 恒 null），点画面永远解不开。
// 修法：createSoftPlayer 监听 'resume' 触发 hooks.onAudioBlocked?.()（wasm
// 同样生效）；unlockAudio() 在 options.mse === true 时直接调实例
// resume()（0.1 秒竞速防挂起），以容器内 <video> 的 muted 真值回
// 'running' / 'suspended'。
// 另附 WebPlayerView 手势入口/onTime 撤钮条件源码断言（node 不挂载 SFC，
// 与 tests/softDecode.test.mjs 的结构断言同口径）。
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

register('./softDecodeSubtitlesStart.hooks.mjs', import.meta.url)

const { createSoftPlayer, softMseVideoMuted } = await import('../src/utils/softDecode.ts')
const { default: FakeAVPlayer, instances: fakePlayers } = await import('./fakeAvPlayer.mjs')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// 变体已打标的地址：resolveSoftDecodeUrl 直接放行，不发探测请求。
const PLAY_URL =
  'https://cdn.test/emby/Videos/0123456789abcdef0123456789abcdef/stream.mkv?MediaSourceId=0123456789abcdef0123456789abcdef:mount_relay'

function resetPresets() {
  FakeAVPlayer.resetAudio()
  FakeAVPlayer.nextUseMSE = undefined
  FakeAVPlayer.nextPlaySilent = undefined
  FakeAVPlayer.nextPlayBlocksAudio = undefined
}

function makeContainer(muted) {
  const video = { muted }
  const container = {
    querySelector: (selector) => (selector === 'video' ? video : null),
  }
  return { container, video }
}

function makeHooks() {
  const calls = { audioBlocked: 0, errors: [] }
  const hooks = {
    onFirstVideo: () => {},
    onFirstAudio: () => {},
    onPlaying: () => {},
    onPaused: () => {},
    onTime: () => {},
    onEnded: () => {},
    onError: (m) => calls.errors.push(m),
    onAudioBlocked: () => {
      calls.audioBlocked += 1
    },
  }
  return { hooks, calls }
}

// ---- softMseVideoMuted：读容器内 <video>.muted 真值，读不到回 null ----
check(
  'mse muted helper: video muted => true',
  softMseVideoMuted({ querySelector: () => ({ muted: true }) }),
  true,
)
check(
  'mse muted helper: video unmuted => false',
  softMseVideoMuted({ querySelector: () => ({ muted: false }) }),
  false,
)
check(
  'mse muted helper: no video => null',
  softMseVideoMuted({ querySelector: () => null }),
  null,
)
check('mse muted helper: empty container {} => null', softMseVideoMuted({}), null)
check('mse muted helper: null container => null', softMseVideoMuted(null), null)
check(
  'mse muted helper: querySelector throws => null',
  softMseVideoMuted({
    querySelector: () => {
      throw new Error('boom')
    },
  }),
  null,
)

// ---- ① MSE 自动起播被拦：'resume' 事件点亮提示，手势里 unlockAudio 解开 ----
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  FakeAVPlayer.nextPlayBlocksAudio = true
  const { container, video } = makeContainer(false)
  const { hooks, calls } = makeHooks()
  const before = fakePlayers.length
  const handle = await createSoftPlayer(container, PLAY_URL, hooks, {
    ext: 'mkv',
    mse: true,
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    assert.ok(player, 'fake player instance created')
    check('mse blocked: play() 拦截触发 resume => onAudioBlocked 一次', calls.audioBlocked, 1)
    check('mse blocked: <video> 被置 muted', video.muted, true)
    check('mse blocked: 没有 AudioContext（状态 null）', handle.audioContextState(), null)
    check('mse blocked: unlockAudio 解锁后回 running', await handle.unlockAudio(), 'running')
    check('mse blocked: unlockAudio 后 <video> 已取消静音', video.muted, false)
    check('mse blocked: 实例 resume() 调了一次', player.resumeCalls, 1)
    // 已未静音再调：直接 running，不再调 resume()（暂停态不能被它带着续播）
    check('mse unmuted: 再次 unlockAudio 仍回 running', await handle.unlockAudio(), 'running')
    check('mse unmuted: 不再调实例 resume()', player.resumeCalls, 1)
  } finally {
    await handle.destroy()
  }
  player.emit('resume')
  check('mse destroyed: resume 事件不再上报 onAudioBlocked', calls.audioBlocked, 1)
}

// ---- ② MSE 解锁没成功（resume 后仍 muted）：回 suspended，钮继续守 ----
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  FakeAVPlayer.nextResumeKeepsMuted = true
  const { container, video } = makeContainer(true)
  const { hooks, calls } = makeHooks()
  const before = fakePlayers.length
  const handle = await createSoftPlayer(container, PLAY_URL, hooks, {
    ext: 'mkv',
    mse: true,
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    check('mse still muted: unlockAudio 回 suspended', await handle.unlockAudio(), 'suspended')
    check('mse still muted: 实例 resume() 调了一次', player.resumeCalls, 1)
    check('mse still muted: <video> 仍 muted', video.muted, true)
    check('mse still muted: 期间无误报 onAudioBlocked', calls.audioBlocked, 0)
  } finally {
    await handle.destroy()
  }
}

// ---- ③ MSE 实例 resume() 挂起：0.1 秒竞速，不拖死解锁链 ----
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  FakeAVPlayer.nextResumeHangs = true
  const { container } = makeContainer(true)
  const { hooks } = makeHooks()
  const before = fakePlayers.length
  const handle = await createSoftPlayer(container, PLAY_URL, hooks, {
    ext: 'mkv',
    mse: true,
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    const t0 = Date.now()
    const r = await handle.unlockAudio()
    const dt = Date.now() - t0
    check('mse hanging resume: 回 suspended（仍静音，不编成功）', r, 'suspended')
    check('mse hanging resume: 1 秒内返回', dt < 1000, true)
    check('mse hanging resume: resume() 确实被调过', player.resumeCalls, 1)
  } finally {
    await handle.destroy()
  }
}

// ---- ④ MSE 容器里查不到 <video>：状态未知按未解开处理（钮不误撤） ----
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  const { hooks } = makeHooks()
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    mse: true,
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    check('mse no video: unlockAudio 回 suspended', await handle.unlockAudio(), 'suspended')
    check('mse no video: 仍调了实例 resume()', player.resumeCalls, 1)
  } finally {
    await handle.destroy()
  }
}

// ---- ⑤ wasm 模式：'resume' 事件同样触发 onAudioBlocked ----
{
  resetPresets()
  const { hooks, calls } = makeHooks()
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    assert.ok(player, 'fake player instance created')
    // 起播后的自动解锁在假类上直接 running，不会误报被拦
    check('wasm: 起播自动解锁未报被拦', calls.audioBlocked, 0)
    player.emit('resume')
    check('wasm: resume 事件触发 onAudioBlocked', calls.audioBlocked, 1)
  } finally {
    await handle.destroy()
  }
  player.emit('resume')
  check('wasm destroyed: resume 事件不再上报', calls.audioBlocked, 1)
}

// ---- ⑥ WebPlayerView 接线断言（SFC 源码结构，同 softDecode.test.mjs 口径）----
{
  const wpvSrc = readFileSync(
    new URL('../src/views/WebPlayerView.vue', import.meta.url),
    'utf8',
  )
  check(
    'view: onTime 不再仅凭 softAudioContextState() === running 撤钮',
    wpvSrc.includes("if (audioBlocked.value && softAudioContextState() === 'running')"),
    false,
  )
  check(
    'view: onTime 仅在 wasm 且已闻声（noAudioHeard）时撤钮',
    wpvSrc.includes(
      'if (audioBlocked.value && softPipeline.value === \'wasm\' && noAudioHeard) {',
    ),
    true,
  )
  for (const fn of ['onSoftTap', 'onPlayerPointerDown', 'onAudioBlockedTap']) {
    const re = new RegExp(
      `function ${fn}\\(\\): void \\{\\n(?:  //[^\\n]*\\n)*  ensurePlaybackAudioSession\\(\\)\\n`,
    )
    check(`view: ${fn} 手势入口先同步调 ensurePlaybackAudioSession()`, re.test(wpvSrc), true)
  }
}

console.log(`\n${passed} passed`)
