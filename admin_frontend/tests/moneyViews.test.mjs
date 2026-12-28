// 管理端钱相关页面核心逻辑回归测试（2026-12-29）：优惠券 Coupons.vue、
// 会员卡码 MemberCodes.vue、订单 Orders.vue、用户授予/延长 Users.vue。
//
// 这些页面的逻辑都写在 Vue SFC 的 <script setup> 里（仓库没有 vitest / SFC 编译测试栈，
// 本次也不改业务代码）。本测试用 TypeScript 编译器 API 从 SFC 源码里原样取出待测的
// 纯函数 / 常量（去类型后直接在 node 里执行），所以测的是页面里的**真实实现**，
// 改坏了会红；再加一层源码契约门钉住评分/退款的关键分支与载荷字段。
//
// node 直接运行（无需前端测试框架，仓库惯例）。
// 运行：cd admin_frontend && node --experimental-strip-types --no-warnings tests/moneyViews.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import ts from 'typescript'
import { formatServerDate } from '../src/utils/serverTime.ts'
import { formatDate } from '../src/utils/format.ts'

const here = dirname(fileURLToPath(import.meta.url))
const viewsDir = join(here, '../src/views')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}
function checkMatch(name, src, re) {
  assert.ok(re instanceof RegExp ? re.test(src) : src.includes(re), `${name}：源码里找不到 ${re}`)
  passed += 1
  console.log(`PASS ${name}`)
}

const viewCache = new Map()
function view(name) {
  if (!viewCache.has(name)) {
    const src = readFileSync(join(viewsDir, name), 'utf8')
    const m = /<script setup lang="ts">([\s\S]*?)<\/script>/.exec(src)
    assert.ok(m, `${name} 缺少 <script setup lang="ts">`)
    viewCache.set(name, { src, script: m[1] })
  }
  return viewCache.get(name)
}

/**
 * 从 SFC 的 <script setup lang="ts"> 里按声明名原样取出函数 / const（TypeScript AST 定位，
 * 不靠手写正则切花括号），去类型后拼成一段可执行 JS，再注入依赖执行。
 */
