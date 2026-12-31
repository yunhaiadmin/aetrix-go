// 播放入口对齐参考站契约测试（2026-12-31）：
// 运行：cd user_frontend && node tests/playEntryAlign.test.mjs
// 口径：参考站没有选播放器/第三方入口——详情主钮开选版本弹层
// （版本卡/播放线路/「开始 播放」段头 + 彩虹钮「开始播放 ·
// 版本名」），点开始直进网页播放器准备态；全部版本不支持网页
// （全 DV）时开始钮禁用、只留一行诚实提示，不设第三方入口；
// import_schemes 在播放入口的消费删净（线路清单不再带出）。
// 数值口径（390 宽参考站实测）：弹层左右边距 11、版本卡与
// 开始钮宽 310（内边距 28）、开始钮高 43、版本卡圆角 11、
// 单选 Ø16、版本名 17px、标签 pill 高 16、元数据 13px、
// 展开圆钮 Ø27、线路 pill 高约 31、标题 22px、副标题 14px；
// 详情续看 pill 高约 28、主钮高 35、收藏/删除圆钮 Ø35、
// 间距 14。惯例同 tests/schemeDvGate.test.mjs：源码契约检查。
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

/* ---------- 无第三方入口、import_schemes 消费删净 ---------- */
check('T1 弹层无第三方区 DOM/样式', !scheme.includes('psp-third'))
check('T2 弹层不消费 importSchemes', !scheme.includes('importSchemes') && !scheme.includes('thirdPartyPlayers'))
check('T3 线路清单不再带 importSchemes', !lines.includes('importSchemes') && !lines.includes('card.import_schemes'))
check('T4 网页钮无次级形态 psp-start--web', !scheme.includes('psp-start--web'))
check('T5 无「免装网页播放」文案', !scheme.includes('免装网页播放') && !detail.includes('免装网页播放'))
check('T6 详情说明不再写第三方优先', !detail.includes('优先用第三方播放器'))

/* ---------- 开始播放彩虹主钮 ---------- */
check('S1 开始钮主文案「开始播放」', scheme.includes(": '开始播放'"))
check('S2 开始钮带版本名段', scheme.includes('psp-start__ver') && scheme.includes('selectedVersion.title'))
check('S3 「开始 播放」两词段头', scheme.includes('<span>开始</span><span>播放</span>'))
check('S4 开始钮高 43', /\.psp-start \{[^}]*height: 43px/.test(scheme))
check('S5 开始钮彩虹配方在位', scheme.includes('var(--ax-rainbow-soft) padding-box'))
check('S6 线路未就绪钮内「正在准备线路」', scheme.includes("'正在准备线路'"))
check('S7 点开始走 web-player 契约', scheme.includes("name: 'web-player'"))
check(
  'S8 ready 不自动 start（点开始才进准备态）',
  /function onPlayStatusReady\(\) \{[^}]*\}/.test(scheme) &&
    !/function onPlayStatusReady\(\) \{[^}]*start\(\)/.test(scheme),
)

/* ---------- 全 DV：禁用 + 诚实提示、无入口 ---------- */
check('F1 全不可播开始钮禁用', scheme.includes(':disabled="noPlayableVersion"'))
check('F2 禁用文案「暂无可播放版本」', scheme.includes('暂无可播放版本'))
check(
  'F3 诚实提示只在全不可播时渲染',
  scheme.includes('v-if="noPlayableVersion" class="psp-start-note"') &&
    scheme.includes('当前版本不支持网页播放'),
)

/* ---------- 弹层数值（390 参考站实测） ---------- */
check('N1 弹层左右边距 11', scheme.includes('left: 11px') && scheme.includes('right: 11px'))
check('N2 内边距 28（卡/钮宽 310）', scheme.includes('padding: 14px 28px 8px') && scheme.includes('padding: 6px 28px 16px'))
check('N3 标题 22px', /\.psp-hero__title \{[^}]*font-size: 22px/.test(scheme))
check('N4 副标题 14px', /\.psp-hero__sub \{[^}]*font-size: 14px/.test(scheme))
check('N5 版本卡圆角 11', /\.psp-ver \{[^}]*border-radius: 11px/.test(scheme))
check('N6 单选 Ø16', /\.psp-ver__radio \{[^}]*width: 16px;[^}]*height: 16px/.test(scheme))
check('N7 版本名 17px 粗', /\.psp-ver__name \{[^}]*font-size: 17px/.test(scheme))
check('N8 标签 pill 高 16', /\.psp-ver__chip \{[^}]*height: 16px/.test(scheme))
check('N9 元数据 13px', /\.psp-ver__meta \{[^}]*font-size: 13px/.test(scheme))
check('N10 展开圆钮 Ø27', /\.psp-tool \{[^}]*width: 27px;[^}]*height: 27px/.test(scheme))
check('N11 版本计数文案', scheme.includes('{{ versions.length }} 个可选版本'))
check('N12 线路段头「播放 线路」', scheme.includes('<span>播放</span><span>线路</span>'))

/* ---------- 详情主钮/续看 pill 数值 ---------- */
check('D1 续看 pill 移动端 padding 6px/13.5px（高约 28）', detail.includes('padding: 6px 14px') && detail.includes('font-size: 13.5px'))
check('D2 主钮移动端高 35', /\.md-actions \.md-btn--play \{\s*height: 35px/.test(detail))
check('D3 收藏圆钮 Ø35', /\.md-btn--fav \{\s*flex: 0 0 35px;[^}]*height: 35px/.test(detail))
check('D4 动作行间距 14', /\.md-actions \{\s*position: sticky;[^}]*gap: 14px/.test(detail))
check('D5 续播主钮文案「续看 N%」', detail.includes('`续看 ${pct}%`'))

/* ---------- 首页续看/下一集开选版本弹层 ---------- */
check('H1 StreamHome 不直达 web-player', !home.includes("name: 'web-player'"))
check(
  'H2 续看钮开弹层（episode_id）',
  /function playResume\(m: PortalResumeItem\) \{[\s\S]*?pickerItemId\.value = m\.episode_id \|\| m\.id[\s\S]*?pickerOpen\.value = true/.test(home),
)
check(
  'H3 下一集钮开弹层（该集 Id）',
  /function playNextUp\(m: EmbyItem\) \{[\s\S]*?pickerItemId\.value = m\.Id[\s\S]*?pickerOpen\.value = true/.test(home),
)
check('H4 卡播放钮 aria「选版本播放」', home.includes('aria-label="选版本播放"'))

console.log(`\n${passed} passed`)
