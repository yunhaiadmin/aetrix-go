// 管理端错误 → 人话映射回归测试（2026-12-29）：
// 订单退款 / 补单、优惠券创建 / 保存、会员卡码生成这些钱相关写操作失败时，
// 页面统一走 toAdminError(e, fallback) 展示。余额不足、支付结果未知这类
// 机器码必须翻译成可执行的人话（引导管理员勾选「允许余额为负」或去查订单状态），
// 纯英文技术信息不许直接上屏。
// node 直接运行（无需前端测试框架，仓库惯例）。
// 运行：cd admin_frontend && node --experimental-strip-types --no-warnings tests/errorMessage.test.mjs
import assert from 'node:assert'
import { toAdminError } from '../src/utils/errorMessage.ts'

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const resp = (status, detail) => ({ response: { status, data: detail === undefined ? {} : { detail } } })

// ---------- 钱相关机器码：全部映射为统一人话 ----------
check('BALANCE_INSUFFICIENT 透出余额不足', toAdminError(resp(400, 'BALANCE_INSUFFICIENT'), '退款失败'), '余额不足，请先充值或选择其他支付方式')
check('INSUFFICIENT_BALANCE 同文案', toAdminError(resp(400, 'INSUFFICIENT_BALANCE'), '退款失败'), '余额不足，请先充值或选择其他支付方式')
check('PAY_FAILED 提示查订单', toAdminError(resp(400, 'PAY_FAILED'), '补单失败'), '这次支付未成功，请查看订单状态后再试')
check('PAYMENT_FAILED 同文案', toAdminError(resp(500, 'PAYMENT_FAILED'), '补单失败'), '这次支付未成功，请查看订单状态后再试')
check('PAY_UNKNOWN 提示先查订单状态', toAdminError(resp(409, 'PAY_UNKNOWN'), '补单失败'), '暂时无法确认支付结果，请先查看订单状态')
check('PAYMENT_UNKNOWN 同文案', toAdminError(resp(409, 'PAYMENT_UNKNOWN'), '补单失败'), '暂时无法确认支付结果，请先查看订单状态')
check('PAYMENT_PENDING 同文案', toAdminError(resp(409, 'PAYMENT_PENDING'), '补单失败'), '暂时无法确认支付结果，请先查看订单状态')
check('未登记的机器码走调用方 fallback', toAdminError(resp(400, 'SOME_NEW_ERROR_CODE'), '退款失败'), '退款失败')
check('小写英文机器码不透传', toAdminError(resp(400, 'insufficient_balance'), '退款失败'), '退款失败')

// ---------- detail 优先级高于 HTTP 状态码 ----------
check('401 + 中文业务 detail 透传', toAdminError(resp(401, 'RC 密码错误'), '验证失败'), 'RC 密码错误')
check('400 + PAY_FAILED 机器码仍走映射', toAdminError(resp(400, 'PAYMENT_FAILED'), '补单失败'), '这次支付未成功，请查看订单状态后再试')
check('中文 detail 原样透传', toAdminError(resp(400, '该订单已退款，不能重复退款'), '退款失败'), '该订单已退款，不能重复退款')
check('纯英文 detail 不透传', toAdminError(resp(400, 'Internal Server Error'), '退款失败'), '退款失败')
check('空 detail 落回状态码兜底', toAdminError(resp(401, '   '), '保存失败'), '登录已过期，请重新登录后继续')

// ---------- FastAPI 422 数组 detail ----------
check('422 数组取首条中文 msg', toAdminError(resp(422, [{ msg: '退款金额不能为负' }]), '退款失败'), '退款金额不能为负')
check('422 数组纯英文 msg 走校验文案', toAdminError(resp(422, [{ msg: 'field required' }]), '退款失败'), '提交的内容有误，请检查后重试')
check('422 数组 message 字段', toAdminError(resp(422, [{ message: '请填写退款原因' }]), '退款失败'), '请填写退款原因')
check('422 空数组走状态码兜底', toAdminError(resp(422, []), '退款失败'), '提交的内容有误，请检查后重试')

