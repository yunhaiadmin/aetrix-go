// 包 C 入口第三方优先契约测试：
// 运行：cd user_frontend && node tests/thirdPartyFirstEntry.test.mjs
// 口径：第三方播放器为主入口（消费账号卡 import_schemes 深链，
// Rex/VidHub/senplayer 导入 scheme），网页播放降为次级
// 「免装网页播放」且不主推；全部版本不支持网页（全 DV）时
// 第三方兜底升级、网页钮禁用；续看/下一集不再直进网页，
// 改开选播放器弹层；起播备好不再自动进网页。
// 惯例同 tests/schemeDvGate.test.mjs：源码契约检查。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const scheme = readFileSync(join(ROOT, 'src/components/panel/PlayerSchemeSheet.vue'), 'utf8')
const home = readFileSync(join(ROOT, 'src/views/panel/StreamHomeView.vue'), 'utf8')
const detail = readFileSync(join(ROOT, 'src/views/panel/MediaDetailView.vue'), 'utf8')
const lines = readFileSync(join(ROOT, 'src/composables/usePlayLines.ts'), 'utf8')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 数据来源：账号卡 import_schemes 同次请求带出 ---------- */
check('T1 usePlayLines 结果带 importSchemes', lines.includes('importSchemes: Record<string, string>'))
check('T2 import_schemes 来自同一次 getAccountCard', lines.includes('card.import_schemes'))
check('T3 脚本类 scheme 不进 href', lines.includes("(javascript|data|vbscript)"))
check('T4 弹层 loadLines 消费 res.importSchemes', scheme.includes('importSchemes.value = res.importSchemes'))

/* ---------- 弹层：第三方主入口在固定区顶部、网页次级 ---------- */
check('P1 第三方区渲染条件 thirdPartyPlayers.length', scheme.includes('v-if="thirdPartyPlayers.length"'))
check(
  'P2 第三方区排在网页钮之前（固定区内先出现）',
  scheme.indexOf('class="psp-third__row"') > -1 &&
    scheme.indexOf('class="psp-third__row"') < scheme.indexOf('class="psp-start-sec"'),
)
check('P3 第三方胶囊是 scheme 深链 <a :href>', scheme.includes(':href="p.url"'))
check('P4 第三方区文案「第三方播放器」+「推荐」', scheme.includes('第三方播放器') && scheme.includes("'推荐'"))
check('P5 导入语义如实说明（添加到播放器）', scheme.includes('把本站添加到播放器'))
check('P6 网页钮文案降为「免装网页播放」', scheme.includes("'免装网页播放'"))
check('P7 网页钮不再以「开始播放」作主文案', !scheme.includes(": '开始播放'"))
check(
  'P8 有第三方时网页钮走次级描边形态 psp-start--web',
  scheme.includes("'psp-start--web': thirdPartyPlayers.length > 0") &&
    scheme.includes('.psp-start--web {'),
)
check(
  'P9 播放器展示顺序 Rex→VidHub→SenPlayer、未知键追加',
  scheme.includes("['rex', 'vidhub', 'senplayer']") && scheme.includes('senplayer: \'SenPlayer\''),
)

/* ---------- 全 DV 等不支持网页：第三方兜底 ---------- */
check(
  'F1 全不可播时第三方区升级兜底形态',
  scheme.includes("'psp-third--fallback': noPlayableVersion") &&
    scheme.includes('.psp-third--fallback .psp-third__chip'),
)
check('F2 兜底文案明示网页播不了', scheme.includes('当前版本不支持网页播放'))
check(
  'F3 网页钮全不可播仍禁用（与 schemeDvGate 同口径）',
  scheme.includes(':disabled="noPlayableVersion"') && scheme.includes('暂无可播放版本'),
)
check(
  'F4 次级形态排在禁用形态之前（禁用压过次级）',
  scheme.indexOf('.psp-start--web {') < scheme.indexOf('.psp-start--none,'),
)

/* ---------- 不再默认进网页 ---------- */
check('A1 自动进网页已撤（无 armAutoOpen/AUTO_OPEN）', !scheme.includes('armAutoOpen') && !scheme.includes('AUTO_OPEN'))
check(
  'A2 ready 回调不调用 start()',
  /function onPlayStatusReady\(\) \{[^}]*\}/.test(scheme) &&
    !/function onPlayStatusReady\(\) \{[^}]*start\(\)/.test(scheme),
)
check('H1 StreamHome 不再直达 web-player', !home.includes("name: 'web-player'"))
check(
  'H2 续看播放钮改开选播放器弹层（对 episode_id）',
  /function playResume\(m: PortalResumeItem\) \{[\s\S]*?pickerItemId\.value = m\.episode_id \|\| m\.id[\s\S]*?pickerOpen\.value = true/.test(home),
)
check(
  'H3 下一集播放钮改开选播放器弹层（对该集 Id）',
  /function playNextUp\(m: EmbyItem\) \{[\s\S]*?pickerItemId\.value = m\.Id[\s\S]*?pickerOpen\.value = true/.test(home),
)
check('H4 卡播放钮 aria 不再叫「直接播放」', !home.includes('aria-label="直接播放"') && home.includes('选播放器播放'))
check('D1 详情页文案第三方优先 + 免装网页次级', detail.includes('优先用第三方播放器打开，也能免装网页播放'))

/* ---------- 390 不溢出形态 ---------- */
check(
  'W1 第三方胶囊等宽可收缩 + 名称省略号',
  scheme.includes('flex: 1 1 0') && scheme.includes('.psp-third__name') && scheme.includes('text-overflow: ellipsis'),
)

console.log(`\n${passed} passed`)
