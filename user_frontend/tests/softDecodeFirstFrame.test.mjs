// 首帧 deadline 回归测试（2026-12-08 Check 批 D / V3）：
// 起播守卫 SOFT_START_TIMEOUT_MS=90000 只 race load()+play()，play()
// 落定后 finally 即撤 timer；首帧等待本身没有任何 deadline——移动端
// Check 里 1080p wasm 路卡在“正在分析容器（mkv）”60 秒无画面、无错误、
// 无回落。修法：createSoftPlayer 在 race 落定后、首帧未到时武装一个
// 首帧 deadline（缺省 45 秒，SOFT_FIRST_FRAME_TIMEOUT_MS），超时走
// 既有 failOnce/onError（调用方中途失败收口）；首帧一到、任何失败、
// 实例销毁时撤防。90 秒守卫已撤，不重叠、不重复触发。
// 模型（假播放器 fakeAvPlayer.mjs，不触 DOM、不拉流；它从不自动发
// 'firstVideoRendered'，除非测试显式 emit）：
//   ① wasm + play() 成功但永不发首帧 → deadline 内 onError 到过一次
//      （超时文案），且只报一次；
//   ② wasm + 首帧在 deadline 前到 → 全程无 onError；
//   ③ 销毁先于 deadline → 无 onError（不泄漏、不误报）；
//   ④ MSE 静默播放、无时间推进 → deadline 同样开火；
//   ⑤ MSE 时间推进补发首帧 → 无 onError。
// 运行：cd user_frontend && node tests/softDecodeFirstFrame.test.mjs
// 惯例与 tests/softDecodeMsePrep.test.mjs 一致：node 直接运行。
import { register } from 'node:module'
import assert from 'node:assert'

register('./softDecodeFirstFrame.hooks.mjs', import.meta.url)

const { createSoftPlayer } = await import('../src/utils/softDecode.ts')
const { default: FakeAVPlayer, instances: fakePlayers } = await import('./fakeAvPlayer.mjs')

const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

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
  FakeAVPlayer.resetAudio()
}

async function makeHandle(mse, firstFrameTimeoutMs) {
  const firstVideoCalls = []
  const errors = []
  const hooks = {
    onFirstVideo: () => firstVideoCalls.push(Date.now()),
    onFirstAudio: () => {},
    onPlaying: () => {},
    onPaused: () => {},
    onTime: () => {},
    onEnded: () => {},
    onError: (m) => errors.push(m),
  }
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    mse,
    startTimeoutMs: 30000,
    firstFrameTimeoutMs,
  })
  const player = fakePlayers[before]
  assert.ok(player, 'fake player instance created')
  return { handle, player, firstVideoCalls, errors }
}

// --- ① wasm：首帧永不到 → deadline 内 onError 一次，且只报一次 ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = undefined
  const { handle, firstVideoCalls, errors } = await makeHandle(false, 60)
  try {
    await sleep(200)
    check('wasm: no first frame -> onError fires once', errors.length, 1)
    check('wasm: first frame timeout message', errors[0], 'soft decode first frame timeout')
    check('wasm: onFirstVideo never fired', firstVideoCalls.length, 0)
    await sleep(200)
    check('wasm: no repeat error after deadline', errors.length, 1)
  } finally {
    await handle.destroy()
  }
}

// --- ② wasm：首帧在 deadline 前到 → 全程无 onError ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = undefined
  const { handle, player, firstVideoCalls, errors } = await makeHandle(false, 60)
  try {
    player.emit('firstVideoRendered')
    await sleep(200)
    check('wasm: first frame in time -> onFirstVideo once', firstVideoCalls.length, 1)
    check('wasm: first frame in time -> no error', errors.length, 0)
  } finally {
    await handle.destroy()
  }
}

// --- ③ 销毁先于 deadline → 无 onError ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = undefined
  const { handle, errors } = await makeHandle(false, 60)
  await handle.destroy()
  await sleep(200)
  check('wasm: destroy before deadline -> no error', errors.length, 0)
}

// --- ④ MSE：静默播放、无时间推进 → deadline 同样开火 ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  FakeAVPlayer.nextPlaySilent = true
  const { handle, firstVideoCalls, errors } = await makeHandle(true, 60)
  try {
    await sleep(200)
    check('mse silent: no first frame -> onError fires once', errors.length, 1)
    check('mse silent: onFirstVideo never fired', firstVideoCalls.length, 0)
  } finally {
    await handle.destroy()
  }
}

// --- ⑤ MSE：时间推进补发首帧 → 无 onError ---
{
  resetPresets()
  FakeAVPlayer.nextUseMSE = true
  FakeAVPlayer.nextPlaySilent = true
  const { handle, player, firstVideoCalls, errors } = await makeHandle(true, 60)
  try {
    player.tick(1)
    player.tick(1)
    check('mse time advance fires firstVideo', firstVideoCalls.length, 1)
    await sleep(200)
    check('mse time advance -> no error', errors.length, 0)
  } finally {
    await handle.destroy()
  }
}

console.log(`\n共 ${passed} 项全过`)
