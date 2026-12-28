// F2 拆分单测：composables/player/usePlayerVolumeFullscreen.ts（音量 / 静音 / 全屏横屏）。
// 运行：cd user_frontend && node --experimental-strip-types tests/playerVolumeFullscreen.test.mjs
// 纯逻辑单测：不触 DOM，video / document / screen / window 全部用内存桩。
import { register } from 'node:module'
import assert from 'node:assert'

register('./playerSplit.hooks.mjs', import.meta.url)

const { ref } = await import('vue')
const { usePlayerVolumeFullscreen } = await import(
  '../src/composables/player/usePlayerVolumeFullscreen.ts'
)

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const flush = () => new Promise((r) => setTimeout(r, 0))

// ---- 环境桩 ----
let coarse = false
let timeoutCalls = []
globalThis.window = {
  matchMedia: () => ({ matches: coarse }),
  setTimeout: (fn, ms) => {
    timeoutCalls.push({ fn, ms })
    return timeoutCalls.length
  },
}
const doc = {
  fullscreenElement: null,
  exits: 0,
  async exitFullscreen() {
    this.exits += 1
    this.fullscreenElement = null
  },
}
globalThis.document = doc
const orient = {
  lockResult: 'ok',
  lockCalls: [],
  unlockCalls: 0,
  async lock(o) {
    this.lockCalls.push(o)
    if (this.lockResult === 'throw') throw new Error('denied')
  },
  unlock() {
    this.unlockCalls += 1
  },
}
globalThis.screen = { orientation: orient }

function make(over = {}) {
  const toasts = []
  let pokes = 0
  let measures = 0
  const video = over.video !== undefined ? over.video : { volume: 0.8, muted: false }
  const deps = {
    videoEl: ref(video),
    rootEl: ref(over.rootEl ?? null),
    softActive: ref(over.softActive ?? false),
    showToast: (t) => toasts.push(t),
    pokeControls: () => {
      pokes += 1
    },
    measureLayout: () => {
      measures += 1
    },
  }
  const r = usePlayerVolumeFullscreen(deps)
  return { deps, r, toasts, video, pokes: () => pokes, measures: () => measures }
}
function resetEnv() {
  coarse = false
  timeoutCalls = []
  doc.fullscreenElement = null
  doc.exits = 0
  orient.lockResult = 'ok'
  orient.lockCalls = []
  orient.unlockCalls = 0
}

// 1) 音量镜像与显示口径
{
  resetEnv()
  const t = make()
  t.r.syncVolumeFromVideo()
  check('sync: mirrors volume', t.r.volume.value, 0.8)
  check('sync: mirrors muted', t.r.muted.value, false)
  check('display: unmuted 80%', [t.r.displayVolume.value, t.r.displayVolumePct.value, t.r.volBubbleLeft.value], [0.8, 80, '46.4px'])
  t.r.muted.value = true
  check('display: muted → 0', [t.r.displayVolume.value, t.r.displayVolumePct.value, t.r.volBubbleLeft.value], [0, 0, '0.0px'])
  const empty = make({ video: null })
  empty.r.syncVolumeFromVideo()
  check('sync: no video no-op', empty.r.volume.value, 1)
}

// 2) 音量条拖动 / 输入
{
  resetEnv()
  const t = make()
  t.r.onVolGrab()
  check('grab: native starts dragging', t.r.volDragging.value, true)
  check('grab: pokes controls', t.pokes(), 1)
  t.r.onVolRelease()
  check('release: ends dragging', t.r.volDragging.value, false)

  t.r.onVolumeInput({ target: { value: '40' } })
  check('input: sets video volume', t.video.volume, 0.4)
  check('input: ref updated', t.r.volume.value, 0.4)
  check('input: pokes controls again', t.pokes(), 2)

  // 静音态拖到 >0 自动取消静音
  t.video.muted = true
  t.r.muted.value = true
  t.r.onVolumeInput({ target: { value: '60' } })
  check('input: unmutes when >0', [t.video.muted, t.r.muted.value], [false, false])
  check('input: volume 0.6', t.video.volume, 0.6)

  t.r.onVolumeInput({ target: { value: '-5' } })
  check('input: clamps low', t.video.volume, 0)

  const s = make({ softActive: true })
  s.r.onVolGrab()
  check('soft: grab ignored', s.r.volDragging.value, false)
  s.r.onVolumeInput({ target: { value: '10' } })
  check('soft: input ignored', s.video.volume, 0.8)
}

