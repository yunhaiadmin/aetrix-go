// 支持的客户端 + 配置步骤单一数据源测试（2026-12-31）
// 运行：cd user_frontend && node --experimental-strip-types tests/supportedClients.test.mjs
// 口径：
//   - 13 款客户端齐备、无重复，免费/付费与分组合法；
//   - 所有入口均为合法 https 官方链接；数据与接入文件零友站字样残留；
//   - 数据与配置步骤不写真实线路地址（地址只由后端按资格下发）；
//   - 平台页签筛选正确：跨平台客户端在 Apple / Android / TV 页签都能看到、绝不漏项；
//   - 「Emby 线路」弹窗的「支持的客户端」「配置教程」精准锚到 #supported-clients / #client-setup。
import assert from 'node:assert/strict'
import { existsSync, readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')

const {
  SUPPORTED_CLIENTS,
  CLIENT_TABS,
  CLIENT_GROUPS,
  CLIENT_PLATFORM_KEYS,
  clientsForTab,
  groupClientsForTab,
  CLIENT_SETUP_STEPS,
  CLIENT_SETUP_FIELDS,
  CLIENT_SETUP_EXAMPLE,
  CLIENT_SETUP_TIPS,
} = await import('../src/data/supportedClients.ts')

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

/* ---------- 13 款齐备、无重复 ---------- */
const EXPECTED_NAMES = [
  'Lenna', 'Infuse', 'Forward', 'SenPlayer',
  'Yamby', 'AfuseKt', 'Hills',
  'Flow', 'TVxEmby',
  'Hills Lite', '小幻影视',
  'VidHub', '卡皮巴拉 CapyPlayer',
]
checkEq('C1 客户端共 13 款', SUPPORTED_CLIENTS.length, 13)
checkEq('C2 客户端名单与清单一致',
  SUPPORTED_CLIENTS.map((c) => c.name).sort(), [...EXPECTED_NAMES].sort())
checkEq('C3 id 唯一', new Set(SUPPORTED_CLIENTS.map((c) => c.id)).size, 13)
check('C4 每款都有平台说明与 1–2 条特点', SUPPORTED_CLIENTS.every(
  (c) => c.platformLabel.trim().length > 0 && c.highlights.length >= 1 && c.highlights.length <= 2,
))
check('C5 价格标签只允许 free / paid', SUPPORTED_CLIENTS.every(
  (c) => c.price === 'free' || c.price === 'paid',
))
check('C6 分组合法', SUPPORTED_CLIENTS.every(
  (c) => CLIENT_GROUPS.some((g) => g.key === c.group),
))
check('C7 每款的 group 都在自己的 platforms 里', SUPPORTED_CLIENTS.every(
  (c) => c.group === 'cross' || c.platforms.includes(c.group),
))
check('C8 platforms 均为合法平台键且不重复', SUPPORTED_CLIENTS.every(
  (c) => c.platforms.length > 0 &&
    new Set(c.platforms).size === c.platforms.length &&
    c.platforms.every((p) => CLIENT_PLATFORM_KEYS.includes(p)),
))

/* ---------- 免费 / 付费 ---------- */
const freeNames = SUPPORTED_CLIENTS.filter((c) => c.price === 'free').map((c) => c.name).sort()
checkEq('P1 免费客户端为 Lenna / Yamby / TVxEmby',
  freeNames, ['Lenna', 'TVxEmby', 'Yamby'])

/* ---------- 链接合法、全是 https 官方入口 ---------- */
for (const c of SUPPORTED_CLIENTS) {
  check(`L-${c.id} 至少一个入口`, c.links.length >= 1)
  for (const l of c.links) {
    let ok = false
    try {
      const u = new URL(l.url)
      ok = u.protocol === 'https:'
    } catch {
      ok = false
    }
    check(`L-${c.id} ${l.label} 是合法 https 链接`, ok)
    check(`L-${c.id} ${l.label} 有按钮文字`, typeof l.label === 'string' && l.label.length > 0)
  }
}
const hosts = SUPPORTED_CLIENTS.flatMap((c) => c.links.map((l) => new URL(l.url).hostname))
check('L1 入口域名只来自各客户端官方渠道（App Store / Google Play / GitHub / Microsoft / 官方站 / Telegram）',
  hosts.every((h) =>
    h === 'apps.apple.com' || h === 'play.google.com' || h === 'github.com' ||
    h === 'apps.microsoft.com' || h === 't.me' || h === 'firecore.com' ||
    h === 'zh.okaapps.com' || h === 'capyplayer.feifeiduck.com',
  ))

/* ---------- 零友站残留、零真实线路地址 ---------- */
const BANNED = ['u' + 'hd', 'u' + 'hd' + 'now']
const watched = [
  'src/data/supportedClients.ts',
  'src/components/panel/SupportedClientsPanel.vue',
  'src/components/panel/supported-clients.css',
  'tests/supportedClients.test.mjs',
]
for (const f of watched) {
  const text = read(f).toLowerCase()
  check(`N-${f} 无友站字样残留`, BANNED.every((b) => !text.includes(b)))
}
const dataText = read('src/data/supportedClients.ts')
const panelText = read('src/components/panel/SupportedClientsPanel.vue')
check('N1 数据源不写真实线路地址', !dataText.includes('aetrix.love') && !dataText.includes('cdn.aetrix'))
check('N2 面板组件不写真实线路地址', !panelText.includes('aetrix.love'))
check('N3 配置示例用占位符并提醒以弹窗实际地址为准',
  CLIENT_SETUP_EXAMPLE.full.includes('<') && CLIENT_SETUP_EXAMPLE.note.includes('以「Emby 线路」弹窗'))

/* ---------- 页签筛选 ---------- */
checkEq('T1 页签为 全部 / Apple / Android / TV / Windows',
  CLIENT_TABS.map((t) => t.key), ['all', 'apple', 'android', 'tv', 'windows'])
const namesOf = (tab) => clientsForTab(SUPPORTED_CLIENTS, tab).map((c) => c.name)
checkEq('T2 全部 = 13 款', namesOf('all').length, 13)
checkEq('T3 Apple = 6 款', namesOf('apple').sort(),
  ['Forward', 'Infuse', 'Lenna', 'SenPlayer', 'VidHub', '卡皮巴拉 CapyPlayer'].sort())
checkEq('T4 Android = 5 款', namesOf('android').sort(),
  ['AfuseKt', 'Hills', 'VidHub', 'Yamby', '卡皮巴拉 CapyPlayer'].sort())
checkEq('T5 TV = 5 款', namesOf('tv').sort(),
  ['AfuseKt', 'Flow', 'TVxEmby', 'VidHub', 'Yamby'].sort())
checkEq('T6 Windows = 2 款', namesOf('windows').sort(), ['Hills Lite', '小幻影视'].sort())
for (const key of ['apple', 'android', 'tv']) {
  check(`T7 跨平台 VidHub 在 ${key} 页签可见`, namesOf(key).includes('VidHub'))
}
for (const key of ['apple', 'android']) {
  check(`T8 跨平台 CapyPlayer 在 ${key} 页签可见`, namesOf(key).includes('卡皮巴拉 CapyPlayer'))
}

/* ---------- 分组：全部页 5 组不重不漏；平台页主平台在前、跨平台在后 ---------- */
const allGroups = groupClientsForTab(SUPPORTED_CLIENTS, 'all')
checkEq('G1 全部页按 5 个分组展示', allGroups.map((g) => g.key),
  ['apple', 'android', 'tv', 'windows', 'cross'])
checkEq('G2 全部页分组总数 = 13 且不重复',
  allGroups.flatMap((g) => g.clients.map((c) => c.id)).length, 13)
checkEq('G3 全部页分组 id 无重复',
  new Set(allGroups.flatMap((g) => g.clients.map((c) => c.id))).size, 13)
const appleGroup = groupClientsForTab(SUPPORTED_CLIENTS, 'apple')
checkEq('G4 平台页只返回一组且不重复画组标题', appleGroup.length === 1 && appleGroup[0].label === '', true)
checkEq('G5 Apple 页主平台在前、跨平台在后',
  appleGroup[0].clients.slice(-2).every((c) => c.group === 'cross'), true)

/* ---------- 配置步骤字段 ---------- */
checkEq('S1 配置步骤 3 步', CLIENT_SETUP_STEPS.length, 3)
check('S2 第 1 步提示到「我的 → 服务器地址」的「Emby 线路」复制地址',
  CLIENT_SETUP_STEPS[0].includes('服务器地址') && CLIENT_SETUP_STEPS[0].includes('Emby 线路'))
checkEq('S3 5 项字段顺序：协议 / 服务器地址 / 端口 / 用户名 / 密码',
  CLIENT_SETUP_FIELDS.map((f) => f.label), ['协议', '服务器地址', '端口', '用户名', '密码'])
const field = (key) => CLIENT_SETUP_FIELDS.find((f) => f.key === key)
checkEq('S4 协议 = https', field('protocol').value, 'https')
checkEq('S5 端口 = 443', field('port').value, '443')
check('S6 服务器地址提醒纯域名/完整地址两种写法', field('host').hint.includes('纯域名') && field('host').hint.includes('https://'))
check('S7 用户名/密码说明与网站账号一致',
  field('username').hint.includes('网站登录账号') && field('password').hint.includes('网站登录密码'))
check('S8 示例含完整地址与分开填两种格式',
  CLIENT_SETUP_EXAMPLE.full === 'https://<你的线路地址>' &&
  CLIENT_SETUP_EXAMPLE.split.protocol === 'https' &&
  CLIENT_SETUP_EXAMPLE.split.port === '443')
checkEq('S9 排查提示 3 条', CLIENT_SETUP_TIPS.length, 3)
check('S10 提示覆盖账号密码/订阅、443 与斜杠、线路测速',
  CLIENT_SETUP_TIPS[0].includes('订阅') && CLIENT_SETUP_TIPS[1].includes('443') &&
  CLIENT_SETUP_TIPS[1].includes('斜杠') && CLIENT_SETUP_TIPS[2].includes('线路测速'))

/* ---------- 组件与唯一挂载处（新人指南）+ /server 重定向 + 弹窗入口接线 ---------- */
check('W1 面板组件从单一数据源取数', panelText.includes("@/data/supportedClients"))
check('W2 面板含 #supported-clients 与 #client-setup 两个锚点',
  panelText.includes('id="supported-clients"') && panelText.includes('id="client-setup"'))
check('W3 面板外链新开页并带 noopener noreferrer',
  panelText.includes('target="_blank"') && panelText.includes('rel="noopener noreferrer"'))
check('W4 面板保留毛玻璃质感', panelText.includes('backdrop-filter'))

const routerText = read('src/router/index.ts')
check('W5 原独立客户端页 ServerView.vue / server-view.css 已删除（全仓零引用后清死代码）',
  !existsSync(join(ROOT, 'src/views/panel/ServerView.vue')) &&
  !existsSync(join(ROOT, 'src/views/panel/server-view.css')))
check('W5b 路由里不再导入 ServerView 组件', !routerText.includes('ServerView'))
check('W6 旧地址 /server 平滑重定向到 /game/guide 并透传 hash / query',
  /path:\s*'\/server',\s*redirect:\s*\(to[\s\S]{0,160}?path:\s*'\/game\/guide',\s*hash:\s*to\.hash,\s*query:\s*to\.query/.test(routerText))

const guide = read('src/views/game/NewbieGuideView.vue')
check('W7 新人指南挂载共享面板', guide.includes('<SupportedClientsPanel'))
check('W8 新人指南不再推荐旧的 Rex 名单', !guide.includes('推荐播放器：Rex'))
check('W9 新人指南保留封禁名单说明', guide.includes('Filmly') && guide.includes('Reflix') && guide.includes('ai-player'))

const sheet = read('src/components/profile/ServerLinesSheet.vue')
check('W10 弹窗「支持的客户端」锚到新人指南 /game/guide#supported-clients',
  sheet.includes("path: '/game/guide', hash: '#supported-clients'"))
check('W11 弹窗「配置教程」锚到新人指南 /game/guide#client-setup',
  sheet.includes("path: '/game/guide', hash: '#client-setup'"))
check('W12 弹窗客户端区不再指向 /game/install', !sheet.includes('to="/game/install"'))

const topup = read('src/components/profile/TopupSheet.vue')
check('W13 充值提示里的「支持的客户端」同样指向新人指南锚点',
  topup.includes("path: '/game/guide', hash: '#supported-clients'"))

const navText = read('src/config/navigation.ts')
check('W14 主导航「客户端」改指新人指南 /game/guide#supported-clients',
  /\{\s*name:\s*'客户端',\s*path:\s*'\/game\/guide#supported-clients'/.test(navText) &&
  !navText.includes("path: '/server'"))

// 全站入口统一改指新人指南：除 router 的旧地址重定向记录外，src 下不再有任何
// 代码/模板把用户指向 /server（含 #锚点）。
const srcFiles = ['src/components/profile/ServerLinesSheet.vue', 'src/components/profile/TopupSheet.vue',
  'src/config/navigation.ts', 'src/views/game/NewbieGuideView.vue', 'src/components/panel/SupportedClientsPanel.vue']
check('W15 入口文件不再出现 path: /server 或 /server# 链接',
  srcFiles.every((f) => !/['"]\/server(#|['"])/.test(read(f))))

console.log(`\n全部 ${passed} 项通过`)
