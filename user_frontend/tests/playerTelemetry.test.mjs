// 线 5 单测：src/api/playerTelemetry.ts（网页播放器客户端失败上报）。
// 运行：cd user_frontend && node --experimental-strip-types tests/playerTelemetry.test.mjs
// 纯 node：navigator / localStorage / fetch 全用内存桩，不挂 DOM。
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

register('./playerSplit.hooks.mjs', import.meta.url)

const mod = await import('../src/api/playerTelemetry.ts')
const {
  PLAYER_CLIENT_ERROR_URL,
  PLAYER_TELEMETRY_LIMITS,
  reportPlayerClientError,
  buildPlayerClientErrorPayload,
  clampElapsedMs,
  playerTelemetryDedupeKey,
  isAudioWasmLoadFailure,
  isStartTimeoutReason,
  classifyRemuxFailure,
  mediaErrorReason,
  __resetPlayerTelemetryForTest,
} = mod

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// ---- 环境桩 ----
const env = { token: 'portal-jwt-token', sendBeacon: null, fetch: null, blobs: [] }
Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Mozilla/5.0 TestUA ' + 'x'.repeat(300),
    sendBeacon: (...args) => env.sendBeacon(...args),
  },
})
globalThis.localStorage = {
  getItem: (k) => (k === 'access_token' ? env.token : null),
  setItem: () => {},
  removeItem: () => {},
}

// ---- 1) 载荷构造：白名单 + 截断 + 清洗 ----
{
  const p = buildPlayerClientErrorPayload({
    itemId: 'i'.repeat(100),
    mediaSourceId: 'm'.repeat(100),
    pipeline: 'remux',
    event: 'onError', // 视图只传白名单里的 event；这里只验证原样透传
    reason: '第一行\n第二行\t\u2028' + '长'.repeat(400),
    elapsedMs: 12.6,
    appVersion: 'v'.repeat(80),
  })
  check('payload keys whitelist', Object.keys(p).sort(), [
    'appVersion',
    'elapsedMs',
    'event',
    'itemId',
    'mediaSourceId',
    'pipeline',
    'reason',
  ])
  check('itemId truncated to 64', p.itemId.length, PLAYER_TELEMETRY_LIMITS.id)
  check('mediaSourceId truncated to 64', p.mediaSourceId.length, PLAYER_TELEMETRY_LIMITS.id)
  check('reason truncated to 256', Array.from(p.reason).length, PLAYER_TELEMETRY_LIMITS.reason)
  check('reason control chars flattened', p.reason.indexOf('\n') === -1 && p.reason.startsWith('第一行 第二行 '), true)
  check('elapsedMs rounded', p.elapsedMs, 13)
  check('appVersion truncated to 32', p.appVersion.length, PLAYER_TELEMETRY_LIMITS.appVersion)
  check('missing fields become empty strings', buildPlayerClientErrorPayload({ pipeline: 'native', event: 'media_error' }), {
    itemId: '',
    mediaSourceId: '',
    pipeline: 'native',
    event: 'media_error',
    reason: '',
    elapsedMs: 0,
    appVersion: buildPlayerClientErrorPayload({ pipeline: 'native', event: 'media_error' }).appVersion,
  })
  check('clampElapsedMs: negative → 0', clampElapsedMs(-5), 0)
  check('clampElapsedMs: NaN → 0', clampElapsedMs(NaN), 0)
  check('clampElapsedMs: string → 0', clampElapsedMs('12'), 0)
  check('clampElapsedMs: over 1h clamps', clampElapsedMs(9_999_999_999), PLAYER_TELEMETRY_LIMITS.elapsedMsMax)
  check('clampElapsedMs: undefined → 0', clampElapsedMs(undefined), 0)
}

// ---- 2) 去重键 ----
{
  check(
    'dedupe key = itemId + event + reason',
    playerTelemetryDedupeKey({ itemId: '42', event: 'media_error', reason: 'x' }),
    '42\u0000media_error\u0000x',
  )
}

