// 追剧订阅（series-follows）未启用静默回归（包 C）：
//   - 后端开关关（SERIES_FOLLOW_ENABLED 未设）时 GET /api/user/series-follows 回 404「追剧订阅未启用」；
//   - economy.ts seriesFollowApi.list 遇 404 不抛错，静默返回 { follows: [], enabled: false }；
//   - 其它错误（500/网络）照旧抛出；成功响应原样返回；
//   - 两个调用方按 enabled === false 隐藏入口（不能因为静默变成「启用但无订阅」）。
// 运行：cd user_frontend && node --experimental-strip-types tests/seriesFollows404.test.mjs
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

register('./economyStub.hooks.mjs', import.meta.url)
const { seriesFollowApi } = await import('../src/api/economy.ts')
const { fakeApi } = await import('./stubs/fakeEconomyApi.mjs')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, `${name}: ${JSON.stringify(actual)} !== ${JSON.stringify(expected)}`)
  passed += 1
  console.log(`PASS ${name}`)
}

const httpError = (status) => Object.assign(new Error(`Request failed with status code ${status}`), {
  response: { status, data: { detail: '追剧订阅未启用' } },
})

// 1) 404（未启用）→ 静默空状态 + enabled:false，不抛错
fakeApi.handler = async () => { throw httpError(404) }
const disabled = await seriesFollowApi.list()
check('404 → 静默返回空状态', disabled.follows, [])
check('404 → 标记 enabled:false', disabled.enabled, false)

// 2) 非 404 错误照旧抛出（500 不能被吞）
fakeApi.handler = async () => { throw httpError(500) }
let thrown = null
try {
  await seriesFollowApi.list()
} catch (e) {
  thrown = e
}
check('500 仍抛出', thrown !== null && thrown.response.status, 500)

// 3) 正常响应原样透传（不带 enabled 字段 → 视为启用）
const data = { follows: [{ follow_id: 1, series_item_id: 2, series_name: 'X', status: 'active', episodes: [] }] }
fakeApi.handler = async () => data
check('200 原样返回', await seriesFollowApi.list(), data)
check('200 不带 enabled 字段', (await seriesFollowApi.list()).enabled, undefined)

// 4) 调用方源码契约：enabled === false 时隐藏入口
const detail = readFileSync(new URL('../src/views/panel/MediaDetailView.vue', import.meta.url), 'utf8')
check('MediaDetailView 未启用时整钮不显示', /if \(res\.enabled === false\) return/.test(detail), true)
const panel = readFileSync(new URL('../src/components/profile/SeriesFollowsPanel.vue', import.meta.url), 'utf8')
check('SeriesFollowsPanel 未启用时不显示整块', /followLoaded\.value = res\.enabled !== false/.test(panel), true)

console.log(`\nseriesFollows404: ${passed} passed`)
