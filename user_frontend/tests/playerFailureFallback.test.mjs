// 包B 守卫：WebPlayerView 终局失败回落与人话报错（2026-12-31 审计）。
// 覆盖：原生无首帧超时、play() 被拒不假 playing、原生超时/转码 alt/
// 软解（MSE-seek）中途终局回落下一管线或给第三方建议、字幕 missing
// 钩子接线、英文原文不上屏（软解失败小字）。
// 运行：cd user_frontend && node tests/playerFailureFallback.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const view = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
/** 取两个标记之间的源码片段（标记缺失即断言失败，不许静默跳过） */
function between(startMark, endMark) {
  const a = view.indexOf(startMark)
  assert.ok(a >= 0, `标记存在：${startMark}`)
  const b = view.indexOf(endMark, a + startMark.length)
  assert.ok(b > a, `标记存在：${endMark}`)
  return view.slice(a, b)
}

// --- 原生无首帧超时：metadata 到了不许撤 30 秒判死闸，判死看 readyState<3 ---
const onMeta = between('function onLoadedMetadata()', 'function onVideoWaiting()')
check('onLoadedMetadata 不清 probeTimer2（无首帧看门狗继续武装）', !onMeta.includes('clearTimeout(probeTimer2)'))
const openSource = between('async function openSource(', '/**\n * 选定版本后的统一入口')
check('原生 30 秒判死条件为 readyState < 3（只有 metadata 不算出首帧）', openSource.includes('v.readyState < 3'))
check('原生超时走 fallbackAfterNativeFailure 回落，不直接终局', openSource.includes('fallbackAfterNativeFailure(source,'))

// --- play() 被拒不假 playing ---
check('openSource 的 play() 被拒按 NotAllowedError 分流', openSource.includes('NotAllowedError'))
check('play() 被拒回 idle 并给人话提示（不留假 playing）', openSource.includes("phase.value = 'idle'") && openSource.includes('自动播放'))
const onCanPlay = between('function onCanPlay()', '/** 内容帧率')
check('onCanPlay 暂停态（play 被拒）不进 playing', onCanPlay.includes('v?.paused') && onCanPlay.includes("phase.value = 'idle'"))
const togglePlay = between('function togglePlay()', 'function onSeekInput')
check('togglePlay 的 play() 被拒有中文 toast，不静默', togglePlay.includes('自动播放') || togglePlay.includes('没能开始播放'))

// --- 原生终局回落：转码 alt 失败回原版软解，软解不接才终局卡/错误页 ---
const fallback = between('async function fallbackAfterNativeFailure(', 'async function retry()')
check('回落目标：alt 失败回原版（currentSource）', fallback.includes('failed.Id !== original.Id'))
check('回落先试强制软解（下一管线）', fallback.includes('startSoftDecode(target, verdict, at, { force: true })'))
check('软解已失败过不再重试（防回落死循环）', fallback.includes('softFailedFor.value !== target.Id'))
check('回落用尽才 failWithDiagnosis 终局', fallback.includes('failWithDiagnosis(target, why)'))
const onVideoError = between('async function onVideoError()', 'function toggleControlsVisibility()')
check('onVideoError 按实际打开的源归因（openedNativeSource，含转码 alt）', onVideoError.includes('openedNativeSource'))
check('onVideoError 终局走 fallbackAfterNativeFailure', onVideoError.includes('fallbackAfterNativeFailure('))
const failByContainer = between('function failByContainer(', 'async function fallbackAfterNativeFailure(')
check('终局错误页给第三方播放器建议', failByContainer.includes('第三方播放器'))

// --- 软解中途终局：MSE-seek 非风险容器回落原生，风险容器给第三方建议 ---
const mseSeek = between('async function startMseSeekRoute(', '/** 把 PlaybackInfo')
check('MSE-seek 中途失败非风险容器回落 playSource（原生）', mseSeek.includes('RISKY_CONTAINERS') && mseSeek.includes('playSource(source,'))
check('MSE-seek 中途失败终局文案带第三方建议', mseSeek.includes('第三方播放器'))

// --- 字幕 missing 钩子接线 ---
check('软解 onSubtitleMissing 钩子已接线并给中文 toast', view.includes('onSubtitleMissing:') && view.includes('字幕没能加载出来'))

// --- 英文原文不上屏：软解失败小字过 CJK 守卫 ---
check('softFailReason 只经 softFailText（CJK 守卫）赋值', !view.includes('softFailReason.value = humanizeSoftError'))
check('softFailText 无中文时回落中文兜底', view.includes('function softFailText(') && view.includes('解码器没能启动'))

console.log(`\nplayerFailureFallback: ${passed} passed`)
