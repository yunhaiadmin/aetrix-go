// 起播预热命中标记回归（2027-01-01）：
// 运行：cd user_frontend && node --experimental-strip-types tests/playbackPrewarm.test.mjs
import { register } from 'node:module'
import assert from 'node:assert'

register('./playerSplit.hooks.mjs', import.meta.url)

const { isPrewarmHit, markPlaybackPrewarm, checkPlaybackPrewarmHit } =
  await import('../src/utils/playbackPrewarm.ts')
const { buildPlayerClientErrorPayload } = await import('../src/api/playerTelemetry.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const t0 = 1_800_000_000_000
const mark = { itemId: 'guid-ep1', at: t0, ttlSec: 120 }
check('同集未过期命中', isPrewarmHit(mark, 'guid-ep1', t0 + 60_000), true)
check('恰好 TTL 边界命中', isPrewarmHit(mark, 'guid-ep1', t0 + 120_000), true)
check('过期不命中', isPrewarmHit(mark, 'guid-ep1', t0 + 120_001), false)
check('别集不命中', isPrewarmHit(mark, 'guid-ep2', t0 + 1_000), false)
check('无标记不命中', isPrewarmHit(null, 'guid-ep1', t0), false)
check('时钟倒退不命中', isPrewarmHit(mark, 'guid-ep1', t0 - 1), false)

// sessionStorage 桩：标记写入后可查回
const store = new Map()
globalThis.sessionStorage = {
  getItem: (k) => (store.has(k) ? store.get(k) : null),
  setItem: (k, v) => store.set(k, String(v)),
}
markPlaybackPrewarm('guid-ep9', 120)
check('标记后查回命中', checkPlaybackPrewarmHit('guid-ep9'), true)
check('标记后别集未命中', checkPlaybackPrewarmHit('guid-ep1'), false)

// telemetry 载荷：prewarmHit 只在 boolean 时进载荷（legacy 形状不变）
const base = { itemId: 'guid-ep1', pipeline: 'unknown', event: 'attempt_started', attemptId: 'attempt-0001' }
check('命中进载荷', buildPlayerClientErrorPayload({ ...base, prewarmHit: true }).prewarmHit, true)
check('未命中进载荷', buildPlayerClientErrorPayload({ ...base, prewarmHit: false }).prewarmHit, false)
check(
  '缺省不进载荷',
  'prewarmHit' in buildPlayerClientErrorPayload({ ...base }),
  false,
)

console.log(`playbackPrewarm: ${passed} passed`)
