// 播放面形态契约测试（2026-11-18 参考站 逐帧盘点差异批·播放面形态组）：
// 运行：cd user_frontend && node tests/playerForms.test.mjs
// 覆盖两处：
//  A) 选集/选版本弹窗（PlayerSchemeSheet）加载失败态 G-155：
//     拉取失败不再被 allSettled 静默吞掉，须有「Load failed」＋「重新获取」重试钮。
//  B) 一起看面板（PlayerTogetherSheet）形态组 G-187/188/190/191/200/202/203/204/206/209：
//     标题/副行/主钮/开启中态/已进房叠层/复制钮与反馈/成员标签/房主皇冠/结束钮/删房间码行。
// 惯例同 tests/detailLoadRace.test.mjs：node 直接运行的源码契约检查，
// 因为这些形态活在 .vue 里，无法用纯模块单测直接驱动。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const scheme = readFileSync(join(ROOT, 'src/components/panel/PlayerSchemeSheet.vue'), 'utf8')
const together = readFileSync(join(ROOT, 'src/components/player/PlayerTogetherSheet.vue'), 'utf8')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- A) G-155 选集弹窗失败态 ---------- */
check('A1 loadFailed 状态声明在位', scheme.includes('const loadFailed = ref(false)'))
check(
  'A2 refresh() 以条目拉取 rejected 落定 loadFailed',
  scheme.includes("loadFailed.value = itemResult.status === 'rejected'"),
)
check('A3 refresh() 入口复位 loadFailed', scheme.includes('loadFailed.value = false'))
check('A4 失败态文案「Load failed」在位', scheme.includes('Load failed'))
check('A5 重试钮文案「重新获取」在位', scheme.includes('重新获取'))
check(
  'A6 重试钮点击重跑 refresh',
  /class="psp-failed__retry"[^>]*@click="refresh"/.test(scheme) ||
    /@click="refresh"[^>]*class="psp-failed__retry"/.test(scheme),
)
check(
  'A7 失败态分支挂在 loading 之后（v-else-if）',
  scheme.includes('v-else-if="loadFailed"'),
)
check(
  'A8 固定区在失败态不渲染',
  // needsBinding 门已随 2026-11-22 播放门禁改版（绑盘下线）删除，
  // 全仓已无 needsBinding；固定区现只认 !loading && !loadFailed，
  // 断言跟随现行代码（只改测试，不改代码）。
  scheme.includes('<div v-if="!loading && !loadFailed" class="psp-fixed">'),
)

/* ---------- B) 一起看面板形态组 ---------- */
check('B1 邀请态标题「邀请朋友一起看」', together.includes('邀请朋友一起看'))
check('B2 副行「最多 10 人，房主控制播放」', together.includes('最多 10 人，房主控制播放'))
check('B3 旧说明长文已删', !together.includes('开一个一起看房间，把链接发给朋友'))
check('B4 主钮文案「开启同看」', together.includes('开启同看'))
check('B5 旧主钮文案「创建一起看」已删', !together.includes('创建一起看'))
check('B6 开启中态文案「正在开启...」', together.includes('正在开启...'))
check('B7 旧开启中文案「正在创建…」已删', !together.includes('正在创建…'))
check(
  'B8 开启中扇形旋转光效（conic-gradient＋旋转动画）',
  together.includes('conic-gradient') && /@keyframes\s+wt-/.test(together),
)
check('B9 已进房内容有独立叠层卡（wt-room-card）', together.includes('wt-room-card'))
check('B10 复制钮文案「复制邀请链接」', together.includes('复制邀请链接'))
check('B11 复制反馈文案「已复制链接」', together.includes('已复制链接'))
check('B12 「邀请链接」小节标题行已删', !together.includes('wp-sec">邀请链接'))
check('B13 房间码行已删', !together.includes('房间码'))
check('B14 旧链接框已删', !together.includes('wt-link-box'))
check('B15 成员标签无人数括号', !together.includes('成员（'))
check('B16 成员标签「成员」在位', together.includes('wp-sec">成员</p>'))
check('B17 房主标识改皇冠图标', together.includes('Crown') && together.includes('wt-crown'))
check('B18 旧金色「房主」胶囊徽标已删', !together.includes('wt-host-badge'))
check('B19 房主结束钮文案「结束同看」', together.includes('结束同看'))
check('B20 旧结束钮文案「结束一起看」已删', !together.includes('结束一起看'))
check('B21 非房主「退出一起看」保留（友站未覆盖分支不动）', together.includes('退出一起看'))

