// F2 拆分单测：composables/player/usePlaybackReport.ts（播放进度上报 + 本地断点续播）。
// 运行：cd user_frontend && node --experimental-strip-types tests/playerReport.test.mjs
// 惯例同 tests/playerPrefs.test.mjs：node 直接运行；上报 API 由 playerSplit.hooks.mjs
// 重定向到 tests/stubs/playerReportApi.mjs，window 定时器换成可断言桩。
import { register } from 'node:module'
import assert from 'node:assert'

register('./playerSplit.hooks.mjs', import.meta.url)

const ls = new Map()
let setItemCalls = 0
globalThis.localStorage = {
  getItem: (k) => (ls.has(k) ? ls.get(k) : null),
  setItem: (k, v) => {
    setItemCalls += 1
    ls.set(k, String(v))
  },
  removeItem: (k) => ls.delete(k),
}

// window 定时器桩：捕获 setInterval 的回调与间隔，可手动触发心跳
const intervals = []
let nextTimerId = 1
const clearedIds = []
globalThis.window = {
  setInterval: (fn, ms) => {
    const id = nextTimerId++
    intervals.push({ id, fn, ms })
    return id
  },
  clearInterval: (id) => {
    if (id !== undefined && id !== null) clearedIds.push(id)
  },
}

const { ref } = await import('vue')
const { usePlaybackReport, reportedPositionSeconds } = await import('../src/composables/player/usePlaybackReport.ts')
const api = await import('./stubs/playerReportApi.mjs')
const RESUME_KEY = 'aetrix:play-resume'

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function tick() {
  return new Promise((r) => setImmediate(r))
}

function make(over = {}) {
  // query 用 ref 包一层：真实应用里 route.query 是响应式对象，computed 会随它失效重算
  const query = ref(over.query ?? {})
  const deps = {
    item: ref(over.item ?? null),
    itemId: ref(over.itemId ?? 'it1'),
    phase: ref(over.phase ?? 'idle'),
    currentTime: ref(over.currentTime ?? 0),
    videoEl: ref(over.videoEl ?? null),
    currentSource: ref(over.currentSource ?? null),
    playbackInfo: ref(over.playbackInfo ?? null),
    getLineBase: () => over.lineBase ?? '',
    getQuery: () => query.value,
    videoActive: over.videoActive,
  }
  const r = usePlaybackReport(deps)
  const setQuery = (q) => {
    query.value = q
  }
  return { deps, r, setQuery }
}
function reset() {
  api.__reset()
  ls.clear()
  setItemCalls = 0
  intervals.length = 0
  clearedIds.length = 0
}

// 1) resumeSeconds：query.at 优先 → 服务端进度与本地记录的更新者
{
  reset()
  const { r, setQuery } = make({
    item: { Id: 'it1', UserData: { PlaybackPositionTicks: 600 * 10000000 } },
  })
  check('resume: server ticks → seconds', r.resumeSeconds.value, 600)
  setQuery({ at: '42' })
  check('resume: query.at wins', r.resumeSeconds.value, 42)

  reset()
  ls.set(
    RESUME_KEY,
    JSON.stringify({ itemId: 'it1', ms: 'v1', positionSeconds: 90, at: Date.now() }),
  )
  const b = make({
    item: { Id: 'it1', UserData: { PlaybackPositionTicks: 60 * 10000000 } },
    query: { ms: 'v1' },
  })
  b.r.applyLocalResume()
  check('resume: fresh local record read', b.r.localResumeSeconds.value, 90)
  check('resume: local newer than server wins', b.r.resumeSeconds.value, 90)
  b.deps.item.value = { Id: 'it1', UserData: { PlaybackPositionTicks: 300 * 10000000 } }
  check('resume: server newer wins', b.r.resumeSeconds.value, 300)

  // 版本不同不认；过期不认
  const c = make({ itemId: 'it1', query: { ms: 'v2' } })
  c.r.applyLocalResume()
  check('resume: ms mismatch ignored', c.r.localResumeSeconds.value, 0)
  reset()
  ls.set(
    RESUME_KEY,
    JSON.stringify({
      itemId: 'it1',
      ms: '',
      positionSeconds: 90,
      at: Date.now() - 25 * 3600 * 1000,
    }),
  )
  const d = make({ itemId: 'it1' })
  d.r.applyLocalResume()
  check('resume: stale record ignored', d.r.localResumeSeconds.value, 0)
  const e = make({ itemId: 'it1' })
  e.r.localResumeSeconds.value = 88
  e.r.applyLocalResume()
  check('resume: no record resets to 0', e.r.localResumeSeconds.value, 0)
}

