// 断点续播 seek 失败保底链回归（2026-12-12《夜班工作》真机事故）：
// 软解冷启动 seek 到 36.52s 时钟零推进，看门狗重试 1 次判死甩回
// 错误页。保底链：延迟 seek 重建 → 从头播放 → 才许上错误页。
// 运行：cd user_frontend && node tests/seekRecovery.test.mjs
import assert from 'node:assert'

const { nextSeekRecovery, shouldIssueResumeSeek } = await import(
  '../src/utils/seekRecovery.ts'
)

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// 第一次 seek 判死：重建实例、等时钟真走起来再 seek（不判死）
check('first failure -> delayed-seek rebuild', nextSeekRecovery('none', 36.52), {
  stage: 'delayed-seek',
  atSeconds: 36.52,
  notice: '',
})
// 延迟 seek 再判死：从头播放保底，带人话提示（不判死）
check('second failure -> from-start', nextSeekRecovery('delayed-seek', 36.52), {
  stage: 'from-start',
  atSeconds: 0,
  notice: '断点没能恢复，已从头播放',
})
// 从头播放后用户拖动再判死：保底用尽，才上错误页
check('from-start failure -> error', nextSeekRecovery('from-start', 120), {
  stage: 'error',
  atSeconds: 120,
  notice: '',
})
// 目标为 0 的 seek 判死没有保底意义：直接错误页
check('zero target -> error', nextSeekRecovery('none', 0), {
  stage: 'error',
  atSeconds: 0,
  notice: '',
})

// 延迟 seek 下发时机：时钟没走起来不许下发（冷启动竞态），
// 走满 1 秒才下发；等待超 8 秒兜底下发，不无限等。
check('clock at 0 -> hold', shouldIssueResumeSeek(0, 0), false)
check('clock 0.5s -> hold', shouldIssueResumeSeek(0.5, 2000), false)
check('clock 1s -> issue', shouldIssueResumeSeek(1, 2000), true)
check('waited 8s -> issue anyway', shouldIssueResumeSeek(0, 8000), true)

console.log(`\n${passed} passed`)
