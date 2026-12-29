// PWA 图标 / manifest / iOS standalone 安全区壳契约（2026-12-29）
// 运行：cd user_frontend && node tests/pwaShell.test.mjs
//
// 事故背景：
//   - 生产 nginx 日志持续出现 /apple-touch-icon*.png 404：iOS 固定探测站点根路径
//     （含 -precomposed 与 120/152/167/180 分尺寸），文件此前只在 public/icons/ 下。
//   - 生产 nginx 把 /manifest.webmanifest 发成 application/octet-stream + nosniff
//     （未给 .webmanifest 登记 MIME），链接改指 /manifest.json（application/json）。
//   - Chrome 130+ 控制台警告 apple-mobile-web-app-capable 已弃用，须补标准名。
//   - 营销页顶栏 / iPad 双胶囊顶栏 / 横屏底部浮坞 / 弹窗四边缺安全区让位。
// 本测试只读仓库文件，不依赖网络与浏览器。
import assert from 'node:assert/strict'
import { existsSync, readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')
const buf = (p) => readFileSync(join(ROOT, p))

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/** 读 PNG IHDR：宽、高、色彩类型（0 灰度 / 2 RGB / 6 RGBA） */
function pngInfo(p) {
  const b = buf(p)
  assert.equal(b.subarray(0, 8).toString('hex'), '89504e470d0a1a0a', `${p} 须是合法 PNG 签名`)
  assert.equal(b.subarray(12, 16).toString('ascii'), 'IHDR', `${p} 首个块须为 IHDR`)
  return { w: b.readUInt32BE(16), h: b.readUInt32BE(20), colorType: b.readUInt8(25) }
}

/* ---------- 1. manifest：JSON 合法、字段齐全、双文件一致 ---------- */
const webmanifestText = read('public/manifest.webmanifest')
const manifestJsonText = read('public/manifest.json')
check('M1 manifest.webmanifest 是合法 JSON', (() => { try { JSON.parse(webmanifestText); return true } catch { return false } })())
const manifest = JSON.parse(webmanifestText)
check('M2 manifest.json 与 manifest.webmanifest 逐字节一致', webmanifestText === manifestJsonText)
check('M3 name / short_name 为 Aetrix', manifest.name === 'Aetrix' && manifest.short_name === 'Aetrix')
check('M4 lang=zh-CN、scope=/、start_url=/library', manifest.lang === 'zh-CN' && manifest.scope === '/' && manifest.start_url === '/library')
check('M5 display=standalone，含背景色与主题色', manifest.display === 'standalone' && /^#[0-9a-f]{6}$/i.test(manifest.background_color) && /^#[0-9a-f]{6}$/i.test(manifest.theme_color))
const anyIcons = (manifest.icons || []).filter((i) => (i.purpose || 'any').split(/\s+/).includes('any'))
const maskableIcons = (manifest.icons || []).filter((i) => (i.purpose || '').split(/\s+/).includes('maskable'))
check('M6 icons 同时含 any（192 + 512）与 maskable（512）',
  anyIcons.some((i) => i.sizes === '192x192') && anyIcons.some((i) => i.sizes === '512x512') &&
  maskableIcons.some((i) => i.sizes === '512x512'))

/* ---------- 2. manifest 引用的图标真实存在且尺寸精确 ---------- */
for (const icon of manifest.icons || []) {
  const file = join('public', icon.src.replace(/^\//, ''))
  check(`I1 ${icon.src} 文件存在`, existsSync(join(ROOT, file)))
  const info = pngInfo(file)
  check(`I2 ${icon.src} 尺寸 ${icon.sizes} 精确匹配（实为 ${info.w}x${info.h}）`,
    icon.sizes === `${info.w}x${info.h}` && icon.type === 'image/png')
}

/* ---------- 3. 根路径 apple-touch 图标（iOS 固定探测路径） ---------- */
const SIZES = [120, 152, 167, 180]
for (const s of SIZES) {
  for (const suffix of ['', '-precomposed']) {
    const p = `public/apple-touch-icon-${s}x${s}${suffix}.png`
    check(`A1 ${p} 存在`, existsSync(join(ROOT, p)))
    const info = pngInfo(p)
    check(`A2 ${p} 为 ${s}x${s} 且不透明（RGB/RGBA 无 alpha 通道：colorType=${info.colorType}）`,
      info.w === s && info.h === s && info.colorType === 2)
  }
}
for (const p of ['public/apple-touch-icon.png', 'public/apple-touch-icon-precomposed.png']) {
  check(`A3 ${p} 存在`, existsSync(join(ROOT, p)))
  const info = pngInfo(p)
  check(`A4 ${p} 为 180x180 不透明`, info.w === 180 && info.h === 180 && info.colorType === 2)
}
const main180 = buf('public/apple-touch-icon.png')
for (const p of ['public/apple-touch-icon-precomposed.png', 'public/apple-touch-icon-180x180.png', 'public/apple-touch-icon-180x180-precomposed.png']) {
  check(`A5 ${p} 与主图标同源同字节`, Buffer.compare(main180, buf(p)) === 0)
}
check('A6 根图标与 public/icons/apple-touch-icon.png 同源', Buffer.compare(main180, buf('public/icons/apple-touch-icon.png')) === 0)

/* ---------- 4. index.html：meta / link 契约 ---------- */
const html = read('index.html')
check('H1 lang=zh-CN', /<html[^>]*\blang="zh-CN"/.test(html))
const viewportMatches = html.match(/<meta\s+name="viewport"[^>]*>/g) || []
check('H2 viewport 唯一且含 viewport-fit=cover', viewportMatches.length === 1 && /viewport-fit=cover/.test(viewportMatches[0]))
const manifestLinks = html.match(/<link\s+rel="manifest"[^>]*>/g) || []
check('H3 manifest 链接唯一并指向 /manifest.json（生产 MIME 正确）',
  manifestLinks.length === 1 && /href="\/manifest\.json"/.test(manifestLinks[0]))
check('H4 含 mobile-web-app-capable=yes（Chrome 标准名）', /<meta\s+name="mobile-web-app-capable"\s+content="yes"\s*\/?>/.test(html))
check('H5 含 apple-mobile-web-app-capable / title / status-bar-style',
  /<meta\s+name="apple-mobile-web-app-capable"\s+content="yes"/.test(html) &&
  /<meta\s+name="apple-mobile-web-app-title"\s+content="Aetrix"/.test(html) &&
  /<meta\s+name="apple-mobile-web-app-status-bar-style"\s+content="black-translucent"/.test(html))
const themeMetas = html.match(/<meta\s+name="theme-color"[^>]*>/g) || []
check('H6 theme-color 唯一（由预套用脚本与 useTheme 按深浅实时改写，避免 media 双条与手选主题打架）',
  themeMetas.length === 1 && /content="#0c0a09"/.test(themeMetas[0]))
check('H7 预套用脚本会把 theme-color 改为浅色 #f5f1ea', html.includes("meta.setAttribute('content', '#f5f1ea')"))
const touchLinks = html.match(/<link\s+rel="apple-touch-icon"[^>]*>/g) || []
check('H8 含分尺寸 apple-touch-icon 链接（180/167/152/120）与默认根图标',
  [180, 167, 152, 120].every((s) => touchLinks.some((l) => l.includes(`sizes="${s}x${s}"`) && l.includes(`/apple-touch-icon-${s}x${s}.png`))) &&
  touchLinks.some((l) => /rel="apple-touch-icon"\s+href="\/apple-touch-icon\.png"/.test(l)))
check('H9 不再引用旧 /icons/apple-touch-icon.png 作为主链接（文件仍在但根路径优先）',
  !touchLinks.some((l) => l.includes('/icons/apple-touch-icon.png')))

/* ---------- 5. 安全区契约：顶栏 / 底坞 / 弹窗 / 营销导航 ---------- */
const has = (file, re, msg) => check(msg, re.test(read(file)))
has('src/components/AppHeader.vue', /\.app-header\s*\{[^}]*padding-top:\s*env\(safe-area-inset-top/, 'S1 AppHeader 顶部安全区')
has('src/components/AppHeader.vue', /\.header-container\s*\{[^}]*padding:\s*0\s+max\(1\.25rem,\s*env\(safe-area-inset-right[\s\S]*?env\(safe-area-inset-left/, 'S2 AppHeader 横屏侧安全区')
has('src/components/ax/AxTopBar.vue', /padding:\s*env\(safe-area-inset-top\)\s+max\(16px,\s*env\(safe-area-inset-right[\s\S]*?env\(safe-area-inset-left/, 'S3 AxTopBar 顶/侧安全区')
has('src/styles/v4-paper.css', /\.v4-tabbar\s*\{[^}]*bottom:\s*calc\(10px \+ env\(safe-area-inset-bottom\)\)[\s\S]*?left:\s*calc\(12px \+ env\(safe-area-inset-left[\s\S]*?right:\s*calc\(12px \+ env\(safe-area-inset-right/, 'S4 v4-tabbar 底/侧安全区')
has('src/components/stream/StreamBottomNav.vue', /\.sbn\s*\{[^}]*left:\s*calc\(12px \+ env\(safe-area-inset-left[\s\S]*?right:\s*calc\(12px \+ env\(safe-area-inset-right[\s\S]*?bottom:\s*calc\(env\(safe-area-inset-bottom\) \+ 10px\)/, 'S5 StreamBottomNav 底/侧安全区')
has('src/components/ax/AxAccountDock.vue', /\.uad\s*\{[^}]*left:\s*calc\(12px \+ env\(safe-area-inset-left[\s\S]*?bottom:\s*calc\(env\(safe-area-inset-bottom\) \+ 10px\)/, 'S6 AxAccountDock 底/侧安全区')
has('src/components/stream/StreamTopbar.vue', /padding:\s*calc\(14px \+ env\(safe-area-inset-top[\s\S]*?env\(safe-area-inset-left/, 'S7 StreamTopbar 顶/侧安全区（iPad/横屏）')
has('src/components/ui/Modal.vue', /\.modal-container\s*\{[^}]*padding:\s*max\(1rem,\s*env\(safe-area-inset-top[\s\S]*?env\(safe-area-inset-right[\s\S]*?env\(safe-area-inset-bottom[\s\S]*?env\(safe-area-inset-left/, 'S8 Modal 四边安全区')
has('src/components/panel/DetailTopPill.vue', /top:\s*calc\(env\(safe-area-inset-top,\s*0px\) \+ 20px\)[\s\S]*?right:\s*max\(16px,\s*env\(safe-area-inset-right/, 'S9 DetailTopPill 顶/侧安全区')
has('src/views/marketing/LandingView.vue', /\.landing-nav\s*\{[^}]*padding-top:\s*env\(safe-area-inset-top/, 'S10 落地页桌面胶囊导航顶部安全区')
has('src/views/marketing/LandingView.vue', /\.m-nav\s*\{[^}]*top:\s*calc\(16px \+ env\(safe-area-inset-top[\s\S]*?left:\s*calc\(12px \+ env\(safe-area-inset-left[\s\S]*?right:\s*calc\(12px \+ env\(safe-area-inset-right/, 'S11 落地页手机顶栏顶/侧安全区')
has('src/views/marketing/PricingView.vue', /\.pricing-nav\s*\{[^}]*padding-top:\s*env\(safe-area-inset-top/, 'S12 定价页胶囊导航顶部安全区')

/* ---------- 5b. 片库首页无 Hero 空态/错误态让位右上浮动胶囊 ---------- */
// 背景：/library 首页默认不垫顶（Hero 通顶、浮胶囊压 Hero），但空库/整页错误
// 时没有 Hero，空态文案直接顶到右上 DetailTopPill 下面被压住（390×844 实拍）。
// 口径：无 Hero 时整块 .sl-content 垫 safe-area + 64；有 Hero 时不垫。
const home = read('src/views/panel/StreamHomeView.vue')
check('L1 片库首页 .sl-content 仅在无 Hero 且 heroStatus 非 pending 时挂 sl-content--no-hero（冷启动等 Hero 期间不先垫顶再撤）',
  /<div class="sl-content"\s+:class="\{ 'sl-content--no-hero': !heroItems\.length && heroStatus !== 'pending' \}">/.test(home))
check('L2 手机端（≤767px）.sl-content--no-hero 垫顶 = calc(env(safe-area-inset-top, 0px) + 64px)（随刘海高度自适应）',
  /@media\s*\(max-width:\s*767px\)\s*\{[\s\S]*?\.sl-content--no-hero\s*\{[^}]*padding-top:\s*calc\(env\(safe-area-inset-top,\s*0px\)\s*\+\s*64px\)/.test(home))
check('L3 无 Hero 手机端 .sl-error 上外边距收为 24px（不再叠 60px 把空态推得过低）',
  /\.sl-content--no-hero\s+\.sl-error\s*\{[^}]*margin-top:\s*24px/.test(home))
check('L4 撤掉 .sl-events:first-child 局部垫顶（空活动 div 会被 :empty 隐藏而失效，留着还会与整块垫顶叠加）',
  !/\.sl-content\s*>\s*\.sl-events:first-child\s*\{/.test(home))
{
  const pill = read('src/components/panel/DetailTopPill.vue')
  const topOff = Number((pill.match(/top:\s*calc\(env\(safe-area-inset-top,\s*0px\)\s*\+\s*(\d+)px\)/) || [])[1])
  const padY = Number((pill.match(/\.dtp\s*\{[^}]*padding:\s*(\d+)px/) || [])[1])
  const btnH = Number((pill.match(/\.dtp__btn\s*\{[^}]*height:\s*(\d+)px/) || [])[1])
  const pillBottom = topOff + padY * 2 + btnH + 2 // 上下边框各 1px
  check(`L5 胶囊底边 = safe + ${pillBottom}px < 留存 64px（零重叠余量 ${64 - pillBottom}px）`,
    topOff === 20 && padY === 3 && btnH === 32 && pillBottom < 64)
}

/* ---------- 6. standalone 壳质感（克制范围：无 SW、不禁选字） ---------- */
const css = read('src/styles/index.css')
check('C1 全局已去 iOS 点击高亮', /-webkit-tap-highlight-color:\s*transparent/.test(css))
check('C2 仅 standalone 下关纵向回弹（普通浏览器下拉刷新不受影响）',
  /@media\s*\(display-mode:\s*standalone\)\s*\{[^}]*overscroll-behavior-y:\s*none/.test(css))
check('C3 未引入 Service Worker 离线缓存', !/serviceWorker\s*\.register/.test(read('src/main.ts')))

console.log(`\nALL PASS (${passed} checks)`)
