// 订阅页套餐显示名随线路切换（2026-12-30 用户拍板）：
// 切到国内直连叫「移动直连版 / 移动家庭版」，国际线路下原名
// 「Global 国际版 / Global 家庭版」。纯函数真执行＋视图接线契约。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { planDisplayName } from '../src/utils/subscriptionDisplay.ts'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
let passed = 0
function checkEq(name, actual, expected) {
  assert.strictEqual(actual, expected, `${name}（实际 ${JSON.stringify(actual)}）`)
  passed += 1
  console.log(`PASS ${name}`)
}
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 纯函数口径 ---------- */
checkEq('国内直连·个人档', planDisplayName('Global 国际版', '国内直连', 0), '移动直连版')
checkEq('国内直连·家庭档', planDisplayName('Global 家庭版', '国内直连', 2), '移动家庭版')
checkEq('国际线路·个人档原名', planDisplayName('Global 国际版', '国际线路', 0), 'Global 国际版')
checkEq('国际线路·家庭档原名', planDisplayName('Global 家庭版', '国际线路', 2), 'Global 家庭版')
checkEq('未知大类原名', planDisplayName('Global 国际版', '某线路', 0), 'Global 国际版')
checkEq('大类缺失原名', planDisplayName('Global 家庭版', '', 2), 'Global 家庭版')
checkEq('权益缺失回退看原名·家庭', planDisplayName('Global 家庭版', '国内直连', null), '移动家庭版')
checkEq('权益缺失回退看原名·个人', planDisplayName('Global 国际版', '国内直连', undefined), '移动直连版')
checkEq('权益为真源压过原名', planDisplayName('Global 国际版', '国内直连', 2), '移动家庭版')

/* ---------- 视图接线：五处套餐名统一走 displayName ---------- */
const view = readFileSync(join(ROOT, 'src/views/game/SubscriptionPlansView.vue'), 'utf8')
for (const spot of [
  '{{ displayName(plan) }}', // 对比表列头 + 套餐卡（两处同串）
  '{{ displayName(selectedPlan) }} · {{ months }} 个月 {{ moneyText(payableTotal) }}', // 订单概要
  '{{ displayName(selectedPlan) }} · {{ months }} 个月</span>', // 吸底栏
  '`订阅 ${displayName(selectedPlan)}`', // 确认弹窗标题
]) {
  check(`接线 ${spot.slice(0, 24)}…`, view.includes(spot))
}
check('对比表+套餐卡两处都接', view.split('{{ displayName(plan) }}').length - 1 === 2)
check('模板不再直出 plan.name', !view.includes('{{ plan.name }}'))
check('模板不再直出 selectedPlan.name', !view.includes('{{ selectedPlan.name }}'))

console.log(`\n${passed} passed`)