//  C) 友站播放器 1:1 第二轮 Check 钉子（2026-12-11 一律学友站）：
//     全局 mobile.css min-height:44px 顶高、控制条 95/40 几何、弹幕默认上半屏、
//     字幕关闭行 ✓ 在左、两张卡内边距拟合总高。390px 真渲染量取见
//     ~/workspace/tmp/friend-player-check/measurements.json。
const wpv = readFileSync(join(ROOT, 'src/views/WebPlayerView.vue'), 'utf8')
const wpvStyle = wpv.slice(wpv.indexOf('<style'))
const subtitle = readFileSync(join(ROOT, 'src/components/player/PlayerSubtitleSheet.vue'), 'utf8')
const deepIdx = wpv.indexOf('.wp-root :deep(button)')
check('C1 播放器中和全局 min-height:44px 必须用 :deep()（scoped 编译只命中本模板钮，子组件弹层钮带自己 hash）',
  deepIdx !== -1 && wpv.slice(deepIdx, deepIdx + 160).includes('min-height: 0'))
check('C2 控制条 padding 11px（条高 95，对研究约 95）',
  /\.wp-bar \{[^}]*padding: 11px 16px 11px/.test(wpvStyle))
check('C2 控制条行距 9px（轨中心到钮行中心 40，对研究约 40）',
  /\.wp-bar-row \{[^}]*margin-top: 9px/.test(wpvStyle))
check('C3 弹幕默认显示区域上半屏（研究默认；旧 full 为本站自定）',
  /const DANMAKU_DEFAULTS[\s\S]*?area: 'half'/.test(wpv))
const closeBtn = subtitle.match(/<button[^>]*class="wp-row"[^>]*>[\s\S]*?关闭字幕[\s\S]*?<\/button>/)
check('C4 字幕关闭行 ✓ 在左（研究 L126「✓ 关闭字幕」；轨道行同式）',
  !!closeBtn && closeBtn[0].indexOf('<Check') !== -1 && closeBtn[0].indexOf('<Check') < closeBtn[0].indexOf('关闭字幕'))
check('C5 准备卡内边距 20px（总高 137.6，对研究约 137）',
  /\.wp-prep \{[^}]*padding: 20px 20px/.test(wpvStyle))
check('C5 版本卡内边距上下 17px（390 真渲染总高 103.6，对研究约 103）',
  /\.psp-ver \{[^}]*padding: 17px 14px/.test(scheme))

//  D) 手机底栏单排（2026-12-21 对齐友站约 95px 条高）：
//     手机不再两排堆叠，7 个核心钮同排均分；选集/静音收起，静音进设置面板。
const playerSettings = readFileSync(join(ROOT, 'src/components/player/PlayerSettingsSheet.vue'), 'utf8')
check('C6 手机媒体查询把控制条两组拆平成单排（.wp-bar-group display: contents）',
  /@media \(max-width: 767px\) \{[\s\S]*?\.wp-bar-group \{\s*display: contents;/.test(wpvStyle))
check('C7 手机单排行距 3px（配 44px 触屏钮总高约 95）',
  /@media \(max-width: 767px\) \{[\s\S]*?\.wp-bar-row \{[^}]*margin-top: 3px/.test(wpvStyle))
check('C8 选集/静音钮挂 wp-bar-hide-m，手机隐藏规则权重压过 .wp-icon',
  (wpv.match(/class="wp-icon wp-bar-hide-m"/g) || []).length === 2 &&
    /\.wp-bar \.wp-icon\.wp-bar-hide-m \{\s*display: none;/.test(wpvStyle))
check('C9 设置面板补静音开关（muted prop、toggle-mute 事件，仅 ≤767px 显示）',
  playerSettings.includes('muted: boolean') &&
    playerSettings.includes("'toggle-mute': []") &&
    playerSettings.includes("emit('toggle-mute')") &&
    playerSettings.includes(':aria-checked="muted"') &&
    /\.wp-row\.wp-mute-row \{\s*display: none;/.test(playerSettings) &&
    /@media \(max-width: 767px\) \{\s*\.wp-row\.wp-mute-row \{\s*display: flex;/.test(playerSettings))
check('C10 播放页把 muted 与 toggleMute 接到设置面板',
  wpv.includes(':muted="muted"') && wpv.includes('@toggle-mute="toggleMute"'))

console.log(`\n${passed} passed`)
