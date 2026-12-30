// 线 5 单测：composables/player/usePlayerWatchTogetherSync.ts（一起看播放器侧同步引擎）。
// 运行：cd user_frontend && node --experimental-strip-types tests/playerWatchTogetherSync.test.mjs
// 连接/房间状态机用内存桩（stubs/useWatchTogetherFake.mjs）驱动 handlers；
// window 定时器用可手动触发的假定时器（不挂 DOM）。
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

register('./playerWatchTogetherSync.hooks.mjs', import.meta.url)

const { ref, computed } = await import('vue')
const { usePlayerWatchTogetherSync } = await import(
  '../src/composables/player/usePlayerWatchTogetherSync.ts'
)
const { wtFake } = await import('./stubs/useWatchTogetherFake.mjs')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const near = (a, b, eps = 0.05) => Math.abs(a - b) <= eps

// ---- 环境桩：window 假定时器 + localStorage ----
let intervals = []
let nextTimerId = 1
globalThis.window = {
  location: { origin: 'https://aetrix.love' },
  setInterval: (fn, ms) => {
    const id = nextTimerId++
    intervals.push({ id, fn, ms, cleared: false })
    return id
  },
  clearInterval: (id) => {
    const it = intervals.find((x) => x.id === id)
    if (it) it.cleared = true
  },
}
const storage = new Map()
globalThis.localStorage = {
  getItem: (k) => (storage.has(k) ? storage.get(k) : null),
  setItem: (k, v) => storage.set(k, String(v)),
  removeItem: (k) => storage.delete(k),
}
function activeIntervals() {
  return intervals.filter((x) => !x.cleared)
}
function fireInterval(ms) {
  const hit = activeIntervals().filter((x) => x.ms === ms)
  hit.forEach((x) => x.fn())
  return hit.length
}

/** 与 WebPlayerView.formatClock 同口径 */
function formatClock(sec) {
  if (!Number.isFinite(sec) || sec < 0) sec = 0
  const s = Math.floor(sec % 60)
  const m = Math.floor((sec / 60) % 60)
  const h = Math.floor(sec / 3600)
  const mm = h > 0 ? String(m).padStart(2, '0') : String(m)
  const ss = String(s).padStart(2, '0')
  return h > 0 ? `${h}:${mm}:${ss}` : `${mm}:${ss}`
}

function makeVideo(over = {}) {
  return {
    currentTime: over.currentTime ?? 0,
    paused: over.paused ?? false,
    playbackRate: over.playbackRate ?? 1,
    playCalls: 0,
    pauseCalls: 0,
    play() {
      this.playCalls += 1
      this.paused = false
      return Promise.resolve()
    },
    pause() {
      this.pauseCalls += 1
      this.paused = true
    },
  }
}

function make(over = {}) {
  wtFake.reset()
  intervals = []
  storage.clear()
  const toasts = []
  const video = over.video ?? makeVideo()
  let startCalls = 0
  const deps = {
    itemId: computed(() => over.itemId ?? '42'),
    joinCode: computed(() => over.joinCode ?? ''),
    selfUserId: computed(() => over.selfUserId ?? 7),
    videoEl: ref(over.noVideo ? null : video),
    phase: ref(over.phase ?? 'idle'),
    isPaused: ref(over.isPaused ?? false),
    currentTime: ref(over.currentTime ?? 0),
    rate: ref(over.rate ?? 1),
    togetherOpen: ref(over.togetherOpen ?? true),
    showToast: (t) => toasts.push(t),
    formatClock,
    requestStart: () => {
      startCalls += 1
    },
  }
  const r = usePlayerWatchTogetherSync(deps)
  return { deps, r, toasts, video, startCalls: () => startCalls }
}

