// 播放器断点续播回归测试（2026-12-11 灰屏回播放前一案）：
// 运行：cd user_frontend && node tests/playResume.test.mjs
// 被测的是 utils/playResume.ts 的纯逻辑（Map 桩存储），不触 DOM。
import assert from 'node:assert'

const {
  PLAY_RESUME_KEY,
  PLAY_RESUME_MAX_AGE_MS,
  PLAY_RESUME_SAVE_INTERVAL_MS,
  PLAY_RESUME_MIN_SECONDS,
  readPlayResume,
  savePlayResume,
  clearPlayResume,
  isFreshPlayResume,
} = await import('../src/utils/playResume.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

function memStore() {
  const m = new Map()
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => {
      m.set(k, v)
    },
    removeItem: (k) => {
      m.delete(k)
    },
    _map: m,
  }
}

check('常量：有效期 24 小时', PLAY_RESUME_MAX_AGE_MS, 24 * 60 * 60 * 1000)
check('常量：节流 5 秒', PLAY_RESUME_SAVE_INTERVAL_MS, 5000)
check('常量：起记 5 秒', PLAY_RESUME_MIN_SECONDS, 5)

// ---- 存取往返 ----
{
  const s = memStore()
  check('空存储读回 null', readPlayResume(s), null)
  const rec = { itemId: 'abc', ms: 'm1', positionSeconds: 120, at: 1000 }
  check('存入回 true', savePlayResume(rec, s), true)
  check('读回与存入一致', readPlayResume(s), rec)
  check('键名钉死', s._map.has(PLAY_RESUME_KEY), true)
}
{
  // 位置不足 5 秒不记。
  const s = memStore()
  check('4 秒不记', savePlayResume({ itemId: 'a', ms: '', positionSeconds: 4, at: 1 }, s), false)
  check('4 秒不记：存储仍空', s._map.size, 0)
  check('5 秒记', savePlayResume({ itemId: 'a', ms: '', positionSeconds: 5, at: 1 }, s), true)
}
check('无存储：存回 false', savePlayResume({ itemId: 'a', ms: '', positionSeconds: 10, at: 1 }, null), false)
check('无存储：读回 null', readPlayResume(null), null)
{
  const s = memStore()
  s.setItem(PLAY_RESUME_KEY, '{bad json')
  check('坏 JSON 读回 null', readPlayResume(s), null)
}
{
  const s = memStore()
  s.setItem(PLAY_RESUME_KEY, JSON.stringify({ ms: '', positionSeconds: 10, at: 1 }))
  check('缺 itemId 读回 null', readPlayResume(s), null)
}
{
  const s = memStore()
  s.setItem(PLAY_RESUME_KEY, JSON.stringify({ itemId: 'a', ms: '', positionSeconds: 0, at: 1 }))
  check('位置 0 读回 null', readPlayResume(s), null)
}
{
  const s = memStore()
  s.setItem(PLAY_RESUME_KEY, JSON.stringify({ itemId: 'a', ms: '', positionSeconds: 'x', at: 1 }))
  check('位置非数字读回 null', readPlayResume(s), null)
}
{
  const s = memStore()
  s.setItem(PLAY_RESUME_KEY, JSON.stringify({ itemId: 'a', ms: '', positionSeconds: 10 }))
  check('缺 at 读回 null', readPlayResume(s), null)
}
{
  const s = memStore()
  s.setItem(PLAY_RESUME_KEY, JSON.stringify({ itemId: 'a', positionSeconds: 10, at: 1 }))
  check('缺 ms 回空串（旧记录兼容）', readPlayResume(s), { itemId: 'a', ms: '', positionSeconds: 10, at: 1 })
}
{
  // 存储抛错不炸：存/读/清都静默失败。
  const bad = {
    getItem: () => {
      throw new Error('denied')
    },
    setItem: () => {
      throw new Error('denied')
    },
    removeItem: () => {
      throw new Error('denied')
    },
  }
  check('写失败回 false', savePlayResume({ itemId: 'a', ms: '', positionSeconds: 10, at: 1 }, bad), false)
  check('读失败回 null', readPlayResume(bad), null)
  clearPlayResume(bad)
  check('清失败不抛错', true, true)
}

// ---- 清除 ----
{
  const s = memStore()
  savePlayResume({ itemId: 'a', ms: '', positionSeconds: 10, at: 1 }, s)
  clearPlayResume(s)
  check('清除后读回 null', readPlayResume(s), null)
}

// ---- 新鲜判定 ----
const rec = (over = {}) => ({ itemId: 'a', ms: 'm1', positionSeconds: 100, at: 100000, ...over })
check('同条目同版本 1 小时内：新鲜', isFreshPlayResume(rec(), 'a', 'm1', 100000 + 3600000), true)
check('恰好 24 小时：新鲜', isFreshPlayResume(rec(), 'a', 'm1', 100000 + PLAY_RESUME_MAX_AGE_MS), true)
check('25 小时：过期', isFreshPlayResume(rec(), 'a', 'm1', 100000 + PLAY_RESUME_MAX_AGE_MS + 3600000), false)
check('未来时间戳：不新鲜', isFreshPlayResume(rec(), 'a', 'm1', 99999), false)
check('版本不同：不新鲜', isFreshPlayResume(rec(), 'a', 'm2', 100000), false)
check('条目不同：不新鲜', isFreshPlayResume(rec(), 'b', 'm1', 100000), false)
check('记录为空：不新鲜', isFreshPlayResume(null, 'a', 'm1', 100000), false)
check('位置 0：不新鲜', isFreshPlayResume(rec({ positionSeconds: 0 }), 'a', 'm1', 100000), false)

console.log(`\n${passed} passed`)
