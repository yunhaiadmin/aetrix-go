// App 质感线 3 单测：composables/player/usePlayerGestures.ts（手机端原生手势状态机）
// 运行：cd user_frontend && node --experimental-strip-types tests/playerGestures.test.mjs
// 纯逻辑单测：不挂载 DOM，所有副作用经依赖注入记录调用；计时用真实定时器。
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const {
  usePlayerGestures,
  GESTURE_TAP_DELAY_MS,
  GESTURE_LONG_PRESS_MS,
  GESTURE_EDGE_GUARD_PX,
  GESTURE_MOVE_THRESHOLD_PX,
  GESTURE_DOUBLE_TAP_SEEK_SECONDS,
  GESTURE_HORIZONTAL_SECONDS_PER_PX,
  GESTURE_VERTICAL_RANGE_PX,
  GESTURE_VERTICAL_RANGE_MIN_PX,
  gestureVerticalRangePx,
  GESTURE_MAX_DIM_OPACITY,
  GESTURE_IGNORE_SELECTOR,
} = await import('../src/composables/player/usePlayerGestures.ts')
const { usePlayerVolumeFullscreen } = await import(
  '../src/composables/player/usePlayerVolumeFullscreen.ts'
)
const { ref } = await import('vue')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
const near = (a, b, eps = 1e-6) => Math.abs(a - b) <= eps

const VIEW = { width: 390, height: 844 }

function make(over = {}) {
  const state = {
    active: true,
    locked: false,
    guest: false,
    paused: false,
    t: 30,
    dur: 600,
    soft: false,
    ios: false,
    rate: 1,
    vol: 0.5,
    ...over,
  }
  const calls = {
    seek: [],
    play: 0,
    controls: 0,
    toast: [],
    rate: [],
    volume: [],
  }
  const deps = {
    isActive: () => state.active,
    isLocked: () => state.locked,
    isGuestLocked: () => state.guest,
    isPaused: () => state.paused,
    getViewport: () => over.viewport || VIEW,
    getCurrentTime: () => state.t,
    getDuration: () => state.dur,
    isSoft: () => state.soft,
    isIOS: () => state.ios,
    getRate: () => state.rate,
    applyTempRate: (m) => calls.rate.push(m),
    getVolume: () => state.vol,
    setVolume: (v) => {
      calls.volume.push(v)
      state.vol = v
    },
    seekTo: (t) => calls.seek.push(t),
    togglePlay: () => {
      calls.play += 1
      state.paused = !state.paused
    },
    toggleControls: () => {
      calls.controls += 1
    },
    showToast: (t) => calls.toast.push(t),
  }
  const gestures = usePlayerGestures(deps)
  return { gestures, deps, state, calls }
}

let seq = 1
function ptr(x, y, over = {}) {
  return {
    pointerId: 1,
    pointerType: 'touch',
    clientX: x,
    clientY: y,
    target: null,
    currentTarget: null,
    ...over,
  }
}
function tap(g, x, y, over = {}) {
  g.onPointerDown(ptr(x, y, over))
  g.onPointerUp(ptr(x, y, over))
}
// 每次新 pointer 用独立 id，避免和前一次（已抬手）混在一起
function freshTap(g, x, y, over = {}) {
  const pointerId = seq++
  tap(g, x, y, { pointerId, ...over })
}

// ---- 常量口径 ----
check('tap 延迟 260ms', GESTURE_TAP_DELAY_MS, 260)
check('长按 500ms', GESTURE_LONG_PRESS_MS, 500)
check('iOS 边缘避让 28px', GESTURE_EDGE_GUARD_PX, 28)
check('方向锁阈值 10–12px', GESTURE_MOVE_THRESHOLD_PX >= 10 && GESTURE_MOVE_THRESHOLD_PX <= 12, true)
check('双击步长 10s', GESTURE_DOUBLE_TAP_SEEK_SECONDS, 10)
check('横滑灵敏度 0.25 s/px', GESTURE_HORIZONTAL_SECONDS_PER_PX, 0.25)
check('亮度蒙层上限 0.7', GESTURE_MAX_DIM_OPACITY, 0.7)
check(
  '忽略名单含控制条/顶栏/弹层/锁钮/提示卡/按钮/输入框/链接',
  ['.wp-bar', '.wp-top', '.wp-sheet-root', '.wp-lock', '.wp-notice', '.wp-audio-blocked', 'button', 'input', 'a'].every(
    (s) => GESTURE_IGNORE_SELECTOR.includes(s),
  ),
  true,
)