// ---- 3) 归类函数 ----
{
  check('wasm: 音频解码扩展', isAudioWasmLoadFailure('音频解码扩展 @mediabunny/ac3 加载失败：boom'), true)
  check('wasm: plain @mediabunny path', isAudioWasmLoadFailure('@mediabunny/dts x'), true)
  check('wasm: unrelated', isAudioWasmLoadFailure('SourceBuffer 更新失败'), false)
  check('timeout: 起播超时（30s）', isStartTimeoutReason('起播超时（30s）'), true)
  check('timeout: timeout word', isStartTimeoutReason('Start timeout'), true)
  check('timeout: unrelated', isStartTimeoutReason('浏览器 MSE 不支持'), false)

  check('classify: wasm load fail wins', classifyRemuxFailure('start', '音频解码扩展 @mediabunny/ac3 加载失败：x'), 'wasm_load_fail')
  check('classify: stall stage → stall_timeout', classifyRemuxFailure('stall', 'remux 播放停滞超过 15s'), 'stall_timeout')
  check('classify: start timeout', classifyRemuxFailure('start', '起播超时（60s）'), 'start_timeout')
  check('classify: MediaSource open timeout', classifyRemuxFailure('start', 'MediaSource 打开超时'), 'start_timeout')
  check('classify: generic start → remux_fallback', classifyRemuxFailure('start', '浏览器 MSE 不支持'), 'remux_fallback')
  check('classify: mid → remux_fallback', classifyRemuxFailure('mid', 'SourceBuffer 更新失败'), 'remux_fallback')

  check('mediaErrorReason: code + message', mediaErrorReason({ code: 4, message: 'DEMUXER_ERROR' }), 'MEDIA_ERR code=4 DEMUXER_ERROR')
  check('mediaErrorReason: code only', mediaErrorReason({ code: 2 }), 'MEDIA_ERR code=2')
  check('mediaErrorReason: null', mediaErrorReason(null), '')
}

