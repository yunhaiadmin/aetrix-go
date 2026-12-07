// 软解字幕起播回归测试（2026-12-08，真机字幕全程不显示诊断 M1）：
// 旧代码起播前用 loadExternalSubtitle 单独注册初始外挂字幕、只给
// 5 秒 race——中继慢、注册超 5 秒时 play() 里的 demux 端口连接循环
// 因 externalSubtitleTasks 为空而跳过，字幕通道永不连接；起播后
// applySubtitleSelection 把渲染端口切向不存在的 VTT task，
// SubtitleRender.pull() 抛错且 pulling 永久卡死，全程零字幕还全程
// 静默。修法：初始外挂字幕随 load() 的 externalSubtitles 一并注册
// （注册与媒体加载重叠），起播后核查渲染层、失败响亮上报。
//
// 模型（假播放器 fakeAvPlayer.mjs，不触 DOM、不拉流）：
//   ① 注册耗时 8 秒（>旧 5 秒 race）：起播后外挂轨已被选中、
//      setSubtitleEnable(true) 已调用，且注册完成先于 play() 调用
//      （把「注册先于播放」这一修复不变量钉死）；
//   ② 注册失败：起播不受阻、记 error、确有一次无字幕重载；
//   ③ play 未选出任何字幕流：精确错误串只记一次、
//      onSubtitleMissing 只触发一次；
//   ④ 播中切轨（对照组）：仍走 loadSoftSubtitleTrack 注册新轨、
//      selectSubtitle 切过去。
// 运行：cd user_frontend && node tests/softDecodeSubtitlesStart.test.mjs
// 惯例与 tests/softSeekResume.test.mjs 一致：node 直接运行；计时用
// 真实定时器（① 用 8 秒真延迟，单文件约 8.5 秒跑完）。
// 注意：假播放器无法复现 libmedia 内部 SubtitleRender.pull() 的卡死，
// ① 是「修复后行为」的特征测试，不是 M1 内部卡死的严格回归测试；
// 真机冷启动与缓存命中两次复现仍是唯一验收。
import { register } from 'node:module'
import assert from 'node:assert'

register('./softDecodeSubtitlesStart.hooks.mjs', import.meta.url)

const { createSoftPlayer } = await import('../src/utils/softDecode.ts')
const { default: FakeAVPlayer, instances: fakePlayers } = await import('./fakeAvPlayer.mjs')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log('PASS ' + name)
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
// 变体已打标的地址：resolveSoftDecodeUrl 直接放行，不发探测请求。
const PLAY_URL =
  'https://cdn.test/emby/Videos/0123456789abcdef0123456789abcdef/stream.mkv?MediaSourceId=0123456789abcdef0123456789abcdef:mount_relay'
const SUBS = [
  {
    index: 41,
    url: 'https://cdn.test/emby/Videos/0123456789abcdef0123456789abcdef/Subtitles/41/Stream.vtt',
    label: '简体中文',
    language: 'chi',
  },
  {
    index: 42,
    url: 'https://cdn.test/emby/Videos/0123456789abcdef0123456789abcdef/Subtitles/42/Stream.vtt',
    label: '繁體中文',
    language: 'zht',
  },
]

function resetPresets() {
  FakeAVPlayer.nextLoadExternalSubtitleDelayMs = undefined
  FakeAVPlayer.nextLoadExternalSubtitleError = undefined
  FakeAVPlayer.nextPlaySelectsNoSubtitle = undefined
}

function makeHooks() {
  const calls = { error: [], subtitleMissing: [] }
  return {
    calls,
    hooks: {
      onFirstVideo: () => {},
      onFirstAudio: () => {},
      onPlaying: () => {},
      onPaused: () => {},
      onTime: () => {},
      onEnded: () => {},
      onError: (m) => calls.error.push(m),
      onSubtitleMissing: () => calls.subtitleMissing.push(true),
    },
  }
}

async function makeHandle(subtitlePrimary) {
  const { calls, hooks } = makeHooks()
  const before = fakePlayers.length
  const handle = await createSoftPlayer({}, PLAY_URL, hooks, {
    ext: 'mkv',
    startTimeoutMs: 30000,
    subtitles: SUBS,
    subtitlePrimary,
    subtitleSecondary: null,
  })
  const player = fakePlayers[before]
  assert.ok(player, 'fake player instance created')
  return { handle, player, calls }
}

