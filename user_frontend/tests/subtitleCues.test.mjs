// WebVTT 解析回归测试（2026-12-14 原生双字幕叠层）：
// 运行：cd user_frontend && node tests/subtitleCues.test.mjs
// 被测是 utils/subtitleCues.ts 的纯逻辑，不触 DOM。
import assert from 'node:assert'

const { parseVttCues, activeCueText } = await import('../src/utils/subtitleCues.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const SAMPLE = `WEBVTT
Kind: captions
Language: zh

NOTE 这是一条注释
不会出现在 cue 里

1
00:00:01.000 --> 00:00:03.500 align:center
第一句

00:00:04.000 --> 00:00:06.000
第二句
换行第二行

00:00:07.000 --> 00:00:08.000
<c.yellow>带标签</c> &amp; 实体`

check('解析条数与时间', parseVttCues(SAMPLE), [
  { start: 1, end: 3.5, text: '第一句' },
  { start: 4, end: 6, text: '第二句\n换行第二行' },
  { start: 7, end: 8, text: '带标签 & 实体' },
])

// --- 短时间戳（MM:SS.mmm）与逗号小数点（SRT 风格） ---
check(
  '短时间戳与逗号',
  parseVttCues(`WEBVTT

00:05,500 --> 00:07,000
短格式`),
  [{ start: 5.5, end: 7, text: '短格式' }],
)

// --- 坏输入不抛错 ---
check('空串', parseVttCues(''), [])
check('null', parseVttCues(null), [])
check('非 VTT（SRT 无头）', parseVttCues('1\n00:00:01,000 --> 00:00:02,000\nx'), [])
check('时间倒置丢弃', parseVttCues('WEBVTT\n\n00:00:05.000 --> 00:00:04.000\nx'), [])
check('只有时间没有文本丢弃', parseVttCues('WEBVTT\n\n00:00:01.000 --> 00:00:02.000\n'), [])
check('NOTE 块跳过', parseVttCues('WEBVTT\n\nNOTE x\n\n00:00:01.000 --> 00:00:02.000\nok'), [
  { start: 1, end: 2, text: 'ok' },
])

// --- 定时查找 ---
const cues = parseVttCues(SAMPLE)
check('1 秒（含起点）', activeCueText(cues, 1), '第一句')
check('3.499', activeCueText(cues, 3.499), '第一句')
check('3.5（不含终点）', activeCueText(cues, 3.5), '')
check('5 秒多行', activeCueText(cues, 5), '第二句\n换行第二行')
check('无数据', activeCueText([], 5), '')
check('负数', activeCueText(cues, -1), '')

// --- 同刻多条：按顺序换行合并 ---
check(
  '同刻多条合并',
  activeCueText(
    [
      { start: 0, end: 10, text: 'A' },
      { start: 1, end: 9, text: 'B' },
    ],
    5,
  ),
  'A\nB',
)

console.log(`\n${passed} 项全部通过`)