// ---- 4) sendBeacon 主路：URL / 载荷 / token 在 body / beacons 去重 ----
{
  __resetPlayerTelemetryForTest()
  env.blobs = []
  let fetchCalls = 0
  globalThis.fetch = () => {
    fetchCalls += 1
    return Promise.resolve({ ok: true })
  }
  env.sendBeacon = (url, blob) => {
    env.blobs.push({ url, blob })
    return true
  }
  const ok1 = reportPlayerClientError({
    itemId: '421577',
    mediaSourceId: 'ms-1',
    pipeline: 'remux',
    event: 'remux_fallback',
    reason: '起播超时（30s）',
    elapsedMs: 30012,
    appVersion: 'abc123',
  })
  check('first report sent via sendBeacon', ok1, true)
  check('sendBeacon called once', env.blobs.length, 1)
  check('beacon url is same-origin api', env.blobs[0].url, PLAYER_CLIENT_ERROR_URL)
  check('beacon blob type json', env.blobs[0].blob.type, 'application/json')
  const body = JSON.parse(await env.blobs[0].blob.text())
  check('beacon body fields', {
    itemId: body.itemId,
    mediaSourceId: body.mediaSourceId,
    pipeline: body.pipeline,
    event: body.event,
    reason: body.reason,
    elapsedMs: body.elapsedMs,
    appVersion: body.appVersion,
  }, {
    itemId: '421577',
    mediaSourceId: 'ms-1',
    pipeline: 'remux',
    event: 'remux_fallback',
    reason: '起播超时（30s）',
    elapsedMs: 30012,
    appVersion: 'abc123',
  })
  check('beacon body carries token for auth', body.token, 'portal-jwt-token')
  check('beacon body ua truncated to 256', Array.from(body.ua).length, PLAYER_TELEMETRY_LIMITS.ua)
  check('beacon body has only whitelisted keys + token + ua', Object.keys(body).sort(), [
    'appVersion',
    'elapsedMs',
    'event',
    'itemId',
    'mediaSourceId',
    'pipeline',
    'reason',
    'token',
    'ua',
  ])

  // 同一 (itemId, event, reason) 去重：不再发
  const ok2 = reportPlayerClientError({
    itemId: '421577',
    pipeline: 'remux',
    event: 'remux_fallback',
    reason: '起播超时（30s）',
    elapsedMs: 30099,
  })
  check('duplicate report dropped', ok2, false)
  check('duplicate did not call sendBeacon again', env.blobs.length, 1)

  // 不同 reason 算另一条
  check(
    'different reason reports again',
    reportPlayerClientError({ itemId: '421577', pipeline: 'remux', event: 'remux_fallback', reason: '另一原因' }),
    true,
  )
  check('second beacon sent', env.blobs.length, 2)

  // 不同 event 算另一条
  check(
    'different event reports again',
    reportPlayerClientError({ itemId: '421577', pipeline: 'remux', event: 'stall_timeout', reason: '起播超时（30s）' }),
    true,
  )
  check('third beacon sent', env.blobs.length, 3)

  // 超长 reason 截断后同键去重（前 256 字符相同 → 同一条）
  const longBase = 'r'.repeat(256)
  check('long reason first', reportPlayerClientError({ itemId: '9', pipeline: 'native', event: 'media_error', reason: longBase + 'A' }), true)
  check('long reason truncated duplicate', reportPlayerClientError({ itemId: '9', pipeline: 'native', event: 'media_error', reason: longBase + 'B' }), false)
  check('no fetch fallback used when beacon ok', fetchCalls, 0)

  // 新会话（清去重表）可重报
  __resetPlayerTelemetryForTest()
  check(
    'after reset same report sent again',
    reportPlayerClientError({ itemId: '421577', pipeline: 'remux', event: 'remux_fallback', reason: '起播超时（30s）' }),
    true,
  )
}

// ---- 5) sendBeacon 返回 false → 回落 fetch keepalive（Authorization 头，body 无 token） ----
{
  __resetPlayerTelemetryForTest()
  const fetchCalls = []
  globalThis.fetch = (url, init) => {
    fetchCalls.push({ url, init })
    return Promise.resolve({ ok: true })
  }
  env.sendBeacon = () => false
  const ok = reportPlayerClientError({
    itemId: '7',
    pipeline: 'softdecode',
    event: 'media_error',
    reason: '解封装失败',
    elapsedMs: 100,
  })
  check('fallback fetch returns sent', ok, true)
  check('fetch called once', fetchCalls.length, 1)
  check('fetch url', fetchCalls[0].url, PLAYER_CLIENT_ERROR_URL)
  check('fetch method POST', fetchCalls[0].init.method, 'POST')
  check('fetch keepalive true', fetchCalls[0].init.keepalive, true)
  check('fetch auth header uses bearer', fetchCalls[0].init.headers.Authorization, 'Bearer portal-jwt-token')
  check('fetch content-type json', fetchCalls[0].init.headers['Content-Type'], 'application/json')
  const body = JSON.parse(fetchCalls[0].init.body)
  check('fetch body has no token field', 'token' in body, false)
  check('fetch body payload', [body.itemId, body.pipeline, body.event, body.reason, body.elapsedMs], ['7', 'softdecode', 'media_error', '解封装失败', 100])
}

// ---- 6) sendBeacon 抛错 → 回落 fetch，且绝不向上抛 ----
{
  __resetPlayerTelemetryForTest()
  let fetchCalled = 0
  globalThis.fetch = () => {
    fetchCalled += 1
    return Promise.reject(new Error('network down'))
  }
  globalThis.navigator.sendBeacon = () => {
    throw new Error('beacon boom')
  }
  let threw = false
  let ok = false
  try {
    ok = reportPlayerClientError({ itemId: '8', pipeline: 'native', event: 'start_timeout', reason: 'x' })
  } catch {
    threw = true
  }
  check('throwing beacon never propagates', threw, false)
  check('fallback fetch still attempted', fetchCalled, 1)
  check('returns sent=true (attempted)', ok, true)
  await new Promise((r) => setTimeout(r, 10)) // 不允许出现未处理拒绝
}

