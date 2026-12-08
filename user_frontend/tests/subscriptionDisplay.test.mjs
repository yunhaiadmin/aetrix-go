// 订阅页移动端展示回归（2026-12-08 移动端全量 pass 第一批 P3）：
// 价格去尾零、吸底栏人民币换算行、卡片规格行移动端文案。
// 运行：cd user_frontend && node tests/subscriptionDisplay.test.mjs
import assert from 'node:assert'

const { trimPrice, usdToCnyText, mobileSpecValue } = await import(
  '../src/utils/subscriptionDisplay.ts'
)

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// 1. 价格去尾零（友站 "USD 1.2" 写法，金额数据不动）
check('trim 1.2', trimPrice(1.2), '1.2')
check('trim 13.2', trimPrice(13.2), '13.2')
check('trim 3.6', trimPrice(3.6), '3.6')
check('trim 39.6', trimPrice(39.6), '39.6')
check('trim 整数 10', trimPrice(10), '10')
check('trim 1.20', trimPrice(1.2), '1.2')
check('trim null', trimPrice(null), '–')
check('trim NaN', trimPrice(Number.NaN), '–')

// 2. 人民币换算行：应付总价 × 生效汇率，取不到汇率整行不显示
check('cny 3.6 x 6.8', usdToCnyText(3.6, '6.8'), '约合 ¥24.48')
check('cny 1.2 x 6.68', usdToCnyText(1.2, '6.68'), '约合 ¥8.02')
check('cny 无汇率', usdToCnyText(3.6, null), '')
check('cny 非法汇率', usdToCnyText(3.6, 'abc'), '')
check('cny 零汇率', usdToCnyText(3.6, '0'), '')
check('cny 负汇率', usdToCnyText(3.6, '-1'), '')
check('cny 无金额', usdToCnyText(null, '6.8'), '')

// 3. 卡片规格行移动端文案（桌面端对照表不动）
check(
  '流量 家庭版补共享',
  mobileSpecValue('流量', '1.5 TB/月', 2),
  '1.5 TB/月 共享',
)
check(
  '流量 国际版不补',
  mobileSpecValue('流量', '500 GB/月', 0),
  '500 GB/月',
)
check('流量 缺失不补', mobileSpecValue('流量', '—', 2), '—')
check('子账号 无改—', mobileSpecValue('子账号', '无', 0), '—')
check('子账号 2个不动', mobileSpecValue('子账号', '2 个', 2), '2 个')
check('下载不动', mobileSpecValue('下载', '支持', 2), '支持')

console.log(`\n${passed} passed`)