function captureConsoleError() {
  const calls = []
  const orig = console.error
  console.error = (...args) => calls.push(args)
  return { calls, restore: () => { console.error = orig } }
}

// --- ① 注册耗时 8 秒（>旧 5 秒 race）：起播后外挂轨已被选中 ---
{
  resetPresets()
  FakeAVPlayer.nextLoadExternalSubtitleDelayMs = 8000
  const err = captureConsoleError()
  const { handle, player, calls } = await makeHandle(41)
  try {
    // 起播后 applySubtitleSelection 是 fire-and-forget：等它跑完。
    await sleep(100)
    check('slow registration: selected is external track', player.getSelectedSubtitleStreamId(), 3)
    check('slow registration: subtitle enabled', player.setSubtitleEnableCalls, [true])
    check(
      'slow registration: registered before play',
      player.events.indexOf('ext-sub-done') < player.events.indexOf('play'),
      true,
    )
    check('slow registration: load carried the subtitle', player.loadCalls[0].options.externalSubtitles.length, 1)
    check('slow registration: no missing report', calls.subtitleMissing, [])
    check('slow registration: no decode error', calls.error, [])
    check('slow registration: no console error', err.calls, [])
  } finally {
    err.restore()
    await handle.destroy()
  }
}

// --- ② 注册失败：起播不受阻、记 error、确有一次无字幕重载 ---
{
  resetPresets()
  FakeAVPlayer.nextLoadExternalSubtitleError = new Error('mock subtitle registration failed')
  const err = captureConsoleError()
  const { handle, player, calls } = await makeHandle(41)
  try {
    await sleep(100)
    check('failed registration: start not blocked', player.status, 7)
    check('failed registration: first load carried subtitle', player.loadCalls[0].options.externalSubtitles.length, 1)
    check('failed registration: reloaded once without subtitles', player.loadCalls.length, 2)
    check(
      'failed registration: second load has no externalSubtitles',
      player.loadCalls[1].options.externalSubtitles,
      undefined,
    )
    check(
      'failed registration: fallback error logged',
      err.calls.some((a) => String(a[0]).includes('带字幕起播失败')),
      true,
    )
    // 注册失败又播中重注册成功、渲染层仍未建：缺字幕只报一次。
    check('failed registration: missing reported once', calls.subtitleMissing.length, 1)
    check('failed registration: no decode error surfaced', calls.error, [])
  } finally {
    err.restore()
    await handle.destroy()
  }
}

// --- ③ play 未选出任何字幕流：精确错误串只记一次、钩子只触发一次 ---
{
  resetPresets()
  FakeAVPlayer.nextPlaySelectsNoSubtitle = true
  const err = captureConsoleError()
  const { handle, player, calls } = await makeHandle(41)
  try {
    await sleep(100)
    check('no subtitle selected: load carried the subtitle', player.loadCalls.length, 1)
    check('no subtitle selected: selected stays -1', player.getSelectedSubtitleStreamId(), -1)
    check(
      'no subtitle selected: exact error logged once',
      err.calls.filter((a) => a[0] === '[softDecode] 字幕渲染层未建: selected=-1').length,
      1,
    )
    check('no subtitle selected: hook fired once', calls.subtitleMissing.length, 1)
    check('no subtitle selected: no decode error surfaced', calls.error, [])
  } finally {
    err.restore()
    await handle.destroy()
  }
}

// --- ④ 播中切轨（对照组）：新轨经 loadSoftSubtitleTrack 注册、切过去 ---
{
  resetPresets()
  const { handle, player, calls } = await makeHandle(41)
  try {
    await sleep(100)
    check('switch: initial track selected', player.getSelectedSubtitleStreamId(), 3)
    await handle.setSubtitleSelection(42, null)
    check('switch: selectSubtitle called with new track', player.selectSubtitleCalls, [4])
    check('switch: selected is new track', player.getSelectedSubtitleStreamId(), 4)
    check('switch: subtitle re-enabled', player.setSubtitleEnableCalls, [true, true])
    check('switch: no missing report', calls.subtitleMissing, [])
    check('switch: no decode error', calls.error, [])
  } finally {
    await handle.destroy()
  }
}

console.log(`softDecodeSubtitlesStart: ${passed} passed`)