// ---- 1) 目标过滤 / 鼠标放行 ----
{
  const { gestures: g, calls } = make()
  const barTarget = {
    closest: (sel) => (sel.includes('.wp-bar') ? {} : null),
  }
  const pid = seq++
  g.onPointerDown(ptr(200, 500, { pointerId: pid, target: barTarget }))
  g.onPointerUp(ptr(200, 500, { pointerId: pid, target: barTarget }))
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('过滤：控制条内点按不切控制层', calls.controls, 0)
  check('过滤：控制条内点按不进入手势（无 suppressClick）', g.suppressClick(), false)

  // 鼠标（桌面）：完全放行，不产生手势、不抑制原 click 路径
  const m = make()
  m.gestures.onPointerDown(ptr(200, 500, { pointerId: seq++, pointerType: 'mouse' }))
  m.gestures.onPointerUp(ptr(200, 500, { pointerId: seq++, pointerType: 'mouse' }))
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('鼠标 pointerType 放行：不切控制层、不抑制 click', [m.calls.controls, m.gestures.suppressClick()], [0, false])
  // 自定义过滤依赖可覆盖默认 closest 判定
  let asked = 0
  const custom = make()
  const g2 = usePlayerGestures({
    ...custom.deps,
    isInteractiveTarget: () => {
      asked += 1
      return true
    },
  })
  g2.onPointerDown(ptr(200, 500, { pointerId: seq++ }))
  g2.onPointerUp(ptr(200, 500, { pointerId: seq++ }))
  check('自定义 isInteractiveTarget 生效', asked >= 1, true)
}

// ---- 2) iOS 边缘返回避让 ----
{
  const { gestures: g, calls } = make()
  freshTap(g, GESTURE_EDGE_GUARD_PX - 8, 400)
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('边缘：clientX < 28 的单击被忽略', calls.controls, 0)
  // 边缘起手横滑也不产生 seek
  const pid = seq++
  g.onPointerDown(ptr(12, 400, { pointerId: pid }))
  g.onPointerMove(ptr(140, 400, { pointerId: pid }))
  g.onPointerUp(ptr(140, 400, { pointerId: pid }))
  check('边缘：边缘起手横滑不 seek、不出 HUD', [calls.seek.length, g.hud.value], [0, null])
  // 28px 内侧（边界值）正常
  freshTap(g, GESTURE_EDGE_GUARD_PX, 400)
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('边缘：clientX = 28 正常响应', calls.controls, 1)
  g.dispose()
}

// ---- 3) 单击延迟 260ms（等双击窗口） ----
{
  const { gestures: g, calls } = make()
  const pid = seq++
  g.onPointerDown(ptr(200, 400, { pointerId: pid }))
  g.onPointerUp(ptr(200, 400, { pointerId: pid }))
  check('单击：抬手时立即记录 suppressClick（浏览器补发 click 由页面放行）', g.suppressClick(), true)
  await sleep(100)
  check('单击：100ms 时还没切控制层（等双击窗）', calls.controls, 0)
  await sleep(GESTURE_TAP_DELAY_MS - 100 + 60)
  check('单击：260ms 后未触发双击 → 切控制层一次', calls.controls, 1)
  g.dispose()
}

// ---- 4) 双击三分区 + 涟漪 ----
{
  const { gestures: g, calls, state } = make({ t: 30, dur: 600 })
  const pid1 = seq++
  const pid2 = seq++
  tap(g, 50, 400, { pointerId: pid1 })
  tap(g, 50, 400, { pointerId: pid2 })
  check('双击左 1/3：后退 10s', calls.seek, [20])
  check('双击左 1/3：不触发单击切控制层', calls.controls, 0)
  check('双击左 1/3：涟漪反馈', [g.ripple.value?.kind, g.ripple.value?.text], ['back', '-10 秒'])
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('双击后不再补发单击显隐', calls.controls, 0)

  const r1 = seq++
  const r2 = seq++
  tap(g, 350, 400, { pointerId: r1 })
  tap(g, 350, 400, { pointerId: r2 })
  check('双击右 1/3：前进 10s', calls.seek, [20, 40])
  check('双击右 1/3：涟漪反馈', [g.ripple.value?.kind, g.ripple.value?.text], ['forward', '+10 秒'])

  const m1 = seq++
  const m2 = seq++
  tap(g, 200, 400, { pointerId: m1 })
  tap(g, 200, 400, { pointerId: m2 })
  check('双击中 1/3：播放/暂停', calls.play, 1)
  check('双击中 1/3：涟漪显示「暂停」（原先在播放）', [g.ripple.value?.kind, g.ripple.value?.text], ['pause', '暂停'])
  // 再双击中间（此刻已暂停）→ 显示「播放」
  const m3 = seq++
  const m4 = seq++
  tap(g, 200, 400, { pointerId: m3 })
  tap(g, 200, 400, { pointerId: m4 })
  check('双击中 1/3 再按：恢复播放并显示「播放」', [calls.play, g.ripple.value?.kind, g.ripple.value?.text], [2, 'play', '播放'])

  // 片头/片尾夹紧
  state.t = 4
  const b1 = seq++
  const b2 = seq++
  tap(g, 40, 400, { pointerId: b1 })
  tap(g, 40, 400, { pointerId: b2 })
  check('双击后退夹紧到 0s', calls.seek[calls.seek.length - 1], 0)
  state.t = 598
  const f1 = seq++
  const f2 = seq++
  tap(g, 360, 400, { pointerId: f1 })
  tap(g, 360, 400, { pointerId: f2 })
  check('双击前进夹紧到片长', calls.seek[calls.seek.length - 1], 600)
  // 涟漪自动消失
  await sleep(700)
  check('涟漪 620ms 后自动清除', g.ripple.value, null)
  g.dispose()
}

