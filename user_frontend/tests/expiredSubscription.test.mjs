// 订阅生效/过期候选回归（2026-12-21 照友站概览「已到期」态；2026-12-30 #3/#14 补强）：
// - 生效判定只看 status === 'active'，最后 24 小时 days_left === 0 仍生效中（#3）；
// - 多条 active 时按 end_date 最新取一条（#14）；
// - 到期前最后 24 小时（active + days_left 0 + end_date 仍未来）不入选已过期候选；
// - 过期候选仍按 end_date 降序取最新（非法日期不抢位）。
// 运行：cd user_frontend && node --experimental-strip-types tests/expiredSubscription.test.mjs
import assert from 'node:assert'

const {
  pickExpiredSubscription,
  pickActiveSubscription,
  isActiveSubscription,
  parseSubEndMs,
} = await import('../src/utils/subscriptionExpired.ts')

/** 固定「此刻」：不依赖跑测机器的系统时钟，任何日期都能复现 */
const NOW = Date.parse('2026-12-30T00:00:00Z')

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
function checkEq(name, actual, expected) {
  assert.strictEqual(actual, expected, `${name}（实际 ${JSON.stringify(actual)}）`)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------------- parseSubEndMs ---------------- */

// 后端 pyISO 上海墙钟 naive（可能带微秒）：按 UTC+8 解析
checkEq(
  'naive T 串按上海墙钟',
  parseSubEndMs('2026-12-31T00:00:00'),
  Date.UTC(2026, 11, 30, 16, 0, 0),
)
checkEq(
  'naive 带微秒',
  parseSubEndMs('2026-12-31T00:00:00.250000'),
  Date.UTC(2026, 11, 30, 16, 0, 0, 250),
)
checkEq(
  '带 Z 后缀按 UTC',
  parseSubEndMs('2026-12-31T00:00:00Z'),
  Date.UTC(2026, 11, 31, 0, 0, 0),
)
checkEq('空串非法', parseSubEndMs(''), null)
checkEq('乱码非法', parseSubEndMs('not-a-date'), null)
checkEq('null 非法', parseSubEndMs(null), null)

/* ---------------- isActiveSubscription（#3） ---------------- */

// 到期前最后 24 小时：status=active、days_left 被后端 floor 成 0、end_date 仍未来
checkEq(
  '最后 24h：active + days_left=0 + end_date 未来 → 仍生效',
  isActiveSubscription(
    mk({ status: 'active', days_left: 0, end_date: '2026-12-30T10:00:00' }),
    NOW,
  ),
  true,
)
checkEq(
  'normal：active + days_left>0 → 生效',
  isActiveSubscription(
    mk({ status: 'active', days_left: 20, end_date: '2027-01-19T00:00:00' }),
    NOW,
  ),
  true,
)
checkEq(
  '陈旧 active：end_date 已过 → 不算生效',
  isActiveSubscription(
    mk({ status: 'active', days_left: 0, end_date: '2026-12-29T23:59:59' }),
    NOW,
  ),
  false,
)
checkEq(
  'end_date 恰好等于此刻 → 不算生效',
  isActiveSubscription(
    mk({ status: 'active', days_left: 0, end_date: '2026-12-30T00:00:00Z' }),
    NOW,
  ),
  false,
)
checkEq(
  'expired 状态恒不生效（即使 end_date 未来）',
  isActiveSubscription(
    mk({ status: 'expired', days_left: 0, end_date: '2027-01-05T00:00:00' }),
    NOW,
  ),
  false,
)
checkEq(
  'active 且 end_date 缺失 → 信后端 status',
  isActiveSubscription(mk({ status: 'active', days_left: 0, end_date: null }), NOW),
  true,
)

/* ---------------- pickActiveSubscription（#14） ---------------- */

{
  const last24h = mk({ id: 11, status: 'active', days_left: 0, end_date: '2026-12-30T09:00:00' })
  check('单条最后 24h 订阅被选中', pickActiveSubscription([last24h], NOW)?.id, 11)
}
{
  const subs = [
    mk({ id: 21, status: 'expired', days_left: 0, end_date: '2026-12-01T00:00:00' }),
    mk({ id: 22, status: 'active', days_left: 5, end_date: '2027-01-04T00:00:00' }),
    mk({ id: 23, status: 'active', days_left: 0, end_date: '2026-12-31T00:00:00' }),
  ]
  check('多条 active 按 end_date 最新取（乱序也不受影响）', pickActiveSubscription(subs, NOW)?.id, 22)
  check('多条 active 倒序同样取最新', pickActiveSubscription([...subs].reverse(), NOW)?.id, 22)
}
{
  const subs = [
    mk({ id: 31, status: 'active', days_left: 0, end_date: '2026-12-29T00:00:00' }), // 陈旧 active
    mk({ id: 32, status: 'expired', days_left: 0, end_date: '2026-12-28T00:00:00' }),
  ]
  check('陈旧 active 不算生效 → null', pickActiveSubscription(subs, NOW), null)
}
check('空列表 / null → null', pickActiveSubscription(null, NOW), null)
check('无 active → null', pickActiveSubscription([mk(), mk({ id: 2, status: 'expired' })], NOW), null)

/* ---------------- pickExpiredSubscription ---------------- */

// 1. 无生效订阅、仅一条过期记录 → 选中它
check('单条过期', pickExpiredSubscription([mk()], false, NOW)?.id, 1)

// 2. 有生效订阅时恒为 null（生效中口径优先）
check(
  '有生效订阅不选过期',
  pickExpiredSubscription([mk(), mk({ id: 2, status: 'active', days_left: 20, end_date: '2027-01-19T00:00:00' })], true, NOW),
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
    NOW,
  )?.id,
  2,
)

