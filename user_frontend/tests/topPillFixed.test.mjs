// 右上胶囊常驻回归（2026-12-12 真机事故）：DetailTopPill 原为
// position:absolute，片库长列表一滚胶囊就滚出屏幕，右上角等于没有
// 胶囊；#336 的 fixture 假内容短、不滚动而漏检。胶囊必须 fixed 常驻。
// 运行：cd user_frontend && node tests/topPillFixed.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const src = readFileSync(new URL('../src/components/panel/DetailTopPill.vue', import.meta.url), 'utf8')
const wrap = src.match(/\.dtp-wrap\s*\{([^}]*)\}/)
assert.ok(wrap, '.dtp-wrap 规则存在')
assert.match(wrap[1], /position:\s*fixed/, '.dtp-wrap 必须 fixed 常驻右上角，不许 absolute 随滚动消失')
assert.doesNotMatch(wrap[1], /position:\s*absolute/, '.dtp-wrap 不许 absolute')
console.log('PASS top pill fixed')