// ---- 1) 初始状态、邀请链接、房主独控、透传 ----
{
  const { r } = make()
  check('not in room → not guest locked', r.wtGuestLocked.value, false)
  check('invite link empty without code', r.wtInviteLink.value, '')
  check('no pending align initially', r.pendingStartSeconds(), null)

  wtFake.code.value = 'AB12'
  check('invite link built from code + itemId', r.wtInviteLink.value, 'https://aetrix.love/play/42?wt=AB12')

  wtFake.inRoom.value = true
  wtFake.isHost.value = false
  check('in room as member → guest locked', r.wtGuestLocked.value, true)
  wtFake.isHost.value = true
  check('in room as host → not guest locked', r.wtGuestLocked.value, false)
  check('wtInRoom / wtIsHost passthrough', [r.wtInRoom.value, r.wtIsHost.value], [true, true])

  r.wt.createRoom('42')
  r.wt.joinRoom('AB12')
  check('wt passthrough createRoom/joinRoom', [wtFake.calls.createRoom, wtFake.calls.joinRoom], [['42'], ['AB12']])
}

// ---- 2) 入房对齐：onJoined（idle → requestStart；playing → consume align） ----
{
  const { deps, r, toasts, video, startCalls } = make({ phase: 'idle', video: makeVideo({ currentTime: 10 }) })
  const handlers = wtFake.handlers
  handlers.onJoined({ state: { position: 100, playing: true, rate: 1, ts: Date.now() / 1000 } })
  check('onJoined closes sheet', deps.togetherOpen.value, false)
  check('onJoined toast', toasts, ['已加入一起看，正在对齐进度'])
  check('idle → requestStart once', startCalls(), 1)
  const startAt = r.pendingStartSeconds()
  check('pendingStartSeconds extrapolates from snapshot', startAt >= 100 && startAt < 100.5, true)

  // 播放中入房：立即 consume align → 跳到外推位置（playing → 不暂停）
  deps.phase.value = 'playing'
  handlers.onJoined({ state: { position: 50, playing: true, rate: 1, ts: Date.now() / 1000 } })
  check('playing → align seeks video to extrapolated position', near(video.currentTime, 50, 0.5), true)
  check('playing → does not pause', video.pauseCalls, 0)
  check('consume align clears pending', r.pendingStartSeconds(), null)
  check('playing → does not requestStart again', startCalls(), 1)

  // 房主暂停中入房：对齐到 position 且暂停
  handlers.onJoined({ state: { position: 33, playing: false, rate: 1, ts: Date.now() / 1000 } })
  check('paused snapshot → seek to position', video.currentTime, 33)
  check('paused snapshot → pause called', video.pauseCalls, 1)
}

// ---- 3) onEvent：远端 seek / play / pause 应用与抑制窗 ----
{
  const { deps, r, toasts, video } = make({ phase: 'playing' })
  wtFake.inRoom.value = true
  wtFake.isHost.value = false
  const handlers = wtFake.handlers

  handlers.onEvent({ event: 'seek', position: 30, playing: true, from_username: '小明' })
  check('remote seek applies', video.currentTime, 30)
  check('remote seek toast', toasts[0], '小明 跳到了 0:30')
  // 刚应用完远端事件的抑制窗内不回声
  r.wtBroadcast('seek')
  check('broadcast suppressed right after remote event', wtFake.calls.sendEvent.length, 0)

  handlers.onEvent({ event: 'pause', position: 30, playing: false, from_username: '' })
  check('remote pause calls video.pause', video.pauseCalls, 1)
  check('remote pause toast falls back to 同伴', toasts[1], '同伴 暂停了')

  // 远端 play：差值 > 直接对齐阈值（3000ms）→ 先硬对齐再播放
  video.currentTime = 0
  video.paused = true
  handlers.onEvent({ event: 'play', position: 100, playing: true, from_username: '小红' })
  check('remote play far → hard seek', video.currentTime, 100)
  check('remote play calls video.play', video.playCalls, 1)
  check('remote play toast', toasts[2], '小红 继续播放')

  // 远端 play：差值小（< 3s）不跳，只播
  const v2 = makeVideo({ currentTime: 100, paused: true })
  const m2 = make({ phase: 'playing', video: v2 })
  wtFake.handlers.onEvent({ event: 'play', position: 100.5, playing: true, from_username: 'a' })
  check('remote play close → no seek', v2.currentTime, 100)
  check('remote play close → plays', v2.playCalls, 1)

  // 非 playing/preparing 阶段忽略
  m2.deps.phase.value = 'idle'
  wtFake.handlers.onEvent({ event: 'seek', position: 5 })
  check('event ignored outside playing/preparing', v2.currentTime, 100)

  // 抑制窗过期后本地动作正常广播（seek 带 !isPaused）
  wtFake.inRoom.value = true
  wtFake.isHost.value = false
  deps.isPaused.value = false
  await new Promise((res) => setTimeout(res, 950))
  wtFake.calls.sendEvent.length = 0
  video.currentTime = 12
  r.wtBroadcast('seek')
  check('broadcast after suppress window', wtFake.calls.sendEvent, [['seek', 12, true]])
  r.wtBroadcast('pause')
  check('broadcast pause has undefined playing flag', wtFake.calls.sendEvent[1], ['pause', 12, undefined])
  wtFake.inRoom.value = false
  r.wtBroadcast('play')
  check('broadcast no-op outside room', wtFake.calls.sendEvent.length, 2)
  wtFake.inRoom.value = true
}