// ---- 7) 传输全不可用 / 全部抛错：返回 false 且不抛 ----
{
  __resetPlayerTelemetryForTest()
  globalThis.navigator.sendBeacon = undefined
  globalThis.fetch = () => {
    throw new Error('sync throw')
  }
  let threw = false
  let ok = true
  try {
    ok = reportPlayerClientError({ itemId: '10', pipeline: 'native', event: 'media_error', reason: 'y' })
  } catch {
    threw = true
  }
  check('sync fetch throw swallowed', threw, false)
  check('returns false when nothing could be sent', ok, false)

  // localStorage 读 token 抛错也不影响发送
  __resetPlayerTelemetryForTest()
  let beaconCalls = 0
  globalThis.localStorage = {
    getItem: () => {
      throw new Error('denied')
    },
    setItem: () => {},
    removeItem: () => {},
  }
  globalThis.navigator.sendBeacon = () => {
    beaconCalls += 1
    return true
  }
  check('token read failure still sends anonymous beacon', reportPlayerClientError({ itemId: '11', pipeline: 'native', event: 'media_error', reason: 'z' }), true)
  check('beacon called without token', beaconCalls, 1)
  globalThis.localStorage = {
    getItem: (k) => (k === 'access_token' ? env.token : null),
    setItem: () => {},
    removeItem: () => {},
  }
}

// ---- 8) 去重表上限：超过 120 条后清表，不无限增长 ----
{
  __resetPlayerTelemetryForTest()
  env.sendBeacon = () => true
  for (let i = 0; i < 125; i++) {
    reportPlayerClientError({ itemId: 'cap', pipeline: 'native', event: 'media_error', reason: `r${i}` })
  }
  // 清表后最早那条可以再报
  check('dedupe table capped & cleared', reportPlayerClientError({ itemId: 'cap', pipeline: 'native', event: 'media_error', reason: 'r0' }), true)
}

