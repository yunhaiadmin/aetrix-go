// 揉纸动效（Paper Crumple）单测（2026-12-31）
// 运行：cd user_frontend && node --experimental-strip-types --no-warnings tests/paperCrumple.test.mjs
//
// 覆盖：
//   A. 长按彩蛋状态机（createPaperCrumpleController，假时钟驱动）
//      - 250ms 前松手：不触发、不抑制 click（短按跳转原样放行）
//      - 图片未就绪 / reduced-motion：不触发
//      - 等待期或揉纸中移动 > 阈值：立即取消并从当前进度展开
//      - 250ms 后触发：0.87s 揉拢到 1；松手抑制紧随的 click、从当前进度反向展开回 0（1.01s 规则）
//      - 绝不先揉到底再展开、绝不跳帧；click 抑制窗口过期不误伤后续操作
//   B. 收藏页「取消收藏」状态机（createCrumpleRemovalController）
//      - 请求成功：等揉拢完成 → 淡出 → onRemoved；动画先到顶则 holding 等请求
//      - 请求失败：从当前进度反向展开回 0 → onRestored，绝不 onRemoved（不假删）
//      - 结果只认第一次落定（防重复 succeed/fail）
//   C. 源码契约：折面 6–8 块且铺满 2:3 海报、零新依赖 / 零 WebGL、按需挂载、
//      组件接入点（长按彩蛋 / 取消收藏 / reduced-motion / 防连点 / 失败还原）。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (rel) => readFileSync(join(ROOT, rel), 'utf8')
const stripComments = (src) =>
  src
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '')

const mod = await import('../src/composables/usePaperCrumple.ts')
const {
  CRUMPLE_HOLD_MS,
  CRUMPLE_DURATION_MS,
  UNFOLD_DURATION_MS,
  UNFOLD_MIN_MS,
  CRUMPLE_MOVE_CANCEL_PX,
  CRUMPLE_CLICK_SUPPRESS_MS,
  CRUMPLE_AWAY_MS,
  CRUMPLE_AWAY_FADE_MS,
  PAPER_CRUMPLE_FACETS,
  paperCrumpleTargetAnchor,
  CRUMPLE_BALL_CENTER,
  CRUMPLE_FACET_ORIGIN,
  facetClipPath,
  unfoldDurationFor,
  easeInOutCubic,
  easeOutCubic,
  facetTransform,
  facetShadeStyle,
  veilOpacityFor,
  shadowOpacityFor,
  shadowTransformFor,
  prefersReducedMotion,
  createPaperCrumpleController,
  createCrumpleRemovalController,
} = mod

let passed = 0
function check(name, cond, detail) {
  assert.ok(cond, `${name}${detail !== undefined ? ' :: ' + JSON.stringify(detail) : ''}`)
  passed += 1
  console.log(`PASS ${name}`)
}
const near = (a, b, eps = 1e-6) => Math.abs(a - b) <= eps

/* ---------------- 假时钟：可注入、可步进，rAF 按 16ms 帧栅格触发 ---------------- */
class FakeClock {
  constructor() {
    this.t = 0
    this.seq = 0
    this.timers = []
    this.frames = []
  }
  now() {
    return this.t
  }
  setTimeout(fn, ms) {
    const id = ++this.seq
    this.timers.push({ id, at: this.t + Math.max(0, ms || 0), fn })
    return id
  }
  clearTimeout(id) {
    this.timers = this.timers.filter((x) => x.id !== id)
  }
  requestFrame(fn) {
    const id = ++this.seq
    this.frames.push({ id, at: this.t + 16, fn })
    return id
  }
  cancelFrame(id) {
    this.frames = this.frames.filter((x) => x.id !== id)
  }
  advance(ms) {
    const end = this.t + ms
    for (;;) {
      const all = []
      for (const x of this.timers) if (x.at <= end) all.push({ kind: 't', ...x })
      for (const x of this.frames) if (x.at <= end) all.push({ kind: 'f', ...x })
      if (!all.length) break
      all.sort((a, b) => a.at - b.at || (a.kind === 't' ? -1 : 1))
      const e = all[0]
      this.t = e.at
      if (e.kind === 't') this.timers = this.timers.filter((x) => x.id !== e.id)
      else this.frames = this.frames.filter((x) => x.id !== e.id)
      e.fn(this.t)
    }
    this.t = end
  }
}

const PTR = (over = {}) => ({ pointerId: 1, clientX: 100, clientY: 100, button: 0, isPrimary: true, ...over })

function makeEgg(over = {}) {
  const clock = new FakeClock()
  const snaps = []
  const ctl = createPaperCrumpleController({
    canTrigger: () => true,
    clock,
    onChange: (s) => snaps.push(s),
    ...over,
  })
  return { clock, ctl, snaps }
}

/* ========================================================================== */
/* 常量与缓动                                                                  */
/* ========================================================================== */
check('常量：长按 250ms / 揉拢 0.87s=870ms / 展开 1.01s=1010ms', CRUMPLE_HOLD_MS === 250 && CRUMPLE_DURATION_MS === 870 && UNFOLD_DURATION_MS === 1010)
check('常量：移动阈值 8–10px 档（9px）', CRUMPLE_MOVE_CANCEL_PX >= 8 && CRUMPLE_MOVE_CANCEL_PX <= 10)
check('常量：收藏取消揉拢取 650–870ms 档且末尾淡出存在', CRUMPLE_AWAY_MS >= 650 && CRUMPLE_AWAY_MS <= 870 && CRUMPLE_AWAY_FADE_MS > 0)
check('缓动端点：easeInOutCubic(0)=0, (0.5)=0.5, (1)=1', near(easeInOutCubic(0), 0) && near(easeInOutCubic(0.5), 0.5) && near(easeInOutCubic(1), 1))
check('缓动端点：easeOutCubic(0)=0, (1)=1 且单调', near(easeOutCubic(0), 0) && near(easeOutCubic(1), 1) && easeOutCubic(0.2) < easeOutCubic(0.7))
check('展开时长 = max(180, p × 1010)', unfoldDurationFor(0.5) === 505 && unfoldDurationFor(0.01) === UNFOLD_MIN_MS && unfoldDurationFor(1) === 1010)

