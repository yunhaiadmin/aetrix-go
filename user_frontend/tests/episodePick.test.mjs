// 剧集容器 → 具体某一集（2026-12-14 起播空源事故兜底）回归测试：
// 运行：cd user_frontend && node tests/episodePick.test.mjs
// 被测是 utils/episodePick.ts 的纯逻辑，不触 DOM。
import assert from 'node:assert'

const { pickEpisodeForPlayback, sortEpisodes } = await import('../src/utils/episodePick.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const T = 10_000_000
const ep = (id, s, e, played = false, resumeSec = 0) => ({
  Id: id,
  ParentIndexNumber: s,
  IndexNumber: e,
  UserData: { Played: played, PlaybackPositionTicks: resumeSec * T },
})

// --- 容器没有可见集 ---
check('null → null', pickEpisodeForPlayback(null), null)
check('undefined → null', pickEpisodeForPlayback(undefined), null)
check('空列表 → null', pickEpisodeForPlayback([]), null)
check('全是没 Id 的脏数据 → null', pickEpisodeForPlayback([{ Id: '' }, { Id: null }]), null)

// --- 只有一集 ---
check('单集直接返回它', pickEpisodeForPlayback([ep('a', 1, 1)])?.Id, 'a')

// --- 续看集优先 ---
check(
  '续看集：有断点且未看完的那集',
  pickEpisodeForPlayback([ep('a', 1, 1, true), ep('b', 1, 2, false, 120), ep('c', 1, 3, false)])?.Id,
  'b',
)
check(
  '续看集按集号升序取第一集（中间没断点的集跳过）',
  pickEpisodeForPlayback([ep('a', 1, 1, false, 300), ep('b', 1, 2, false), ep('c', 1, 3, false, 60)])?.Id,
  'a',
)
check(
  '已看完（Played）的集即便有断点也不算续看',
  pickEpisodeForPlayback([ep('a', 1, 1, true, 600), ep('b', 1, 2, false)])?.Id,
  'b',
)
check(
  '断点不足 5 秒不算续看（与断点续播口径一致）',
  pickEpisodeForPlayback([ep('a', 1, 1, false, 3), ep('b', 1, 2, false)])?.Id,
  'a',
)

// --- 没有断点：第一个未看集 ---
check(
  '新剧从第一集开始',
  pickEpisodeForPlayback([ep('a', 1, 1, false), ep('b', 1, 2, false)])?.Id,
  'a',
)
check(
  '前两集已看完 → 第三集',
  pickEpisodeForPlayback([ep('a', 1, 1, true), ep('b', 1, 2, true), ep('c', 1, 3, false)])?.Id,
  'c',
)
check(
  '全部看完 → 回第一集重看',
  pickEpisodeForPlayback([ep('a', 1, 1, true), ep('b', 1, 2, true)])?.Id,
  'a',
)

// --- 排序：季 / 集号，缺字段兜底 ---
check(
  '乱序输入按季集号排序',
  sortEpisodes([ep('c', 1, 3), ep('a', 2, 1), ep('b', 1, 1)]).map((e) => e.Id),
  ['b', 'c', 'a'],
)
check(
  '缺季号按第 1 季、缺集号按 0 参与排序',
  sortEpisodes([{ Id: 'x', IndexNumber: 2 }, { Id: 'y' }]).map((e) => e.Id),
  ['y', 'x'],
)
check('排序不改原数组', (() => {
  const src = [ep('b', 1, 2), ep('a', 1, 1)]
  sortEpisodes(src)
  return src.map((e) => e.Id)
})(), ['b', 'a'])

// --- 真实事故样本：Series 容器的集列表（第 3 集在播、断点 0，第 4 集有断点）---
const realSeries = [
  ep('e1', 1, 1, true),
  ep('e2', 1, 2, true),
  ep('e3', 1, 3, false, 0),
  ep('e4', 1, 4, false, 900),
  ep('e5', 1, 5, false),
]
check('事故样本：解析到第 4 集（真断点那集）', pickEpisodeForPlayback(realSeries)?.Id, 'e4')

console.log(`\n${passed} 项断言全部通过`)