// ---------- 对象型 detail ----------
check('对象 code 机器码走映射', toAdminError(resp(400, { code: 'PAY_FAILED' }), '补单失败'), '这次支付未成功，请查看订单状态后再试')
check('对象 code 未登记机器码走 fallback', toAdminError(resp(400, { code: 'ORDER_LOCKED' }), '补单失败'), '补单失败')
check('对象 code 小写英文不透传', toAdminError(resp(400, { code: 'user_not_found' }), '保存失败'), '保存失败')
check('对象 message 中文透传', toAdminError(resp(400, { message: '邀请人余额不足，返利撤回失败' }), '退款失败'), '邀请人余额不足，返利撤回失败')
check('对象 message 纯英文走 fallback', toAdminError(resp(400, { message: 'bad request' }), '退款失败'), '退款失败')

// ---------- HTTP 状态码兜底 ----------
check('401 状态码', toAdminError(resp(401), '保存失败'), '登录已过期，请重新登录后继续')
check('403 状态码', toAdminError(resp(403), '保存失败'), '当前账号没有执行此操作的权限')
check('429 状态码', toAdminError(resp(429), '保存失败'), '请求有些频繁，请稍后再试')
check('422 状态码', toAdminError(resp(422), '保存失败'), '提交的内容有误，请检查后重试')
check('500 状态码', toAdminError(resp(500), '保存失败'), '服务器开小差了，请稍后重试')
check('400 无 detail 用调用方 fallback', toAdminError(resp(400), '保存失败'), '保存失败')
check('503 无 detail 用调用方 fallback', toAdminError(resp(503), '保存失败'), '保存失败')

// ---------- 无响应（断网 / 超时） ----------
check('ERR_NETWORK', toAdminError({ code: 'ERR_NETWORK' }, '退款失败'), '网络暂时连不上，请检查连接后重试')
check('ECONNABORTED', toAdminError({ code: 'ECONNABORTED' }, '退款失败'), '网络暂时连不上，请检查连接后重试')
check('ETIMEDOUT', toAdminError({ code: 'ETIMEDOUT' }, '退款失败'), '网络暂时连不上，请检查连接后重试')
check('Error(Network Error)', toAdminError(new Error('Network Error'), '退款失败'), '网络暂时连不上，请检查连接后重试')
check('Error(请求超时)', toAdminError(new Error('请求超时'), '退款失败'), '网络暂时连不上，请检查连接后重试')

// ---------- 非 axios Error 的 message 场景映射 ----------
check('Request failed with status code 500', toAdminError(new Error('Request failed with status code 500'), '退款失败'), '服务器开小差了，请稍后重试')
check('Request failed with status code 429', toAdminError(new Error('Request failed with status code 429'), '退款失败'), '请求有些频繁，请稍后再试')
check('Request failed with status code 403', toAdminError(new Error('Request failed with status code 403'), '退款失败'), '当前账号没有执行此操作的权限')
check('Request failed with status code 400 走 fallback', toAdminError(new Error('Request failed with status code 400'), '退款失败'), '退款失败')
check('panel api error 走服务器文案', toAdminError(new Error('panel api error'), '退款失败'), '服务器开小差了，请稍后重试')
check('中文 Error message 透传', toAdminError(new Error('后端开小差了，稍后再试'), '退款失败'), '后端开小差了，稍后再试')
check('纯英文 Error message 不透传', toAdminError(new Error('boom'), '退款失败'), '退款失败')
check('机器码风格 Error message 走 fallback', toAdminError(new Error('SOME_ERROR'), '退款失败'), '退款失败')

// ---------- 兜底 ----------
check('null 用默认兜底', toAdminError(null), '请求失败，请稍后重试')
check('undefined 用自定义兜底', toAdminError(undefined, '创建失败'), '创建失败')
check('普通对象用自定义兜底', toAdminError({ foo: 1 }, '保存失败'), '保存失败')

console.log(`\n${passed} passed`)
