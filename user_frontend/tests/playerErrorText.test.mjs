// 播放器错误文案回归测试（2026-12-11 真机事故：axios 原始
// "Network Error" 盖掉正确诊断）：
// 运行：cd user_frontend && node tests/playerErrorText.test.mjs
import assert from 'node:assert'

const { playerErrorText } = await import('../src/utils/playerErrorText.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const fallback = '播放没能开始，请稍后再试。'

check('axios Network Error 无 response：返回 fallback', playerErrorText(new Error('Network Error'), fallback), fallback)
check(
  'axios Network Error：不透传原始英文',
  playerErrorText(new Error('Network Error'), fallback).includes('Network Error'),
  false,
)
check('timeout 无 response：返回 fallback', playerErrorText(new Error('timeout of 10000ms exceeded'), fallback), fallback)
check('ECONNABORTED 无 response：返回 fallback', playerErrorText(new Error('ECONNABORTED'), fallback), fallback)
check('ERR_NETWORK 无 response：返回 fallback', playerErrorText(new Error('ERR_NETWORK'), fallback), fallback)
check(
  '有 response 的 Network Error：仍按原逻辑透传 message',
  playerErrorText({ response: { status: 500, data: {} }, message: 'Network Error' }, fallback),
  'Network Error',
)
check(
  '403：播放门禁文案为订阅口径（绑盘已下线、公共池已删，不许再提）',
  playerErrorText({ response: { status: 403, data: {} }, message: 'Forbidden' }, fallback),
  '还没过播放门禁：需要有效的会员订阅才能播放，请先开通会员。',
)
check(
  '403：文案不含已下线的绑盘/公共池说法',
  /绑定|网盘|公共池/.test(
    playerErrorText({ response: { status: 403, data: {} }, message: 'Forbidden' }, fallback),
  ),
  false,
)
check(
  '409：保持准备中文案',
  playerErrorText({ response: { status: 409, data: {} }, message: 'Conflict' }, fallback),
  '这部片正在准备中（转存/搬运），过一会儿再点播放。',
)
check(
  'TRAFFIC_EXHAUSTED：保持后端人话 message',
  playerErrorText(
    {
      response: {
        status: 403,
        data: { detail: { error_code: 'TRAFFIC_EXHAUSTED', message: '本月流量已用完。' } },
      },
      message: 'Forbidden',
    },
    fallback,
  ),
  '本月流量已用完。',
)
check(
  '结构化 detail.message：保持优先透出',
  playerErrorText(
    { response: { status: 500, data: { detail: { message: '源暂时不可用。' } } }, message: 'x' },
    fallback,
  ),
  '源暂时不可用。',
)
check('普通 Error：仍返回其 message', playerErrorText(new Error('boom'), fallback), 'boom')
check('无 message：返回 fallback', playerErrorText({}, fallback), fallback)

console.log(`\nplayerErrorText: ${passed} passed`)