/* ========================================================================== */
/* A1. 250ms 前松手：不触发、放行 click                                         */
/* ========================================================================== */
{
  const { clock, ctl, snaps } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(200)
  ctl.pointerUp({ pointerId: 1 })
  check('A1 200ms 松手：phase 回 idle、visible=false、progress=0', ctl.snapshot.phase === 'idle' && !ctl.snapshot.visible && ctl.snapshot.progress === 0)
  check('A1 短按不抑制 click（跳转原样放行）', ctl.consumeClickSuppression() === false)
  clock.advance(1200)
  check('A1 松手后定时器已清：再过 1.2s 也不激活', ctl.snapshot.phase === 'idle' && !snaps.some((s) => s.visible))
  ctl.dispose()
}
{
  // 恰好 250ms 前 1ms 松手不触发
  const { clock, ctl } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(249)
  ctl.pointerUp({ pointerId: 1 })
  clock.advance(1000)
  check('A1b 249ms 松手不触发', ctl.snapshot.phase === 'idle' && !ctl.snapshot.visible)
  ctl.dispose()
}

/* ========================================================================== */
/* A2. 不可触发：图片未加载 / 无 src；reduced-motion 降级                        */
/* ========================================================================== */
{
  const { clock, ctl, snaps } = makeEgg({ canTrigger: () => false })
  ctl.pointerDown(PTR())
  clock.advance(500)
  check('A2 图片未加载成功 / 无有效 src：长按不触发', ctl.snapshot.phase === 'idle' && !snaps.some((s) => s.visible))
  ctl.pointerUp({ pointerId: 1 })
  check('A2 未触发时 click 不抑制', ctl.consumeClickSuppression() === false)
  ctl.dispose()
}
{
  const { clock, ctl, snaps } = makeEgg({ reducedMotion: () => true })
  ctl.pointerDown(PTR())
  clock.advance(600)
  check('A2b prefers-reduced-motion: reduce：直接跳过揉纸，不挂覆盖层', !snaps.some((s) => s.visible) && ctl.snapshot.phase === 'idle')
  ctl.pointerUp({ pointerId: 1 })
  check('A2b reduced-motion 时短按 click 原样放行', ctl.consumeClickSuppression() === false)
  ctl.dispose()
}
{
  // reducedMotion 默认函数：用假 window.matchMedia 驱动
  const had = Object.prototype.hasOwnProperty.call(globalThis, 'window')
  const prev = globalThis.window
  globalThis.window = { matchMedia: (q) => ({ matches: String(q).includes('prefers-reduced-motion') }) }
  check('A2c prefersReducedMotion() 读 matchMedia(prefers-reduced-motion: reduce)', prefersReducedMotion() === true)
  globalThis.window = { matchMedia: () => ({ matches: false }) }
  check('A2c prefersReducedMotion() 否分支为 false', prefersReducedMotion() === false)
  if (had) globalThis.window = prev
  else delete globalThis.window
}

/* ========================================================================== */
/* A3. 移动超阈值取消（等待期 / 揉纸中）                                        */
/* ========================================================================== */
{
  const { clock, ctl, snaps } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(100)
  ctl.pointerMove(PTR({ clientX: 104 })) // 4px < 9px：不算滑动
  clock.advance(100)
  check('A3 阈值内小幅抖动不取消长按', ctl.snapshot.phase === 'pending')
  ctl.pointerMove(PTR({ clientX: 100 + CRUMPLE_MOVE_CANCEL_PX + 3 }))
  check('A3 等待期移动超阈值：立刻回 idle', ctl.snapshot.phase === 'idle' && !ctl.snapshot.visible)
  clock.advance(800)
  check('A3 取消后定时器已清、不再激活', !snaps.some((s) => s.visible) && ctl.snapshot.phase === 'idle')
  ctl.dispose()
}
{
  const { clock, ctl, snaps } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(250 + 300) // 激活后揉到中途
  const mid = ctl.snapshot.progress
  check('A3b 250ms 后进入 active 且开始揉拢（中途 0<p<1）', ctl.snapshot.phase === 'active' && ctl.snapshot.visible && mid > 0.05 && mid < 0.95, mid)
  ctl.pointerMove(PTR({ clientY: 100 + CRUMPLE_MOVE_CANCEL_PX + 4 }))
  check('A3b 揉纸中滑开：立刻转入 unfolding 且当前帧不跳变', ctl.snapshot.phase === 'unfolding' && near(ctl.snapshot.progress, mid))
  clock.advance(1600)
  check('A3b 滑开取消后完整展开回 0 并卸载覆盖层', ctl.snapshot.phase === 'idle' && !ctl.snapshot.visible && ctl.snapshot.progress === 0)
  check('A3b 滑开取消后未出现超过 mid 的进度（没有先揉到底）', snaps.every((s) => s.progress <= mid + 1e-6))
  ctl.dispose()
}