// ---- 5) 长按 ~500ms：临时 2× 倍速 + HUD，松手复位 ----
{
  const { gestures: g, calls } = make({ rate: 1.25 })
  const pid = seq++
  g.onPointerDown(ptr(200, 400, { pointerId: pid }))
  await sleep(GESTURE_LONG_PRESS_MS - 120)
  check('长按 500ms 内：尚未进入倍速', [calls.rate.length, g.hud.value], [0, null])
  await sleep(180)
  check('长按 500ms：进入临时 2× 倍速', calls.rate, [2])
  check('长按 HUD：倍速 / 2× / 松手恢复原速', [g.hud.value?.kind, g.hud.value?.label, g.hud.value?.main, g.hud.value?.sub], ['speed', '倍速', '2×', '松手恢复原速'])
  g.onPointerUp(ptr(200, 400, { pointerId: pid }))
  check('松手：恢复基础倍速（null）', calls.rate, [2, null])
  check('松手：HUD 清空', g.hud.value, null)
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('长按松手不算单击（不切控制层）', calls.controls, 0)

  // 暂停中长按：忽略倍速，也不算单击
  const p = make({ paused: true })
  const pidP = seq++
  p.gestures.onPointerDown(ptr(200, 400, { pointerId: pidP }))
  await sleep(GESTURE_LONG_PRESS_MS + 40)
  p.gestures.onPointerUp(ptr(200, 400, { pointerId: pidP }))
  await sleep(GESTURE_TAP_DELAY_MS + 40)
  check('暂停中长按：不调倍速、不切控制层', [p.calls.rate, p.calls.controls], [[], 0])
  g.dispose()
  p.gestures.dispose()
}

// ---- 6) 方向锁：阈值内算 tap，超过后锁定 ----
{
  const { gestures: g, calls } = make()
  // 阈值内小抖动后抬手 → 仍是 tap
  const pid = seq++
  g.onPointerDown(ptr(200, 400, { pointerId: pid }))
  g.onPointerMove(ptr(200 + GESTURE_MOVE_THRESHOLD_PX - 3, 400, { pointerId: pid }))
  g.onPointerUp(ptr(200 + GESTURE_MOVE_THRESHOLD_PX - 3, 400, { pointerId: pid }))
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('方向锁：阈值内移动按单击处理', calls.controls, 1)

  // 横向超过阈值 → 锁 horizontal，结束时只 seek 一次，不切控制层
  const h = make({ t: 40, dur: 600 })
  const pidH = seq++
  h.gestures.onPointerDown(ptr(100, 400, { pointerId: pidH }))
  h.gestures.onPointerMove(ptr(100 + GESTURE_MOVE_THRESHOLD_PX + 8, 400, { pointerId: pidH }))
  check('方向锁：横向锁后出现 seek HUD', h.gestures.hud.value?.kind, 'seek')
  h.gestures.onPointerUp(ptr(100 + GESTURE_MOVE_THRESHOLD_PX + 8, 400, { pointerId: pidH }))
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('方向锁：横向手势不触发单击', h.calls.controls, 0)
  check('方向锁：横向手势松手 seek 一次', h.calls.seek.length, 1)

  // 纵向超过阈值 → 锁 vertical，不 seek / 不切控制层
  const v = make()
  const pidV = seq++
  v.gestures.onPointerDown(ptr(100, 400, { pointerId: pidV }))
  v.gestures.onPointerMove(ptr(100, 400 + GESTURE_MOVE_THRESHOLD_PX + 8, { pointerId: pidV }))
  check('方向锁：纵向锁后出现亮度 HUD', v.gestures.hud.value?.kind, 'brightness')
  v.gestures.onPointerUp(ptr(100, 400 + GESTURE_MOVE_THRESHOLD_PX + 8, { pointerId: pidV }))
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('方向锁：纵向手势不 seek、不切控制层', [v.calls.seek.length, v.calls.controls], [0, 0])
  g.dispose()
  h.gestures.dispose()
  v.gestures.dispose()
}