function loadFromView(name, declNames, deps = {}) {
  const { script } = view(name)
  const sf = ts.createSourceFile(`${name}.ts`, script, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
  const found = new Map()
  for (const stmt of sf.statements) {
    if (ts.isFunctionDeclaration(stmt) && stmt.name && declNames.includes(stmt.name.text)) {
      found.set(stmt.name.text, script.slice(stmt.getStart(sf), stmt.getEnd()))
    } else if (ts.isVariableStatement(stmt)) {
      for (const decl of stmt.declarationList.declarations) {
        if (ts.isIdentifier(decl.name) && declNames.includes(decl.name.text)) {
          // 取整条语句（含 const / let 关键字）：VariableDeclaration 节点本身不含关键字
          found.set(decl.name.text, script.slice(stmt.getStart(sf), stmt.getEnd()))
        }
      }
    }
  }
  const missing = declNames.filter((n) => !found.has(n))
  assert.ok(missing.length === 0, `${name} 里找不到声明：${missing.join(', ')}`)
  const joined = declNames.map((n) => found.get(n)).join('\n')
  const js = ts.transpileModule(joined, {
    compilerOptions: { target: ts.ScriptTarget.ES2020, module: ts.ModuleKind.ESNext },
  }).outputText
  const depNames = Object.keys(deps)
  const factory = new Function(...depNames, `${js}\nreturn { ${declNames.join(', ')} }`)
  return factory(...depNames.map((k) => deps[k]))
}

// ======================================================================
// 一、优惠券 Coupons.vue：折扣文案、适用范围、有效期、额度与校验/载荷契约
// ======================================================================
{
  const { src } = view('Coupons.vue')
  const { discountText, scopeText, validText, usageText } = loadFromView(
    'Coupons.vue',
    ['discountText', 'scopeText', 'validText', 'usageText'],
    { formatServerDate },
  )

  // ---- discountText：percent 是「实付百分比」（90 = 九折），fixed 是美元减免 ----
  check('percent 90 → 9 折（实付 90%）', discountText({ discount_type: 'percent', value: 90 }), '9 折（实付 90%）')
  check('percent 85 → 8.5 折（实付 85%）', discountText({ discount_type: 'percent', value: 85 }), '8.5 折（实付 85%）')
  check('percent 100 → 10 折（实付 100%）', discountText({ discount_type: 'percent', value: 100 }), '10 折（实付 100%）')
  check('percent 75 → 7.5 折（实付 75%）', discountText({ discount_type: 'percent', value: 75 }), '7.5 折（实付 75%）')
  check('percent 99 → 9.9 折（实付 99%）', discountText({ discount_type: 'percent', value: 99 }), '9.9 折（实付 99%）')
  check('percent 1 → 0.1 折（实付 1%）', discountText({ discount_type: 'percent', value: 1 }), '0.1 折（实付 1%）')
  check('fixed 12.5 → 减 $12.50', discountText({ discount_type: 'fixed', value: 12.5 }), '减 $12.50')
  check('fixed 0.5 → 减 $0.50', discountText({ discount_type: 'fixed', value: 0.5 }), '减 $0.50')
  check('fixed 100 → 减 $100.00', discountText({ discount_type: 'fixed', value: 100 }), '减 $100.00')

  // ---- scopeText：按套餐限定 / 存量 recharge 标注 / 归属服后缀 ----
  check('scope recharge 标已下线', scopeText({ kind: 'recharge' }), '仅充值（已下线）')
  check('scope 限定套餐', scopeText({ kind: 'subscription', plan_id: 3, plan_name: '年卡' }), '仅限 年卡')
  check('scope 限套餐但缺名称用指定套餐兜底', scopeText({ kind: 'subscription', plan_id: 3, plan_name: '' }), '仅限 指定套餐')
  check('scope 不限套餐', scopeText({ kind: 'all', plan_id: null }), '全部套餐')
  check('scope 带归属服后缀', scopeText({ kind: 'subscription', plan_id: null, realm_name: '乙服' }), '全部套餐 · 乙服')
  check('scope recharge + 归属服', scopeText({ kind: 'recharge', realm_name: '甲服' }), '仅充值（已下线） · 甲服')

  // ---- validText：空起止 = 长期有效；单边缺失兜底「即日 / 不限」 ----
  check('valid 双双为空 = 长期有效', validText({ valid_from: null, valid_until: null }), '长期有效')
  const from = '2026-01-01T00:00:00'
  const until = '2026-12-31T00:00:00'
  check('valid 起止都有', validText({ valid_from: from, valid_until: until }), `${formatServerDate(from)} → ${formatServerDate(until)}`)
  check('valid 只有截止', validText({ valid_from: null, valid_until: until }), `即日 → ${formatServerDate(until)}`)
  check('valid 只有起始', validText({ valid_from: from, valid_until: null }), `${formatServerDate(from)} → 不限`)
  check('valid 非法起止日期兜底', validText({ valid_from: 'oops', valid_until: 'bad' }), '即日 → 不限')

  // ---- usageText：max_uses=0 表示不限 ----
  check('usage 不限次数', usageText({ max_uses: 0, use_count: 3 }), '3 / 不限')
  check('usage 有上限', usageText({ max_uses: 50, use_count: 2 }), '2 / 50 次')

  // ---- 契约门：新建 / 编辑校验（钱相关数值边界） ----
  checkMatch('Coupons 百分比下限 1', src, 'const min = percent ? 1 : 0.01')
  checkMatch('Coupons 百分比/减免上限', src, 'const max = percent ? 100 : 100000')
  checkMatch('Coupons 百分比校验文案', src, "'实付百分比应在 1 到 100 之间'")
  checkMatch('Coupons 减免金额校验文案', src, "'减免金额应在 0.01 到 100000 美元之间'")
  checkMatch('Coupons 校验拒绝非数字 / 非有限值', src, /typeof value !== 'number' \|\| !Number\.isFinite\(value\) \|\| value < min \|\| value > max/)
  check('Coupons 校验文案新建/编辑各一份（createRules + editRules）', (src.match(/实付百分比应在 1 到 100 之间/g) || []).length, 2)

  // ---- 契约门：创建载荷（指定自定义码时数量强制 1、码大写去空格、有效期二选一） ----
  checkMatch('Coupons 自定义码 trim + 大写', src, 'code: f.code ? f.code.trim().toUpperCase() : undefined,')
  checkMatch('Coupons 自定义码数量强制 1', src, 'count: f.code ? 1 : Number(f.count || 1),')
  checkMatch('Coupons 按天有效期仅 >0 才带 valid_days', src, 'if (Number(f.valid_days || 0) > 0) payload.valid_days = Number(f.valid_days)')
  checkMatch('Coupons 按日期有效期带 valid_until', src, 'payload.valid_until = f.valid_until_text')
  checkMatch('Coupons 创建金额 Number 化', src, 'min_amount: Number(f.min_amount || 0),')
  checkMatch('Coupons 创建封顶 Number 化', src, 'max_discount: Number(f.max_discount || 0),')

  // ---- 契约门：编辑载荷显式传 plan_id（null 表示取消套餐限定）与 valid_until ----
  checkMatch('Coupons 编辑显式传 plan_id（含 null）', src, 'plan_id: f.plan_id || null,')
  checkMatch('Coupons 编辑清空 valid_until 不发值', src, 'valid_until: f.valid_until_text || undefined,')
  checkMatch('Coupons 保存提示只影响之后的订单', src, '只影响之后的订单，已下单的金额不变')

  // ---- 契约门：停用券（危险方向）要确认，且说明已下订单不受影响；启用直接放行 ----
  checkMatch('Coupons 停用前确认', src, 'if (row.is_active) {')
  checkMatch('Coupons 停用确认文案说明已下订单不受影响', src, '已下的订单不受影响')

  // ---- 契约门：占用额度统计（reserved 预订中 / consumed 已核销） ----
  checkMatch('Coupons 统计 reserved 占用中', src, /const reserved = coupons\.value\.reduce\(\(acc, c\) => acc \+ \(c\.stats\?\.reserved \|\| 0\), 0\)/)
  checkMatch('Coupons 统计 consumed 已核销', src, /const consumed = coupons\.value\.reduce\(\(acc, c\) => acc \+ \(c\.stats\?\.consumed \|\| 0\), 0\)/)
}

// ======================================================================
// 二、会员卡码 MemberCodes.vue：有效期换算（真实函数执行）+ 生成/批量停用契约
// ======================================================================
{
  const { src } = view('MemberCodes.vue')

  // 固定本地时间 2027-01-01 12:00:00，让日期换算与运行时区无关
  const fixedNow = new Date(2027, 0, 1, 12, 0, 0)
  class FakeDate extends Date {
    constructor(...args) {
      if (args.length === 0) super(fixedNow.getTime())
      else super(...args)
    }
    static now() { return fixedNow.getTime() }
  }
  const warnings = []
  const ElMessage = { warning: (msg) => warnings.push(msg) }

  const genForm = {
    value: {
      code_type: 2, days: 30, expires_mode: 'days', expires_days: 30, expires_date: '',
      reward_type: 'subscription',
    },
  }
  const { resolveExpiresDays } = loadFromView(
    'MemberCodes.vue',
    ['resolveExpiresDays'],
    { genForm, ElMessage, Date: FakeDate },
  )

  // ---- 按天数：原样返回（含 0 与 3650 边界） ----
  genForm.value.expires_mode = 'days'
  genForm.value.expires_days = 30
  warnings.length = 0
  check('有效期按天数直接返回 30', resolveExpiresDays(), 30)
  genForm.value.expires_days = 0
  check('有效期按天数 0 行原样返回（不误判为未填）', resolveExpiresDays(), 0)
  genForm.value.expires_days = 3650
  check('有效期按天数 3650 原样返回', resolveExpiresDays(), 3650)
  check('按天数模式不弹警告', warnings, [])

  // ---- 按绝对日期：未选日期拦下 ----
  genForm.value.expires_mode = 'date'
  genForm.value.expires_date = ''
  warnings.length = 0
  check('绝对日期未选返回 null', resolveExpiresDays(), null)
  check('绝对日期未选弹提示', warnings, ['请选择绝对有效日期，或切回「按天数」'])

  // ---- 绝对日期换算：今天 23:59:59 截止算 1 天，明天算 2 天（含当天） ----
  genForm.value.expires_date = '2027-01-01'
  warnings.length = 0
  check('绝对日期=今天 → 1 天', resolveExpiresDays(), 1)
  genForm.value.expires_date = '2027-01-02'
  check('绝对日期=明天 → 2 天（按当天 23:59:59 截止向上取整）', resolveExpiresDays(), 2)

  // ---- 过去日期拒绝 ----
  genForm.value.expires_date = '2026-12-31'
  warnings.length = 0
  check('绝对日期=昨天返回 null', resolveExpiresDays(), null)
  check('绝对日期=昨天弹提示', warnings, ['绝对有效日期须在今天之后'])

  // ---- 超长日期封顶 3650 天（与后端上限一致） ----
  genForm.value.expires_date = '2040-01-01'
  warnings.length = 0
  check('绝对日期超长封顶 3650 天', resolveExpiresDays(), 3650)
  check('封顶不弹警告', warnings, [])

  // ---- 契约门：生成会员卡码（钱/权益）载荷与守卫 ----
  checkMatch('MemberCodes 余额码不能配白名单码', src, "if (genForm.value.reward_type === 'balance' && genForm.value.code_type === 3)")
  checkMatch('MemberCodes 余额码+白名单提示文案', src, '余额码不能与白名单码组合，请改奖励类型或改码的用途')
  checkMatch('MemberCodes 白名单码天数发 -1（永久）', src, 'days: genForm.value.code_type === 3 ? -1 : genForm.value.days,')
  checkMatch('MemberCodes 余额面额仅余额码发送', src, 'balance_value: genForm.value.reward_type === \'balance\' ? genForm.value.balance_value : undefined,')
  checkMatch('MemberCodes 生成载荷带 expires_days', src, 'expires_days: expiresDays,')
  checkMatch('MemberCodes 生成载荷带 reward_type 与 discount_pct', src, 'discount_pct: genForm.value.discount_pct,')
  checkMatch('MemberCodes 余额面额默认字符串避免 float 丢精度', src, "balance_value: '50',")
  checkMatch('MemberCodes 余额面额注释说明字符串口径', src, '字符串避免 float 丢精度')

  // ---- 契约门：打开生成向导的默认值 ----
  checkMatch('MemberCodes 续期码默认 7 天 / 白名单码默认 30 天', src, 'genForm.value.days = codeType === 2 ? 7 : 30')
  checkMatch('MemberCodes 打开向导重置有效期模式为按天数', src, "genForm.value.expires_mode = 'days'")
  checkMatch('MemberCodes 打开向导清空绝对日期', src, "genForm.value.expires_date = ''")
  checkMatch('MemberCodes 生成默认归属当前服', src, 'genForm.value.realm_id = realm.activeId ?? null')
  checkMatch('MemberCodes 白名单码展示为永久', src, "genForm.value.code_type === 3 ? '永久' : `${genForm.value.days} 天`")
}

// ======================================================================
// 三、订单 Orders.vue：状态映射 + 补单/退款/关单关键分支契约
// ======================================================================
{
  const { src } = view('Orders.vue')
  const { STATUS_META, statusText, statusType, statusPill } = loadFromView(
    'Orders.vue',
    ['STATUS_META', 'statusText', 'statusType', 'statusPill'],
  )

  // ---- 状态文案与语气 ----
  check('statusText 已支付', statusText('paid'), '已支付')
  check('statusText 待支付', statusText('pending'), '待支付')
  check('statusText 已退款', statusText('refunded'), '已退款')
  check('statusText 已关闭', statusText('closed'), '已关闭')
  check('statusText 未知状态原样返回', statusText('weird'), 'weird')
  check('statusType 已支付 success', statusType('paid'), 'success')
  check('statusType 待支付 warning', statusType('pending'), 'warning')
  check('statusType 已退款 danger', statusType('refunded'), 'danger')
  check('statusType 已关闭 info', statusType('closed'), 'info')
  check('statusType 未知状态兜底 info', statusType('weird'), 'info')
  check('statusPill 待支付琥珀', statusPill('pending'), 'is-butter')
  check('statusPill 已支付薄荷', statusPill('paid'), 'is-mint')
  check('statusPill 已退款珊瑚', statusPill('refunded'), 'is-coral')
  check('statusPill 已关闭灰', statusPill('closed'), 'is-mute')
  check('statusPill 未知状态灰', statusPill('weird'), 'is-mute')
  check('STATUS_META 四种状态齐全', Object.keys(STATUS_META).sort(), ['closed', 'paid', 'pending', 'refunded'])

  // ---- 契约门：退款 / 批量退款默认开关（默认回滚权益、默认撤回返利、默认不允许余额为负） ----
  checkMatch('Orders 单条退款表单默认值', src, /const refundDialog = ref\(\{\s*visible: false,\s*row: null as OrderRow \| null,\s*reason: '',\s*revoke: true,\s*allowNegative: false,\s*reverseRebate: true,\s*\}\)/)
  checkMatch('Orders 批量退款表单默认值', src, /const batchRefundDialog = ref\(\{\s*visible: false,\s*ids: \[\] as string\[\],\s*reason: '',\s*revoke: true,\s*allowNegative: false,\s*reverseRebate: true,\s*\}\)/)

  // ---- 契约门：批量补单只处理待支付、上限 100、失败留在选中态可重试 ----
  checkMatch('Orders 批量补单只筛待支付', src, "const pendings = selectedOrders().filter((o) => o.status === 'pending')")
  checkMatch('Orders 批量补单空选提示', src, "ElMessage.warning('所选项中没有待支付订单')")
  checkMatch('Orders 批量补单超上限拦截', src, 'if (pendings.length > BULK_LIMIT)')
  checkMatch('Orders 批量补单逐单调 markOrderPaid', src, 'runBulkOperation(pendings.map((o) => o.order_id), (id) => markOrderPaid(id))')
  checkMatch('Orders 批量补单汇总动词「补单」', src, "bulkSummaryText(summary, '补单')")
  checkMatch('Orders 批量补单失败保留选中态', src, 'selection.selectedKeys.value = summary.failedKeys as RowKey[]')

  // ---- 契约门：批量退款只处理已支付、上限 100、并发 2、拒绝空原因 ----
  checkMatch('Orders 批量退款只筛已支付', src, "const ids = selectedOrders().filter((o) => o.status === 'paid').map((o) => o.order_id)")
  checkMatch('Orders 批量退款空选提示', src, "ElMessage.warning('所选项中没有已支付订单')")
  checkMatch('Orders 批量退款超上限拦截', src, 'if (ids.length > BULK_LIMIT)')
  checkMatch('Orders 批量退款汇总动词「退款」', src, "bulkSummaryText(summary, '退款')")
  checkMatch('Orders 批量退款并发 2', src, '{ concurrency: 2 }')
  check('Orders 退款原因必填校验有两处（单条 + 批量）', (src.match(/if \(!d\.reason\.trim\(\)\) \{/g) || []).length, 2)
  checkMatch('Orders 退款原因必填提示', src, '请填写退款原因（对账与客服复盘都要用）')

  // ---- 契约门：单条/批量退款发给后端的开关字段一致 ----
  check('Orders revoke_entitlement 透传', (src.match(/revoke_entitlement: d\.revoke,/g) || []).length, 2)
  check('Orders allow_negative 透传', (src.match(/allow_negative: d\.allowNegative,/g) || []).length, 2)
  check('Orders reverse_rebate 透传', (src.match(/reverse_rebate: d\.reverseRebate,/g) || []).length, 2)
  check('Orders 退款原因两端都 trim 后提交', (src.match(/reason: d\.reason\.trim\(\),/g) || []).length, 2)
  checkMatch('Orders 退款成功提示撤回返利金额', src, 'if (res.rebate_reversed) bits.push(`撤回返利 $${res.rebate_reversed}`)')
  checkMatch('Orders 退款成功提示回滚天数', src, 'if (res.revoked_days) bits.push(`回滚 ${res.revoked_days} 天`)')
  checkMatch('Orders 退款成功提示撤销订阅', src, "if (res.cancelled) bits.push('该订阅已撤销')")
  checkMatch('Orders 返利撤回失败提示待处理', src, '返利未能撤回（邀请人余额不足，计提行已标记待处理）')

  // ---- 契约门：关单 / 补单确认与调用 ----
  checkMatch('Orders 关单前确认并说明未支付用户不收到通知', src, '它还没有支付，用户不会收到通知')
  checkMatch('Orders 关单调 closeOrder', src, 'await closeOrder(row.order_id)')
  checkMatch('Orders 单条补单调 markOrderPaid', src, 'await markOrderPaid(row.order_id)')
  checkMatch('Orders 补单确认文案用于线下收款或回调丢失', src, '用于线下收款或回调丢失的补单')
}

// ======================================================================
// 四、用户 Users.vue：授予/延长会员与授权卡片（会员状态）逻辑
// ======================================================================
{
  const { src } = view('Users.vue')
  const { fmtCount, grantState, grantReason } = loadFromView(
    'Users.vue',
    ['fmtCount', 'grantState', 'grantReason'],
    { formatDate },
  )

  // ---- fmtCount：null 显示 — 而不是 0；千分位 ----
  check('fmtCount null → —', fmtCount(null), '—')
  check('fmtCount undefined → —', fmtCount(undefined), '—')
  check('fmtCount 0 → 0', fmtCount(0), '0')
  check('fmtCount 12 → 12', fmtCount(12), '12')
  check('fmtCount 1234 → 1,234', fmtCount(1234), '1,234')
  check('fmtCount 1234567 → 1,234,567', fmtCount(1234567), '1,234,567')

  // ---- grantState：即将到期显示剩余天数，缺 subscription 兜底 0 天 ----
  check('grantState warn 显示剩余天数', grantState({ state: 'warn', grant_label: '会员', subscription: { days_left: 3 } }), { cls: 'warn', text: '3 天后到期' })
  check('grantState warn 缺 subscription 兜底 0 天', grantState({ state: 'warn', grant_label: '会员' }), { cls: 'warn', text: '0 天后到期' })
  check('grantState ok 用授权标签', grantState({ state: 'ok', grant_label: '永久会员' }), { cls: 'ok', text: '永久会员' })
  check('grantState off 用授权标签', grantState({ state: 'off', grant_label: '未开通' }), { cls: 'off', text: '未开通' })

  // ---- grantReason：会员来源一句话 ----
  const end = '2027-01-01T00:00:00'
  check(
    'grantReason 生效订阅',
    grantReason({ grant: 'subscription', subscription: { plan_name: '年卡', end_date: end } }),
    `年卡 · ${formatDate(end)} 到期`,
  )
  check(
    'grantReason 生效订阅缺套餐名兜底会员',
    grantReason({ grant: 'subscription', subscription: { end_date: end } }),
    `会员 · ${formatDate(end)} 到期`,
  )
  check(
    'grantReason 退款取消',
    grantReason({ grant: 'expired', subscription: { plan_name: '年卡', cancelled: true } }),
    '年卡 已退款取消',
  )
  check(
    'grantReason 已到期',
    grantReason({ grant: 'expired', subscription: { plan_name: '年卡', end_date: end } }),
    `年卡 已于 ${formatDate(end)} 到期`,
  )
  check(
    'grantReason 已到期缺套餐名兜底会员',
    grantReason({ grant: 'expired', subscription: { end_date: end } }),
    `会员 已于 ${formatDate(end)} 到期`,
  )
  check(
    'grantReason 未开通会员提示付费墙',
    grantReason({ grant: 'none' }),
    '未开通会员，播放会被付费墙拦下',
  )

  // ---- 契约门：授予 / 延长会员载荷 ----
  checkMatch('Users 授予会员必须选套餐', src, 'if (!subForm.planId) {')
  checkMatch('Users 未选套餐提示', src, "ElMessage.warning('请选择套餐')")
  checkMatch('Users 授予会员载荷 plan_id + duration_days', src, 'grantSubscription(u.id, { plan_id: subForm.planId, duration_days: subForm.days })')
  checkMatch('Users 延长会员必须已有生效订阅', src, "if (!u.subscription_id) { ElMessage.warning('该用户当前无生效订阅，无法延长'); return }")
  checkMatch('Users 延长会员载荷 days', src, 'extendSubscription(u.subscription_id, subForm.days)')
  checkMatch('Users 切套餐同步 duration_days', src, 'if (plan) subForm.days = plan.duration_days')
  checkMatch('Users 打开授予表单默认套餐天数（缺省 30）', src, 'subForm.days = plans.value[0]?.duration_days ?? 30')
  checkMatch('Users 打开延长表单默认 30 天', src, /subForm\.mode = 'extend'\s*\n\s*subForm\.days = 30/)
}

console.log(`\n${passed} passed`)
