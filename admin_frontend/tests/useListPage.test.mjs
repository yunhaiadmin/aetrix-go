// useListPage 单测（2026-12-26）：node 直接运行（无需前端测试框架，仓库惯例）。
// 运行：cd admin_frontend && node --experimental-strip-types --no-warnings tests/useListPage.test.mjs
import assert from 'node:assert'
import { useListPage } from '../src/composables/useListPage.ts'

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// 通用时间 flush：load 是 async 时也能等到调用落地
const tick = () => new Promise((r) => setTimeout(r, 0))

// ---------- 偏移式口径（DataTable @page-change） ----------
{
  const calls = []
  const list = useListPage({ pageSize: 50, load: () => { calls.push(list.offset.value) } })

  check('初始 page=1', list.page.value, 1)
  check('初始 total=0', list.total.value, 0)
  check('初始 offset=0', list.offset.value, 0)
  check('初始 pageCount=1', list.pageCount.value, 1)

  list.total.value = 120
  check('pageCount 按 pageSize 向上取整', list.pageCount.value, 3)

  list.onPageChange(2)
  check('翻页后 page=2', list.page.value, 2)
  check('翻页后 offset=(page-1)*pageSize', list.offset.value, 50)
  check('翻页调用 load 且此时 offset 已更新', calls, [50])

  list.onPageChange(3)
  check('再翻页 page=3', list.page.value, 3)
  check('再翻页 offset=100', list.offset.value, 100)
  check('每次翻页都调用 load', calls, [50, 100])

  list.loadFromStart()
  check('loadFromStart 回到 page=1', list.page.value, 1)
  check('loadFromStart 后 offset=0', list.offset.value, 0)
  check('loadFromStart 也调用 load', calls, [50, 100, 0])
}

// ---------- 页码式口径（el-pagination @current-change） ----------
{
  // 模拟页面：load 里用 page.value 换算 offset
  const offsets = []
  const list = useListPage({
    pageSize: 20,
    load: async () => { offsets.push((list.page.value - 1) * 20) },
  })
  list.onPageChange(3)
  await tick()
  check('页码式翻页传 page=3', list.page.value, 3)
  check('页码式 load 内换算 offset=40', offsets, [40])
  list.loadFromStart()
  await tick()
  check('页码式 loadFromStart 回第一页', list.page.value, 1)
  check('页码式 loadFromStart 后 offset=0', offsets, [40, 0])
}

// ---------- 非法页码防御 ----------
{
  const calls = []
  const list = useListPage({ pageSize: 10, load: () => { calls.push(list.page.value) } })
  list.onPageChange(0)
  check('页码 0 落到第 1 页', list.page.value, 1)
  list.onPageChange(-3)
  check('负页码落到第 1 页', list.page.value, 1)
  list.onPageChange(Number.NaN)
  check('NaN 落到第 1 页', list.page.value, 1)
  list.onPageChange(2.9)
  check('小数页码向下取整', list.page.value, 2)
  check('每次切换仍调用 load', calls, [1, 1, 1, 2])
}

// ---------- beforeLoad 钩子：翻页/回第一页前执行（MemberCodes 清勾选口径） ----------
{
  const events = []
  const list = useListPage({
    pageSize: 50,
    beforeLoad: () => { events.push('clear') },
    load: () => { events.push(`load@${list.page.value}`) },
  })
  list.onPageChange(4)
  list.loadFromStart()
  check('beforeLoad 在每次 load 之前', events, ['clear', 'load@4', 'clear', 'load@1'])
}

// ---------- 默认 pageSize=20 ----------
{
  const list = useListPage({ load: () => {} })
  list.onPageChange(2)
  check('默认 pageSize=20', list.offset.value, 20)
}

console.log(`\n${passed} passed`)