// ---- 9) WebPlayerView 接线契约（源码断言，node 不挂载 SFC） ----
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check('view: imports telemetry module', wpv.includes("from '@/api/playerTelemetry'"), true)
  check('view: report helper posts with itemId from store', /function reportPlayerFailure\([\s\S]{0,500}reportPlayerClientError\(\{[\s\S]{0,120}itemId: itemId\.value \|\| item\.value\?\.Id/.test(wpv), true)
  check('view: remux fallback reports classified event', /classifyRemuxFailure\(stage, reason\)/.test(wpv) && /pipeline: 'remux',\s*event: classifyRemuxFailure\(stage, reason\)/.test(wpv), true)
  check('view: native start timeout reports start_timeout', /event: 'start_timeout',\s*reason: '视频数据迟迟没到'/.test(wpv), true)
  check('view: onVideoError reports media_error', /event: 'media_error',\s*reason: mediaErrorReason\(v\.error\)/.test(wpv), true)
  check('view: audio transcode pipeline labelled', wpv.includes("isAudioTranscodeSource(source) ? 'audio_transcode' : 'native'"), true)
  check('view: soft decode error reports', /pipeline: 'softdecode',\s*event: !started && \/timeout\/i\.test\(message\) \? 'start_timeout' : 'media_error'/.test(wpv), true)
}


// ---- 10) 量测载荷字段（包 A）：带值才进载荷、非法 attemptId 丢弃、去重按 attempt 隔离 ----
{
  const p = buildPlayerClientErrorPayload({
    itemId: '42',
    pipeline: 'unknown',
    event: 'attempt_started',
    attemptId: 'attempt-0001',
    firstFrameMs: 1234.6,
    audioOk: false,
    frameSource: 'rvfc',
  })
  check('attempt payload fields', [p.attemptId, p.firstFrameMs, p.audioOk, p.frameSource], [
    'attempt-0001',
    1235,
    false,
    'rvfc',
  ])
  const legacy = buildPlayerClientErrorPayload({ pipeline: 'native', event: 'media_error' })
  check('legacy payload has no attempt keys', ['attemptId', 'firstFrameMs', 'audioOk', 'frameSource'].filter((k) => k in legacy), [])
  const bad = buildPlayerClientErrorPayload({
    pipeline: 'unknown',
    event: 'success',
    attemptId: 'bad id!',
    audioOk: 'yes',
    frameSource: 'poster',
  })
  check('invalid attempt fields dropped', ['attemptId', 'audioOk', 'frameSource'].filter((k) => k in bad), [])
  check(
    'dedupe key isolated by attempt',
    playerTelemetryDedupeKey({ itemId: '42', event: 'success', reason: '', attemptId: 'attempt-0001' }) !==
      playerTelemetryDedupeKey({ itemId: '42', event: 'success', reason: '', attemptId: 'attempt-0002' }),
    true,
  )
  check('gate status 401/403', [mod.isGateBlockedStatus(401), mod.isGateBlockedStatus(403), mod.isGateBlockedStatus(500), mod.isGateBlockedStatus(undefined)], [true, true, false, false])
  check('new attempt id shape', /^[A-Za-z0-9_-]{8,64}$/.test(mod.newPlayerAttemptId()), true)
}

// ---- 11) PlayerAttemptTracker：success 口径与终态机 ----
{
  let nowMs = 0
  let seq = 0
  const sent = []
  const tracker = new mod.PlayerAttemptTracker({
    send: (input) => {
      sent.push(input)
      return true
    },
    now: () => nowMs,
    newId: () => `attempt-${String(++seq).padStart(4, '0')}`,
  })
  const sample = (over = {}) => ({
    phase: 'preparing',
    clockSeconds: 0,
    paused: true,
    firstFrame: false,
    pipeline: 'native',
    mediaSourceId: 'ms-1',
    ...over,
  })

  // 成功路：started → 首帧+playing → 时钟前进满 0.5s 才 success
  tracker.begin({ itemId: '42' })
  check('tracker emits attempt_started', sent.map((s) => s.event), ['attempt_started'])
  nowMs = 2000
  tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: 10, firstFrame: true, frameSource: 'rvfc', audioOk: true }))
  check('first frame alone is not success', sent.length, 1)
  nowMs = 2400
  tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: 10.4, firstFrame: true }))
  check('advance 0.4s is not success yet', sent.length, 1)
  nowMs = 2600
  tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: 10.55, firstFrame: true }))
  check('advance >=0.5s emits success', sent.map((s) => s.event), ['attempt_started', 'success'])
  check('success carries firstFrameMs/audioOk/frameSource/pipeline', [
    sent[1].firstFrameMs,
    sent[1].audioOk,
    sent[1].frameSource,
    sent[1].pipeline,
    sent[1].attemptId,
  ], [2000, true, 'rvfc', 'native', 'attempt-0001'])
  // 终态后采样/terminate 都是空操作
  tracker.observe(sample({ phase: 'error', reason: 'late' }))
  tracker.terminate('abandoned', 'unmounted')
  check('terminal is final', sent.length, 2)

  // seek 跳变不算前进：跳 30s 后仍须真实前进 0.5s
  sent.length = 0
  nowMs = 10000
  tracker.begin({ itemId: '43' })
  tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: 0, firstFrame: true, frameSource: 'ready_state' }))
  nowMs = 10100
  tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: 30, firstFrame: true }))
  check('seek jump does not count as advance', sent.map((s) => s.event), ['attempt_started'])
  tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: 30.3, firstFrame: true }))
  tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: 30.6, firstFrame: true }))
  check('real advance after seek succeeds', sent.map((s) => s.event), ['attempt_started', 'success'])

  // 无首帧不算成功（playing+时钟走也不行）
  sent.length = 0
  nowMs = 20000
  tracker.begin({ itemId: '44' })
  for (let i = 0; i <= 10; i++) {
    tracker.observe(sample({ phase: 'playing', paused: false, clockSeconds: i * 0.2, firstFrame: false }))
  }
  check('no first frame no success', sent.map((s) => s.event), ['attempt_started'])
  // phase error → failure；同 item 重进复用未终态 attempt
  const reuseId = tracker.begin({ itemId: '44' })
  check('same item begin reuses attempt', [reuseId, sent.length], ['attempt-0003', 1])
  tracker.observe(sample({ phase: 'error', reason: '取播放地址失败' }))
  check('phase error is failure', sent.map((s) => [s.event, s.reason]), [
    ['attempt_started', ''],
    ['failure', '取播放地址失败'],
  ])

  // unsupported → gate_blocked（解码门禁单列）；forceNew 前旧 attempt abandoned
  sent.length = 0
  nowMs = 30000
  tracker.begin({ itemId: '45' })
  tracker.observe(sample({ phase: 'unsupported', reason: 'HEVC 解不了' }))
  check('unsupported is gate_blocked', sent.map((s) => [s.event, s.reason]), [
    ['attempt_started', ''],
    ['gate_blocked', 'decode_unsupported:HEVC 解不了'],
  ])
  sent.length = 0
  tracker.begin({ itemId: '46' })
  tracker.begin({ itemId: '46', forceNew: true })
  check('forceNew abandons previous attempt', sent.map((s) => s.event), [
    'attempt_started',
    'abandoned',
    'attempt_started',
  ])
  check('abandoned and new attempt ids differ', sent[1].attemptId !== sent[2].attemptId, true)
  // 显式 gate_blocked（权益门禁）后 phase error 不再改终态
  tracker.terminate('gate_blocked', 'http_403')
  tracker.observe(sample({ phase: 'error', reason: 'x' }))
  check('explicit gate_blocked is final', sent.map((s) => s.event), [
    'attempt_started',
    'abandoned',
    'attempt_started',
    'gate_blocked',
  ])

  // deadline：360s 无终态判 failure
  sent.length = 0
  nowMs = 100000
  tracker.begin({ itemId: '47' })
  nowMs = 100000 + mod.PLAYER_ATTEMPT_DEADLINE_MS + 1
  tracker.observe(sample({}))
  check('deadline failure', sent.map((s) => [s.event, s.reason]), [
    ['attempt_started', ''],
    ['failure', 'attempt_deadline'],
  ])
}

// ---- 12) WebPlayerView 量测接线契约（源码断言） ----
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check('view: attempt begins in start()', /beginPlayerAttempt\(item\.value\.Id\)/.test(wpv), true)
  check('view: source switch forceNew attempt', /beginPlayerAttempt\(itemId\.value \|\| item\.value\?\.Id \|\| '', true\)/.test(wpv), true)
  check('view: gate 401/403 terminates gate_blocked', /isGateBlockedStatus\(status\)[\s\S]{0,120}terminate\('gate_blocked'/.test(wpv), true)
  check('view: legacy failure carries attemptId', /attemptId: playerAttempt\.attemptId \|\| null/.test(wpv), true)
  check('view: sampling interval 100ms', /setInterval\(samplePlayerAttempt, 100\)/.test(wpv), true)
  check('view: unmount/pagehide/item-switch abandon', ['unmounted', 'pagehide', 'item_switch'].every((r) => wpv.includes(`abandonPlayerAttempt('${r}')`)), true)
  check('view: first frame needs playing phase', /phase\.value === 'playing'[\s\S]{0,300}readyState >= 2/.test(wpv), true)
}

console.log(`\nplayerTelemetry: ${passed} passed`)
