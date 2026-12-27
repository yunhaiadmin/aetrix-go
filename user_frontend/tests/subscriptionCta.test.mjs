// 会员主按钮文案回归（2026-12-27 用户亲抓的文案 bug）：
// 运行：cd user_frontend && node --experimental-strip-types tests/subscriptionCta.test.mjs
// 未开通（从未订阅 / 无历史记录）→「立即开通」；已开通 / 已过期（有订阅历史）→「续费订阅」。
import assert from 'node:assert'

const { primaryPlanCta } = await import('../src/utils/subscriptionCta.ts')

let passed = 0
function check(name, actual, expected) {
  assert.strictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

check('未开通（无任何订阅记录）→ 立即开通', primaryPlanCta({ active: false, expired: false, hasHistory: false }), '立即开通')
check('生效中 → 续费订阅', primaryPlanCta({ active: true, expired: false, hasHistory: true }), '续费订阅')
check('已到期（有历史）→ 续费订阅', primaryPlanCta({ active: false, expired: true, hasHistory: true }), '续费订阅')
check('仅有已取消/已结束记录也算有历史 → 续费订阅', primaryPlanCta({ active: false, expired: false, hasHistory: true }), '续费订阅')
check('口径兜底：active 为真即视为已开通 → 续费订阅', primaryPlanCta({ active: true, expired: false, hasHistory: false }), '续费订阅')
check('口径兜底：expired 为真即视为有历史 → 续费订阅', primaryPlanCta({ active: false, expired: true, hasHistory: false }), '续费订阅')

console.log(`\n${passed} passed`)
