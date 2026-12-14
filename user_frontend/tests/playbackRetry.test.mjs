// 取流瞬态错误判定与退避（2026-12-14 播放稳定化）回归测试：
// 运行：cd user_frontend && node tests/playbackRetry.test.mjs
import assert from 'node:assert'

const { isTransientPlaybackError, playbackRetryDelayMs, PLAYBACK_INFO_MAX_RETRIES } = await import(
  '../src/utils/playbackRetry.ts'
)

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// --- 值得重试：没有响应（断网 / 超时 / DNS）---
check('断网无响应 → 重试', isTransientPlaybackError({ message: 'Network Error' }), true)
check('超时无响应 → 重试', isTransientPlaybackError({ code: 'ECONNABORTED', message: 'timeout of 30000ms exceeded' }), true)
check('response 为空对象（无 status）→ 重试', isTransientPlaybackError({ response: {} }), true)

// --- 值得重试：5xx 与限流/超时码 ---
for (const status of [500, 502, 503, 504, 599]) {
  check(`HTTP ${status} → 重试`, isTransientPlaybackError({ response: { status } }), true)
}
check('HTTP 408 → 重试', isTransientPlaybackError({ response: { status: 408 } }), true)
check('HTTP 429 → 重试', isTransientPlaybackError({ response: { status: 429 } }), true)

// --- 不该重试：门禁 / 权限 / 不存在，重试多少次都一样 ---
for (const status of [400, 401, 403, 404, 409, 410, 422]) {
  check(`HTTP ${status} → 不重试`, isTransientPlaybackError({ response: { status } }), false)
}
check('取消的请求 → 不重试', isTransientPlaybackError({ message: 'canceled' }), false)
check('CanceledError → 不重试', isTransientPlaybackError({ code: 'ERR_CANCELED', message: 'canceled' }), false)
check('null → 不重试', isTransientPlaybackError(null), false)

// --- 退避与次数上限 ---
check('第一次退避 400ms', playbackRetryDelayMs(0), 400)
check('第二次退避 800ms', playbackRetryDelayMs(1), 800)
check('越界取最后一次', playbackRetryDelayMs(9), 800)
check('负数也不炸', playbackRetryDelayMs(-3), 400)
check('最多再试 2 次', PLAYBACK_INFO_MAX_RETRIES, 2)

console.log(`\n${passed} 项断言全部通过`)