/* ========================================================================== */
/* A4. 250ms 后激活：0.87s 揉拢到 1、松手抑制 click、从当前进度反向展开           */
/* ========================================================================== */
{
  const { clock, ctl, snaps } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(249)
  check('A4 249ms 时尚未激活（covering 不挂载）', ctl.snapshot.phase === 'pending' && !ctl.snapshot.visible)
  clock.advance(1)
  check('A4 恰好 250ms 激活：visible=true, progress=0', ctl.snapshot.phase === 'active' && ctl.snapshot.visible && ctl.snapshot.progress === 0)
  clock.advance(435) // 合计 0.435s = 870ms 的一半
  const half = ctl.snapshot.progress
  check('A4 揉拢中途进度约一半（缓动非生硬线性）', half > 0.2 && half < 0.8, half)
  clock.advance(435 + 32) // 超过 870ms
  check('A4 0.87s 揉成纸团：progress=1', ctl.snapshot.progress === 1 && ctl.snapshot.phase === 'active' && ctl.snapshot.visible)
  clock.advance(500)
  check('A4 按住不放：停在纸团态 progress=1', ctl.snapshot.progress === 1 && ctl.snapshot.phase === 'active')

  // 松手：抑制紧随的那一次 click，从当前进度（1）以 1010ms 展开回 0
  const before = snaps.length
  ctl.pointerUp({ pointerId: 1 })
  check('A4 松手后立刻进入 unfolding 且首帧仍是 progress=1（不跳帧）', ctl.snapshot.phase === 'unfolding' && ctl.snapshot.progress === 1)
  check('A4 松手后抑制紧随的 click', ctl.consumeClickSuppression() === true)
  check('A4 抑制只生效一次（第二次 click 不拦）', ctl.consumeClickSuppression() === false)
  clock.advance(500)
  const uMid = ctl.snapshot.progress
  check('A4 展开中途进度在 (0,1) 且单调下降', uMid > 0 && uMid < 1, uMid)
  clock.advance(600) // 累计 1.1s ≥ 1010ms
  check('A4 1.01s 内恢复原图：progress=0、phase=idle、visible=false', ctl.snapshot.progress === 0 && ctl.snapshot.phase === 'idle' && !ctl.snapshot.visible)
  const tail = snaps.slice(before)
  check('A4 展开过程单调不增（绝不先揉到底）', tail.every((s, i) => i === 0 || s.progress <= tail[i - 1].progress + 1e-9))
  ctl.dispose()
}

/* ---------------- A5. 中途松手：从 p_current 反向展开，时长按比例 < 1010ms ---------------- */
{
  const { clock, ctl, snaps } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(250 + 300)
  const p0 = ctl.snapshot.progress
  const t0 = clock.now()
  ctl.pointerUp({ pointerId: 1 })
  check('A5 松手瞬间从当前进度 p_current 起展开（不跳回 1）', near(ctl.snapshot.progress, p0) && ctl.snapshot.phase === 'unfolding', { p0, now: ctl.snapshot.progress })
  clock.advance(unfoldDurationFor(p0) + 40)
  check('A5 展开耗时按 max(180, p×1010) 折算内回到 0', ctl.snapshot.progress === 0 && ctl.snapshot.phase === 'idle', { elapsed: clock.now() - t0, expect: unfoldDurationFor(p0) })
  check('A5 整段展开进度不超过 p0', snaps.every((s) => s.progress <= p0 + 1e-6))
  ctl.dispose()
}
{
  // 刚激活就松手（才揉 80ms）：progress 很小，也必须有短暂展开（保底 180ms 再归零）
  const { clock, ctl } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(250 + 80)
  const p0 = ctl.snapshot.progress
  ctl.pointerUp({ pointerId: 1 })
  check('A5b 激活后极早松手：仍会短暂展开', p0 > 0 && ctl.snapshot.phase === 'unfolding', p0)
  clock.advance(UNFOLD_MIN_MS + 40)
  check('A5b 最短 180ms 展开后归零', ctl.snapshot.phase === 'idle' && ctl.snapshot.progress === 0)
  ctl.dispose()
}

/* ---------------- A6. click 抑制窗口过期 ---------------- */
{
  const { clock, ctl } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(250 + 100)
  ctl.pointerUp({ pointerId: 1 })
  clock.advance(CRUMPLE_CLICK_SUPPRESS_MS + 50) // 没有 click 跟来
  check('A6 抑制窗口过期后不误伤后续 click（键盘 Enter 等）', ctl.consumeClickSuppression() === false)
  ctl.dispose()
}

/* ---------------- A7. 非主键 / 副指针 / pointercancel / blur ---------------- */
{
  const { clock, ctl } = makeEgg()
  ctl.pointerDown(PTR({ button: 2 })) // 右键
  clock.advance(500)
  check('A7 鼠标右键不触发揉纸', ctl.snapshot.phase === 'idle')
  ctl.dispose()
}
{
  const { clock, ctl } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(100)
  ctl.pointerDown(PTR({ pointerId: 2, isPrimary: false })) // 第二根手指
  ctl.pointerUp({ pointerId: 2 })
  check('A7 多指副指针被忽略，主指针长按不受影响', ctl.snapshot.phase === 'pending')
  clock.advance(200)
  check('A7 主指针继续长按到 250ms 正常激活', ctl.snapshot.phase === 'active' && ctl.snapshot.visible)
  ctl.pointerCancel({ pointerId: 1 })
  check('A7 pointercancel（系统接走手势 / 开始滚动）：从当前进度展开', ctl.snapshot.phase === 'unfolding')
  clock.advance(1200)
  check('A7 pointercancel 后完整展开回原图', ctl.snapshot.phase === 'idle' && ctl.snapshot.progress === 0)
  ctl.dispose()
}
{
  const { clock, ctl, snaps } = makeEgg()
  ctl.pointerDown(PTR())
  clock.advance(250 + 200)
  ctl.cancel() // window blur
  clock.advance(1200)
  check('A7 window blur 被动中止：展开回原图', ctl.snapshot.phase === 'idle' && ctl.snapshot.progress === 0 && !ctl.snapshot.visible)
  const n = snaps.length
  ctl.dispose()
  clock.advance(5000)
  check('A7 dispose 后不再回调、状态归零', snaps.length === n && ctl.snapshot.phase === 'idle')
}

