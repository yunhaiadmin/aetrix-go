// 网格卡裸图回归（2026-12-13 用户真机：白框盒窄而笨重）：
// size=grid 必须无白底/描边/圆角裁切，片名元信息无内缩贴海报左缘；
// 行卡（row）桌面白盒形态不许被误伤。
// 运行：cd user_frontend && node tests/gridCardBare.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const src = readFileSync(new URL('../src/components/stream/StreamPosterCard.vue', import.meta.url), 'utf8')

const grid = src.match(/\.sp-card--grid\s*\{([^}]*)\}/)
assert.ok(grid, '.sp-card--grid 规则存在')
assert.match(grid[1], /background:\s*transparent/, '网格卡不许白底盒')
assert.match(grid[1], /border:\s*0/, '网格卡不许描边盒')
assert.match(grid[1], /overflow:\s*visible/, '网格卡不许圆角裁切盒')

for (const sel of ['.sp-card--grid .sp-title', '.sp-card--grid .sp-meta']) {
  const rule = src.match(new RegExp(sel.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '\\s*\\{([^}]*)\\}'))
  assert.ok(rule, `${sel} 规则存在`)
  assert.match(rule[1], /padding:\s*0/, `${sel} 不许内缩，文字贴海报左缘`)
}
console.log('PASS grid card bare')
