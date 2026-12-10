// 软解音频仪表回归测试（2026-12-11 录屏诊断）：
// 运行：cd user_frontend && node tests/softDecodeAudioStats.test.mjs
// 背景：用户真机 wasm 软解全程无声，诊断层“首声：—”恒为 —，但
// 诊断层没有任何音频仪表，无法区分“系统静音”与“管线已死”。
// 修法：handle 暴露 libmedia GlobalData.stats 的音频计数
// （audioFrameDecodeCount / audioFrameRenderCount /
// audioDecodeErrorPacketCount，产物实证）与已选音频流 id，
// 诊断层据此显示上下文状态、音频流（含编码）、解码/渲染帧数。
// 被测的是 createSoftPlayer 返回的 handle（假播放器），不触 DOM。
import { register } from 'node:module'
import assert from 'node:assert'

register('./softDecodeSubtitlesStart.hooks.mjs', import.meta.url)

const { createSoftPlayer } = await import('../src/utils/softDecode.ts')
const { default: FakeAVPlayer, instances: fakePlayers } = await import('./fakeAvPlayer.mjs')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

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

{
  FakeAVPlayer.resetAudio()
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    assert.ok(player, 'fake player instance created')
    check('音频统计：初始解码 0 帧', handle.audioStats().decodeCount, 0)
    check('音频统计：初始渲染 0 帧', handle.audioStats().renderCount, 0)
    check('音频统计：初始解码错误 0', handle.audioStats().decodeErrors, 0)
    player.audioStats.audioFrameDecodeCount = 120
    player.audioStats.audioFrameRenderCount = 118
    player.audioStats.audioDecodeErrorPacketCount = 2
    check('音频统计：解码计数跟随 getStats', handle.audioStats().decodeCount, 120)
    check('音频统计：渲染计数跟随 getStats', handle.audioStats().renderCount, 118)
    check('音频统计：解码错误计数跟随 getStats', handle.audioStats().decodeErrors, 2)
    check('已选音频流：load 后为音频流 id 2', handle.selectedAudioStreamId(), 2)
    player.selectedAudioStreamId = -1
    check('已选音频流：未选中时回 -1', handle.selectedAudioStreamId(), -1)
  } finally {
    await handle.destroy()
  }
}

{
  // handle.unlockAudio：实例级 resume() 挂起时不许拖住解锁
  // （0.1 秒竞速超时，照 libmedia 内部做法）。
  FakeAVPlayer.resetAudio()
  FakeAVPlayer.nextResumeHangs = true
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    startTimeoutMs: 30000,
  })
  const player = fakePlayers[before]
  try {
    assert.ok(player, 'fake player instance created')
    const t0 = Date.now()
    const r = await handle.unlockAudio()
    const dt = Date.now() - t0
    check('挂起的实例 resume：unlockAudio 回 running', r, 'running')
    check('挂起的实例 resume：1 秒内返回', dt < 1000, true)
    check('挂起的实例 resume：player.resume 确实被调过', player.resumeCalls, 1)
  } finally {
    await handle.destroy()
  }
}

console.log(`\n${passed} passed`)
