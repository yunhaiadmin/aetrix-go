// 线 5 单测：composables/player/usePlayerKeyboard.ts（桌面键盘快捷键映射）。
// 运行：cd user_frontend && node --experimental-strip-types tests/playerKeyboard.test.mjs
// 纯逻辑单测：不挂 DOM，按键事件用最小内存桩，动作全部是计数桩。
import { register } from 'node:module'
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

register('./playerSplit.hooks.mjs', import.meta.url)

const { ref, computed } = await import('vue')
const { usePlayerKeyboard } = await import('../src/composables/player/usePlayerKeyboard.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

function make(over = {}) {
  const calls = {
    nudgeSubtitleDelay: [],
    togglePlay: 0,
    toggleMute: 0,
    toggleFullscreen: 0,
    openSubtitles: 0,
    openDanmaku: 0,
    seekBy: [],
    goEpisode: [],
    nudgeVolume: [],
  }
  const deps = {
    phase: ref(over.phase ?? 'playing'),
    videoEl: ref(over.noVideo ? null : {}),
    softHandle: ref(over.soft ?? null),
    danmakuSiteOn: ref(over.danmakuSiteOn ?? true),
    danmakuOpen: ref(over.danmakuOpen ?? false),
    subtitleOpen: ref(over.subtitleOpen ?? false),
    settingsOpen: ref(over.settingsOpen ?? false),
    togetherOpen: ref(over.togetherOpen ?? false),
    nextEpisode: computed(() => over.nextEpisode),
    prevEpisode: computed(() => over.prevEpisode),
    nudgeSubtitleDelay: (d) => calls.nudgeSubtitleDelay.push(d),
    togglePlay: () => {
      calls.togglePlay += 1
    },
    toggleMute: () => {
      calls.toggleMute += 1
    },
    toggleFullscreen: () => {
      calls.toggleFullscreen += 1
    },
    openSubtitles: () => {
      calls.openSubtitles += 1
    },
    openDanmaku: () => {
      calls.openDanmaku += 1
    },
    seekBy: (d) => calls.seekBy.push(d),
    goEpisode: (ep) => calls.goEpisode.push(ep),
    nudgeVolume: (d) => calls.nudgeVolume.push(d),
  }
  const r = usePlayerKeyboard(deps)
  return { deps, r, calls }
}

function key(k, mods = {}, target = null) {
  const ev = {
    key: k,
    altKey: !!mods.alt,
    ctrlKey: !!mods.ctrl,
    metaKey: !!mods.meta,
    shiftKey: !!mods.shift,
    target: target ?? { tagName: 'BODY' },
    prevented: 0,
    preventDefault() {
      this.prevented += 1
    },
  }
  return ev
}

// ---- 1) 输入框目标不抢键 ----
{
  const { r, calls } = make()
  for (const t of [{ tagName: 'INPUT' }, { tagName: 'TEXTAREA' }, { tagName: 'SELECT' }, { tagName: 'DIV', isContentEditable: true }]) {
    r.onKeydown(key(' ', {}, t))
  }
  check('typing targets ignored', [calls.togglePlay, calls.seekBy.length], [0, 0])
  check('isTypingTarget null safe', r.isTypingTarget(null), false)
  check('isTypingTarget BODY false', r.isTypingTarget({ tagName: 'BODY' }), false)
  check('isTypingTarget INPUT true', r.isTypingTarget({ tagName: 'INPUT' }), true)
}

// ---- 2) 字幕延迟微调：Ctrl/⌘ − / + ----
{
  const { r, calls } = make()
  const minus = key('-', { ctrl: true })
  r.onKeydown(minus)
  check('Ctrl - nudges -100ms', calls.nudgeSubtitleDelay, [-100])
  check('Ctrl - preventDefault', minus.prevented, 1)
  r.onKeydown(key('_', { meta: true }))
  check('⌘ _ also nudges -100ms', calls.nudgeSubtitleDelay, [-100, -100])
  const plus = key('=', { ctrl: true })
  r.onKeydown(plus)
  check('Ctrl = nudges +100ms', calls.nudgeSubtitleDelay, [-100, -100, 100])
  check('Ctrl = preventDefault', plus.prevented, 1)
  r.onKeydown(key('+', { meta: true }))
  check('⌘ + nudges +100ms', calls.nudgeSubtitleDelay, [-100, -100, 100, 100])
  // 带 Alt 不算
  r.onKeydown(key('-', { ctrl: true, alt: true }))
  check('Ctrl+Alt - ignored', calls.nudgeSubtitleDelay.length, 4)
  // 不按修饰键的 - / = 不触发
  r.onKeydown(key('-'))
  r.onKeydown(key('='))
  check('bare -/= ignored', calls.nudgeSubtitleDelay.length, 4)
}

// ---- 3) Esc：按 弹幕 → 字幕 → 设置 → 一起看 的顺序关最上层 ----
{
  const { r, deps } = make({ danmakuOpen: true, subtitleOpen: true, settingsOpen: true, togetherOpen: true })
  const e1 = key('Escape')
  r.onKeydown(e1)
  check('Esc closes danmaku first', [deps.danmakuOpen.value, deps.subtitleOpen.value, deps.settingsOpen.value, deps.togetherOpen.value], [false, true, true, true])
  check('Esc with sheet preventDefault', e1.prevented, 1)
  r.onKeydown(key('Escape'))
  check('Esc then closes subtitle', deps.subtitleOpen.value, false)
  r.onKeydown(key('Escape'))
  check('Esc then closes settings', deps.settingsOpen.value, false)
  r.onKeydown(key('Escape'))
  check('Esc then closes together', deps.togetherOpen.value, false)
  const e5 = key('Escape')
  r.onKeydown(e5)
  check('Esc with no sheet not prevented', e5.prevented, 0)
  // Esc 不看 phase（准备卡/错误页也能关弹层）
  deps.phase.value = 'error'
  deps.settingsOpen.value = true
  r.onKeydown(key('Escape'))
  check('Esc works outside playing', deps.settingsOpen.value, false)
  // closeTopSheet 直调
  deps.togetherOpen.value = true
  check('closeTopSheet returns true when closed', r.closeTopSheet(), true)
  check('closeTopSheet returns false when empty', r.closeTopSheet(), false)
  // Esc + 修饰键不处理
  deps.settingsOpen.value = true
  r.onKeydown(key('Escape', { ctrl: true }))
  check('Esc with Ctrl ignored', deps.settingsOpen.value, true)
}

// ---- 4) 播放态快捷键 ----
{
  const next = { Id: 'ep2' }
  const prev = { Id: 'ep0' }
  const { r, calls, deps } = make({ nextEpisode: next, prevEpisode: prev })
  const space = key(' ')
  r.onKeydown(space)
  check('Space toggles play + preventDefault', [calls.togglePlay, space.prevented], [1, 1])
  r.onKeydown(key('k'))
  r.onKeydown(key('K'))
  check('k/K toggle play', calls.togglePlay, 3)
  r.onKeydown(key('m'))
  r.onKeydown(key('M'))
  check('m/M toggle mute', calls.toggleMute, 2)
  r.onKeydown(key('f'))
  r.onKeydown(key('F'))
  check('f/F toggle fullscreen', calls.toggleFullscreen, 2)

  // C：字幕开关（未开 → openSubtitles；已开 → 直接关）
  r.onKeydown(key('c'))
  check('c opens subtitles when closed', [calls.openSubtitles, deps.subtitleOpen.value], [1, false])
  deps.subtitleOpen.value = true
  r.onKeydown(key('C'))
  check('C closes subtitles when open', [deps.subtitleOpen.value, calls.openSubtitles], [false, 1])

  // D：弹幕开关（站内弹幕关时不响应）
  deps.danmakuSiteOn.value = false
  const dOff = key('d')
  r.onKeydown(dOff)
  check('d ignored when site danmaku off', [calls.openDanmaku, dOff.prevented], [0, 0])
  deps.danmakuSiteOn.value = true
  r.onKeydown(key('d'))
  check('d opens danmaku when closed', calls.openDanmaku, 1)
  deps.danmakuOpen.value = true
  r.onKeydown(key('D'))
  check('D closes danmaku when open', deps.danmakuOpen.value, false)

  // ←/→ ±10s；Shift 切集
  r.onKeydown(key('ArrowRight'))
  r.onKeydown(key('ArrowLeft'))
  check('arrows seek ±10s', calls.seekBy, [10, -10])
  r.onKeydown(key('ArrowRight', { shift: true }))
  check('Shift+→ goes next episode', calls.goEpisode, [next])
  r.onKeydown(key('ArrowLeft', { shift: true }))
  check('Shift+← goes prev episode', calls.goEpisode, [next, prev])
  r.onKeydown(key('ArrowLeft', { shift: true }))
  check('Shift+← accumulates again (both exist)', calls.goEpisode.length, 3)

  // ↑/↓ 音量 ±5%
  r.onKeydown(key('ArrowUp'))
  r.onKeydown(key('ArrowDown'))
  check('arrows adjust volume ±0.05', calls.nudgeVolume, [0.05, -0.05])

  // 未知键无事
  const unknown = key('z')
  r.onKeydown(unknown)
  check('unknown key ignored', unknown.prevented, 0)

  // 修饰键组合（除 Ctrl -/+ 与 Esc 外）不响应
  const before = JSON.stringify(calls)
  r.onKeydown(key(' ', { alt: true }))
  r.onKeydown(key('k', { ctrl: true }))
  r.onKeydown(key('m', { meta: true }))
  check('modifier combos ignored', JSON.stringify(calls), before)

  // 无 video 且无软解句柄：播放快捷键忽略
  deps.videoEl.value = null
  r.onKeydown(key(' '))
  check('no playback target → ignored', calls.togglePlay, 3)
  // 软解句柄在场（videoEl 为空）仍响应
  deps.softHandle.value = { id: 'soft' }
  r.onKeydown(key(' '))
  check('soft handle counts as playback target', calls.togglePlay, 4)
}

// ---- 5) 非 playing 阶段：只有字幕延迟与 Esc 生效 ----
{
  for (const phase of ['loading', 'idle', 'preparing', 'unsupported', 'error']) {
    const { r, calls, deps } = make({ phase, danmakuSiteOn: true })
    r.onKeydown(key(' '))
    r.onKeydown(key('ArrowRight'))
    r.onKeydown(key('m'))
    check(`phase ${phase}: playback keys ignored`, [calls.togglePlay, calls.seekBy.length, calls.toggleMute], [0, 0, 0])
    r.onKeydown(key('-', { ctrl: true }))
    check(`phase ${phase}: subtitle delay still works`, calls.nudgeSubtitleDelay, [-100])
    deps.danmakuOpen.value = true
    r.onKeydown(key('Escape'))
    check(`phase ${phase}: Esc still closes sheet`, deps.danmakuOpen.value, false)
  }
}

// ---- 6) 无下一集/上一集时 Shift+方向键不切 ----
{
  const { r, calls } = make({ nextEpisode: undefined, prevEpisode: undefined })
  r.onKeydown(key('ArrowRight', { shift: true }))
  r.onKeydown(key('ArrowLeft', { shift: true }))
  check('shift arrows without neighbours do nothing', calls.goEpisode.length, 0)
}

// ---- 7) WebPlayerView 接线契约（源码断言：快捷键拆走后监听仍在生命周期里） ----
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check('view: imports usePlayerKeyboard', wpv.includes("from '@/composables/player/usePlayerKeyboard'"), true)
  check('view: no inline onKeydown left behind', wpv.includes('function onKeydown(e: KeyboardEvent): void {'), false)
  check('view: no inline closeTopSheet/isTypingTarget left behind', wpv.includes('function closeTopSheet(): boolean {') || wpv.includes('function isTypingTarget('), false)
  check('view: onKeydown comes from composable', wpv.includes('const { onKeydown } = usePlayerKeyboard({'), true)
  check('view: keydown listener mounted', wpv.includes("document.addEventListener('keydown', onKeydown)"), true)
  check('view: keydown listener removed on unmount', wpv.includes("document.removeEventListener('keydown', onKeydown)"), true)
  check(
    'view: injects deps (subtitles delay / mute / fullscreen / seek / volume / episodes)',
    [
      'nudgeSubtitleDelay,',
      'togglePlay,',
      'toggleMute,',
      'toggleFullscreen,',
      'openSubtitles,',
      'openDanmaku,',
      'seekBy,',
      'goEpisode,',
      'nudgeVolume,',
      'nextEpisode,',
      'prevEpisode,',
    ].every((s) => wpv.includes(s)),
    true,
  )
}

console.log(`\nplayerKeyboard: ${passed} passed`)