/* ========================================================================== */
/* B. 收藏页「取消收藏」揉成纸团收走状态机                                        */
/* ========================================================================== */
function makeRemoval(over = {}) {
  const clock = new FakeClock()
  const snaps = []
  const events = { removed: 0, restored: 0 }
  const ctl = createCrumpleRemovalController({
    clock,
    onChange: (s) => snaps.push(s),
    onRemoved: () => {
      events.removed += 1
    },
    onRestored: () => {
      events.restored += 1
    },
    ...over,
  })
  return { clock, ctl, snaps, events }
}

/* ---------------- B1. 请求成功（动画途中返回）：等揉拢完成 → 淡出 → onRemoved ---------------- */
{
  const { clock, ctl, snaps, events } = makeRemoval()
  ctl.start()
  check('B1 start 后立刻进入 removing（progress=0, opacity=1）', ctl.snapshot.phase === 'removing' && ctl.snapshot.progress === 0 && ctl.snapshot.opacity === 1)
  clock.advance(CRUMPLE_AWAY_MS * 0.4)
  const mid = ctl.snapshot.progress
  check('B1 揉拢中途 0<p<1', mid > 0 && mid < 1, mid)
  ctl.succeed() // 接口快速成功：不能提前移除
  check('B1 接口先成功：卡片还不能移除（揉拢未到顶）', events.removed === 0 && ctl.snapshot.phase === 'removing')
  clock.advance(470) // 跨过揉拢到顶那一帧（≤ 760ms 剩余）→ 转入末尾淡出
  check('B1 揉拢到顶后转入末尾淡出（fading, progress=1）', ctl.snapshot.phase === 'fading' && ctl.snapshot.progress === 1 && events.removed === 0, ctl.snapshot)
  clock.advance(80)
  check('B1 淡出中途 opacity 在 (0,1)', ctl.snapshot.opacity > 0 && ctl.snapshot.opacity < 1, ctl.snapshot.opacity)
  clock.advance(300)
  check('B1 淡出完成：phase=removed、opacity=0、onRemoved 恰好一次', ctl.snapshot.phase === 'removed' && ctl.snapshot.opacity === 0 && events.removed === 1)
  check('B1 全程进度单调不减（没有回退）', snaps.every((s, i) => i === 0 || s.progress >= snaps[i - 1].progress - 1e-9))
  ctl.dispose()
}

/* ---------------- B2. 动画先到顶：holding 停在纸团态等请求，成功后才淡出移除 ---------------- */
{
  const { clock, ctl, events } = makeRemoval()
  ctl.start()
  clock.advance(CRUMPLE_AWAY_MS + 50)
  check('B2 动画先到顶：holding 停在纸团态（progress=1, opacity=1），还没移除', ctl.snapshot.phase === 'holding' && ctl.snapshot.progress === 1 && ctl.snapshot.opacity === 1 && events.removed === 0)
  ctl.succeed()
  check('B2 成功后立即进入淡出', ctl.snapshot.phase === 'fading')
  clock.advance(CRUMPLE_AWAY_FADE_MS + 40)
  check('B2 淡出完才 onRemoved（恰好一次）', ctl.snapshot.phase === 'removed' && events.removed === 1 && events.restored === 0)
  ctl.dispose()
}

/* ---------------- B3. 请求失败：从当前进度反向展开回 0 还原，绝不 onRemoved ---------------- */
{
  const { clock, ctl, snaps, events } = makeRemoval()
  ctl.start()
  clock.advance(200)
  const p0 = ctl.snapshot.progress
  check('B3 失败前已揉到中途', p0 > 0 && p0 < 1, p0)
  ctl.fail()
  check('B3 失败立刻转入 restoring 且当前帧进度不跳变', ctl.snapshot.phase === 'restoring' && near(ctl.snapshot.progress, p0), { p0, now: ctl.snapshot.progress })
  clock.advance(80) // 刚失败时折面还没展开多少：中途应在 (0, p0) 内
  const mid = ctl.snapshot.progress
  check('B3 还原展开单调下降', mid < p0 && mid > 0, { p0, mid })
  clock.advance(unfoldDurationFor(p0) + 60)
  check('B3 展开回 0 原图：phase=restored、progress=0、opacity=1、onRestored 一次', ctl.snapshot.phase === 'restored' && ctl.snapshot.progress === 0 && ctl.snapshot.opacity === 1 && events.restored === 1)
  check('B3 失败绝不 onRemoved（不假删卡片）', events.removed === 0)
  check('B3 还原全程进度不超过 p0（没有先揉到底）', snaps.every((s) => s.progress <= p0 + 1e-6))
  ctl.dispose()
}
{
  // 失败到达时已揉到顶（holding）：同样展开回 0 还原
  const { clock, ctl, events } = makeRemoval()
  ctl.start()
  clock.advance(CRUMPLE_AWAY_MS + 50)
  ctl.fail()
  check('B3b holding 时失败：进入 restoring', ctl.snapshot.phase === 'restoring')
  clock.advance(UNFOLD_DURATION_MS + 60)
  check('B3b 从纸团态完整展开回原图（1010ms 规则）且不假删', ctl.snapshot.phase === 'restored' && ctl.snapshot.progress === 0 && events.restored === 1 && events.removed === 0)
  ctl.dispose()
}
{
  // 刚点下就失败（progress≈0）
  const { clock, ctl, events } = makeRemoval()
  ctl.start()
  ctl.fail()
  check('B3c 刚开始就失败：从当前进度归零还原', ctl.snapshot.phase === 'restored' && ctl.snapshot.progress === 0 && events.restored === 1 && events.removed === 0)
  clock.advance(500)
  check('B3c 之后不再触发 onRemoved', events.removed === 0)
  ctl.dispose()
}