// ---- 7) 多指：第二指按下立即中止并回滚 ----
{
  // 7a) 竖滑音量进行中，第二指按下 → 音量回滚到起手值、HUD 消失、本次不再生效
  const { gestures: g, calls, state } = make({ vol: 0.4 })
  const pid1 = seq++
  g.onPointerDown(ptr(300, 500, { pointerId: pid1 }))
  g.onPointerMove(ptr(300, 500 - GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: pid1 }))
  check('多指前：音量已跟手调到 0.9', near(state.vol, 0.9), true)
  check('多指前：音量 HUD 在', g.hud.value?.kind, 'volume')
  const pid2 = seq++
  g.onPointerDown(ptr(150, 400, { pointerId: pid2 }))
  check('第二指按下：立即中止（HUD 消失）', g.hud.value, null)
  check('第二指按下：音量回滚到起手值 0.4', state.vol, 0.4)
  const volCallsAtAbort = calls.volume.length
  g.onPointerMove(ptr(300, 300, { pointerId: pid1 }))
  g.onPointerMove(ptr(150, 500, { pointerId: pid2 }))
  g.onPointerUp(ptr(150, 500, { pointerId: pid2 }))
  g.onPointerUp(ptr(300, 300, { pointerId: pid1 }))
  check('中止后：两指移动/抬手不再改音量、不 seek、不切控制层', [calls.volume.length, calls.seek.length, calls.controls], [volCallsAtAbort, 0, 0])
  await sleep(GESTURE_TAP_DELAY_MS + 40)
  check('中止后：不会补发单击', calls.controls, 0)

  // 7b) 长按计时中第二指按下 → 取消长按，不起倍速
  const p = make()
  const a = seq++
  p.gestures.onPointerDown(ptr(200, 400, { pointerId: a }))
  await sleep(200)
  const b = seq++
  p.gestures.onPointerDown(ptr(150, 400, { pointerId: b }))
  await sleep(GESTURE_LONG_PRESS_MS)
  p.gestures.onPointerUp(ptr(150, 400, { pointerId: b }))
  p.gestures.onPointerUp(ptr(200, 400, { pointerId: a }))
  check('长按中第二指按下：取消长按、不调倍速', p.calls.rate, [])
  g.dispose()
  p.gestures.dispose()
}

// ---- 8) 竖滑：左半屏亮度蒙层，右半屏音量 ----
{
  const { gestures: g, calls, state } = make({ vol: 0.5 })
  // 左半屏向下 110px → 亮度 50%，蒙层 opacity = 0.35
  const l1 = seq++
  g.onPointerDown(ptr(100, 300, { pointerId: l1 }))
  g.onPointerMove(ptr(100, 300 + GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: l1 }))
  check('左竖滑：亮度 HUD 50%', [g.hud.value?.kind, g.hud.value?.label, g.hud.value?.main], ['brightness', '亮度', '50%'])
  check('左竖滑：亮度条 fill 0.5', g.hud.value?.fill, 0.5)
  check('左竖滑：蒙层 opacity 0.35', near(g.dimOpacity.value, GESTURE_MAX_DIM_OPACITY * 0.5), true)
  g.onPointerUp(ptr(100, 300 + GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: l1 }))
  check('左竖滑松手：HUD 消失、蒙层保持 0.35', [g.hud.value, near(g.dimOpacity.value, 0.35)], [null, true])

  // 再向上 110px → 回到亮度 100%，蒙层 0
  const l2 = seq++
  g.onPointerDown(ptr(100, 500, { pointerId: l2 }))
  g.onPointerMove(ptr(100, 500 - GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: l2 }))
  check('左竖滑向上：亮度回 100%、蒙层 0', [g.hud.value?.main, near(g.dimOpacity.value, 0)], ['100%', true])
  g.onPointerUp(ptr(100, 500 - GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: l2 }))

  // 蒙层夹紧：向下超过一屏 → 亮度 0%，opacity 0.7（不超 0.7）
  const l3 = seq++
  g.onPointerDown(ptr(100, 100, { pointerId: l3 }))
  g.onPointerMove(ptr(100, 700, { pointerId: l3 }))
  check('左竖滑夹紧：亮度 0%、蒙层上限 0.7', [g.hud.value?.main, near(g.dimOpacity.value, 0.7)], ['0%', true])
  g.onPointerUp(ptr(100, 700, { pointerId: l3 }))

  // 右半屏向上 110px → 音量 0.5 → 1.0
  const r1 = seq++
  g.onPointerDown(ptr(300, 500, { pointerId: r1 }))
  g.onPointerMove(ptr(300, 500 - GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: r1 }))
  check('右竖滑：音量 HUD 100%', [g.hud.value?.kind, g.hud.value?.label, g.hud.value?.main], ['volume', '音量', '100%'])
  check('右竖滑：音量写入 1 并夹紧', [state.vol, calls.volume[calls.volume.length - 1]], [1, 1])
  g.onPointerUp(ptr(300, 500 - GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: r1 }))
  check('右竖滑松手：HUD 消失、音量保持', [g.hud.value, state.vol], [null, 1])

  // 右半屏向下 220px → 音量到 0
  const r2 = seq++
  g.onPointerDown(ptr(300, 100, { pointerId: r2 }))
  g.onPointerMove(ptr(300, 100 + GESTURE_VERTICAL_RANGE_PX, { pointerId: r2 }))
  check('右竖滑向下：音量到 0', [state.vol, g.hud.value?.main], [0, '0%'])
  g.onPointerUp(ptr(300, 100 + GESTURE_VERTICAL_RANGE_PX, { pointerId: r2 }))
  g.dispose()

  // 软解：右竖滑只弹一次「软解模式请用系统音量」，不改音量、不显 HUD
  const soft = make({ soft: true, vol: 0.6 })
  const s = seq++
  soft.gestures.onPointerDown(ptr(300, 500, { pointerId: s }))
  soft.gestures.onPointerMove(ptr(300, 450, { pointerId: s }))
  soft.gestures.onPointerMove(ptr(300, 400, { pointerId: s }))
  soft.gestures.onPointerMove(ptr(300, 350, { pointerId: s }))
  soft.gestures.onPointerUp(ptr(300, 350, { pointerId: s }))
  check('软解右竖滑：toast 只弹一次', soft.calls.toast, ['软解模式请用系统音量'])
  check('软解右竖滑：不写音量、不出 HUD、不切控制层', [soft.calls.volume.length, soft.gestures.hud.value, soft.calls.controls], [0, null, 0])

  // iOS：单次手势内只提示一次「请用侧边音量键」
  const ios = make({ ios: true, vol: 0.6 })
  const i1 = seq++
  ios.gestures.onPointerDown(ptr(300, 500, { pointerId: i1 }))
  ios.gestures.onPointerMove(ptr(300, 450, { pointerId: i1 }))
  ios.gestures.onPointerMove(ptr(300, 400, { pointerId: i1 }))
  ios.gestures.onPointerUp(ptr(300, 400, { pointerId: i1 }))
  check('iOS 右竖滑：单次手势 toast 只弹一次', ios.calls.toast, ['请用侧边音量键'])
  check('iOS 右竖滑：不写音量、不出 HUD', [ios.calls.volume.length, ios.gestures.hud.value], [0, null])
  // 下一次手势再弹（每手势一次）
  const i2 = seq++
  ios.gestures.onPointerDown(ptr(300, 500, { pointerId: i2 }))
  ios.gestures.onPointerMove(ptr(300, 400, { pointerId: i2 }))
  ios.gestures.onPointerUp(ptr(300, 400, { pointerId: i2 }))
  check('iOS 右竖滑：下一次手势重新提示一次', ios.calls.toast, ['请用侧边音量键', '请用侧边音量键'])
  soft.gestures.dispose()
  ios.gestures.dispose()
}