// 2) saveResumeProgress：仅 playing + ≥5 秒；节流 5 秒；force 补记
{
  reset()
  const { deps, r } = make({ item: { Id: 'it1' }, query: { ms: 'v1' } })
  r.saveResumeProgress()
  check('save: idle phase writes nothing', ls.has(RESUME_KEY), false)
  deps.phase.value = 'playing'
  deps.currentTime.value = 3
  r.saveResumeProgress()
  check('save: below 5s writes nothing', ls.has(RESUME_KEY), false)
  deps.currentTime.value = 30
  r.saveResumeProgress()
  check('save: writes record', JSON.parse(ls.get(RESUME_KEY)), {
    itemId: 'it1',
    ms: 'v1',
    positionSeconds: 30,
    at: JSON.parse(ls.get(RESUME_KEY)).at,
  })
  check('save: one write', setItemCalls, 1)
  deps.currentTime.value = 31
  r.saveResumeProgress()
  check('save: throttled within interval', setItemCalls, 1)
  r.saveResumeProgress(true)
  check('save: force bypasses throttle', setItemCalls, 2)
  check('save: forced record updated', JSON.parse(ls.get(RESUME_KEY)).positionSeconds, 31)
}

// 3) reportStartIfNeeded / sendProgress / sendStopped 与 payload 口径
{
  reset()
  const item = { Id: 'it1' }
  const source = { Id: 'src1' }
  const videoEl = { currentTime: 12.5 }
  const { deps, r } = make({
    item,
    phase: 'playing',
    currentTime: 99,
    videoEl,
    currentSource: source,
    playbackInfo: { PlaySessionId: 'sess1' },
    lineBase: 'https://line2',
  })
  r.reportStartIfNeeded()
  check('reportStart: called once', api.calls.playing.length, 1)
  check('reportStart: payload', api.calls.playing[0], {
    payload: {
      itemId: 'it1',
      positionSeconds: 12.5,
      playMethod: 'DirectPlay',
      mediaSourceId: 'src1',
      playSessionId: 'sess1',
    },
    line: 'https://line2',
  })
  check('reportStart: 15s heartbeat registered', intervals.map((i) => i.ms), [15000])

  // 心跳触发 → reportProgress(paused=false)
  intervals[0].fn()
  check('heartbeat: reportProgress false', api.calls.progress.length, 1)
  check('heartbeat: paused=false + line', api.calls.progress[0].paused, false)
  check('heartbeat: line passed', api.calls.progress[0].line, 'https://line2')

  // 同条目同源不重复报
  r.reportStartIfNeeded()
  check('reportStart: deduped same source', api.calls.playing.length, 1)
  check('reportStart: no duplicate timer', intervals.length, 1)

  // 换源后重报（旧 timer 清掉、新 timer 挂上）
  deps.currentSource.value = { Id: 'src2' }
  r.reportStartIfNeeded()
  check('reportStart: re-report on source change', api.calls.playing.length, 2)
  check('reportStart: old timer cleared', clearedIds.length, 1)
  check('reportStart: second timer', intervals.length, 2)

  r.clearReportedPlaying()
  r.reportStartIfNeeded()
  check('reportStart: clearReportedPlaying allows re-report', api.calls.playing.length, 3)

  r.stopProgressTimer()
  check('stopProgressTimer: clears latest timer', clearedIds[clearedIds.length - 1], intervals[2].id)

  // sendProgress：非 playing / 无条目一律不发
  deps.phase.value = 'preparing'
  r.sendProgress(true)
  check('sendProgress: gated by phase', api.calls.progress.length, 1)
  deps.phase.value = 'playing'
  r.sendProgress(true)
  check('sendProgress: paused flag passes through', api.calls.progress[1].paused, true)

  // sendStopped：无条目不发；有条目发，失败走 beacon 兜底
  const bare = make()
  bare.r.sendStopped()
  check('sendStopped: no item no call', api.calls.stopped.length, 0)
  r.sendStopped()
  await tick()
  check('sendStopped: reportStopped called', api.calls.stopped.length, 1)
  check('sendStopped: beacon not called on success', api.calls.beacon.length, 0)
  api.__failStopped(true)
  r.sendStopped()
  await tick()
  await tick()
  check('sendStopped: reject falls back to beacon', api.calls.beacon.length, 1)
  check('sendStopped: beacon payload itemId', api.calls.beacon[0].payload.itemId, 'it1')
  api.__failStopped(false)
}