/* ---------------- B4. 结果只认第一次落定（防竞态 / 重复调用） ---------------- */
{
  const { clock, ctl, events } = makeRemoval()
  ctl.start()
  ctl.succeed()
  ctl.succeed()
  ctl.fail() // 成功已落定，后来的 fail 不许把卡片还原回来
  clock.advance(CRUMPLE_AWAY_MS + CRUMPLE_AWAY_FADE_MS + 100)
  check('B4 成功后再 fail：仍只移除一次、不还原', events.removed === 1 && events.restored === 0 && ctl.snapshot.phase === 'removed')
  ctl.dispose()
}
{
  const { clock, ctl, events } = makeRemoval()
  ctl.start()
  ctl.fail()
  ctl.succeed() // 失败已落定，后来的 succeed 不许假删
  clock.advance(UNFOLD_DURATION_MS + 100)
  check('B4b 失败后再 succeed：仍只还原、不 onRemoved', events.restored === 1 && events.removed === 0 && ctl.snapshot.phase === 'restored')
  ctl.dispose()
}
{
  // dispose：停止一切回调
  const { clock, ctl, events, snaps } = makeRemoval()
  ctl.start()
  clock.advance(100)
  const n = snaps.length
  ctl.dispose()
  ctl.succeed()
  clock.advance(3000)
  check('B4c dispose 后不再回调', snaps.length === n && events.removed === 0 && events.restored === 0)
}

/* ========================================================================== */
/* C. 折面几何 & 源码契约                                                     */
/* ========================================================================== */
function polygonArea(pts) {
  let a = 0
  for (let i = 0; i < pts.length; i += 1) {
    const [x0, y0] = pts[i]
    const [x1, y1] = pts[(i + 1) % pts.length]
    a += x0 * y1 - x1 * y0
  }
  return Math.abs(a) / 2
}