// ---- 4) onSync：成员纠偏（seek / rate / restore）与房主不纠偏 ----
{
  const video = makeVideo({ currentTime: 0, paused: false, playbackRate: 1 })
  const { deps } = make({ phase: 'playing', video })
  wtFake.inRoom.value = true
  wtFake.isHost.value = false
  const handlers = wtFake.handlers
  const nowSec = () => Date.now() / 1000

  // 大差（> 3000ms）：直接硬对齐到目标
  handlers.onSync({ playing: true, position: 500, rate: 1, ts: nowSec() })
  check('member onSync far → hard seek to target', near(video.currentTime, 500, 0.5), true)
  check('hard seek keeps anchor rate', video.playbackRate, 1)

  // 中差（1000ms < diff ≤ 3000ms）：倍速微调 +5%（正差 = 本地落后）
  video.currentTime = 0
  handlers.onSync({ playing: true, position: 2, rate: 1, ts: nowSec() })
  check('member onSync mid → playbackRate bumped', video.playbackRate, 1.05)
  check('member onSync mid → no seek', video.currentTime, 0)

  // 收敛后（correcting 且差 ≤ endMs=200）→ restore 基准倍速
  video.currentTime = 2
  handlers.onSync({ playing: true, position: 2, rate: 1, ts: nowSec() })
  check('member onSync converged → restore rate', video.playbackRate, 1)

  // 房主 onSync 不纠偏
  wtFake.isHost.value = true
  video.currentTime = 0
  handlers.onSync({ playing: true, position: 500, rate: 1, ts: nowSec() })
  check('host ignores drift (no seek)', video.currentTime, 0)

  // 非 playing 阶段忽略 onSync
  wtFake.isHost.value = false
  deps.phase.value = 'preparing'
  handlers.onSync({ playing: true, position: 500, rate: 1, ts: nowSec() })
  check('onSync ignored outside playing', video.currentTime, 0)
  deps.phase.value = 'playing'

  // 房主暂停的锚点：纠正中的本地先收掉纠偏倍速
  video.currentTime = 0
  handlers.onSync({ playing: true, position: 2, rate: 1, ts: nowSec() })
  check('re-enters correction at 1.05x', video.playbackRate, 1.05)
  handlers.onSync({ playing: false, position: 2, rate: 1, ts: nowSec() })
  check('host paused → local restores anchor rate', video.playbackRate, 1)
  check('host paused → onSync pauses local playback (evaluate only restores rate)', video.pauseCalls, 1)

  // 房主恢复播放：本地暂停中 → onSync 自动 play 跟上，已同步时不跳
  const playsBefore = video.playCalls
  video.paused = true
  video.currentTime = 500
  handlers.onSync({ playing: true, position: 500, rate: 1, ts: nowSec() })
  check('host resumed → onSync calls video.play', video.playCalls, playsBefore + 1)
  check('host resumed → no seek when in sync', near(video.currentTime, 500, 0.5), true)
  video.paused = false
}