// 4. status 仍是 active、days_left <= 0 且 end_date 已过 → 算过期
check(
  'active + days_left=0 + end_date 已过 算过期',
  pickExpiredSubscription([mk({ id: 4, status: 'active', days_left: 0 })], false, NOW)?.id,
  4,
)

// 5. status=expired 但 days_left > 0 也算过期
check(
  'expired 状态算过期',
  pickExpiredSubscription([mk({ id: 5, days_left: 3 })], false, NOW)?.id,
  5,
)

// 6. 从未开通（空列表）→ null
check('从未开通', pickExpiredSubscription([], false, NOW), null)

// 7. 只有生效中的记录、但没有 activeSub（口径外兜底）→ null
check(
  '生效记录不算过期',
  pickExpiredSubscription([mk({ status: 'active', days_left: 30, end_date: '2027-01-29T00:00:00' })], false, NOW),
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
    NOW,
  )?.id,
  7,
)

// 9. #3：到期前最后 24 小时（active + days_left=0 + end_date 仍未来）不入选已过期
check(
  '最后 24h 生效中不入选已过期',
  pickExpiredSubscription(
    [mk({ id: 8, status: 'active', days_left: 0, end_date: '2026-12-30T12:00:00' })],
    false,
    NOW,
  ),
  null,
)
// 10. active + days_left=0 + end_date 缺失/非法 → 信 status，不误判过期
check(
  'active 无有效 end_date 不入选已过期',
  pickExpiredSubscription(
    [mk({ id: 9, status: 'active', days_left: 0, end_date: 'bad-date' })],
    false,
    NOW,
  ),
  null,
)
// 11. 既有已过期记录又有最后 24h 生效记录（hasActive 误传 false 的兜底）：只选真正过期的
check(
  '最后 24h 行不抢已过期记录的位置',
  pickExpiredSubscription(
    [
      mk({ id: 10, status: 'active', days_left: 0, end_date: '2026-12-30T12:00:00' }),
      mk({ id: 11, end_date: '2026-12-18T00:00:00Z' }),
    ],
    false,
    NOW,
  )?.id,
  11,
)

console.log(`\n${passed} passed`)
