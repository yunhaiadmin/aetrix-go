// 联系客服深链回归：统一跳 Bot 客服系统 src_support，与官网抽屉同口径；
// Bot 未配置（空名）返回空串，入口据此不渲染，不回落站内工单页。
// 运行：cd user_frontend && node --experimental-strip-types tests/supportBot.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const { supportBotUrl } = await import('../src/utils/supportBot.ts')

assert.strictEqual(supportBotUrl('Aetrixemby_bot'), 'https://t.me/Aetrixemby_bot?start=src_support')
assert.strictEqual(supportBotUrl('@Aetrixemby_bot '), 'https://t.me/Aetrixemby_bot?start=src_support')
assert.strictEqual(supportBotUrl(''), '')
assert.strictEqual(supportBotUrl('  '), '')

// 钱包胶囊不再跳站内工单页
const wallet = readFileSync(new URL('../src/views/game/WalletView.vue', import.meta.url), 'utf8')
assert.ok(!wallet.includes('to="/game/requests">联系客服'), '钱包联系客服仍跳站内工单页')
assert.ok(wallet.includes('supportBotUrl'), '钱包未接客服深链')

// 包 C 回归：Bot 用户名接口失败/为空时仍有兜底深链，胶囊不消失；提示文案对齐 Bot 客服
assert.ok(/supportUrl = ref\(supportBotUrl\(FALLBACK_SUPPORT_BOT\)\)/.test(wallet), '钱包客服胶囊缺默认兜底链接')
assert.ok(wallet.includes("FALLBACK_SUPPORT_BOT = 'Aetrixemby_bot'"), '钱包兜底 Bot 用户名缺失')
assert.ok(/if \(url\) supportUrl\.value = url/.test(wallet), '接口返回空时不应清空兜底链接')
assert.ok(wallet.includes('客服 Bot') && !wallet.includes('「联系客服」提交工单'), '钱包提示文案未对齐 Bot 客服')
assert.ok(wallet.includes('v-if="supportUrl"') && wallet.includes(':href="supportUrl"'), '钱包客服胶囊链接失效')

console.log('PASS supportBot')