// ---- 9) 横滑：预览 HUD，松手一次性 seekTo ----
{
  const { gestures: g, calls } = make({ t: 30, dur: 600 })
  const pid = seq++
  g.onPointerDown(ptr(200, 400, { pointerId: pid }))
  g.onPointerMove(ptr(300, 400, { pointerId: pid }))
  // dx=100 → +25s → 55s
  check('横滑预览：HUD 目标时刻 0:55 / +25 秒', [g.hud.value?.kind, g.hud.value?.main, g.hud.value?.sub], ['seek', '0:55', '+25 秒'])
  check('横滑预览：进度条 fill = 55/600', near(g.hud.value?.fill, 55 / 600), true)
  check('横滑预览：移动过程中不提前 seek', calls.seek.length, 0)
  g.onPointerMove(ptr(360, 400, { pointerId: pid }))
  // dx=160 → +40s → 70s
  check('横滑预览：继续右滑更新 HUD 1:10 / +40 秒', [g.hud.value?.main, g.hud.value?.sub], ['1:10', '+40 秒'])
  g.onPointerUp(ptr(360, 400, { pointerId: pid }))
  check('横滑松手：一次性 seekTo(70)', calls.seek, [70])
  check('横滑松手：HUD 消失', g.hud.value, null)

  // 向左滑到片头之外：夹紧到 0，HUD 显示实际差值
  const back = make({ t: 5, dur: 600 })
  const pidB = seq++
  back.gestures.onPointerDown(ptr(300, 400, { pointerId: pidB }))
  back.gestures.onPointerMove(ptr(200, 400, { pointerId: pidB }))
  check('横滑预览夹紧片头：0:00 / -5 秒', [back.gestures.hud.value?.main, back.gestures.hud.value?.sub], ['0:00', '-5 秒'])
  back.gestures.onPointerUp(ptr(200, 400, { pointerId: pidB }))
  check('横滑松手：seekTo(0)', back.calls.seek, [0])

  // 滑出后又滑回原位：不产生无意义的 seek
  const noop = make({ t: 30, dur: 600 })
  const pidN = seq++
  noop.gestures.onPointerDown(ptr(200, 400, { pointerId: pidN }))
  noop.gestures.onPointerMove(ptr(320, 400, { pointerId: pidN }))
  noop.gestures.onPointerMove(ptr(200, 400, { pointerId: pidN }))
  noop.gestures.onPointerUp(ptr(200, 400, { pointerId: pidN }))
  check('横滑滑回原位：不调用 seekTo', noop.calls.seek, [])
  g.dispose()
  back.gestures.dispose()
  noop.gestures.dispose()
}

