// 七彩棱镜主钮 · 真机 iOS 契约（2026-12-14）
// 运行：cd user_frontend && node tests/prismRingIos.test.mjs
//
// 事故（IMG_4353，2026-12-14 用户 iPhone · Safari · 深色）：
//   详情页「立即播放」深色版的 2px 七彩描边整条不渲染，只剩一条灰紫暗框。
//   代码用的是 ::before + -webkit-mask-composite: xor / mask-composite: exclude 环切
//   （本仓 2026-11-18 texture-tokens-3 批统一做的口径），真机上不成立；
//   另外 StreamHero 浅色版的 background 简写首层写的是颜色值 var(--ax-l-surface)，
//   按规范整条声明被丢弃，白底与彩虹边一起没了（Chrome 实测边零饱和像素）。
//
// 现口径（三颗主钮同一套配方，改一处就要三处一起改）：
//   环 ＝ ::before，边框宽＝环宽 + background-clip: border-area（iOS 18.2+／Chrome 150+），
//        彩虹只画在边框区，绝不铺到钮面（否则会透过半透玻璃盘晕染成色块，#309 返工同坑）；
//        老内核 @supports not 兜底用 mask 环切（长手写，避开简写重置 mask-composite）。
//   面 ＝ ::after，inset 取边框宽、圆角＝外壳圆角−边框宽，半透黑玻璃 + 顶部内高光；
//        模糊（backdrop-filter）留在钮上——真机已验证可用的用法。
//   层叠 ：钮 z-index:0 自成层叠上下文，两个伪元素为负 z，图标/文字永远在最上。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function blockOf(text, sel) {
  const m = text.match(new RegExp(`\\.${sel}(?![\\w-])[^{]*\\{([^}]*)\\}`))
  return m ? m[1] : ''
}

/* ---------- 1. AxButton 深色主钮（落地页首屏「免费注册」/ 各深色面主钮） ---------- */
const btn = read('src/components/ax/AxButton.vue')
const btnDark = blockOf(btn, 'ax-btn--primary.ax-btn--dark')
const btnRing = (btn.match(/\.ax-btn--primary\.ax-btn--dark::before\s*\{([^}]*)\}/) || [])[1] || ''
const btnPlate = (btn.match(/\.ax-btn--primary\.ax-btn--dark::after\s*\{([^}]*)\}/) || [])[1] || ''
check('P1 深色主钮钮面透明（无彩虹 border-box 整面铺底、无玻璃整面）',
  /background:\s*transparent/.test(btnDark) && !btnDark.includes('var(--ax-rainbow)') && !btnDark.includes('border-box'))
check('P1 深色主钮保留玻璃模糊＋自成层叠上下文',
  btnDark.includes('backdrop-filter: var(--ax-glass-filter)') && btnDark.includes('z-index: 0'))
check('P1 环在 ::before：边框宽＝环宽＋border-box 原点＋负 z',
  btnRing.includes('border: var(--ax-rainbow-border-w) solid transparent') &&
  btnRing.includes('background-image: var(--ax-rainbow)') &&
  btnRing.includes('background-origin: border-box') && btnRing.includes('z-index: -1'))
check('P1 主路径 border-area（@supports 里关掉 mask 兜底）',
  /@supports \(background-clip: border-area\)[\s\S]{0,400}background-clip: border-area[\s\S]{0,200}mask-image: none/.test(btn))
check('P1 玻璃盘在 ::after（inset＝环宽／玻璃底／内高光／负 z）',
  btnPlate.includes('inset: var(--ax-rainbow-border-w)') && btnPlate.includes('var(--ax-glass-btn-d)') &&
  btnPlate.includes('inset 0 1px 0 rgba(255, 255, 255, 0.22)') && btnPlate.includes('z-index: -2'))
check('P1 深色主钮边框归零（环贴胶囊最外缘）', btnDark.includes('border-width: 0'))
check('P1 禁用态彩虹环一并退场',
  /\.ax-btn--primary\.ax-btn--dark:disabled::before\s*\{[^}]*display:\s*none/.test(btn))
