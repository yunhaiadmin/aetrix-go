// 管理端 ElMessage 异步加载回归（2026-12-28 审查）：
// request.ts 的 onError 此前 `await loadElMessage()` 无 catch——发版后旧
// 标签页里 ElMessage chunk 404 时，onError 抛的是 chunk 加载错误，
// 原业务错误（文案 + response/status）被掩盖；且 rejected promise 被
// messageLoader 永久缓存，之后每次错误提示都重复失败直到整页刷新。
// 口径：提示加载失败绝不掩盖原错误；失败后下次重试重新加载。
// 运行：cd admin_frontend && node --experimental-strip-types tests/elMessage.test.mjs
import assert from 'node:assert'

const { createElMessageLoader, showElMessageError } = await import('../src/utils/elMessage.ts')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// 1) chunk 加载失败：showElMessageError 不抛（原错误由调用方照常抛出）
{
  let attempts = 0
  const load = createElMessageLoader(async () => {
    attempts += 1
    throw new Error('Failed to fetch dynamically imported module')
  })
  await showElMessageError(load, '保存失败：名称重复')
  check('chunk 404 时提示失败不抛错、不掩盖原错误', attempts === 1)
}

// 2) 失败不缓存：下一次错误提示重新尝试加载，成功后正常弹出
{
  let attempts = 0
  const shown = []
  const load = createElMessageLoader(async () => {
    attempts += 1
    if (attempts === 1) throw new Error('chunk 404')
    return { ElMessage: { error: (msg) => shown.push(msg) } }
  })
  await showElMessageError(load, '第一次')
  await showElMessageError(load, '第二次')
  check('加载失败后重试重新加载并弹出', attempts === 2 && shown.length === 1 && shown[0] === '第二次')
}

// 3) 成功后缓存：多次提示只加载一次
{
  let attempts = 0
  const shown = []
  const load = createElMessageLoader(async () => {
    attempts += 1
    return { ElMessage: { error: (msg) => shown.push(msg) } }
  })
  await showElMessageError(load, '甲')
  await showElMessageError(load, '乙')
  check('成功后模块缓存常驻、只加载一次', attempts === 1 && shown.join(',') === '甲,乙')
}

// 4) 并发提示共享同一次加载
{
  let attempts = 0
  const shown = []
  const load = createElMessageLoader(async () => {
    attempts += 1
    await new Promise((r) => setTimeout(r, 10))
    return { ElMessage: { error: (msg) => shown.push(msg) } }
  })
  await Promise.all([showElMessageError(load, '一'), showElMessageError(load, '二')])
  check('并发提示单飞加载', attempts === 1 && shown.length === 2)
}

console.log(`ALL ${passed} PASSED`)
