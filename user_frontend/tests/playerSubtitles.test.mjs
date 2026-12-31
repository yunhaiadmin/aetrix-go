// F2 拆分单测：composables/player/usePlayerSubtitles.ts（字幕选轨 / 延迟 / 原生路叠层）。
// 运行：cd user_frontend && node --experimental-strip-types tests/playerSubtitles.test.mjs
// 惯例同 tests/chapters.test.mjs：node 直接运行；fetch 换成内存桩（不发网络）。
import { register } from 'node:module'
import assert from 'node:assert'

register('./playerSplit.hooks.mjs', import.meta.url)

const VTT_PRIMARY = `WEBVTT

1
00:00:01.000 --> 00:00:03.000
主字幕一

2
00:00:04.000 --> 00:00:06.000
主字幕二
`
const VTT_SECONDARY = `WEBVTT

1
00:00:01.000 --> 00:00:03.000
副字幕一
`
const fetchLog = []
let vttByUrl = {}
globalThis.fetch = async (url) => {
  fetchLog.push(url)
  const body = vttByUrl[url]
  if (body === undefined) return { ok: false, status: 404, text: async () => '' }
  return { ok: true, status: 200, text: async () => body }
}

const { ref } = await import('vue')
const { usePlayerSubtitles } = await import('../src/composables/player/usePlayerSubtitles.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
const flush = () => new Promise((r) => setTimeout(r, 0))

const SOURCE = {
  MediaStreams: [
    { Index: 1, Type: 'Video', Codec: 'h264' },
    { Index: 2, Type: 'Subtitle', IsTextSubtitleStream: true, DeliveryUrl: 'https://x/sub2.vtt', Language: 'zh' },
    { Index: 3, Type: 'Subtitle', IsTextSubtitleStream: true, DeliveryUrl: 'https://x/sub3.vtt', Language: 'en' },
    { Index: 4, Type: 'Subtitle', IsTextSubtitleStream: false, DeliveryUrl: 'https://x/sub4.sup' },
  ],
}

function make(over = {}) {
  const toasts = []
  let persisted = 0
  const softLog = []
  const softHandle = ref(
    over.softHandle ?? {
      setSubtitleSelection: async (p, s) => {
        softLog.push(['sel', p, s])
      },
      setSubtitleDelayMs: (ms) => {
        softLog.push(['delay', ms])
      },
    },
  )
  const deps = {
    currentSource: ref(over.currentSource ?? SOURCE),
    softHandle,
    softActive: ref(over.softActive ?? false),
    phase: ref(over.phase ?? 'playing'),
    currentTime: ref(over.currentTime ?? 0),
    controlsVisible: ref(over.controlsVisible ?? false),
    locked: ref(over.locked ?? false),
    stageHeight: ref(over.stageHeight ?? 500),
    stageBottomRel: ref(over.stageBottomRel ?? 500),
    barTopRel: ref(over.barTopRel ?? 405),
    barHeight: ref(over.barHeight ?? 0),
    isGraphicSubtitleIndex: (i) => i === 4,
    initialDelayMs: over.initialDelayMs,
    initialFontSize: over.initialFontSize,
    showToast: (t) => toasts.push(t),
    persistPlayerPrefs: () => {
      persisted += 1
    },
  }
  const r = usePlayerSubtitles(deps)
  return { deps, r, toasts, softLog, persisted: () => persisted }
}
function reset() {
  fetchLog.length = 0
  vttByUrl = {
    'https://x/sub2.vtt': VTT_PRIMARY,
    'https://x/sub3.vtt': VTT_SECONDARY,
  }
}

// 1) 初值：未传用默认；传了跟本地偏好
{
  reset()
  const a = make()
  check('init: defaults', [a.r.primarySub.value, a.r.secondarySub.value, a.r.subtitleDelayMs.value, a.r.subtitleFontSize.value], [null, null, 0, 'default'])
  const b = make({ initialDelayMs: -300, initialFontSize: 'large' })
  check('init: prefs passed through', [b.r.subtitleDelayMs.value, b.r.subtitleFontSize.value], [-300, 'large'])
}

// 2) 选主轨 → 拉 VTT → 原生路叠层文本
{
  reset()
  const t = make({ currentTime: 2 })
  t.r.onPrimarySub(2)
  await flush()
  check('primary: fetch once', fetchLog, ['https://x/sub2.vtt'])
  check('primary: sub1Text at 2s', t.r.sub1Text.value, '主字幕一')
  t.deps.currentTime.value = 4.5
  check('primary: sub1Text at 4.5s', t.r.sub1Text.value, '主字幕二')
  t.deps.currentTime.value = 7
  check('primary: gap → empty', t.r.sub1Text.value, '')
  t.deps.phase.value = 'preparing'
  t.deps.currentTime.value = 2
  check('primary: hidden unless playing', t.r.sub1Text.value, '')
  t.deps.phase.value = 'playing'
  // 主轨为空、副轨在 → 副轨顶主位（与软解路「实际渲染轨 = 主 ?? 副」同口径）
  const u = make({ currentTime: 2 })
  u.r.onSecondarySub(3)
  await flush()
  check('fallback: secondary tops sub1 when primary off', u.r.sub1Text.value, '副字幕一')
  check('fallback: sub2Text stays empty without primary', u.r.sub2Text.value, '')
  check('fallback: no toasts', u.toasts, [])
}

// 3) 主副同显 / 同轨互斥 / 图形字幕提示
{
  reset()
  const t = make({ currentTime: 2 })
  t.r.onPrimarySub(2)
  await flush()
  t.r.onSecondarySub(3)
  await flush()
  check('dual: both fetched', fetchLog, ['https://x/sub2.vtt', 'https://x/sub3.vtt'])
  check('dual: sub1Text is primary', t.r.sub1Text.value, '主字幕一')
  check('dual: sub2Text is secondary', t.r.sub2Text.value, '副字幕一')
  // 副轨选主轨 → 拒绝并提示
  t.r.onSecondarySub(2)
  check('dual: secondary=primary rejected', t.r.secondarySub.value, 3)
  check('dual: toast on same track', t.toasts.pop(), '副字幕不能和主字幕选同一条轨')
  // 主轨选到副轨上 → 自动关副轨并提示
  t.r.onPrimarySub(3)
  await flush()
  check('dual: primary→secondary auto-clears secondary', t.r.secondarySub.value, null)
  check('dual: auto-close toast', t.toasts.pop(), '已关掉副字幕（主副不能选同一条轨）')
  check('dual: primary switched', t.r.primarySub.value, 3)
  // 图形字幕（PGS 等）选中即拒
  const before = t.r.primarySub.value
  t.r.onPrimarySub(4)
  check('graphic: primary rejected', t.r.primarySub.value, before)
  check('graphic: primary toast', t.toasts.pop(), '软解模式暂不支持图形字幕（PGS 等），请选择文本字幕')
  t.r.onSecondarySub(4)
  check('graphic: secondary rejected', t.r.secondarySub.value, null)
}

// 4) 延迟：±5000 夹紧、重算时间轴不重下、原文缓存复用、落盘
{
  reset()
  const t = make({ currentTime: 2 })
  t.r.onPrimarySub(2)
  await flush()
  check('delay: fetch count before', fetchLog.length, 1)
  t.r.onSubtitleDelay(1000)
  await flush()
  check('delay: ref clamped/updated', t.r.subtitleDelayMs.value, 1000)
  check('delay: persisted', t.persisted(), 1)
  check('delay: cached raw, no refetch', fetchLog.length, 1)
  // 延迟 +1s：原 1–3s 的 cue 变 2–4s，t=2.5 在 1–3 之外但 cue 已移走？2.5 在 2–4 内 → 命中
  t.deps.currentTime.value = 2.5
  check('delay: shifted cue active', t.r.sub1Text.value, '主字幕一')
  // 原 4–6 的 cue 移到 5–7：t=4.5 不再命中
  t.deps.currentTime.value = 4.5
  check('delay: original slot vacated', t.r.sub1Text.value, '')
  t.r.onSubtitleDelay(99999)
  check('delay: clamp +5000', t.r.subtitleDelayMs.value, 5000)
  await flush()
  t.r.onSubtitleDelay(-99999)
  check('delay: clamp -5000', t.r.subtitleDelayMs.value, -5000)
  await flush()
  t.r.subtitleDelayMs.value = 0
  t.r.nudgeSubtitleDelay(100)
  await flush()
  check('delay: nudge +100', t.r.subtitleDelayMs.value, 100)
  check('delay: nudge toast', t.toasts.pop(), '字幕延迟 +0.1 秒')
  t.r.onSubtitleDelay(0)
  await flush()
  t.r.nudgeSubtitleDelay(-100)
  await flush()
  check('delay: nudge -100', t.r.subtitleDelayMs.value, -100)
  check('delay: nudge negative toast', t.toasts.pop(), '字幕延迟 -0.1 秒')
  t.r.onSubtitleFontSize('large')
  check('font: updated', t.r.subtitleFontSize.value, 'large')
}

// 5) 取不到：主轨 404 提示、副轨 404 只提示且主轨照常
{
  reset()
  delete vttByUrl['https://x/sub2.vtt']
  const t = make({ currentTime: 2 })
  t.r.onPrimarySub(2)
  await flush()
  check('fail: primary 404 toast', t.toasts, ['主字幕文件取不到，先不显示字幕'])
  check('fail: primary cues empty', t.r.sub1Text.value, '')

  reset()
  delete vttByUrl['https://x/sub3.vtt']
  const u = make({ currentTime: 2 })
  u.r.onPrimarySub(2)
  await flush()
  u.r.onSecondarySub(3)
  await flush()
  check('fail: secondary 404 toast', u.toasts, ['副字幕文件取不到，只显示主字幕'])
  check('fail: primary still shown', u.r.sub1Text.value, '主字幕一')
  check('fail: secondary empty', u.r.sub2Text.value, '')
}

// 6) 软解路径：AVPlayer 接管——叠层清空、选轨/延迟直递 handle
{
  reset()
  const t = make({ softActive: true, currentTime: 2 })
  t.r.onPrimarySub(2)
  await flush()
  check('soft: selection forwarded', t.softLog, [['sel', 2, null]])
  check('soft: no native fetch', fetchLog, [])
  check('soft: sub1Text empty', t.r.sub1Text.value, '')
  t.r.onSecondarySub(3)
  await flush()
  check('soft: secondary forwarded', t.softLog[1], ['sel', 2, 3])
  t.r.onSubtitleDelay(250)
  check('soft: delay forwarded', t.softLog[2], ['delay', 250])
  check('soft: persisted', t.persisted(), 1)
  // 切回原生再调 loadSubtitleCues：软解时清空的叠层由原生路重新装载
  t.deps.softActive.value = false
  await t.r.loadSubtitleCues()
  check('soft→native: reloaded', t.r.sub1Text.value, '主字幕一')
}

// 7) subsStyle：默认贴画面底 6%；控制条出现时抬到条顶上方 12px
{
  reset()
  const t = make({ stageHeight: 500, barHeight: 0 })
  check('style: default 6% of stage', t.r.subsStyle.value, { bottom: '30px' })
  t.deps.controlsVisible.value = true
  t.deps.barHeight.value = 95
  check('style: lifted above bar (overlap 95 + 12)', t.r.subsStyle.value, { bottom: '107px' })
  t.deps.locked.value = true
  check('style: locked → bar hidden, back to 6%', t.r.subsStyle.value, { bottom: '30px' })
  t.deps.locked.value = false
  t.deps.phase.value = 'preparing'
  check('style: not playing → back to 6%', t.r.subsStyle.value, { bottom: '30px' })
}

// 7b) 2026-12-30 真机「字幕太大了」：字号四档都按舞台高度 cqh 算（竖屏 219px ~ 13px）
//     且无矩底底框（纯文字阴影）；四档都不能再只有 vh 写法（一选档打回大字号）
{
  const { readFileSync } = await import('node:fs')
  const view = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  const cssBlock = view.slice(view.indexOf('.wp-sub1,\n.wp-sub2 {'), view.indexOf('.wp-soft .ASS-dialogue'))
  check('sub css: base uses cqh clamp 13px', /\.wp-sub1,\s*\.wp-sub2 \{[\s\S]*?font-size: clamp\(13px, 5\.2cqh, 32px\);/.test(cssBlock), true)
  check('sub css: no heavy box background', /background: transparent;/.test(cssBlock) && !/background: rgba\(0, 0, 0, 0\.55\)/.test(cssBlock), true)
  check('sub css: tightened line-height 1.25', /line-height: 1\.25;/.test(cssBlock), true)
  check('sub css: light text-shadow kept', /text-shadow:\s*\n?\s*0 1px 2px rgba\(0, 0, 0, 0\.95\)/.test(cssBlock), true)
  const tiers = ['small .wp-sub1', 'small .wp-sub2', 'medium .wp-sub1', 'medium .wp-sub2', 'large .wp-sub1', 'large .wp-sub2']
  for (const tier of tiers) {
    const re = new RegExp(`\\.wp-cue-${tier.replace('.', '\\.')} \\{[\\s\\S]*?cqh[\\s\\S]*?\\}`)
    check(`sub css: tier ${tier} has cqh size`, re.test(cssBlock), true)
  }
  check('sub css: subs layer closer to stage bottom (6%)', /\.wp-subs \{[\s\S]*?bottom: 6%;/.test(view), true)
  check('sub css: portrait 390 fallback uses min(vh, vw)', /font-size: clamp\(12px, min\(4\.5vh, 3\.6vw\), 32px\);/.test(cssBlock), true)
}

console.log(`\nplayerSubtitles: ${passed} passed`)

// 8) 慢取提示 + 起播预取契约（2026-12-30 真机：remux 预选字幕不显示）
{
  reset()
  const origFetch = globalThis.fetch
  globalThis.fetch = async (url) => {
    await new Promise((r) => setTimeout(r, 1400))
    return { ok: true, status: 200, text: async () => VTT_PRIMARY }
  }
  const t = make({ currentTime: 2 })
  t.r.onPrimarySub(2)
  await new Promise((r) => setTimeout(r, 1500))
  check('slow: loading toast shown', t.toasts.includes('字幕加载中，稍等一下'), true)
  check('slow: cues arrive after wait', t.r.sub1Text.value, '主字幕一')
  globalThis.fetch = origFetch

  const { readFileSync } = await import('node:fs')
  const view = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  const playSource = view.slice(view.indexOf('async function playSource'), view.indexOf('async function destroySoft'))
  check('contract: playSource prefetches cues (remux path)', playSource.includes('void loadSubtitleCues()'), true)
  const applyRouteSub = view.slice(view.indexOf('function applyRouteSub'), view.indexOf('// ---------- 起播'))
  check('contract: applyRouteSub reloads cues', applyRouteSub.includes('void loadSubtitleCues()'), true)
  // 有效 sub 分支不许提前 return 绕过补装载（#551 只补了默认轨分支）
  check('contract: applyRouteSub valid-sub no early return', /if \(ok\) \{\s*primarySub\.value = idx\s*return/.test(applyRouteSub), false)
}

console.log(`\nplayerSubtitles: ${passed} passed (incl. slow/contract)`)