// 4) 音频转码源 PlayMethod 标 Transcode；位置兜底 currentTime；空 lineBase 传 undefined
{
  reset()
  const { r } = make({
    item: { Id: 'it9' },
    phase: 'playing',
    currentTime: 7,
    currentSource: { Id: 'it9:audio_transcode' },
    lineBase: '',
  })
  r.sendProgress(false)
  check('playMethod: audio transcode → Transcode', api.calls.progress[0].payload.playMethod, 'Transcode')
  check('position: falls back to currentTime', api.calls.progress[0].payload.positionSeconds, 7)
  check('line: empty → undefined', api.calls.progress[0].line, undefined)
}

// 5) window.clearInterval 在 reportStart 挂新心跳前一定先清旧 timer
{
  reset()
  const { deps, r } = make({ item: { Id: 'it1' }, currentSource: { Id: 'a' } })
  r.reportStartIfNeeded()
  deps.currentSource.value = { Id: 'b' }
  r.reportStartIfNeeded()
  check('reportStart: clear before re-arm', clearedIds, [intervals[0].id])
}

// 6) 切换播放后端（原生 ↔ 软解画布）：软解在场时不能再读 videoEl 残留的旧 currentTime
{
  reset()
  let videoOn = true
  const video = { currentTime: 120 }
  const { r } = make({
    item: { Id: 'it1' },
    phase: 'playing',
    currentTime: 300,
    videoEl: video,
    videoActive: () => videoOn,
  })
  r.sendProgress(false)
  check('backend: native reads videoEl.currentTime', api.calls.progress[0].payload.positionSeconds, 120)

  // 从原生切到软解：videoEl 停在 120 不再更新，软解时钟已到 300
  videoOn = false
  r.sendProgress(false)
  check('backend: soft ignores stale videoEl time', api.calls.progress[1].payload.positionSeconds, 300)

  // 再切回原生：应重新以 videoEl 为准
  videoOn = true
  video.currentTime = 181
  r.sendProgress(false)
  check('backend: back to native reads videoEl again', api.calls.progress[2].payload.positionSeconds, 181)

  // 没有 videoActive（既有调用）保持旧行为；videoEl 未就绪/为 NaN 时仍兜底 currentTime
  check('position helper: default active true', reportedPositionSeconds(video, 300), 181)
  check('position helper: inactive → currentTime', reportedPositionSeconds(video, 300, false), 300)
  check('position helper: null video → currentTime', reportedPositionSeconds(null, 300, true), 300)
  // 0 是合法播放位置（从头播/刚跳回开头）：不得回退到可能残留旧值的 currentTime
  check(
    'position helper: zero video time is a valid position (no stale fallback)',
    reportedPositionSeconds({ currentTime: 0 }, 42, true),
    0,
  )
  check('position helper: NaN video time → fallback', reportedPositionSeconds({ currentTime: NaN }, 42, true), 42)

  // 上报载荷层：videoEl 是当前后端、currentTime 为 0，上报就是 0 而不是旧值 99
  reset()
  const zero = make({
    item: { Id: 'it1' },
    phase: 'playing',
    currentTime: 99,
    videoEl: { currentTime: 0 },
    videoActive: () => true,
  })
  zero.r.sendProgress(false)
  check(
    'position payload: video.currentTime 0 reported as 0 (not stale currentTime)',
    api.calls.progress[0].payload.positionSeconds,
    0,
  )
}

console.log(`\nplayerReport: ${passed} passed`)
