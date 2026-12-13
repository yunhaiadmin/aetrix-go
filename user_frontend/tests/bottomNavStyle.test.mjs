// 底栏借鉴友站回归（2026-12-13 用户「借鉴友站」+ 录屏帧实测）：
// 片库图标四宫格、选中粉椭圆+品红字、深色胶囊、滚动收起为站标圆。
// 运行：cd user_frontend && node tests/bottomNavStyle.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const src = readFileSync(new URL('../src/components/stream/StreamBottomNav.vue', import.meta.url), 'utf8')

assert.match(src, /LayoutGrid/, '片库图标须四宫格')
assert.doesNotMatch(src, /Clapperboard/, '片库不许场记板图标')
assert.match(src, /CalendarDays/, '追新图标须带日期点日历')
assert.match(src, /\.sbn-slider\s*\{[^}]*background:\s*#ffdaef/i, '选中滑块须粉椭圆底（帧采样 #FFDAEF）')
assert.match(src, /\.sbn-tab--on\s*\{[^}]*color:\s*#c2186b/i, '选中字须品红')
assert.match(src, /data-stream-theme="dark"[^}]*\.sbn-main/, '深色态胶囊须有覆盖规则')
assert.match(src, /collapsed/, '须有滚动收起状态')
assert.match(src, /addEventListener\('scroll'/, '须监听滚动收起/恢复')
console.log('PASS bottom nav style')
