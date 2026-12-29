// 线 C 回归（2026-12-30）：到期前最后 24h 全站误判 #3 + 多条订阅排序 #14 +
// 概览 KeepAlive 刷新 #6 + 全站展示名 #7 + 流量弹窗余额 #12。
// 纯函数口径在 expiredSubscription.test.mjs / eventsPromo.test.mjs 真执行；
// 本文件守住各视图/接口的接线契约（源码契约，照仓库既有惯例）。
// 运行：cd user_frontend && node --experimental-strip-types tests/subscriptionLast24h.test.mjs
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (rel) => readFileSync(join(ROOT, rel), 'utf8')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function checkEq(name, actual, expected) {
  assert.strictEqual(actual, expected, `${name}（实际 ${JSON.stringify(actual)}）`)
  passed += 1
  console.log(`PASS ${name}`)
}

const apiIdx = read('src/api/index.ts')
const store = read('src/stores/subscription.ts')
const appHeader = read('src/components/AppHeader.vue')
const detailTopPill = read('src/components/panel/DetailTopPill.vue')
const teamView = read('src/views/game/TeamView.vue')
const accountMenu = read('src/views/game/AccountMenuView.vue')
const personalCenter = read('src/views/game/PersonalCenterView.vue')
const statusAlertBar = read('src/components/profile/StatusAlertBar.vue')

/* ---------------- #3 api/index.ts isExpiringSoon ---------------- */
check(
  'isExpiringSoon 下界覆盖 days_left >= 0（最后 24h 仍提示即将到期）',
  /export function isExpiringSoon\([\s\S]*?daysLeft >= 0 && daysLeft <= EXPIRY_WARN_DAYS/.test(apiIdx),
)
check(
  'isExpiringSoon 不再要求 days_left > 0',
  !/isExpiringSoon[\s\S]{0,400}?days_left > 0/.test(apiIdx),
)

/* ---------------- #3/#14 生效判定：全站走 getMine 的 5 处 ---------------- */
const coldActive = /status === 'active' && (?:s|sub|x)\.days_left > 0/
check('stores/subscription.ts activeSub 走 pickActiveSubscription', store.includes('pickActiveSubscription(subscriptions.value)'))
check('stores/subscription.ts 不再用 days_left > 0 判生效', !coldActive.test(store))
check('AppHeader 订阅拉取走 pickActiveSubscription', appHeader.includes('pickActiveSubscription(subs)'))
check('AppHeader 不再用 days_left > 0 判生效', !/status === 'active' && s\.days_left > 0/.test(appHeader))
check('DetailTopPill 订阅拉取走 pickActiveSubscription', detailTopPill.includes('pickActiveSubscription(subs)'))
check('DetailTopPill 不再用 days_left > 0 判生效', !/status === 'active' && s\.days_left > 0/.test(detailTopPill))
check('TeamView 生效否走 isActiveSubscription', teamView.includes('isActiveSubscription(s)'))
check('TeamView 不再用 days_left > 0 判生效', !/s\.status === 'active' && s\.days_left > 0/.test(teamView))

/* ---------------- #3 文案：不写「还有 0 天 / 剩 0 天」 ---------------- */
check('StatusAlertBar 最后 24h 文案「不足 1 天到期」', statusAlertBar.includes('会员不足 1 天到期'))
check('StatusAlertBar 不再写「会员还有 X 天到期」0 天版', !statusAlertBar.includes('`会员还有 ${sub.days_left} 天到期`'))
check('StatusAlertBar 正天数才说「会员还有 N 天到期」', /daysLeft > 0 \? `会员还有 \$\{daysLeft\} 天到期`/.test(statusAlertBar))
check('AppHeader 徽章 0 天显示「不足 1 天」', appHeader.includes("不足 1 天") && appHeader.includes('subDaysText.value'))
check('DetailTopPill 0 天显示「不足 1 天」', detailTopPill.includes("'不足 1 天'"))

/* ---------------- #6 概览 KeepAlive onActivated ---------------- */
check('PersonalCenterView 引入 onActivated', /import \{[^}]*onActivated[^}]*\} from 'vue'/.test(personalCenter))
check('PersonalCenterView 注册 onActivated', personalCenter.includes('onActivated(() => {'))
check('PersonalCenterView 短 TTL 防抖（4 秒）', /ACTIVATE_REFRESH_TTL_MS = 4000/.test(personalCenter))
{
  const idx = personalCenter.indexOf('onActivated(() => {')
  const block = idx >= 0 ? personalCenter.slice(idx, idx + 600) : ''
  for (const fn of ['loadTraffic()', 'loadDevices()', 'loadWallet()', 'loadSubAccounts()', 'loadInviteRebate()', 'loadRecentWatch()']) {
    check(`onActivated 静默重拉 ${fn}`, block.includes(fn))
  }
}