// ---- 5) 定时器：startSyncTimers（房主锚点 10s + 成员自查 intervalMs） ----
{
  const video = makeVideo({ currentTime: 77.5, paused: false, playbackRate: 1.25 })
  const { r, deps } = make({ phase: 'playing', video })
  check('startSyncTimers registers two intervals', r.wtSyncParams.value.intervalMs, 3000)
  r.startSyncTimers()
  check('two active intervals (anchor 10s + align 3s)', activeIntervals().map((x) => x.ms).sort((a, b) => a - b), [3000, 10000])

  // 房主在房 + playing：锚点定时器发 sendState
  wtFake.inRoom.value = true
  wtFake.isHost.value = true
  fireInterval(10000)
  check('host anchor sends state', wtFake.calls.sendState, [[77.5, true, 1.25]])
  wtFake.isHost.value = false
  fireInterval(10000)
  check('member does not send anchor', wtFake.calls.sendState.length, 1)
  wtFake.isHost.value = true
  deps.phase.value = 'preparing'
  fireInterval(10000)
  check('anchor silent outside playing', wtFake.calls.sendState.length, 1)
  deps.phase.value = 'playing'

  // 成员自查定时器跑纠偏：大差 → seek
  wtFake.isHost.value = false
  video.currentTime = 0
  wtFake.handlers.onSync({ playing: true, position: 500, rate: 1, ts: Date.now() / 1000 })
  video.currentTime = 0 // 再手动拉回旧位置
  fireInterval(3000)
  check('member align interval evaluates drift', near(video.currentTime, 500, 0.5), true)
  wtFake.isHost.value = true
  video.currentTime = 0
  fireInterval(3000)
  check('align interval skips when host', video.currentTime, 0)
}

// ---- 6) 「应用设置」：保存本地 + 重建自查定时器间隔 + 即时纠偏 ----
{
  const video = makeVideo({ currentTime: 0 })
  const { r, deps } = make({ phase: 'playing', video })
  wtFake.inRoom.value = true
  wtFake.isHost.value = false
  r.startSyncTimers()
  const before = activeIntervals().find((x) => x.ms === 3000)
  r.onApplyWtSyncParams({ startMs: 800, endMs: 150, directMs: 2500, ratePct: 10, intervalMs: 5000 })
  check('params applied in memory (sanitized)', r.wtSyncParams.value, {
    startMs: 800,
    endMs: 150,
    directMs: 2500,
    ratePct: 10,
    intervalMs: 5000,
  })
  check('params persisted to localStorage', JSON.parse(storage.get('aetrix-wt-sync-params')).intervalMs, 5000)
  check('old align interval cleared', before.cleared, true)
  check('new align interval at 5000ms', activeIntervals().some((x) => x.ms === 5000), true)
  deps.phase.value = 'playing'
  video.currentTime = 0
  wtFake.handlers.onSync({ playing: true, position: 1.5, rate: 1, ts: Date.now() / 1000 })
  check('new ratePct 10% applied immediately', video.playbackRate, 1.1)
}

// ---- 7) 离房 / 解散 / 切集退房 / 卸载 ----
{
  const video = makeVideo({ currentTime: 0 })
  const { r, deps, toasts } = make({ phase: 'playing', video, rate: 1.5 })
  wtFake.inRoom.value = true
  wtFake.isHost.value = false
  wtFake.handlers.onSync({ playing: true, position: 2, rate: 1, ts: Date.now() / 1000 })
  check('correction holds 1.05x', video.playbackRate, 1.05)

  r.onWtLeave()
  check('leave calls wt.leave', wtFake.calls.leave, 1)
  check('leave returns rate to user preference', video.playbackRate, 1.5)
  check('leave closes sheet', deps.togetherOpen.value, false)

  // 不在房：leaveForItemSwitch 什么都不做
  toasts.length = 0
  r.leaveForItemSwitch()
  check('leaveForItemSwitch outside room is no-op', [wtFake.calls.leave, toasts.length], [1, 0])

  wtFake.inRoom.value = true
  r.leaveForItemSwitch()
  check('leaveForItemSwitch leaves', wtFake.calls.leave, 2)
  check('leaveForItemSwitch toast', toasts, ['已切换条目，退出了一起看'])

  wtFake.inRoom.value = true
  deps.togetherOpen.value = true
  r.onWtDissolve()
  check('dissolve calls wt.dissolve', wtFake.calls.dissolve, 1)
  check('dissolve closes sheet', deps.togetherOpen.value, false)
  check('dissolve toast', toasts[toasts.length - 1], '一起看已结束')

  // 卸载：定时器清掉 + wt.dispose
  r.startSyncTimers()
  r.dispose()
  check('dispose clears all intervals', activeIntervals().length, 0)
  check('dispose calls wt.dispose', wtFake.calls.dispose, 1)
}

