// 概览「已到期」态订阅选择回归（2026-12-21，照友站概览横幅与会员卡状态）：
// activeSub 优先、多条过期按 end_date 取最新、status/days_left 两种过期口径。
// 运行：cd user_frontend && node --experimental-strip-types tests/expiredSubscription.test.mjs
import assert from 'node:assert'

const { pickExpiredSubscription } = await import(
  '../src/utils/subscriptionExpired.ts'
)

const mk = (over = {}) => ({
  id: 1,
  plan_name: 'Global 家庭版',
  start_date: '2026-11-18T00:00:00Z',
  end_date: '2026-12-18T00:00:00Z',
  status: 'expired',
  auto_renew: false,
  days_left: 0,
  ...over,
})

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// 1. 无生效订阅、仅一条过期记录 → 选中它
check('单条过期', pickExpiredSubscription([mk()], false)?.id, 1)

// 2. 有生效订阅时恒为 null（生效中口径优先）
check(
  '有生效订阅不选过期',
  pickExpiredSubscription([mk(), mk({ id: 2, status: 'active', days_left: 20 })], true),
  null,
)

// 3. 多条过期按 end_date 降序取最新
check(
  '多条过期取最新',
  pickExpiredSubscription(
    [
      mk({ id: 1, end_date: '2026-10-01T00:00:00Z' }),
      mk({ id: 2, end_date: '2026-12-18T00:00:00Z' }),
      mk({ id: 3, end_date: '2026-11-01T00:00:00Z' }),
    ],
    false,
  )?.id,
  2,
)

// 4. status 仍是 active 但 days_left <= 0 也算过期
check(
  'days_left<=0 算过期',
  pickExpiredSubscription([mk({ id: 4, status: 'active', days_left: 0 })], false)?.id,
  4,
)

// 5. status=expired 但 days_left > 0 也算过期
check(
  'expired 状态算过期',
  pickExpiredSubscription([mk({ id: 5, days_left: 3 })], false)?.id,
  5,
)

// 6. 从未开通（空列表）→ null
check('从未开通', pickExpiredSubscription([], false), null)

// 7. 只有生效中的记录、但没有 activeSub（口径外兜底）→ null
check(
  '生效记录不算过期',
  pickExpiredSubscription([mk({ status: 'active', days_left: 30 })], false),
  null,
)

// 8. 非法 end_date 不抢位：有合法日期时以合法日期为准
check(
  '非法日期不抢位',
  pickExpiredSubscription(
    [
      mk({ id: 6, end_date: 'not-a-date' }),
      mk({ id: 7, end_date: '2026-11-01T00:00:00Z' }),
    ],
    false,
  )?.id,
  7,
)

console.log(`\n${passed} passed`)
