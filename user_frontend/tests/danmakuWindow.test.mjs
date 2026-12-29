// 弹幕时间窗拉取口径回归（2026-12-30 首窗回空不重试事故）：
// 运行：cd user_frontend && node tests/danmakuWindow.test.mjs
import assert from 'node:assert'

const {
  DANMAKU_CHUNK_SECONDS,
  danmakuWindowStart,
  danmakuWindowsNeeded,
  danmakuPendingShouldRetry,
  danmakuSpawnIndexAfter,
} = await import('../src/utils/danmakuWindow.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

check('窗长 180', DANMAKU_CHUNK_SECONDS, 180)
check('0 秒在首窗', danmakuWindowStart(0), 0)
check('179 秒在首窗', danmakuWindowStart(179), 0)
check('180 秒在第二窗', danmakuWindowStart(180), 180)
check('seek 到 3600 直达对应窗', danmakuWindowStart(3600), 3600)
check('负数/NaN 回首窗', [danmakuWindowStart(-5), danmakuWindowStart(NaN)], [0, 0])

check('起播只拉首窗', danmakuWindowsNeeded(0, 2700), [0])
check('119 秒仍只首窗', danmakuWindowsNeeded(119, 2700), [0])
check('121 秒预拉下一窗', danmakuWindowsNeeded(121, 2700), [0, 180])
check('seek 中段直达所在窗', danmakuWindowsNeeded(1000, 2700), [900])
check('seek 到窗尾段连下一窗', danmakuWindowsNeeded(1030, 2700), [900, 1080])
check('片尾不拉超窗', danmakuWindowsNeeded(2600, 2700), [2520])
check('时长未知照常预拉', danmakuWindowsNeeded(121, 0), [0, 180])

check('pending 前几次重试', [1, 2, 19].map(danmakuPendingShouldRetry), [true, true, true])
check('pending 到上限放弃', danmakuPendingShouldRetry(20), false)

const pool = [1, 5, 10, 30, 60].map((position_seconds) => ({ position_seconds }))
check('下标重定位到 lastTick 之后第一条', danmakuSpawnIndexAfter(pool, 10, 0), 3)
check('补拉早期条目不重播已过点', danmakuSpawnIndexAfter(pool, 29, 0), 3)
check('全部过点下标到尾', danmakuSpawnIndexAfter(pool, 60, 0), 5)
check('偏移参与重定位', danmakuSpawnIndexAfter(pool, 10, 5), 2)
check('空池下标 0', danmakuSpawnIndexAfter([], 10, 0), 0)

console.log(`\n${passed} passed`)