// ---- 10) 锁定态（locked）屏蔽全部手势 ----
{
  const { gestures: g, calls, state } = make({ locked: true, vol: 0.5 })
  freshTap(g, 200, 400)
  await sleep(GESTURE_TAP_DELAY_MS + 40)
  check('locked：单击不切控制层', calls.controls, 0)
  // 横滑不 seek
  const pidH = seq++
  g.onPointerDown(ptr(100, 400, { pointerId: pidH }))
  g.onPointerMove(ptr(250, 400, { pointerId: pidH }))
  g.onPointerUp(ptr(250, 400, { pointerId: pidH }))
  // 竖滑不改音量/亮度
  const pidV = seq++
  g.onPointerDown(ptr(300, 500, { pointerId: pidV }))
  g.onPointerMove(ptr(300, 300, { pointerId: pidV }))
  g.onPointerUp(ptr(300, 300, { pointerId: pidV }))
  // 长按不倍速
  const pidL = seq++
  g.onPointerDown(ptr(200, 400, { pointerId: pidL }))
  await sleep(GESTURE_LONG_PRESS_MS + 40)
  g.onPointerUp(ptr(200, 400, { pointerId: pidL }))
  check('locked：横滑/竖滑/长按/双击全被忽略', [calls.seek.length, state.vol, near(g.dimOpacity.value, 0), calls.rate.length, g.hud.value, g.ripple.value], [0, 0.5, true, 0, null, null])
  g.dispose()
}

// ---- 11) 一起看成员（wtGuestLocked）：seek/播放暂停/长按忽略，单击与音量照常 ----
{
  const { gestures: g, calls, state } = make({ guest: true, t: 30, dur: 600, vol: 0.5 })
  // 双击左/右/中 全部忽略
  const l1 = seq++
  const l2 = seq++
  tap(g, 40, 400, { pointerId: l1 })
  tap(g, 40, 400, { pointerId: l2 })
  const r1 = seq++
  const r2 = seq++
  tap(g, 350, 400, { pointerId: r1 })
  tap(g, 350, 400, { pointerId: r2 })
  const m1 = seq++
  const m2 = seq++
  tap(g, 200, 400, { pointerId: m1 })
  tap(g, 200, 400, { pointerId: m2 })
  check('guestLocked：双击三分区全忽略', [calls.seek.length, calls.play, g.ripple.value], [0, 0, null])

  // 横滑忽略（不出 HUD、不 seek、不切控制层）
  const pidH = seq++
  g.onPointerDown(ptr(100, 400, { pointerId: pidH }))
  g.onPointerMove(ptr(260, 400, { pointerId: pidH }))
  check('guestLocked：横滑不出 HUD', g.hud.value, null)
  g.onPointerUp(ptr(260, 400, { pointerId: pidH }))
  check('guestLocked：横滑不 seek', calls.seek, [])

  // 长按忽略倍速
  const pidL = seq++
  g.onPointerDown(ptr(200, 400, { pointerId: pidL }))
  await sleep(GESTURE_LONG_PRESS_MS + 40)
  check('guestLocked：长按不倍速、不出 HUD', [calls.rate, g.hud.value], [[], null])
  g.onPointerUp(ptr(200, 400, { pointerId: pidL }))
  await sleep(GESTURE_TAP_DELAY_MS + 40)
  check('guestLocked：长按松手不算单击', calls.controls, 0)

  // 单击照常切控制层
  freshTap(g, 200, 400)
  await sleep(GESTURE_TAP_DELAY_MS + 60)
  check('guestLocked：单击切控制层照常', calls.controls, 1)

  // 竖滑音量（个人操作）照常
  const pidV = seq++
  g.onPointerDown(ptr(300, 500, { pointerId: pidV }))
  g.onPointerMove(ptr(300, 500 - GESTURE_VERTICAL_RANGE_PX / 2, { pointerId: pidV }))
  check('guestLocked：右竖滑音量照常', [state.vol, g.hud.value?.kind], [1, 'volume'])
  g.onPointerUp(ptr(300, 400, { pointerId: pidV }))
  g.dispose()
}

