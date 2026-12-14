// 底栏五页签回归（2026-12-14 用户亲点换回现行形态 + 截图逐像素量测）：
// 首页/电影/剧集/日历/收藏、选中灰 pill、深色玻璃、滚动收起为站标圆。
// 运行：cd user_frontend && node tests/bottomNavStyle.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const src = readFileSync(new URL('../src/components/stream/StreamBottomNav.vue', import.meta.url), 'utf8')

for (const label of ['首页', '电影', '剧集', '日历', '收藏']) {
  assert.match(src, new RegExp(`label: '${label}'`), `须有${label}页签`)
}
for (const to of ['/library', '/library/movies', '/library/series', '/library/calendar', '/favorites']) {
  assert.match(src, new RegExp(`to: '${to.replaceAll('/', '\\/')}'`), `页签落点须含 ${to}`)
}
assert.match(src, /Clapperboard/, '电影图标须场记板')
assert.match(src, /\bTv\b/, '剧集图标须电视')
assert.match(src, /CalendarDays/, '日历图标须带日期点日历')
assert.match(src, /Heart/, '收藏图标须爱心')
assert.match(src, /width: calc\(\(100% - 8px\) \/ 5\)/, '选中滑块须五等分')
assert.match(src, /\.sbn-slider\s*\{[^}]*background:\s*rgba\(17, 17, 17, 0\.08\)/, '浅色选中须浅灰 pill')
assert.doesNotMatch(src, /#ffdaef|#c2186b/i, '不许粉椭圆/品红选中')
assert.match(src, /data-stream-theme="dark"[^}]*\.sbn-main/, '深色态胶囊须有覆盖规则')
assert.match(src, /data-stream-theme="dark"[^}]*\.sbn-slider\s*\{[^}]*rgba\(255, 255, 255, 0\.16\)/, '深色选中须半透明白灰 pill')
assert.match(src, /collapsed/, '须有滚动收起状态')
assert.match(src, /addEventListener\('scroll'/, '须监听滚动收起/恢复')
console.log('PASS bottom nav style')
