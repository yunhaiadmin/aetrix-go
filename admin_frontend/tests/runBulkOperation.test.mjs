// 批量钱相关操作共用执行器回归测试（2026-12-29）：
// 订单批量补单 / 批量退款（Orders.vue）、会员卡码批量停用（MemberCodes.vue）、
// 用户批量启停（Users.vue）都走 runBulkOperation / bulkSummaryText。
// node 直接运行（无需前端测试框架，仓库惯例）。
// 运行：cd admin_frontend && node --experimental-strip-types --no-warnings tests/runBulkOperation.test.mjs
import assert from 'node:assert'
import { BULK_LIMIT, bulkSummaryText, runBulkOperation } from '../src/utils/runBulkOperation.ts'

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms))

// ---------- 全部成功：并发默认 2、每项只执行一次、进度按完成数递增 ----------
{
  let inFlight = 0
  let maxInFlight = 0
  const calls = []
  const progress = []
  const keys = Array.from({ length: 7 }, (_, i) => `order-${i}`)
  const summary = await runBulkOperation(
    keys,
    async (key) => {
      inFlight += 1
      maxInFlight = Math.max(maxInFlight, inFlight)
      calls.push(key)
      await tick()
      inFlight -= 1
    },
    { onProgress: (done, total) => progress.push([done, total]) },
  )

  check('全部成功 summary 口径', summary, { total: 7, succeeded: 7, failed: 0, failedKeys: [] })
  check('默认并发恰好跑满 2 个 worker', maxInFlight, 2)
  check('每项只调用一次', calls.length, 7)
  check('进度回调 done 1..7 / total 恒 7', progress, [
    [1, 7], [2, 7], [3, 7], [4, 7], [5, 7], [6, 7], [7, 7],
  ])
}

// ---------- concurrency 参数生效 ----------
{
  let inFlight = 0
  let maxInFlight = 0
  const summary = await runBulkOperation(
    [1, 2, 3, 4, 5, 6, 7, 8],
    async () => {
      inFlight += 1
      maxInFlight = Math.max(maxInFlight, inFlight)
      await tick()
      inFlight -= 1
    },
    { concurrency: 4 },
  )
  check('concurrency=4 同时最多 4 个', maxInFlight, 4)
  check('concurrency=4 全成功', summary, { total: 8, succeeded: 8, failed: 0, failedKeys: [] })
}

// ---------- 单项失败：不重试、不中断后续、failedKeys 保持输入顺序 ----------
{
  const attempts = new Map()
  const keys = ['ord-a', 'ord-b', 'ord-c', 'ord-d', 'ord-e']
  const summary = await runBulkOperation(keys, async (key) => {
    attempts.set(key, (attempts.get(key) || 0) + 1)
    if (key === 'ord-b' || key === 'ord-d') throw new Error(`退款失败：${key}`)
  })

  check('部分失败汇总（失败键按输入顺序）', summary, {
    total: 5, succeeded: 3, failed: 2, failedKeys: ['ord-b', 'ord-d'],
  })
  check('失败项一次也不重试', [...attempts.values()], [1, 1, 1, 1, 1])
  check('每一项都只调用一次', [...attempts.keys()], keys)
}

// ---------- 全部失败 ----------
{
  const summary = await runBulkOperation(['x', 'y', 'z'], async () => {
    throw new Error('余额不足，请先充值或选择其他支付方式')
  })
  check('全部失败汇总', summary, { total: 3, succeeded: 0, failed: 3, failedKeys: ['x', 'y', 'z'] })
}

// ---------- 非 Error 抛值也计为失败（不吞异常、不让整批中断） ----------
{
  let after = false
  const summary = await runBulkOperation(['x', 'y'], async (key) => {
    if (key === 'x') throw 'boom'
    after = true
  })
  check('抛字符串也继续跑完其余项', after, true)
  check('抛字符串汇总', summary, { total: 2, succeeded: 1, failed: 1, failedKeys: ['x'] })
}

// ---------- 空输入 ----------
{
  const summary = await runBulkOperation([], async () => {
    assert.fail('空输入不应调用执行函数')
  })
  check('空输入直接返回零汇总', summary, { total: 0, succeeded: 0, failed: 0, failedKeys: [] })
}

// ---------- 非法并发参数：抛 RangeError，不许悄悄按 1 或 Infinity 跑 ----------
for (const bad of [0, -1, 1.5, Number.NaN, Number.POSITIVE_INFINITY]) {
  await assert.rejects(
    () => runBulkOperation([1], async () => {}, { concurrency: bad }),
    (e) => e instanceof RangeError && e.message.includes('concurrency'),
    `concurrency=${bad} 应抛 RangeError`,
  )
  passed += 1
  console.log(`PASS concurrency=${bad} 抛 RangeError`)
}

// ---------- 建议上限常量（Orders / MemberCodes 超过此值会先拦下提示拆分） ----------
check('BULK_LIMIT 保持 100', BULK_LIMIT, 100)

// ---------- 汇总文案（Orders 的「补单」「退款」、MemberCodes 的「停用」） ----------
check('total=0 文案', bulkSummaryText({ total: 0, succeeded: 0, failed: 0 }, '退款'), '没有可退款的项')
check('全部成功文案', bulkSummaryText({ total: 3, succeeded: 3, failed: 0 }, '退款'), '已退款 3 项')
check('全部失败文案', bulkSummaryText({ total: 2, succeeded: 0, failed: 2 }, '补单'), '2 项补单失败，请稍后重试')
check('部分成功文案', bulkSummaryText({ total: 5, succeeded: 3, failed: 2 }, '补单'), '已补单 3 项，2 项未完成')
check('批量停用文案', bulkSummaryText({ total: 1, succeeded: 1, failed: 0 }, '停用'), '已停用 1 项')

console.log(`\n${passed} passed`)