// 3) 静音 / 音量微调
{
  resetEnv()
  const t = make()
  t.r.toggleMute()
  check('mute: toggles on', [t.video.muted, t.r.muted.value], [true, true])
  check('mute: toast on', t.toasts.pop(), '已静音')
  check('mute: pokes', t.pokes(), 1)
  t.r.toggleMute()
  check('mute: toggles off', [t.video.muted, t.r.muted.value], [false, false])
  check('mute: toast off', t.toasts.pop(), '已取消静音')

  t.r.nudgeVolume(0.05)
  check('nudge: +5%', t.video.volume, 0.85)
  check('nudge: toast', t.toasts.pop(), '音量 85%')
  t.r.nudgeVolume(0.05)
  t.r.nudgeVolume(0.05)
  check('nudge: rounds to 0.95', t.video.volume, 0.95)
  t.r.nudgeVolume(0.2)
  check('nudge: clamps at 1', t.video.volume, 1)
  t.video.muted = true
  t.r.muted.value = true
  t.r.nudgeVolume(-0.05)
  check('nudge: unmutes when volume > 0', [t.video.muted, t.r.muted.value], [false, false])

  const s = make({ softActive: true })
  s.r.toggleMute()
  check('soft mute: toast only', [s.toasts.pop(), s.video.muted], ['软解模式请用系统音量', false])
  s.r.nudgeVolume(0.05)
  check('soft nudge: toast only', [s.toasts.pop(), s.video.volume], ['软解模式请用系统音量', 0.8])

  // volumechange 事件回写
  t.r.onVolumeChange({ target: { muted: true, volume: 0.3 } })
  check('volumechange: mirrors state', [t.r.muted.value, t.r.volume.value], [true, 0.3])
}

// 4) 全屏标签（粗指针 → 横屏；桌面 → 全屏）
{
  resetEnv()
  coarse = false
  check('label: desktop', make().r.fullscreenLabel.value, '全屏')
  coarse = true
  check('label: coarse pointer', make().r.fullscreenLabel.value, '横屏')
}

// 5) 全屏 / 横屏三分支
{
  resetEnv()
  const noRoot = make()
  await noRoot.r.toggleFullscreen()
  check('fullscreen: no root → no-op', [noRoot.toasts, noRoot.measures()], [[], 0])

  // 已在全屏 → 退出并解锁方向
  resetEnv()
  doc.fullscreenElement = {}
  const t = make({ rootEl: { async requestFullscreen() {} } })
  await t.r.toggleFullscreen()
  check('fullscreen: exits when already fullscreen', doc.exits, 1)
  check('fullscreen: unlocks orientation on exit', orient.unlockCalls, 1)

  // 标准 API 成功，但锁横屏被拒 + 粗指针 → 提示横拿手机
  resetEnv()
  coarse = true
  orient.lockResult = 'throw'
  let reqCalls = 0
  const root = {
    async requestFullscreen() {
      reqCalls += 1
    },
  }
  const a = make({ rootEl: root })
  await a.r.toggleFullscreen()
  await flush()
  check('fullscreen: requestFullscreen called', reqCalls, 1)
  check('fullscreen: attempted landscape lock', orient.lockCalls, ['landscape'])
  check('fullscreen: coarse + lock denied toast', a.toasts, ['横拿手机就能横屏观看'])
  check('fullscreen: re-measures layout', a.measures(), 1)

  // 标准 API 成功 + 锁横屏成功 → 不提示
  resetEnv()
  coarse = true
  reqCalls = 0
  const b = make({ rootEl: root })
  await b.r.toggleFullscreen()
  await flush()
  check('fullscreen: lock ok no toast', b.toasts, [])
  check('fullscreen: lock ok still re-measures', b.measures(), 1)

  // 标准 API 被拒 → 回落 iOS 原生全屏播放器
  resetEnv()
  coarse = true
  let webkitCalls = 0
  const videoWithWebkit = {
    volume: 1,
    muted: false,
    webkitEnterFullscreen() {
      webkitCalls += 1
    },
  }
  const c = make({
    rootEl: {
      async requestFullscreen() {
        throw new Error('denied')
      },
    },
    video: videoWithWebkit,
  })
  await c.r.toggleFullscreen()
  check('fullscreen: falls back to webkitEnterFullscreen', webkitCalls, 1)
  check('fullscreen: no toast on native fallback', c.toasts, [])

  // 没有标准 API、也没有 webkit：软解 → 横拿手机；原生 → 不支持网页全屏
  resetEnv()
  const soft = make({ rootEl: {}, softActive: true, video: videoWithWebkit })
  await soft.r.toggleFullscreen()
  check('fullscreen: soft canvas toast', soft.toasts, ['横拿手机就能横屏观看'])
  const plain = make({ rootEl: {}, video: { volume: 1, muted: false } })
  await plain.r.toggleFullscreen()
  check('fullscreen: unsupported browser toast', plain.toasts, ['这个浏览器不支持网页全屏，可用系统全屏手势'])
  check('fullscreen: soft never enters native fullscreen', webkitCalls, 1)
}

// 6) fullscreenchange / orientationchange 回调
{
  resetEnv()
  const t = make()
  doc.fullscreenElement = {}
  t.r.onFullscreenChange()
  check('fullscreenchange: enters → immersive', [t.r.isFullscreen.value, t.r.immersive.value], [true, true])
  doc.fullscreenElement = null
  t.r.onFullscreenChange()
  check('fullscreenchange: exits → not immersive', t.r.isFullscreen.value, false)
  check('fullscreenchange: exit unlocks orientation', orient.unlockCalls, 1)

  resetEnv()
  const u = make()
  u.r.onOrientationChange()
  check('orientationchange: debounced 120ms', timeoutCalls.map((c) => c.ms), [120])
  timeoutCalls[0].fn()
  check('orientationchange: re-measures layout', u.measures(), 1)
}

console.log(`\nplayerVolumeFullscreen: ${passed} passed`)
