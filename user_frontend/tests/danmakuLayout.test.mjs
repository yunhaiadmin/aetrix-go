// 弹幕排版（2026-12-14 弹幕防糊脸）回归测试：
// 运行：cd user_frontend && node tests/danmakuLayout.test.mjs
// 被测是 utils/danmakuLayout.ts 的纯计算，不触 DOM。
import assert from 'node:assert'

const {
  danmakuMetrics,
  estimateTextWidthPx,
  laneHeadwaySeconds,
  pickLane,
  DM_AREA_FRACTIONS,
  DM_BOTTOM_SAFE,
} = await import('../src/utils/danmakuLayout.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function ok(name, cond, detail) {
  assert.ok(cond, `${name}${detail ? ' · ' + JSON.stringify(detail) : ''}`)
  passed += 1
  console.log(`PASS ${name}`)
}

// --- 矮画面（手机横屏 390、竖屏 letterbox 219）：字号压到 13–15px ---
for (const h of [219, 300, 390, 449]) {
  const m = danmakuMetrics(h, 'half', 'medium', 10)
  ok(`舞台高 ${h} 半屏中号字号 ${m.fontPx}px 在 13–15`, m.fontPx >= 13 && m.fontPx <= 15, m)
}
ok('矮画面大号也不超过 18px', danmakuMetrics(390, 'half', 'large', 10).fontPx <= 18)
ok('矮画面小号也不小于 13px', danmakuMetrics(219, 'half', 'small', 10).fontPx >= 13)

// --- 高画面（桌面 810）：按 5% 放大，封顶 28 ---
check('桌面 810 中号 = 10%？不，5% → 28 封顶', danmakuMetrics(810, 'half', 'medium', 60).fontPx, 28)
check('760 高台 5% = 28 封顶', danmakuMetrics(560, 'half', 'medium', 60).fontPx, 28)
check('480 高台 5% = 24', danmakuMetrics(480, 'half', 'medium', 10).fontPx, 24)

// --- 行高与轨道数：行高 ≥ 20、轨道 2–14、随高度收敛 ---
ok('行高至少 20px', danmakuMetrics(219, 'half', 'medium', 10).laneH >= 20)
ok('390 高台横屏 4 条左右轨道', danmakuMetrics(390, 'half', 'medium', 55).lanes >= 3 && danmakuMetrics(390, 'half', 'medium', 55).lanes <= 6)
ok('桌面轨道数封顶 14', danmakuMetrics(810, 'full', 'small', 60).lanes <= 14)
ok('极矮舞台也至少 2 条轨道', danmakuMetrics(120, 'third', 'medium', 60).lanes >= 2)

// --- 半屏只占上方 42%（不糊脸），全屏仍留底部字幕带 ---
check('半屏比例 0.42', DM_AREA_FRACTIONS.half, 0.42)
check('底部字幕带 24%', DM_BOTTOM_SAFE, 0.24)
ok('半屏区域高度 = 42%', Math.abs(danmakuMetrics(400, 'half', 'medium', 0).areaPx - 168) <= 1)
ok('全屏区域不含底部字幕带', danmakuMetrics(400, 'full', 'medium', 0).areaPx <= 400 * 0.76 + 1)
ok('顶部 1/3 比半屏更小', danmakuMetrics(810, 'third', 'medium', 10).areaPx < danmakuMetrics(810, 'half', 'medium', 10).areaPx)

// --- 文本宽度估算：中文 1em、拉丁 0.55em ---
check('四个汉字 = 4em', estimateTextWidthPx('开放世界', 20), 80)
ok('等长拉丁更窄', estimateTextWidthPx('open world', 20) < estimateTextWidthPx('开放世界啊啊', 20))
check('空串至少一个字宽', estimateTextWidthPx('', 16), 16)

// --- 同轨头距：速度越快头距越短，文本越长头距越长 ---
const slow = laneHeadwaySeconds(200, 800, 13)
const fast = laneHeadwaySeconds(200, 800, 7.5)
ok('慢速档头距更长', slow > fast, { slow, fast })
ok('长文本头距更长', laneHeadwaySeconds(400, 800, 10) > laneHeadwaySeconds(100, 800, 10))
ok('头距恒为正', laneHeadwaySeconds(10, 10, 100, 0) > 0)
// 速度 = (800+200)/10 = 100px/s；尾巴进满 200/100 = 2s，加 24px 间距 0.24s
ok('头距 = (文本宽+间距)/速度', Math.abs(laneHeadwaySeconds(200, 800, 10, 24) - 2.24) < 0.01, laneHeadwaySeconds(200, 800, 10, 24))
check('时长为 0 不产生 Infinity', Number.isFinite(laneHeadwaySeconds(100, 800, 0)), true)

// --- 轨道选择：空轨道直接给，全忙返回 -1 ---
check('第一条空轨道', pickLane([0, 0, 0], 5, [0, 1, 2]), 0)
check('按顺序挑第一条空出来的（第 0 条还占着，跳过）', pickLane([9, 3, 4], 5, [0, 1, 2]), 1)
check('轮转顺序生效：从第 1 条开始试', pickLane([3, 3, 3], 5, [2, 1, 0]), 2)
check('全部占用 → -1（丢这条，宁少不糊）', pickLane([9, 9, 9], 5, [0, 1, 2]), -1)
check('越界轨道号跳过', pickLane([0], 1, [7, 0]), 0)

console.log(`\n${passed} 项断言全部通过`)