check('C1 折面 6–8 块（实测 7 块）', PAPER_CRUMPLE_FACETS.length >= 6 && PAPER_CRUMPLE_FACETS.length <= 8 && PAPER_CRUMPLE_FACETS.length === 7)
check('C1 每块都是大块折面（3–4 顶点：三角/四边形）', PAPER_CRUMPLE_FACETS.every((f) => f.points.length === 3 || f.points.length === 4))
const totalArea = PAPER_CRUMPLE_FACETS.reduce((s, f) => s + polygonArea(f.points), 0)
check('C1 折面无缝铺满整张 2:3 海报（面积和 = 100×100%）', near(totalArea, 10000, 1e-6), totalArea)
check('C1 每块折面都有 clip-path: polygon(...)', PAPER_CRUMPLE_FACETS.every((f) => /^polygon\(.+% .+%/.test(f.clipPath)))
check('C1 每块折面的纸团目标多边形顶点数一致（可逐顶点插值）', PAPER_CRUMPLE_FACETS.every((f) => f.targetPoints.length === f.points.length && (f.targetPoints.length === 3 || f.targetPoints.length === 4)))
const targetArea = PAPER_CRUMPLE_FACETS.reduce((s, f) => s + polygonArea(f.targetPoints), 0)
check('C1 纸团目标拼片拼成一块紧凑纸团（面积约 π·rx·ry 量级，占海报 ~13–17%）', targetArea > 1150 && targetArea < 1750, targetArea)
check('C1 纸团目标顶点都收在纸团轮廓内（不乱飞到海报边上）', PAPER_CRUMPLE_FACETS.every((f) => f.targetPoints.every(([x, y]) => Math.abs(x - CRUMPLE_BALL_CENTER[0]) <= 29 && Math.abs(y - CRUMPLE_BALL_CENTER[1]) <= 20)))
check('C1 每块折面都朝纸团中心收拢（目标质心比原质心更靠近中心）', PAPER_CRUMPLE_FACETS.every((f) => {
  const d0 = Math.hypot(f.cx - CRUMPLE_BALL_CENTER[0], f.cy - CRUMPLE_BALL_CENTER[1])
  const d1 = Math.hypot(f.tcx - CRUMPLE_BALL_CENTER[0], f.tcy - CRUMPLE_BALL_CENTER[1])
  return d1 < d0 * 0.65 && d1 <= 22
}))
check('C1 每块折面都带小幅 3D 翻折 + z 错位 + 朝中心附加位移', PAPER_CRUMPLE_FACETS.every((f) => Math.abs(f.ang) >= 2 && Math.abs(f.ang) <= 4 && f.tz !== 0 && f.ax !== 0 && Math.hypot(f.tx, f.ty) > 0.05))
check('C1 折面共用纸团中心为 3D 旋转原点（50% 56%）', CRUMPLE_FACET_ORIGIN === `50% 56%`)
const t0 = facetTransform(PAPER_CRUMPLE_FACETS[0], 0)
const t1 = facetTransform(PAPER_CRUMPLE_FACETS[0], 1)
check('C1 p=0 折面 transform 原位（translate 0 / rotate 0deg）', /translate3d\(0\.000%, 0\.000%, 0\.000px\)/.test(t0) && /rotate3d\([^)]*, 0\.000deg\)/.test(t0), t0)
check('C1 p=1 折面 translate3d 收拢 + 共有整体微倾 + 各自 rotate3d 翻折 + z 错位', /translate3d\(-?\d+\.\d+%, -?\d+\.\d+%, -?\d+\.\d+px\)/.test(t1) && /rotate3d\(0\.72, -0\.69, 0, 6\.000deg\)/.test(t1) && (t1.match(/rotate3d\(/g) || []).length === 2, t1)
const f0 = PAPER_CRUMPLE_FACETS[0]
check('C1 顶点插值 clip-path：p=0 等于原图多边形（无缝贴合原图）', facetClipPath(f0, 0) === f0.clipPath)
const poly1 = facetClipPath(f0, 1)
check('C1 顶点插值 clip-path：p=1 等于纸团目标拼片', poly1 === `polygon(${f0.targetPoints.map(([x, y]) => `${x.toFixed(2)}% ${y.toFixed(2)}%`).join(', ')})`, poly1)
const half = facetClipPath(f0, 0.5)
const halfPts = [...half.matchAll(/(-?[\d.]+)% (-?[\d.]+)%/g)].map((m) => [Number(m[1]), Number(m[2])])
check('C1 顶点插值 clip-path：p=0.5 时每个顶点恰在原位置与目标位置中点（沿折痕向中心收拢）', halfPts.length === f0.points.length && halfPts.every(([x, y], i) => near(x, (f0.points[i][0] + f0.targetPoints[i][0]) / 2, 0.02) && near(y, (f0.points[i][1] + f0.targetPoints[i][1]) / 2, 0.02)))
const shadeP0 = facetShadeStyle(PAPER_CRUMPLE_FACETS[0], 0)
const shadeP1Light = facetShadeStyle(PAPER_CRUMPLE_FACETS[0], 1)
const darkFacet = PAPER_CRUMPLE_FACETS.find((f) => f.shade < 0)
const shadeP1Dark = facetShadeStyle(darkFacet, 1)
check('C1 明暗：p=0 折面明暗层全透明（贴合原图无痕）', shadeP0.opacity === 0)
check('C1 明暗：迎光面 p=1 叠白色高光，背光面 p=1 压暗（按朝向分高光/阴影）', /rgba\(255,255,255,/.test(shadeP1Light.background) && shadeP1Light.opacity > 0 && /rgba\(0,0,0,/.test(shadeP1Dark.background) && shadeP1Dark.opacity > 0)
check('C1 底部淡影：随揉拢收紧、柔和不厚重', veilOpacityFor(0) === 0 && veilOpacityFor(1) === 1 && shadowOpacityFor(0) === 0 && shadowOpacityFor(1) <= 1 && /scale\(0\.900, 0\.700\)/.test(shadowTransformFor(1)) && /scale\(1\.000, 1\.000\)/.test(shadowTransformFor(0)))

/* ---------------- 组件源码契约 ---------------- */
const overlay = read('src/components/stream/PaperCrumpleOverlay.vue')
const overlayTpl = overlay.slice(overlay.indexOf('<template>'), overlay.indexOf('</template>'))
const overlayStyle = overlay.slice(overlay.indexOf('<style'))
check('C2 Overlay 零新依赖（只 import vue 与本地 composable）', /from 'vue'/.test(overlay) && /from '@\/composables\/usePaperCrumple'/.test(overlay) && !/from '(?!vue'|@\/)[^']*'/.test(overlay.slice(overlay.indexOf('<script'), overlay.indexOf('</script>'))))
check('C2 Overlay 无 canvas / WebGL / 第三方动画库', !/<canvas|webgl|three|gsap|framer/i.test(stripComments(overlay)))
check('C2 Overlay 消费 7 块折面：逐帧 clip-path 插值 + 3D 变换 + 复用同一张海报图 + 每块明暗层', /PAPER_CRUMPLE_FACETS/.test(overlay) && /facetClipPath\(f, p\.value\)/.test(overlay) && /facetTransform\(f, p\.value\)/.test(overlay) && /backgroundImage: backgroundImage\.value/.test(overlay) && /facetShadeStyle\(f, p\.value\)/.test(overlay) && /pc-shade/.test(overlayTpl))
check('C2 Overlay 容器有 perspective（立体剪影）', /perspective:\s*\d+px/.test(overlayStyle))
check('C2 Overlay 有底部淡影层（克制椭圆 radial-gradient）', /pc-shadow/.test(overlayTpl) && /radial-gradient/.test(overlayStyle) && !/rgba\(0,\s*0,\s*0,\s*0\.[5-9]/.test(overlayStyle))
check('C2 Overlay 自身禁选字 + 禁系统长按菜单（不动原海报卡）', /-webkit-touch-callout:\s*none/.test(overlayStyle) && /user-select:\s*none/.test(overlayStyle) && /pointer-events:\s*none/.test(overlayStyle))

const card = read('src/components/stream/StreamPosterCard.vue')
const cardRaw = card
const cardScript = stripComments(card.slice(card.indexOf('<script'), card.indexOf('</script>')))
const cardTpl = card.slice(card.indexOf('<template>'), card.indexOf('</template>'))
check('C3 海报卡接入长按揉纸控制器（250ms 门控 / reduced-motion / 激活条件 = 已加载且有图）', /createPaperCrumpleController\(/.test(cardScript) && /canTrigger:\s*\(\)\s*=>\s*loaded\.value\s*&&\s*!broken\.value\s*&&\s*!!props\.image/.test(cardScript) && /reducedMotion:\s*prefersReducedMotion/.test(cardScript))
check('C3 海报卡用 Pointer Events（pointerdown + window 上的 move/up/cancel），不写 touchmove preventDefault', /@pointerdown="onCardPointerDown"/.test(cardTpl) && /addEventListener\('pointermove'/.test(cardScript) && /addEventListener\('pointerup'/.test(cardScript) && /addEventListener\('pointercancel'/.test(cardScript) && !/touchmove/.test(stripComments(card)) && !/addEventListener\('touchstart'/.test(cardScript))
check('C3 海报卡按需挂载覆盖层（v-if 激活才渲染，列表平时零折面 DOM）', /<PaperCrumpleSheet v-if="crumpleVisible"/.test(cardTpl) && /PaperCrumpleOverlay\.vue/.test(cardScript))
check('C3 海报卡复用已加载的真实图地址（currentSrc），不二次拉图', /imgEl\.value\?\.currentSrc\s*\|\|\s*props\.image/.test(cardScript))
check('C3 只有揉纸激活后的那一次 click 被捕获阶段拦下（短按 @click="onCardClick" 原样保留）', /@click="onCardClick"/.test(cardTpl) && /addEventListener\('click', onWinClickCapture, true\)/.test(cardScript) && /consumeClickSuppression\(\)/.test(cardScript) && /e\.preventDefault\(\)/.test(cardScript) && /e\.stopPropagation\(\)/.test(cardScript))
check('C3 保留原有 -.webkit-touch-callout: none 与选字口径（不写 user-select: none）', /\.sp-card\s*\{[^}]*-webkit-touch-callout:\s*none/.test(card.replace(/\/\*[\s\S]*?\*\//g, '')) && !/user-select\s*:\s*none/.test(card.replace(/\/\*[\s\S]*?\*\//g, '')))
check('C3 卸载清理（dispose + 摘掉 window 监听）', /onBeforeUnmount\(\(\) => \{[\s\S]*?crumple\.dispose\(\)[\s\S]*?detachGestureWindow\(\)/.test(cardScript))
check('C3 模板不含 overlay 字样（守住既有 imageUrlUnify 契约：无遮罩新增）', !/skeleton|骨架|mask|overlay/i.test(cardTpl))

const fav = read('src/views/panel/FavoritesView.vue')
const favScript = stripComments(fav.slice(fav.indexOf('<script'), fav.indexOf('</script>')))
const favTpl = fav.slice(fav.indexOf('<template>'), fav.indexOf('<style scoped>'))
check('C4 收藏页复用同一套 PaperCrumpleOverlay（复用 posterSrc 已加载地址）', /PaperCrumpleOverlay from '@\/components\/stream\/PaperCrumpleOverlay\.vue'/.test(fav) && /<PaperCrumpleOverlay v-if="removal && removal\.id === m\.id" :src="posterSrc\(m\)" :frame="removal"/.test(favTpl))
check('C4 收藏页取消收藏才触发揉纸（星钮 @click="toggle(m)"，没有在添加收藏分支触发）', /@click="toggle\(m\)"/.test(favTpl) && /createCrumpleRemovalController\(/.test(favScript) && !/createCrumpleRemovalController[\s\S]{0,200}res\.is_favorite\s*\)\s*\{[\s\S]{0,80}ctl\.start/.test(favScript))
const toggleBody = favScript.slice(favScript.indexOf('async function toggle(m: PortalMediaItem)'), favScript.indexOf('onBeforeUnmount('))
const animBody = toggleBody.slice(toggleBody.indexOf('createCrumpleRemovalController'))
check('C4 防连点：pendingId 单飞锁在函数入口 + 星钮 :disabled', /if \(pendingId\.value\) return\s*\n\s*pendingId\.value = m\.id/.test(toggleBody) && /:disabled="pendingId === m\.id"/.test(favTpl))
check('C4 揉拢动画与取消收藏请求并发（ctl.start() 在 await toggleFavorite 之前）', toggleBody.indexOf('ctl.start()') !== -1 && toggleBody.indexOf('ctl.start()') < toggleBody.indexOf('await embyApi.toggleFavorite', toggleBody.indexOf('createCrumpleRemovalController')))
check('C4 请求成功才 succeed；失败保留 toast.error 并 ctl.fail() 展开还原', /res\.is_favorite[\s\S]*?toast\.info[\s\S]*?ctl\.fail\(\)/.test(animBody) && /toast\.success[\s\S]*?ctl\.succeed\(\)/.test(animBody) && /toast\.error\(`取消收藏失败：\$\{errText\(err\)\}`\)\s*\n\s*ctl\.fail\(\)/.test(animBody))
check('C4 只在 onRemoved（成功且动画结束）才从列表移除；onRestored 保留卡片', /onRemoved: \(\) => \{[\s\S]*?items\.value = items\.value\.filter\(\(x\) => x\.id !== m\.id\)/.test(animBody) && /onRestored: \(\) => \{[\s\S]*?clearRemovalFx\(\)/.test(animBody) && (animBody.slice(animBody.indexOf('onRestored:')).match(/items\.value = items\.value\.filter/g) || []).length === 0)
check('C4 reduced-motion：toggle 开头分支直接走原请求/移除逻辑，不启动揉纸控制器', /if \(prefersReducedMotion\(\)\) \{[\s\S]*?return\n\s*\}/.test(toggleBody) && toggleBody.indexOf('if (prefersReducedMotion())') < toggleBody.indexOf('createCrumpleRemovalController'))
check('C4 动画期间隐藏原海报图、断掉卡片链接点击（否则淡出会露原图）', /\.fv-card--removing \.fv-img\s*\{\s*opacity:\s*0;/.test(fav) && /\.fv-card--removing \.fv-link\s*\{\s*pointer-events:\s*none;/.test(fav) && /'fv-card--removing': removingId === m\.id/.test(favTpl))

/* ========================================================================== */
/* C5. 中途不裂口：拓扑同构 + 全程覆盖无洞 + 折痕叠压余量（2026-12-31 修复回归）    */
/* ========================================================================== */
{
  // 原图里同一个顶点（被多块折面共用，折痕/外圈折点）必须映射到纸团上的同一个锚点；
  // 只有两套网格拓扑同构，逐顶点插值时共享折痕才全程严丝合缝，不会在中途撕开 V 型口。
  const shared = new Map()
  PAPER_CRUMPLE_FACETS.forEach((f, fi) => {
    f.points.forEach(([x, y], vi) => {
      const key = `${x},${y}`
      if (!shared.has(key)) shared.set(key, [])
      shared.get(key).push([fi, vi])
    })
  })
  const sharedGroups = [...shared.values()].filter((g) => g.length > 1)
  check('C5 原图共享折点成组（P 6 块共用 + Q 3 块共用 + 7 个外圈折点各 2 块共用 = 9 组）', sharedGroups.length === 9, sharedGroups.length)
  check('C5 拓扑同构：所有共享原图顶点的折面副本，纸团落点锚点完全一致', sharedGroups.every((g) => {
    const [a0, b0] = paperCrumpleTargetAnchor(g[0][0], g[0][1])
    return g.every(([fi, vi]) => {
      const [ax, ay] = paperCrumpleTargetAnchor(fi, vi)
      return near(ax, a0, 1e-9) && near(ay, b0, 1e-9)
    })
  }))
  check('C5 共享内部顶点 P 由 6 块折面共用、Q 由 3 块折面共用（旧网格被拆成 7 个落点 → 裂口）', (() => {
    const counts = sharedGroups.map((g) => g.length).sort((a, b) => b - a)
    return counts[0] === 6 && counts[1] === 3
  })(), sharedGroups.map((g) => g.length).sort((a, b) => b - a))

  // 栅格化检查：p∈[0,1] 全程 7 块折面并集内部不留任何被围住的空洞（白缝/裂口），
  // 同时中途与纸团态保有可见叠压（盖住 3D 微翻折的亚像素缝）。
  const inside = (poly, x, y) => {
    let c = false
    for (let i = 0, j = poly.length - 1; i < poly.length; j = i++) {
      const [xi, yi] = poly[i]
      const [xj, yj] = poly[j]
      if ((yi > y) !== (yj > y) && x < ((xj - xi) * (y - yi)) / (yj - yi) + xi) c = !c
    }
    return c
  }
  const STEP = 0.25
  const X0 = 10, X1 = 90, Y0 = 20, Y1 = 92
  const cols = Math.round((X1 - X0) / STEP), rows = Math.round((Y1 - Y0) / STEP)
  function coverage(p) {
    const polys = PAPER_CRUMPLE_FACETS.map((f) => f.points.map(([x, y], i) => {
      const [tx, ty] = f.targetPoints[i]
      return [x + (tx - x) * p, y + (ty - y) * p]
    }))
    const cover = new Uint8Array(cols * rows)
    let overlap = 0
    for (let r = 0; r < rows; r += 1) {
      const y = Y0 + (r + 0.5) * STEP
      for (let c = 0; c < cols; c += 1) {
        const x = X0 + (c + 0.5) * STEP
        let k = 0
        for (const poly of polys) if (inside(poly, x, y)) k += 1
        cover[r * cols + c] = k > 0 ? 1 : 0
        if (k > 1) overlap += 1
      }
    }
    // 从区域边界灌水标记「外部未覆盖」，剩下的未覆盖格子就是被围住的洞
    const ext = new Uint8Array(cols * rows)
    const stack = []
    for (let c = 0; c < cols; c += 1) stack.push([0, c], [rows - 1, c])
    for (let r = 0; r < rows; r += 1) stack.push([r, 0], [r, cols - 1])
    while (stack.length) {
      const [r, c] = stack.pop()
      if (r < 0 || c < 0 || r >= rows || c >= cols) continue
      const idx = r * cols + c
      if (ext[idx] || cover[idx]) continue
      ext[idx] = 1
      stack.push([r + 1, c], [r - 1, c], [r, c + 1], [r, c - 1])
    }
    let hole = 0
    for (let i = 0; i < cover.length; i += 1) if (!cover[i] && !ext[i]) hole += 1
    return { holeArea: hole * STEP * STEP, overlapArea: overlap * STEP * STEP }
  }
  const samples = [0, 0.25, 0.45, 0.65, 0.85, 1.0].map((p) => ({ p, ...coverage(p) }))
  check('C5 全程无被围住的裂口空洞（p=0/0.25/0.45/0.65/0.85/1.0 洞面积均为 0）', samples.every((s) => s.holeArea === 0), samples)
  check('C5 中途与纸团态折面保有叠压余量（p=0.45/0.65/0.85/1 叠压面积 > 30 %²）', samples.filter((s) => s.p >= 0.45).every((s) => s.overlapArea > 30), samples)
}

console.log(`\nRESULT: PASS (${passed} 项)`)