// ---- 8) 其余房间事件回调的提示文案 ----
{
  const { r, toasts } = make({ selfUserId: 7 })
  const handlers = wtFake.handlers
  handlers.onCreated()
  check('onCreated toast', toasts[0], '一起看已创建，把链接发给朋友')
  handlers.onMemberJoined({ username: '阿花' })
  check('onMemberJoined toast', toasts[1], '阿花 加入了一起看')
  handlers.onMemberJoined({})
  check('onMemberJoined fallback name', toasts[2], '朋友 加入了一起看')
  handlers.onMemberLeft()
  check('onMemberLeft toast', toasts[3], '有成员退出了一起看')
  handlers.onHostChanged(7)
  check('onHostChanged to self', toasts[4], '房主转给了你')
  handlers.onHostChanged(8)
  check('onHostChanged to other is silent', toasts.length, 5)
  handlers.onError('网络不好')
  check('onError toast', toasts[5], '网络不好')

  // onEnded：清掉待对齐 + 收掉纠偏 + 提示
  handlers.onJoined({ state: { position: 10, playing: true, rate: 1, ts: Date.now() / 1000 } })
  handlers.onEnded('disconnected')
  check('onEnded disconnected toast', toasts[toasts.length - 1], '一起看连接断了')
  check('onEnded clears pending align', r.pendingStartSeconds(), null)
  handlers.onEnded('host_left')
  check('onEnded other toast', toasts[toasts.length - 1], '一起看已结束')
  check('extra onJoined toast recorded', toasts.includes('已加入一起看，正在对齐进度'), true)
}

// ---- 9) WebPlayerView 接线契约（源码断言：拆走的名字仍接回模板与生命周期） ----
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check('view: imports composable', wpv.includes("from '@/composables/player/usePlayerWatchTogetherSync'"), true)
  check('view: no direct useWatchTogether wiring left', wpv.includes('useWatchTogether({'), false)
  check('view: no wt sync helpers left behind', ['function wtEvaluateDrift', 'function wtSafeSeek', 'function wtBroadcast'].every((s) => !wpv.includes(s)), true)
  check(
    'view: destructures wt bindings',
    [
      'wtInRoom,',
      'wtIsHost,',
      'wtCode,',
      'wtMembers,',
      'wtBusy,',
      'wtError,',
      'wtInviteLink,',
      'wtGuestLocked,',
      'wtSyncParams,',
      'wtBroadcast,',
      'wtConsumeAlign,',
      'onApplyWtSyncParams,',
      'onWtLeave,',
      'onWtDissolve,',
    ].every((s) => wpv.includes(s)),
    true,
  )
  check('view: start() uses pendingStartSeconds', wpv.includes('const wtStartAt = pendingStartSeconds()'), true)
  check('view: route switch leaves via helper', wpv.includes('leaveForItemSwitch()'), true)
  check('view: mount starts sync timers', wpv.includes('startSyncTimers()'), true)
  check('view: unmount disposes watch together', wpv.includes('disposeWatchTogether()'), true)
  check('view: template bindings intact', ['@update:open="togetherOpen = $event"', '@apply-sync-params="onApplyWtSyncParams"', '@leave="onWtLeave"', '@dissolve="onWtDissolve"', ':sync-params="wtSyncParams"'].every((s) => wpv.includes(s)), true)
}

console.log(`\nplayerWatchTogetherSync: ${passed} passed`)
