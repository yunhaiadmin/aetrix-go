// 软解音频解锁回归测试（2026-11-26）：
// 运行：cd user_frontend && node tests/softDecodeAudioUnlock.test.mjs
// 背景：iPhone Safari 软解有画面没声音——libmedia 的 AudioContext
// 在起播异步链路里创建，落在用户手势窗口之外，iOS 给 suspended；
// libmedia 内部只在选流时抢救一次 resume（0.1 秒竞速），抢不到就
// 只剩日志 "the audioContext was not allowed to start. It must be
// resumed after a user gesture"。我方此前从未在手势里 resume。
// 被测的是 softDecode.ts 的纯判定与解锁编排（假 AVPlayer 类），
// 不触 DOM、不加载真实播放器。
import { register } from 'node:module'
import assert from 'node:assert'

register('./softDecode.hooks.mjs', import.meta.url)
// handle 级用例要走 createSoftPlayer：把动态 import 的站内 avplayer
// 地址重定向到假播放器（与 softDecodeSubtitlesStart.test.mjs 同口径）。
register('./softDecodeSubtitlesStart.hooks.mjs', import.meta.url)

const {
  audioContextNeedsUnlock,
  unlockAudioContextOf,
  createSoftPlayer,
} = await import('../src/utils/softDecode.ts')
const { default: FakeAVPlayer, instances: fakePlayers } = await import('./fakeAvPlayer.mjs')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// ---- 状态判定 ----
check('running 不需要解锁', audioContextNeedsUnlock('running'), false)
check('suspended 需要解锁', audioContextNeedsUnlock('suspended'), true)
check('interrupted 需要解锁', audioContextNeedsUnlock('interrupted'), true)
check('closed 不需要解锁', audioContextNeedsUnlock('closed'), false)
check('null 不需要解锁', audioContextNeedsUnlock(null), false)
check('undefined 不需要解锁', audioContextNeedsUnlock(undefined), false)

// ---- 解锁编排（假类） ----
function fakeClass(state, { resumeFails = false } = {}) {
  const calls = { start: 0, resume: 0 }
  const ctx = {
    state,
    async resume() {
      calls.resume += 1
      if (resumeFails) throw new Error('not allowed')
      ctx.state = 'running'
    },
  }
  const cls = {
    audioContext: ctx,
    async startAudioContext() {
      calls.start += 1
    },
  }
  return { cls, ctx, calls }
}

{
  const { cls, calls } = fakeClass('running')
  check('running：解锁后仍 running', await unlockAudioContextOf(cls), 'running')
  check('running：不调 resume', calls.resume, 0)
}
{
  const { cls, calls } = fakeClass('suspended')
  check('suspended：resume 后 running', await unlockAudioContextOf(cls), 'running')
  check('suspended：不调 start、只 resume 一次', [calls.start, calls.resume], [0, 1])
}
{
  const { cls } = fakeClass('interrupted', { resumeFails: true })
  check('resume 被拒不抛错、回真实状态', await unlockAudioContextOf(cls), 'interrupted')
}
check('类未加载：返回 null', await unlockAudioContextOf(null), null)
check('类无 startAudioContext：返回 null', await unlockAudioContextOf({}), null)

// ---- libmedia 真实行为：上下文已存在时再调 startAudioContext 即抛 ----
// （假播放器 fakeAvPlayer.mjs 静态面；2026-12-08 真机全程无声根因：
// 起播时 play() 路已建好一个 suspended 上下文，旧解锁又调一次
// startAudioContext，第二次调用重注册 AudioWorklet 即抛
// NotSupportedError，抛错在 resume() 之前、catch 又静默吞掉，
// 上下文永远 suspended。修法：已存在只 resume，绝不再 start。）
{
  FakeAVPlayer.resetAudio()
  // play() 路已建过一次上下文（suspended）。
  await FakeAVPlayer.startAudioContext()
  check('existing suspended: context starts suspended', FakeAVPlayer.audioContext.state, 'suspended')
  check('existing suspended: 1st unlock returns running', await unlockAudioContextOf(FakeAVPlayer), 'running')
  check('existing suspended: 2nd unlock returns running', await unlockAudioContextOf(FakeAVPlayer), 'running')
  check('existing suspended: 3rd unlock returns running', await unlockAudioContextOf(FakeAVPlayer), 'running')
  check('existing suspended: startAudioContext called once in total', FakeAVPlayer.startAudioContextCalls, 1)
}
{
  // 无上下文（对照组）：正常创建并 resume，修法不许把这条路改坏。
  FakeAVPlayer.resetAudio()
  check('no context: unlock returns running', await unlockAudioContextOf(FakeAVPlayer), 'running')
  check('no context: startAudioContext called once', FakeAVPlayer.startAudioContextCalls, 1)
  check('no context: context is running', FakeAVPlayer.audioContext.state, 'running')
}
{
  // 假播放器建模本身：第二次 start 即抛 NotSupportedError。
  FakeAVPlayer.resetAudio()
  await FakeAVPlayer.startAudioContext()
  let err = null
  try {
    await FakeAVPlayer.startAudioContext()
  } catch (e) {
    err = e
  }
  check('second start throws NotSupportedError', err?.name, 'NotSupportedError')
}

// ---- handle 级：解锁成功后补调一次实例级 player.resume() ----
// （变体已打标的地址：resolveSoftDecodeUrl 直接放行，不发探测请求。）
{
  FakeAVPlayer.resetAudio()
  const PLAY_URL =
    'https://cdn.test/emby/Videos/0123456789abcdef0123456789abcdef/stream.mkv?MediaSourceId=0123456789abcdef0123456789abcdef:mount_relay'
  const hooks = {
    onFirstVideo: () => {},
    onFirstAudio: () => {},
    onPlaying: () => {},
    onPaused: () => {},
    onTime: () => {},
    onEnded: () => {},
    onError: () => {},
  }
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    assert.ok(player, 'fake player instance created')
    check('handle unlock: player.resume not called yet', player.resumeCalls, 0)
    check('handle unlock: returns running', await handle.unlockAudio(), 'running')
    check('handle unlock: player.resume called once', player.resumeCalls, 1)
  } finally {
    await handle.destroy()
  }
}

console.log(`\n${passed} passed`)