// ---- 12) pointercancel / dispose 清理 ----
{
  const { gestures: g, state } = make({ vol: 0.5 })
  const pid = seq++
  g.onPointerDown(ptr(300, 500, { pointerId: pid }))
  g.onPointerMove(ptr(300, 300, { pointerId: pid }))
  const changed = state.vol
  check('cancel 前：音量已改', changed > 0.5, true)
  g.onPointerCancel(ptr(300, 300, { pointerId: pid }))
  check('pointercancel：回滚音量与 HUD', [state.vol, g.hud.value], [0.5, null])

  // 长按中途卸载：倍速恢复，定时器清掉
  const p = make()
  const pid2 = seq++
  p.gestures.onPointerDown(ptr(200, 400, { pointerId: pid2 }))
  await sleep(GESTURE_LONG_PRESS_MS + 40)
  check('dispose 前：已进入 2× 倍速', p.calls.rate, [2])
  p.gestures.dispose()
  check('dispose：恢复基础倍速并清 HUD', [p.calls.rate, p.gestures.hud.value], [[2, null], null])
  p.gestures.dispose()
  check('dispose 幂等：不重复恢复倍速', p.calls.rate, [2, null])
  g.dispose()
}

// ---- 12b) 竖滑量程按视口高度自适应（844×390 横屏约 195px，竖屏 390×844 仍 220px）----
{
  check('竖滑量程：竖屏 390×844 → 220（上限）', gestureVerticalRangePx(844), 220)
  check('竖滑量程：横屏 844×390 → 195（视口高度一半）', gestureVerticalRangePx(390), 195)
  check('竖滑量程：极矮视口不低于下限 140', [GESTURE_VERTICAL_RANGE_MIN_PX, gestureVerticalRangePx(160)], [140, 140])
  check('竖滑量程：未知高度兜底 220', gestureVerticalRangePx(0), 220)

  // 横屏手机（844×390）右半屏向上拖 195px（视口高度一半）→ 音量从 0 到 100%
  const land = make({ vol: 0, viewport: { width: 844, height: 390 } })
  const pidL = seq++
  land.gestures.onPointerDown(ptr(600, 260, { pointerId: pidL }))
  land.gestures.onPointerMove(ptr(600, 260 - gestureVerticalRangePx(390), { pointerId: pidL }))
  check('横屏竖滑：拖满视口一半（195px）音量到 1', [near(land.state.vol, 1), land.gestures.hud.value?.main], [true, '100%'])
  land.gestures.onPointerUp(ptr(600, 260 - gestureVerticalRangePx(390), { pointerId: pidL }))
  land.gestures.dispose()

  // 同手势竖屏（390×844）：量程仍 220px，拖 195px 只到 195/220
  const port = make({ vol: 0 })
  const pidP = seq++
  port.gestures.onPointerDown(ptr(300, 500, { pointerId: pidP }))
  port.gestures.onPointerMove(ptr(300, 500 - gestureVerticalRangePx(390), { pointerId: pidP }))
  check('竖屏竖滑：量程仍 220（同 195px 未到满格）', near(port.state.vol, 195 / 220), true)
  port.gestures.onPointerUp(ptr(300, 500 - gestureVerticalRangePx(390), { pointerId: pidP }))
  port.gestures.dispose()
}

// ---- 13) usePlayerVolumeFullscreen.setVolume：非软解写 <video>.volume 并取消静音；软解不动作 ----
{
  const makeVF = (over = {}) => {
    const video = { volume: 0.3, muted: true }
    const toasts = []
    const r = usePlayerVolumeFullscreen({
      videoEl: ref(over.video === null ? null : video),
      rootEl: ref(null),
      softActive: ref(!!over.soft),
      showToast: (t) => toasts.push(t),
      pokeControls: () => {},
      measureLayout: () => {},
    })
    return { r, video, toasts }
  }
  const a = makeVF()
  a.r.setVolume(0.65)
  check('setVolume：写 volume 并同步镜像', [near(a.video.volume, 0.65), near(a.r.volume.value, 0.65)], [true, true])
  check('setVolume：>0 自动取消静音', [a.video.muted, a.r.muted.value], [false, false])
  a.r.setVolume(2)
  check('setVolume：上限夹紧到 1', a.video.volume, 1)
  a.r.setVolume(-1)
  check('setVolume：下限夹紧到 0', a.video.volume, 0)
  const s = makeVF({ soft: true })
  s.r.setVolume(0.9)
  check('setVolume：软解模式不动作', [s.video.volume, s.toasts], [0.3, []])
  const n = makeVF({ video: null })
  n.r.setVolume(0.5)
  check('setVolume：无 video 安全返回', n.toasts, [])
}