/* ---------------- #7 全站展示名接通 planDisplayName ---------------- */
check('PersonalCenterView 引入 planDisplayName', personalCenter.includes("import { planDisplayName } from '@/utils/subscriptionDisplay'"))
check(
  'PersonalCenterView memberPlanName 走 planDisplayName',
  /const memberPlanName = computed\(\(\) => \{[\s\S]{0,700}?planDisplayName\(activeSub\.value\.plan_name, activeSub\.value\.line_category, undefined\)/.test(personalCenter),
)
check(
  'PersonalCenterView 已到期档名也走 planDisplayName',
  personalCenter.includes('planDisplayName(expiredSub.value.plan_name, expiredSub.value.line_category, undefined)'),
)
check('AccountMenuView 引入 planDisplayName', accountMenu.includes("import { planDisplayName } from '@/utils/subscriptionDisplay'"))
check(
  'AccountMenuView statusLine 走 planDisplayName',
  /const statusLine = computed\(\(\) => \{[\s\S]{0,300}?planDisplayName\(s\.plan_name, s\.line_category, undefined\)/.test(accountMenu),
)
check(
  'AccountMenuView 订阅服务行 value 走 planDisplayName',
  /key: 'subscribe',[\s\S]{0,250}?planDisplayName\(activeSub\.value\.plan_name, activeSub\.value\.line_category, undefined\)/.test(accountMenu),
)
check('TeamView 引入 planDisplayName', teamView.includes("import { planDisplayName } from '@/utils/subscriptionDisplay'"))
check(
  'TeamView family.planName/subLine 走 planDisplayName',
  /const displayName = planDisplayName\(\s*sub\.plan_name,\s*sub\.line_category,\s*matchedPlan\?\.entitlements\?\.sub_account_limit,?\s*\)/.test(teamView),
)
check('TeamView family.planName 用展示名', teamView.includes('planName: displayName,'))
check('TeamView family.subLine 用展示名', teamView.includes('subLine: familySubLine(displayName,'))
check('TeamView 不再把「Global 家庭版」拆拼成「家庭版 · Global」', !teamView.includes("rest.join(' ')") && !teamView.includes('const [line, ...rest]'))
check('DetailTopPill 引入 planDisplayName', detailTopPill.includes("import { planDisplayName } from '@/utils/subscriptionDisplay'"))
check(
  'DetailTopPill 用户菜单副行走 planDisplayName',
  detailTopPill.includes('planDisplayName(active.plan_name, active.line_category, undefined)'),
)
check('StatusAlertBar 套餐名也走 planDisplayName', statusAlertBar.includes('planDisplayName(sub.plan_name, sub.line_category, undefined)'))

/* ---------------- #12 流量弹窗成交后余额刷新 ---------------- */
{
  const idx = personalCenter.indexOf('function onTrafficExchanged')
  const block = idx >= 0 ? personalCenter.slice(idx, idx + 600) : ''
  check('onTrafficExchanged 不再用 summary 覆盖旧概览假装最新', !block.includes('...traffic.value, ...summary'))
  check('onTrafficExchanged 静默重拉 getTraffic（loadTraffic）', block.includes('void loadTraffic()'))
  check('onTrafficExchanged 同步刷新钱包余额', block.includes('void loadWallet()'))
  check('onTrafficExchanged 时间换流量后刷新订阅到期', block.includes('void subStore.refresh()'))
}

console.log(`\n${passed} passed`)
