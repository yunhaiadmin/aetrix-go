// MSE 管线准备卡回归测试（2026-12-08 真机事故）：
// 用户播《疾风劲草》S01E01（3840x1616 HEVC，4K 走 MSE 管线），画面
// 背后已在放、有声音，但中央“准备播放”卡 73 秒不消失，已接收字节
// 从 9.9MB 爬到 28.5MB，文案停在“网速较慢，仍在读取”。
// 根因：准备卡只看 phase === 'preparing'，软解路径只有 onFirstVideo
// 回调把 phase 置 'playing'；MSE 管线下视频帧由浏览器经 MSE 硬解
// 渲染，不走 libmedia 视频渲染器，'firstVideoRendered' 永不触发，
// phase 永远停在 'preparing'。
// 修法：createSoftPlayer 在 MSE 模式下以播放器自己的开播信号补发
// onFirstVideo——'playing'/'played' 与首个推进的 'time' 各发一次。
// 模型（假播放器 fakeAvPlayer.mjs，不触 DOM、不拉流；它从不发
// 'firstVideoRendered'，与真机 MSE 管线同口径）：
//   ① MSE + play() 发 'playing' → onFirstVideo 已调用（撤卡信号到过）；
//   ② MSE + play() 静默（不发 'playing'）→ 起播后 onFirstVideo 未调
//      用；tick 一次（首个时间事件，只记基准）仍未调用；再 tick 一次
//      （时间推进）即调用，且后续 tick 不再重复调用；
//   ③ wasm 模式（对照组）：play() + 两次 tick 都不调用 onFirstVideo，
//      直到补发 'firstVideoRendered' 才调用一次——wasm 首帧语义不动。
// 视图层 phase/prepSlow 的翻转走同一 onFirstVideo 回调（WebPlayerView
// 的 handler，wasm 已生产验证），本文件钉住“信号本身在 MSE 模式下
// 到达”这一可测接缝；phase 翻转本身由 handler 的 phase 判定保证，
// 不在 node 里复建 DOM 测视图。
// 运行：cd user_frontend && node tests/softDecodeMsePrep.test.mjs
// 惯例与 tests/softDecodeSubtitlesStart.test.mjs 一致：node 直接运行。
import { register } from 'node:module'
import assert from 'node:assert'

register('./softDecodeMsePrep.hooks.mjs', import.meta.url)

const { createSoftPlayer } = await import('../src/utils/softDecode.ts')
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
  FakeAVPlayer.nextUseMSE = undefined
  FakeAVPlayer.nextPlaySilent = undefined
  FakeAVPlayer.nextLoadExternalSubtitleDelayMs = undefined
  FakeAVPlayer.nextLoadExternalSubtitleError = undefined
  FakeAVPlayer.nextPlaySelectsNoSubtitle = undefined
}

async function makeHandle(mse) {
  const firstVideoCalls = []
  const hooks = {
    onFirstVideo: () => firstVideoCalls.push(Date.now()),
    onFirstAudio: () => {},
    onPlaying: () => {},
    onPaused: () => {},
    onTime: () => {},
    onEnded: () => {},
    onError: (m) => {
      throw new Error('unexpected soft decode error: ' + m)
    },
  }
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    mse,
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  assert.ok(player, 'fake player instance created')
  return { handle, player, firstVideoCalls }
}

// --- ① MSE：play() 发 'playing' 即补发首帧（撤卡信号到过） ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  const { handle, player, firstVideoCalls } = await makeHandle(true)
  try {
    check('mse: playing fires onFirstVideo', firstVideoCalls.length, 1)
    check('mse: player actually started', player.status, 7)
    check('mse: no firstVideoRendered emitted', player.events.includes('firstVideoRendered'), false)
  } finally {
    await handle.destroy()
  }
}

// --- ② MSE：play() 静默时靠时间推进补发，且只发一次 ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  FakeAVPlayer.nextPlaySilent = true
  const { handle, player, firstVideoCalls } = await makeHandle(true)
  try {
    check('mse silent play: no firstVideo yet', firstVideoCalls.length, 0)
    player.tick(1)
    check('mse silent play: first time event only baselines', firstVideoCalls.length, 0)
    player.tick(1)
    check('mse silent play: advancing time fires firstVideo', firstVideoCalls.length, 1)
    player.tick(1)
    player.tick(1)
    check('mse silent play: no repeat firing', firstVideoCalls.length, 1)
  } finally {
    await handle.destroy()
  }
}

// --- ③ wasm 对照组：不靠 playing/time，只认 firstVideoRendered ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = undefined
  const { handle, player, firstVideoCalls } = await makeHandle(false)
  try {
    check('wasm: playing alone does not fire firstVideo', firstVideoCalls.length, 0)
    player.tick(1)
    player.tick(1)
    check('wasm: advancing time does not fire firstVideo', firstVideoCalls.length, 0)
    player.emit('firstVideoRendered')
    check('wasm: firstVideoRendered fires firstVideo', firstVideoCalls.length, 1)
  } finally {
    await handle.destroy()
  }
}

console.log(`\n共 ${passed} 项全过`)