// ---- 14) WebPlayerView 接线契约（源码断言，node 不挂载 SFC） ----
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check('view: 引入并接线 usePlayerGestures', wpv.includes("from '@/composables/player/usePlayerGestures'") && wpv.includes('usePlayerGestures({'), true)
  check(
    'view: 根节点 pointer 事件接到手势状态机',
    wpv.includes('@pointerdown="onRootPointerDown"') &&
      wpv.includes('@pointermove="handleGestureMove"') &&
      wpv.includes('@pointerup="handleGestureUp"') &&
      wpv.includes('@pointercancel="handleGestureCancel"') &&
      wpv.includes('@touchstart.passive="onRootTouchStart"'),
    true,
  )
  check('view: onRootPointerDown 先走 onPlayerPointerDown（首行契约保持）', /function onRootPointerDown\(e: PointerEvent\): void \{\n  onPlayerPointerDown\(\)\n  handleGestureDown\(e\)\n\}/.test(wpv), true)
  check(
    'view: 原有三个手势入口签名与首行 ensurePlaybackAudioSession 保持',
    ['onSoftTap', 'onPlayerPointerDown', 'onAudioBlockedTap'].every((fn) =>
      new RegExp(`function ${fn}\\(\\): void \\{\\n(?:  //[^\\n]*\\n)*  ensurePlaybackAudioSession\\(\\)\\n`).test(wpv),
    ),
    true,
  )
  check('view: onVideoTap 放行手势刚处理过的补发 click', /function onVideoTap\(\): void \{\n(?:  \/\/[^\n]*\n)*  if \(suppressGestureClick\(\)\) return\n  toggleControlsVisibility\(\)\n\}/.test(wpv), true)
  check(
    'view: 桌面 mousemove 改走 onRootMouseMove（忽略触屏补发的兼容 mousemove，避免一次点按先亮再切）',
    wpv.includes('@mousemove="onRootMouseMove"') &&
      !wpv.includes('@mousemove="pokeControls"') &&
      /function onRootMouseMove\(e: MouseEvent\): void \{\n  if \(suppressGestureClick\(\)\) return\n[\s\S]{0,220}firesTouchEvents/.test(wpv),
    true,
  )
  check('view: 抽出统一 seekTo(target, poke) 三管线', wpv.includes('function seekTo(target: number, poke = true): void {') && /function onSeekCommit\(e: Event\): void \{[\s\S]{0,220}seekTo\(target\)\n\}/.test(wpv), true)
  check('view: 手势 seek 走统一 seekTo 且不唤醒控制条', wpv.includes('seekTo: (target) => seekTo(target, false)'), true)
  check('view: 手势接线含依赖（软解/iOS/倍速/音量/锁定）', ['isSoft: () => softActive.value', 'isIOS: () => isIOSDevice', 'applyTempRate,', 'setVolume,', 'isGuestLocked: () => wtGuestLocked.value', 'isLocked: () => locked.value'].every((s) => wpv.includes(s)), true)
  check('view: 卸载时 dispose 手势定时器', /onUnmounted\(\(\) => \{[\s\S]{0,160}stopWait\(true\)\n  disposePlayerGestures\(\)/.test(wpv), true)
  check('view: 亮度蒙层 .wp-dim 放在字幕层之前（DOM 顺序在 .wp-subs 之上、z-index 低于字幕）', wpv.includes('class="wp-dim" :style="{ opacity: dimOpacity }"') && wpv.indexOf('class="wp-dim"') < wpv.indexOf('class="wp-subs"'), true)
  check('view: HUD / 涟漪绑定到手势状态', wpv.includes('v-if="gestureHud"') && wpv.includes('v-if="gestureRipple"') && wpv.includes('wp-ripple-pop'), true)
  const style = wpv.slice(wpv.indexOf('<style'))
  const rootRule = style.slice(style.indexOf('.wp-root {'), style.indexOf('}', style.indexOf('.wp-root {')))
  check('style: .wp-root 补 overscroll/user-select/callout/touch-action', ['overscroll-behavior: none', 'user-select: none', '-webkit-user-select: none', '-webkit-touch-callout: none', 'touch-action: none'].every((s) => rootRule.includes(s)), true)
  check('style: .wp-dim 纯 opacity 蒙层、z-index 8（弹幕 8 之上、字幕 9 之下）', /\.wp-dim \{[^}]*background: #000;[^}]*pointer-events: none;/.test(style) && /\.wp-dim \{[^}]*z-index: 8;/.test(style), true)
  check('style: 涟漪动效只动 transform/opacity，reduced-motion 降级静态', /@keyframes wp-ripple-pop \{[\s\S]*?transform: translate\(-50%, -50%\) scale\(1\.16\);\n  \}\n\}/.test(style) && /@media \(prefers-reduced-motion: reduce\) \{\n  \.wp-ripple \{\n    animation: none;/.test(style), true)
  check('style: 播放器按钮 :active 按压态（含 .wp-icon / .wp-lock / .wp-back）', ['.wp-icon:active', '.wp-lock:active', '.wp-back:active', '.wp-together:active'].every((s) => style.includes(s)), true)
  check('view: 不做 CSS 伪横屏旋转（无 rotate(90deg) / rotate(-90deg)）', /rotate\((?:-?90)deg\)/.test(wpv), false)
}

console.log(`\nplayerGestures: ${passed} passed`)
