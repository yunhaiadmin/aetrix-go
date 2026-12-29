// 订阅页线路/当前状态回归（2026-12-30 用户真机截图亲点）：
// - 双线路 Tab 只有一个「当前」：isCurrent 必须比对订阅行 line_category 与所选线路；
// - 跨线路同档（同档名同服、线路不同）CTA 写「切换到{目标线路}」、弹窗「切换线路」；
// - 到期前最后 24h 后端 days_left 归 0 但 status 仍 active：有效订阅只认 status==='active'；
// - 多条 active 订阅：优先所选线路，其次 end_date 最新；
// - 确认弹窗 quote 未回显示「计算中…」（不猜「升级套餐」）；
// - 手机端页头 .sub-head 吸顶＋顶部安全区＋毛玻璃（#4）。
// 测法：纯逻辑段 `subscriptionLineLogic` 活在 SubscriptionPlansView.vue 的标记段里，
// 本测试抽取标记段真执行；另加源码契约断言接线在位。
import assert from 'node:assert/strict'
import { readFileSync, writeFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')
const view = read('src/views/game/SubscriptionPlansView.vue')
const script = view.slice(view.indexOf('<script'), view.indexOf('</script>'))
const template = view.slice(0, view.indexOf('<script'))
const style = view.slice(view.indexOf('<style'))
const code = script.replace(/\/\*[\s\S]*?\*\//g, '').replace(/\/\/.*$/gm, '')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function checkEq(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, `${name}（实际 ${JSON.stringify(actual)}）`)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 抽取纯逻辑段真执行 ---------- */
const START = '// === subscriptionLineLogic 开始 ==='
const END = '// === subscriptionLineLogic 结束 ==='
const sIdx = script.indexOf(START)
const eIdx = script.indexOf(END)
check('T0 纯逻辑段标记在位（开始/结束）', sIdx !== -1 && eIdx > sIdx)
const block = script.slice(sIdx + START.length, eIdx)
const tmpFile = join(tmpdir(), `subscriptionLineLogic-${process.pid}.ts`)
writeFileSync(
  tmpFile,
  `${block}\nexport { normLineCategory, isLiveSub, latestActiveSubscription, pickActiveSubscription, isCurrentPlan, crossLineTarget, switchKindLabel }\n`,
)
let mod
try {
  mod = await import(pathToFileURL(tmpFile).href)
} finally {
  rmSync(tmpFile, { force: true })
}
const {
  normLineCategory,
  isLiveSub,
  latestActiveSubscription,
  pickActiveSubscription,
  isCurrentPlan,
  crossLineTarget,
  switchKindLabel,
} = mod

const PLAN_PERSONAL = { name: 'Global 国际版', realm_id: 1 }
const PLAN_FAMILY = { name: 'Global 家庭版', realm_id: 1 }
const mkSub = (over = {}) => ({
  id: 1,
  plan_name: 'Global 家庭版',
  realm_id: 1,
  line_category: '国内直连',
  status: 'active',
  end_date: '2027-03-01 00:00:00',
  days_left: 61,
  ...over,
})

/* ---------- 1. 线路大类规范化（存量空值回国际线路） ---------- */
checkEq('L1 空值回国际线路', normLineCategory(''), '国际线路')
checkEq('L2 null 回国际线路', normLineCategory(null), '国际线路')
checkEq('L3 纯空白回国际线路', normLineCategory('  '), '国际线路')
checkEq('L4 国内直连原样', normLineCategory(' 国内直连 '), '国内直连')

/* ---------- 2. 有效订阅只看 status（最后 24h days_left=0 仍有效） ---------- */
check('A1 status=active 且 days_left=0 → 有效', isLiveSub(mkSub({ days_left: 0 })))
check('A2 status=active 且 days_left 负数 → 有效', isLiveSub(mkSub({ days_left: -1 })))
check('A3 status=expired → 无效', !isLiveSub(mkSub({ status: 'expired', days_left: 0 })))
check('A4 status=cancelled → 无效', !isLiveSub(mkSub({ status: 'cancelled' })))
check('A5 null → 无效', !isLiveSub(null))

/* ---------- 3. 多条 active：优先所选线路，其次 end_date 最新 ---------- */
const TWO_LINES = [
  mkSub({ id: 1, line_category: '国际线路', end_date: '2027-01-10 00:00:00' }),
  mkSub({ id: 2, line_category: '国内直连', end_date: '2027-02-01 00:00:00' }),
]
checkEq('P1 选国际线路命中该线（即便 end_date 更早）', pickActiveSubscription(TWO_LINES, '国际线路')?.id, 1)
checkEq('P2 选国内直连命中该线', pickActiveSubscription(TWO_LINES, '国内直连')?.id, 2)
checkEq(
  'P3 所选线路无订阅 → 回落 end_date 最新',
  pickActiveSubscription(
    [
      mkSub({ id: 1, line_category: '国际线路', end_date: '2027-01-10 00:00:00' }),
      mkSub({ id: 2, line_category: '国内直连', end_date: '2027-02-01 00:00:00' }),
    ],
    '某未知线路',
  )?.id,
  2,
)
checkEq(
  'P4 空线路大类按国际线路匹配',
  pickActiveSubscription(
    [mkSub({ id: 1, line_category: '', end_date: '2027-01-01 00:00:00' }), mkSub({ id: 2, line_category: '国内直连', end_date: '2027-02-01 00:00:00' })],
    '',
  )?.id,
  1,
)
checkEq('P5 只有 expired 时返回 null', pickActiveSubscription([mkSub({ status: 'expired' })], '国际线路'), null)
checkEq('P6 空列表返回 null', pickActiveSubscription([], '国际线路'), null)
checkEq(
  'P7 多条同线 active 取 end_date 最新（含 days_left=0 的最后一天）',
  pickActiveSubscription(
    [
      mkSub({ id: 1, line_category: '国内直连', end_date: '2027-03-01 00:00:00' }),
      mkSub({ id: 2, line_category: '国内直连', end_date: '2027-04-01 00:00:00', days_left: 0 }),
    ],
    '国内直连',
  )?.id,
  2,
)
checkEq(
  'P8 默认线路取 end_date 最新的 active（不看线路偏好）',
  latestActiveSubscription(TWO_LINES)?.id,
  2,
)

/* ---------- 4. 双线路只有一个「当前」 ---------- */
const SUB_CN = mkSub() // 国内直连 · Global 家庭版 · active
check('C1 国内直连 Tab：移动家庭版是当前', isCurrentPlan(SUB_CN, PLAN_FAMILY, '国内直连') === true)
check('C2 国际线路 Tab：Global 家庭版不是当前（旧 bug 双当前）', isCurrentPlan(SUB_CN, PLAN_FAMILY, '国际线路') === false)
check('C3 国内直连 Tab：移动直连版不是当前', isCurrentPlan(SUB_CN, PLAN_PERSONAL, '国内直连') === false)
const SUB_GLOBAL = mkSub({ line_category: '国际线路' })
check('C4 国际线路 Tab：Global 家庭版是当前', isCurrentPlan(SUB_GLOBAL, PLAN_FAMILY, '国际线路') === true)
check('C5 国内直连 Tab：移动家庭版不是当前', isCurrentPlan(SUB_GLOBAL, PLAN_FAMILY, '国内直连') === false)
check('C6 存量空线路大类视作国际线路（国际 Tab 当前）', isCurrentPlan(mkSub({ line_category: '' }), PLAN_FAMILY, '国际线路') === true)
check('C7 存量空线路大类（国内 Tab 不当前）', isCurrentPlan(mkSub({ line_category: '' }), PLAN_FAMILY, '国内直连') === false)
check('C8 不同服不算当前', isCurrentPlan(mkSub({ realm_id: 2 }), { name: 'Global 家庭版', realm_id: 1 }, '国内直连') === false)
check('C9 无订阅不算当前', isCurrentPlan(null, PLAN_FAMILY, '国内直连') === false)
check('C10 最后 24h（days_left=0）仍是当前', isCurrentPlan(mkSub({ days_left: 0 }), PLAN_FAMILY, '国内直连') === true)

/* ---------- 5. 跨线路同档目标线路 ---------- */
checkEq('X1 国内直连订户在国际线路 Tab 看同档 → 切到国际线路', crossLineTarget(SUB_CN, PLAN_FAMILY, '国际线路'), '国际线路')
checkEq('X2 国际线路订户在国内直连 Tab 看同档 → 切到国内直连', crossLineTarget(SUB_GLOBAL, PLAN_FAMILY, '国内直连'), '国内直连')
checkEq('X3 同线路同档不是跨线（续费）', crossLineTarget(SUB_CN, PLAN_FAMILY, '国内直连'), null)
checkEq('X4 跨线路不同档不是跨线（走升级）', crossLineTarget(SUB_CN, PLAN_PERSONAL, '国际线路'), null)
checkEq('X5 无订阅读不是跨线', crossLineTarget(null, PLAN_FAMILY, '国际线路'), null)

/* ---------- 6. 确认弹窗「切换类型」 ---------- */
checkEq('S1 跨线路同档 → 切换线路（quote 未回也确定）', switchKindLabel({ quoteLoaded: false, crossLine: true, hasActive: true }), '切换线路')
checkEq('S2 quote 未回 → 计算中…（不猜升级套餐）', switchKindLabel({ quoteLoaded: false, hasActive: true }), '计算中…')
checkEq('S3 quote 失败 → —（不再假装还在算）', switchKindLabel({ quoteLoaded: false, quoteFailed: true, hasActive: true }), '—')
checkEq('S4 后端回 renew → 续费', switchKindLabel({ quoteLoaded: true, switchType: 'renew', hasActive: true }), '续费')
checkEq('S5 后端回 switch（跨线路同档由前端先行承接，同线路升级照旧）', switchKindLabel({ quoteLoaded: true, switchType: 'switch', hasActive: true }), '升级套餐')
checkEq('S6 后端线 A 回 line_switch → 切换线路', switchKindLabel({ quoteLoaded: true, switchType: 'line_switch', hasActive: true }), '切换线路')
checkEq('S7 后端回 new → 新开通', switchKindLabel({ quoteLoaded: true, switchType: 'new' }), '新开通')
checkEq('S8 未订阅未知值 → 新开通', switchKindLabel({ quoteLoaded: true, hasActive: false }), '新开通')

/* ---------- 7. 视图接线契约 ---------- */
check('V1 activeSub 走 pickActiveSubscription(mySubs, selectedLine)', script.includes('pickActiveSubscription(mySubs.value, selectedLine.value)'))
check('V2 isCurrent 走 isCurrentPlan(activeSub, plan, selectedLine)', script.includes('isCurrentPlan(activeSub.value, plan, selectedLine.value)'))
check('V3 订阅页不再拿 days_left > 0 当有效订阅门槛', !/days_left\s*>\s*0/.test(code))
check('V4 默认线路走 latestActiveSubscription', script.includes('latestActiveSubscription(mySubs.value)'))
check('V5 CTA 跨线路分支「切换到{目标线路}」', script.includes('if (target) return `切换到${target}`') && script.includes('crossLineFor(plan)'))
check('V6 switchTypeText 走 switchKindLabel（含 quoteLoaded/quoteFailed）',
  /const switchTypeText = computed\(\(\) => switchKindLabel\(\{[\s\S]*?quoteLoaded: !!quote\.value[\s\S]*?quoteFailed: quoteFailed\.value[\s\S]*?crossLine: !!crossLineTargetLine\.value/.test(script))
check('V7 不再有 ?.switch_type ?? (activeSub ? \'switch\' : \'new\') 的猜法', !script.includes("quote.value?.switch_type ?? (activeSub.value ? 'switch' : 'new')"))
check('V8 选档/选月/切线路时清空旧 quote 重新试算', /watch\(\[selectedPlanId, months, selectedLine\], \(\) => \{[\s\S]*?quote\.value = null[\s\S]*?void refreshQuote\(\)/.test(script))
check('V9 确认弹窗标注原线路 → 新线路（跨线路时）',
  template.includes('v-if="crossLineFrom" class="cfm-line-switch"') &&
  template.includes('{{ crossLineFrom }}') &&
  template.includes('→') &&
  template.includes('cfm-line-note'))
check('V10 桌面比对表跨线路按钮文案「切换线路」', template.includes("crossLineFor(plan) ? '切换线路' : '升级'"))
check('V11 购买成功 toast 套餐名按线路大类映射展示名', script.includes('planDisplayName(res.plan_name, selectedLine.value, plan.entitlements?.sub_account_limit)'))

/* ---------- 8. #4 手机端吸顶头 / 状态栏避让 / 毛玻璃 ---------- */
const headRule = (style.match(/\.sub-head\s*\{[^}]*\}/) || [''])[0]
check('H1 .sub-head 吸顶 top:0', /position:\s*sticky/.test(headRule) && /top:\s*0/.test(headRule))
check('H2 .sub-head z-index 50', /z-index:\s*50/.test(headRule))
check('H3 .sub-head 顶部安全区垫高 calc(8px + env(safe-area-inset-top, 0px))',
  /padding:[^;]*calc\(8px \+ env\(safe-area-inset-top, 0px\)\)/.test(headRule))
check('H4 保留苹果风毛玻璃（backdrop-filter blur + saturate + -webkit- 前缀）',
  /backdrop-filter:\s*blur\(18px\)\s*saturate\(170%\)/.test(headRule) &&
  /-webkit-backdrop-filter:\s*blur\(18px\)\s*saturate\(170%\)/.test(headRule))
check('H5 浅色玻璃底半透', /background:\s*rgba\(248,\s*248,\s*248,\s*0\.82\)/.test(headRule))
check('H6 深色态玻璃底（html:not([data-theme=\'light\']) .sub-head）',
  style.includes("html:not([data-theme='light']) .sub-head { background: rgba(9, 9, 11, 0.8); }"))
check('H7 桌面断点取消吸顶玻璃（不钻到全局顶栏底下）',
  /@media\s*\(min-width:\s*769px\)[\s\S]*?\.sub-head,\s*\n\s*html:not\(\[data-theme='light'\]\) \.sub-head\s*\{[^}]*position:\s*static/.test(style))
check('H8 吸底主钮长文案不换行（white-space: nowrap）',
  /\.sub-sticky__cta\s*\{[^}]*white-space:\s*nowrap/.test(style))

/* ---------- 9. #8 文案契约 ---------- */
const guide = read('src/views/game/NewbieGuideView.vue')
check('N1 新人指南四档：国际 $1.2 / $3.6', guide.includes('Global 国际版 $1.2/月') && guide.includes('Global 家庭版 $3.6/月'))
check('N2 新人指南四档：移动 $1.8 / $5.4', guide.includes('移动直连版 $1.8/月') && guide.includes('移动家庭版 $5.4/月'))
check('N3 新人指南注明仅中国移动网络可用', guide.includes('仅中国移动网络可用'))
check('N4 新人指南注明电信/联通选国际线路', guide.includes('电信、联通用户请选国际线路'))
check('N5 新人指南不再写「在售套餐两档」', !guide.includes('在售套餐两档'))

const pricing = read('src/views/marketing/PricingView.vue')
const compare = read('src/components/ax/AxPlanCompare.vue')
check('PR1 官网定价页不再写「与站内完全一致」', !pricing.includes('与站内完全一致'))
check('PR2 官网定价页接 line_categories 线路分段', pricing.includes('res.line_categories') && pricing.includes('pricing-lines'))
check('PR3 官网定价页向对比表传 line-group 与 price-multiplier',
  pricing.includes(':line-group="selectedLine"') && pricing.includes(':price-multiplier="lineMultiplier"'))
check('PR4 官网定价页说明年付 11 个月计价', pricing.includes('年付按 11 个月月价计价'))
check('PR5 对比表按线路倍率算月价（monthly_price × multiplier）',
  /function monthlyOf\(plan: SubscriptionPlan\)[\s\S]*?return round2\(base \* multiplier\.value\)/.test(compare))
check('PR6 对比表年付 11 个月价', /function annualOf\(plan: SubscriptionPlan\)[\s\S]*?monthlyOf\(plan\) \* 11/.test(compare))
check('PR7 对比表套餐名走 planDisplayName（国内直连 → 移动直连版/移动家庭版）',
  compare.includes('planDisplayName(plan.name, lineLabel.value, plan.entitlements?.sub_account_limit)'))
check('PR8 对比表价格显示月价＋年付两行', compare.includes('{{ trimPrice(monthlyOf(plan)) }}') && compare.includes('{{ trimPrice(annualOf(plan)) }}'))

console.log(`\n全部 ${passed} 项通过`)
