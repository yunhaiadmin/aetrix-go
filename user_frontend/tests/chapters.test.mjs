// 章节分段回归测试（2026-12-14 网页播放器四项细节 · 章节进度条）：
// 运行：cd user_frontend && node tests/chapters.test.mjs
// 被测是 utils/chapters.ts 的纯逻辑，不触 DOM。
import assert from 'node:assert'

const { chapterSegments, chapterAt, chapterTickOffsets } = await import(
  '../src/utils/chapters.ts'
)

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const T = 10_000_000

// --- 无数据：空数组/undefined/null 一律 []，调用方走平滑进度条 ---
check('无 dida', chapterSegments(undefined), [])
check('null', chapterSegments(null), [])
check('空数组', chapterSegments([]), [])
check('没有 Chapter 标记（只有片头片尾）', chapterSegments([
  { Name: 'Intro', StartPositionTicks: 0, MarkerType: 'IntroStart' },
  { Name: 'Credits', StartPositionTicks: 60 * T, MarkerType: 'Credits' },
]), [])

// --- 正常章节：tick 换算、按起点排序、标题回落 ---
check(
  '章节换算与排序',
  chapterSegments([
    { Name: '第二章', StartPositionTicks: 10 * 60 * T, MarkerType: 'Chapter' },
    { Name: '', StartPositionTicks: 0, MarkerType: 'Chapter' },
    { Name: '第三章', StartPositionTicks: 25 * 60 * T, MarkerType: 'Chapter' },
  ]),
  [
    { index: 1, title: '第 1 章', startSeconds: 0 },
    { index: 2, title: '第二章', startSeconds: 600 },
    { index: 3, title: '第三章', startSeconds: 1500 },
  ],
)

// --- 去重（同一起点只留一条）、非法点丢弃 ---
check(
  '同起点去重与非法点',
  chapterSegments([
    { Name: 'A', StartPositionTicks: 0, MarkerType: 'Chapter' },
    { Name: 'A dup', StartPositionTicks: 1 * T, MarkerType: 'Chapter' },
    { Name: 'A dup2', StartPositionTicks: 1.9 * T, MarkerType: 'Chapter' },
    { Name: 'bad', StartPositionTicks: -5, MarkerType: 'Chapter' },
    { Name: 'nan', StartPositionTicks: undefined, MarkerType: 'Chapter' },
  ]),
  [
    { index: 1, title: 'A', startSeconds: 0 },
    { index: 2, title: 'A dup', startSeconds: 1 },
  ],
)

// --- 时长护栏：起点 ≥ 时长的脏点丢弃 ---
check(
  '越界点丢弃',
  chapterSegments(
    [
      { Name: 'A', StartPositionTicks: 0, MarkerType: 'Chapter' },
      { Name: '尾后脏点', StartPositionTicks: 610 * T, MarkerType: 'Chapter' },
    ],
    600,
  ),
  [{ index: 1, title: 'A', startSeconds: 0 }],
)

// --- MarkerType 缺省（旧数据）按章节读 ---
check(
  '无 MarkerType 视为章节',
  chapterSegments([{ Name: '旧', StartPositionTicks: 30 * T }]),
  [{ index: 1, title: '旧', startSeconds: 30 }],
)

// --- chapterAt：时刻定位，早于首章返回 null ---
const segs = [
  { index: 1, title: '开场', startSeconds: 0 },
  { index: 2, title: '第二', startSeconds: 600 },
  { index: 3, title: '第三', startSeconds: 1500 },
]
check('chapterAt 0', chapterAt(segs, 0)?.title, '开场')
check('chapterAt 599.9', chapterAt(segs, 599.9)?.title, '开场')
check('chapterAt 600', chapterAt(segs, 600)?.title, '第二')
check('chapterAt 末段', chapterAt(segs, 5000)?.title, '第三')
check('chapterAt 无数据', chapterAt([], 10), null)
check('chapterAt 负数', chapterAt(segs, -1), null)

// --- 刻度：0 起点不画、末尾越界不画、百分比三位小数 ---
check('刻度位置', chapterTickOffsets(segs, 1800), [
  { left: '33.333%', index: 2, title: '第二' },
  { left: '83.333%', index: 3, title: '第三' },
])
check('刻度无时长', chapterTickOffsets(segs, 0), [])
check('刻度无章节', chapterTickOffsets([], 600), [])

console.log(`\n${passed} 项全部通过`)
