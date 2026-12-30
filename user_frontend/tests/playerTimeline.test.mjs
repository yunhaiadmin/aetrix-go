// 线 5 单测：composables/player/usePlayerTimeline.ts（进度条时间轴：进度千分比 /
// 章节分段与刻度 / 悬停与拖动气泡 / 读屏值）。
// 运行：cd user_frontend && node --experimental-strip-types tests/playerTimeline.test.mjs
// 纯逻辑单测：不挂 DOM，ref 用 vue 的 ref（同 playerVolumeFullscreen.test.mjs 口径）。
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

register('./playerSplit.hooks.mjs', import.meta.url)

const { ref, computed } = await import('vue')
const { usePlayerTimeline } = await import('../src/composables/player/usePlayerTimeline.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/** 与 WebPlayerView.formatClock 同口径（分:秒 / 时:分:秒） */
function formatClock(sec) {
  if (!Number.isFinite(sec) || sec < 0) sec = 0
  const s = Math.floor(sec % 60)
  const m = Math.floor((sec / 60) % 60)
  const h = Math.floor(sec / 3600)
  const mm = h > 0 ? String(m).padStart(2, '0') : String(m)
  const ss = String(s).padStart(2, '0')
  return h > 0 ? `${h}:${mm}:${ss}` : `${mm}:${ss}`
}

const TICKS = 10_000_000
function chapter(name, sec) {
  return { Name: name, StartPositionTicks: sec * TICKS, MarkerType: 'Chapter' }
}

function make(over = {}) {
  const deps = {
    currentSource: ref(over.currentSource ?? null),
    playbackInfo: ref(over.playbackInfo ?? null),
    item: ref(over.item ?? null),
    getQuery: () => over.query ?? {},
    duration: ref(over.duration ?? 0),
    currentTime: ref(over.currentTime ?? 0),
    seeking: ref(over.seeking ?? false),
    seekPreview: ref(over.seekPreview ?? 0),
    pickSource: over.pickSource ?? ((info, wanted) => {
      const list = info?.MediaSources || []
      if (wanted) {
        const hit = list.find((s) => s.Id === wanted)
        if (hit) return hit
      }
      return list.find((s) => s.DirectStreamUrl) || list[0] || null
    }),
    formatClock: over.formatClock ?? formatClock,
  }
  const r = usePlayerTimeline(deps)
  return { deps, r }
}

function hoverEvent(clientX, left, width) {
  return {
    clientX,
    currentTarget: { getBoundingClientRect: () => ({ left, width }) },
  }
}

// ---- 1) 进度千分比 / 比例 / 百分比 ----
{
  const { r, deps } = make({ duration: 120, currentTime: 30 })
  check('progressPermille: 30/120', r.progressPermille.value, 250)
  check('progressRatio', r.progressRatio.value, 0.25)
  check('progressPct', r.progressPct.value, 25)
  // 拖动中优先预览值
  deps.seeking.value = true
  deps.seekPreview.value = 60
  check('progressPermille uses seekPreview while seeking', r.progressPermille.value, 500)
  deps.seeking.value = false
  check('progressPermille back to currentTime', r.progressPermille.value, 250)
  // 无时长 / 越界夹紧
  deps.duration.value = 0
  check('progressPermille 0 without duration', r.progressPermille.value, 0)
  deps.duration.value = 60
  deps.currentTime.value = 999
  check('progressPermille clamps to 1000', r.progressPermille.value, 1000)
  // 负时刻负值（拆前原样口径，不额外夹下界）
  deps.currentTime.value = -10
  check('progressPermille keeps prior no-lower-clamp semantics', r.progressPermille.value, -167)
  deps.currentTime.value = 0
}

// ---- 2) 无章节：时刻码气泡（hover / 拖动） ----
{
  const { r, deps } = make({ duration: 200 })
  check('no chapters → chapters empty', r.chapters.value, [])
  check('no chapters → chapterTicks empty', r.chapterTicks.value, [])
  check('no hover → timeTip null', r.timeTip.value, null)
  check('no hover → chapterTip null', r.chapterTip.value, null)

  r.onProgressHover(hoverEvent(50, 0, 200)) // 25%
  check('hoverPct recorded', r.hoverPct.value, 25)
  check('hoverChapter stays null without chapters', r.hoverChapter.value, null)
  check('timeTip follows hover', r.timeTip.value, { left: '25.00%', at: '0:50' })

  // 越界夹紧 3%–97%
  r.onProgressHover(hoverEvent(999, 0, 200))
  check('hover clamped to 100', r.hoverPct.value, 100)
  check('timeTip left clamped to 97%', r.timeTip.value.left, '97.00%')
  r.onProgressHover(hoverEvent(-50, 0, 200))
  check('hover clamped to 0', r.hoverPct.value, 0)
  check('timeTip left clamped to 3%', r.timeTip.value.left, '3.00%')

  // 拖动中（seeking）显示预览时刻
  deps.seeking.value = true
  deps.seekPreview.value = 100
  check('dragging timeTip uses seek preview', r.timeTip.value, { left: '50.00%', at: '1:40' })
  deps.seeking.value = false

  // 按住瞬间（seekDragging=true、还没 input）：用 currentTime
  r.seekDragging.value = true
  deps.currentTime.value = 40
  check('seekDragging timeTip uses currentTime', r.timeTip.value, { left: '20.00%', at: '0:40' })
  r.seekDragging.value = false

  r.onProgressLeave()
  check('leave clears hoverPct', r.hoverPct.value, null)
  check('leave clears timeTip', r.timeTip.value, null)

  // 宽度为 0 的 rect 不更新
  r.onProgressHover(hoverEvent(10, 0, 0))
  check('zero-width rect ignored', r.hoverPct.value, null)

  // 读屏值：无章节只给时刻
  deps.currentTime.value = 65
  check('chapterAriaText without chapters', r.chapterAriaText.value, '1:05')
}

// ---- 3) 有章节：章节刻度 / 章节气泡 / 读屏值带章节名 ----
{
  const src = {
    Id: 'ms-1',
    Chapters: [chapter('片头', 0), chapter('启程', 40), chapter('夜行', 100)],
  }
  const { r, deps } = make({ duration: 200, currentTime: 50, currentSource: src })
  check('chapters parsed from currentSource', r.chapters.value.map((c) => [c.index, c.title, c.startSeconds]), [
    [1, '片头', 0],
    [2, '启程', 40],
    [3, '夜行', 100],
  ])
  check('chapterTicks skip chapter at 0', r.chapterTicks.value.map((t) => t.left), ['20.000%', '50.000%'])
  check('chapterTicks carry index/title', r.chapterTicks.value[1], { left: '50.000%', index: 3, title: '夜行' })

  // 悬停在 50% = 100s → 第三章「夜行」
  r.onProgressHover(hoverEvent(100, 0, 200))
  check('hoverChapter computed', r.hoverChapter.value, { pct: 50, time: 100 })
  check('chapterTip shows chapter title + clock', r.chapterTip.value, {
    left: '50.000%',
    title: '第 3 章 · 夜行',
    at: '1:40',
  })
  check('timeTip suppressed when chapters exist', r.timeTip.value, null)

  // 悬停 40% = 80s → 第二章「启程」
  r.onProgressHover(hoverEvent(80, 0, 200))
  check('chapterTip second chapter', r.chapterTip.value.title, '第 2 章 · 启程')

  // 拖动中优先显示拖动点所在章节（手机无悬停）
  deps.seeking.value = true
  deps.seekPreview.value = 110
  check('chapterTip follows drag position', r.chapterTip.value, {
    left: '55.000%',
    title: '第 3 章 · 夜行',
    at: '1:50',
  })
  deps.seeking.value = false

  // 左右夹边 6%–94%
  r.onProgressHover(hoverEvent(0, 0, 200))
  check('chapterTip left clamped to 6%', r.chapterTip.value.left, '6.000%')
  r.onProgressHover(hoverEvent(200, 0, 200))
  check('chapterTip left clamped to 94%', r.chapterTip.value.left, '94.000%')

  // 读屏值带章节名
  deps.currentTime.value = 50
  check('chapterAriaText with chapter', r.chapterAriaText.value, '0:50，启程')

  r.onProgressLeave()
  check('leave clears hoverChapter', r.hoverChapter.value, null)
  check('leave clears chapterTip', r.chapterTip.value, null)
}

// ---- 4) chaptersSource 回落顺序：正在播 → PlaybackInfo（query.ms 命中）→ 条目首源 ----
{
  const itemSource = { Id: 'item-0', Chapters: [chapter('条目章', 10)] }
  const liveSource = { Id: 'ms-live', Chapters: [chapter('在播章', 30)] }
  const playbackInfo = {
    MediaSources: [
      { Id: 'ms-a', DirectStreamUrl: 'https://x/a' },
      { Id: 'ms-b', DirectStreamUrl: 'https://x/b', Chapters: [chapter('选定章', 20)] },
    ],
  }
  const item = { MediaSources: [itemSource], RunTimeTicks: 200 * TICKS }

  // ① 正在播 → currentSource
  const a = make({ currentSource: liveSource, playbackInfo, item, duration: 200 })
  check('chaptersSource prefers currentSource', a.r.chaptersSource.value.Id, 'ms-live')
  check('chapters from live source', a.r.chapters.value[0].title, '在播章')

  // ② 未起播 + query.ms 命中 → PlaybackInfo 选定源
  const b = make({ playbackInfo, item, duration: 200, query: { ms: 'ms-b' } })
  check('chaptersSource falls to PlaybackInfo picked source', b.r.chaptersSource.value.Id, 'ms-b')
  check('chapters from picked source', b.r.chapters.value[0].title, '选定章')

  // ③ query.ms 不命中 → PlaybackInfo 回落首个有地址的源
  const c = make({ playbackInfo, item, duration: 200, query: { ms: 'nope' } })
  check('chaptersSource falls to first playable source', c.r.chaptersSource.value.Id, 'ms-a')

  // ④ 没有 PlaybackInfo → 条目首源
  const d = make({ item, duration: 200 })
  check('chaptersSource falls to item first source', d.r.chaptersSource.value.Id, 'item-0')
  check('chapters from item source', d.r.chapters.value[0].title, '条目章')

  // ⑤ 什么都没有 → null / 空章节
  const e = make({})
  check('chaptersSource null when nothing available', e.r.chaptersSource.value, null)
  check('chapters empty when nothing available', e.r.chapters.value, [])
}

// ---- 5) 时长缺省时章节分段用条目 RunTimeTicks ----
{
  const item = { MediaSources: [{ Id: 'm', Chapters: [chapter('A', 0), chapter('B', 100)] }], RunTimeTicks: 150 * TICKS }
  const { r } = make({ item }) // duration 0
  check('chapters fallback duration from RunTimeTicks', r.chapters.value.length, 2)
  check('chapterTicks empty without duration', r.chapterTicks.value, [])
  // 时长 0 → 进度与气泡均保持 0 口径
  check('progressPermille 0 with no duration', r.progressPermille.value, 0)
}

// ---- 6) WebPlayerView 接线契约：拆走的名字仍接回模板（源码断言） ----
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check('view: imports usePlayerTimeline', wpv.includes("from '@/composables/player/usePlayerTimeline'"), true)
  check(
    'view: destructures timeline bindings for template',
    ['progressPermille,', 'progressRatio,', 'progressPct,', 'chapterTicks,', 'chapterTip,', 'timeTip,', 'chapterAriaText,', 'onProgressHover,', 'onProgressLeave,'].every(
      (s) => wpv.includes(s),
    ),
    true,
  )
  check('view: keeps onSeekGrab with stall-watch reset (remuxDiag pin)', /function onSeekGrab\(\): void \{[\s\S]{0,200}resetRemuxStallWatch\(\)/.test(wpv), true)
  check('view: no duplicated chapter computeds left behind', wpv.includes('const chapterTip = computed') || wpv.includes('const timeTip = computed'), false)
}

console.log(`\nplayerTimeline: ${passed} passed`)
