// 求片系统暂时关闭提示测试（2026-12-11 用户亲令：双十二期间关闭求片、
// 用户端要提示，活动结束后恢复）。
// 运行：cd user_frontend && node tests/seekClosedNotice.test.mjs
// 口径：开关状态由后端现有读口下发 seek_enabled（GET /api/user/media-seek
//  与 /media-seek/missing 各补一字段），前端纯配置驱动、不写死关闭；
//  只有明确 false 才算关闭，字段缺失/响应残缺按开启（fail-open，
//  与后端 media_seek_enabled 缺省开同口径，不误报正常用户）。
// 测法：判定纯函数 seekClosedFromList 活在 RequestFeedbackView.vue
//  标记段里，本测试抽取真执行；另加源码契约断言提示条/禁用接线在位。
import assert from 'node:assert/strict'
import { readFileSync, writeFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const view = readFileSync(join(ROOT, 'src/views/game/RequestFeedbackView.vue'), 'utf8')
const script = view.slice(view.indexOf('<script'), view.indexOf('</script>'))
const api = readFileSync(join(ROOT, 'src/api/index.ts'), 'utf8')
const episodeList = readFileSync(join(ROOT, 'src/components/panel/SeriesEpisodeList.vue'), 'utf8')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function checkEq(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, `${name}（实际 ${JSON.stringify(actual)}）`)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 抽取纯判定段真执行 ---------- */
const START = '// === seekClosedFromList 开始 ==='
const END = '// === seekClosedFromList 结束 ==='
const sIdx = script.indexOf(START)
const eIdx = script.indexOf(END)
check('T0 判定段标记在位（开始/结束）', sIdx !== -1 && eIdx > sIdx)
const block = script.slice(sIdx + START.length, eIdx)
const tmpFile = join(tmpdir(), `seekClosedFromList-${process.pid}.ts`)
writeFileSync(tmpFile, `${block}\nexport { seekClosedFromList }\n`)
let mod
try {
  mod = await import(pathToFileURL(tmpFile).href)
} finally {
  rmSync(tmpFile, { force: true })
}
const closed = mod.seekClosedFromList
check('T1 判定函数可执行导出', typeof closed === 'function')

/* ---------- seekClosedFromList 判定 ---------- */
checkEq('S1 seek_enabled=false → 关闭', closed({ seek_enabled: false }), true)
checkEq('S2 seek_enabled=true → 开启', closed({ seek_enabled: true }), false)
checkEq('S3 字段缺失（旧后端）→ 开启', closed({}), false)
checkEq('S4 响应为 null → 开启', closed(null), false)
checkEq('S5 响应为 undefined → 开启', closed(undefined), false)

/* ---------- 源码契约：提示与禁用接线 ---------- */
check('C1 求片页顶部提示文案在位', view.includes('求片系统暂时关闭'))
check('C2 提示含恢复说明', view.includes('活动结束后恢复'))
check('C3 页面接线 seekClosedFromList 判定', script.includes('seekClosedFromList(seekRes)'))
check('C4 搜索框关闭时禁用', view.includes(':disabled="seekClosed"'))
check('C5 打开提交弹层前守卫关闭态', /function openSubmitModal[\s\S]{0,200}seekClosed\.value/.test(script))
check('C6 api 类型带 seek_enabled（我的列表）', /getMyRequests[\s\S]{0,200}seek_enabled/.test(api))
check('C7 api 类型带 seek_enabled（缺集信息）', /interface MissingInfo \{[\s\S]{0,600}seek_enabled/.test(api))
check('C8 详情页求补钮关闭时禁用', episodeList.includes('seekClosed') && /:disabled="fillBusy \|\| seekClosed"/.test(episodeList))
check('C9 详情页求补关闭提示文案在位', episodeList.includes('求片系统暂时关闭'))

console.log(`\n全部 ${passed} 项通过`)