const btnLight = (btn.match(/\n\.ax-btn--primary \{([^}]*)\}/) || [])[1] || ''
check('P1 浅色主钮白底＋彩虹边框（双层 background，首层为同色渐变）',
  btnLight.includes('var(--ax-l-surface), var(--ax-l-surface)) padding-box') &&
  btnLight.includes('var(--ax-rainbow) border-box') &&
  !btn.includes('.ax-btn--primary:not(.ax-btn--dark)::before'))

/* ---------- 2. 落地页首屏：只准换底图，不准写 background 简写 ---------- */
// background 简写会把环上的 background-clip / background-origin 一起重置，
// 彩虹就整块铺到钮面上（2026-12-14 截图实测「免费注册」变成彩虹块）。
const landing = read('src/views/marketing/LandingView.vue')
const heroRing = (landing.match(/\.hero-actions :deep\(\.ax-btn--primary\.ax-btn--dark\)::before\s*\{([^}]*)\}/) || [])[1] || ''
check('P2 落地页主钮环只覆盖 background-image（无 background 简写）',
  heroRing.includes('background-image: conic-gradient(') && !/(^|\n)\s*background:/.test(heroRing))

/* ---------- 3. 片库首页 Hero 播放钮 / 详情页播放主钮 ---------- */
const SITES = [
  ['src/components/stream/StreamHero.vue', '.stream-scope[data-stream-theme="dark"] .sh-play'],
  ['src/views/panel/MediaDetailView.vue', '.stream-scope[data-stream-theme="dark"] .md-btn--play'],
]
for (const [f, sel] of SITES) {
  const text = read(f)
  const esc = sel.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const ring = (text.match(new RegExp(esc + '::before\\s*\\{([^}]*)\\}')) || [])[1] || ''
  const plate = (text.match(new RegExp(esc + '::after\\s*\\{([^}]*)\\}')) || [])[1] || ''
  const face = (text.match(new RegExp(esc + '\\s*\\{([^}]*)\\}')) || [])[1] || ''
  check(`P3 ${f.split('/').pop()} 环只在边框区（边框宽＝环宽＋负 z＋彩虹底）`,
    ring.includes('solid transparent') && ring.includes('var(--ax-rainbow') &&
    ring.includes('background-origin: border-box') && ring.includes('z-index: -1') &&
    !ring.includes('background-clip: border-area'))
  check(`P3 ${f.split('/').pop()} 玻璃盘（负 z／玻璃底／inset＝环宽）`,
    plate.includes('z-index: -2') && plate.includes('var(--ax-glass-btn-d)') &&
    /inset:\s*(2px|var\(--ax-rainbow-border-w\))/.test(plate))
  check(`P3 ${f.split('/').pop()} 有 border-area 主路径＋mask 兜底`,
    /@supports \(background-clip: border-area\)/.test(text) && ring.includes('mask-composite: exclude'))
  check(`P3 ${f.split('/').pop()} 深色钮自身钮面透明（环/面全在伪元素上）`,
    /background:\s*transparent/.test(face) && face.includes('z-index: 0'))
  // 边框归零：定位子元素的包含块是内边距盒，留着透明边框会让环缩进 2px、
  // 外面多出一圈透背景的缝（详情页播放钮还挂着 overflow:hidden，负 inset 会被裁掉）
  check(`P3 ${f.split('/').pop()} 深色钮边框归零（环贴胶囊最外缘）`,
    face.includes('border-width: 0'))
}
// 详情页深色播放钮：底环＋流光两层渐变（任何一帧都是满圈七彩，不会半圈剩灰线）
const mdText = read('src/views/panel/MediaDetailView.vue')
const mdRing = (mdText.match(/\.stream-scope\[data-stream-theme="dark"\] \.md-btn--play::before\s*\{([^}]*)\}/) || [])[1] || ''
check('P3 详情页深色播放钮流光层引用 flow 令牌（200% 位移扫光）',
  mdRing.includes('var(--ax-rainbow-border-flow)') && mdRing.includes('background-size: 200% 100%'))

/* ---------- 4. Hero 浅色播放钮：首层不能是颜色值 ---------- */
check('P4 StreamHero 浅色播放钮双层背景首层为同色渐变（颜色值首层会被整条丢弃）',
  /background:\s*\n?\s*linear-gradient\(var\(--ax-l-surface\), var\(--ax-l-surface\)\) padding-box/.test(read('src/components/stream/StreamHero.vue')))

console.log(`\n通过 ${passed} 条`)
