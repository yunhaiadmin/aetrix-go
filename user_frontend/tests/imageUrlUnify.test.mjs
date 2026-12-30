// 统一图片 URL 回归（2026-12-29 统一参数顺序；2026-12-30 治本：图片鉴权走
// 同源 HttpOnly Cookie，网页端图片 URL 去 api_key）。
//
// 口径：所有条目图 URL 统一为 maxWidth → format=webp → 其余按名排序，
// 默认不再带 api_key（旧的残留 api_key 也被剥掉）；只有跨源部署回退时才由
// 调用方显式传 opts.apiKey（api_key 排在 format 之后）。外链图床绝不拼 key。
// 运行：cd user_frontend && node --experimental-strip-types tests/imageUrlUnify.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const { canonicalImageUrl, sameImageUrl, imageUrlCompareKey, isEmbyItemImage } = await import(
  '../src/utils/imageUrl.ts'
)
const { setEmbyApiKey, withImageKey, withImageWidth } = await import('../src/api/imageKey.ts')

const read = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, `${name}: ${JSON.stringify(actual)} !== ${JSON.stringify(expected)}`)
  passed += 1
  console.log(`PASS ${name}`)
}
function ok(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const BASE = 'https://ea.example.com'
const KEY = 'web-token-abc123'

/* ---------------- 同源网页端：确定性参数顺序，绝不带 api_key ---------------- */
check(
  '条目图裸地址补 maxWidth + format=webp，不再带 api_key',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 520 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=520&format=webp`,
)
check(
  '残留旧的 api_key（前/后位置）被剥掉，规整为无 key 的同串',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?api_key=${KEY}&maxWidth=520`, { maxWidth: 520 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=520&format=webp`,
)
check(
  'posterUrl 与 imageAuthUrl 两条路径产出完全一致（同 id、同宽）',
  canonicalImageUrl(`${BASE}/emby/Items/abc/Images/Primary`, { maxWidth: 520 }),
  canonicalImageUrl(`/emby/Items/abc/Images/Primary`, { maxWidth: 520 }).replace(/^\/emby/, `${BASE}/emby`),
)
check(
  '无 maxWidth 时不补尺寸，仍有 format=webp',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Backdrop`),
  `${BASE}/emby/Items/123/Images/Backdrop?format=webp`,
)
check(
  '既带 format=jpg / api_key 的地址被统一为 format=webp 且去 key',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?format=jpg&api_key=${KEY}`, { maxWidth: 320 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=320&format=webp`,
)
check(
  '既有 maxWidth 优先（旧 withImageWidth 尊重既有档位口径）',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?maxWidth=320`, { maxWidth: 520 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=320&format=webp`,
)
check(
  '其它参数保留并按名排序排在固定两段之后',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?tag=z&alpha=1&api_key=${KEY}`, { maxWidth: 456 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=456&format=webp&alpha=1&tag=z`,
)
check(
  'width 取整（浮点容错）',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 319.6 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=320&format=webp`,
)
check(
  'hash 保留在末尾',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?a=1#frag`, { maxWidth: 100 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=100&format=webp&a=1#frag`,
)
check('空串返回空串', canonicalImageUrl('', { maxWidth: 520 }), '')

/* ---------------- 跨源回退（分离部署）：调用方显式传 apiKey 才带 ---------------- */
check(
  '跨源回退显式传 apiKey：api_key 排在 format 之后',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 520, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=520&format=webp&api_key=${KEY}`,
)
check(
  '跨源回退特殊字符按 encodeURIComponent 编码',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 240, apiKey: 'a+b/c=d' }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=240&format=webp&api_key=${encodeURIComponent('a+b/c=d')}`,
)
check(
  '跨源回退既有 api_key 原样保留且优先于 opts',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?api_key=oldKey`, { maxWidth: 240, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=240&format=webp&api_key=oldKey`,
)

/* ---------------- 非条目图 ---------------- */
const PERSON = '/emby/Persons/张三/Images/Primary'
check('人物图同源：剥掉 api_key，不加 format / maxWidth', canonicalImageUrl(`${PERSON}?api_key=${KEY}`), PERSON)
check(
  '人物图跨源回退：显式传 apiKey 时补在末尾',
  canonicalImageUrl(PERSON, { apiKey: KEY }),
  `${PERSON}?api_key=${KEY}`,
)
const EXT = 'https://image.tmdb.org/t/p/w500/poster.jpg'
check('外链图不加 format / maxWidth / api_key', canonicalImageUrl(EXT, { maxWidth: 520, apiKey: KEY }), EXT)
ok('条目图路由判定', isEmbyItemImage(`${BASE}/emby/Items/1/Images/Primary`) && !isEmbyItemImage(EXT))

/* ---------------- sameImageUrl：规范化后比较 ---------------- */
check('同图两套顺序 → sameImageUrl 为 true',
  sameImageUrl(`${BASE}/emby/Items/1/Images/Primary?maxWidth=520&api_key=k`, `${BASE}/emby/Items/1/Images/Primary?api_key=k&maxWidth=520`), true)
check('首尾空白差异 → true', sameImageUrl(` ${BASE}/emby/Items/1/Images/Primary?maxWidth=520 `, `${BASE}/emby/Items/1/Images/Primary?maxWidth=520`), true)
check('空串 vs 非空 → false', sameImageUrl(`${BASE}/emby/Items/1/Images/Primary?maxWidth=520`, '  '), false)
check('不同尺寸档 → false', sameImageUrl(`${BASE}/emby/Items/1/Images/Primary?maxWidth=240`, `${BASE}/emby/Items/1/Images/Primary?maxWidth=456`), false)
check('空串与空值 → true', sameImageUrl('', null), true)
check('重排键稳定', imageUrlCompareKey(`${BASE}/emby/Items/1/Images/Primary?b=2&a=1`), `${BASE}/emby/Items/1/Images/Primary?a=1&b=2`)

/* ---------------- imageKey 旧入口也走同一口径（无 api_key） ---------------- */
setEmbyApiKey(KEY)
check(
  'withImageKey + withImageWidth 与 canonicalImageUrl 同串（无 api_key）',
  withImageWidth(withImageKey('/emby/Items/9/Images/Primary'), 320),
  '/emby/Items/9/Images/Primary?maxWidth=320&format=webp',
)
check(
  'withImageKey 对条目图带 format=webp 且不带 api_key',
  withImageKey('/emby/Items/9/Images/Primary'),
  '/emby/Items/9/Images/Primary?format=webp',
)
setEmbyApiKey('')

/* ---------------- 源码契约：同源不拼 key、跨源才回退、视频流不受影响 ---------------- */
const emby = read('../src/api/emby.ts')
const imageUrlBody = emby.match(/export function imageUrl\([^)]*\): string \{([\s\S]*?)\n\}/)
ok('emby.ts imageUrl 存在', !!imageUrlBody)
ok('imageUrl 走 canonicalImageUrl', /canonicalImageUrl\(/.test(imageUrlBody[1]))
ok('imageUrl 不再手工拼 maxWidth / api_key 参数', !/params\.push|api_key=/.test(imageUrlBody[1]))
ok(
  'imageUrl 的 apiKey 仅跨源回退时传（isCrossOriginUrl 门控）',
  /apiKey:\s*isCrossOriginUrl\(url\)\s*\?\s*embyApiKeyRef\.value\s*\|\|\s*undefined\s*:\s*undefined/.test(imageUrlBody[1]),
)
const authBody = emby.match(/export function imageAuthUrl\([^)]*\): string \{([\s\S]*?)\n\}/)
ok('imageAuthUrl 存在且走 canonicalImageUrl', !!authBody && /canonicalImageUrl\(/.test(authBody[1]))
ok('imageAuthUrl 不再单独调用 withImageWidth/withImageKey', !!authBody && !/withImageWidth|withImageKey/.test(authBody[1]))
ok(
  'imageAuthUrl 的 apiKey 仅跨源回退时传（isCrossOriginUrl 门控）',
  /apiKey:\s*isCrossOriginUrl\(abs\)\s*\?\s*embyApiKeyRef\.value\s*\|\|\s*undefined\s*:\s*undefined/.test(authBody[1]),
)
ok('emby.ts 不再引入 withImageKey/withImageWidth', !/import \{[^}]*withImage(Key|Width)[^}]*\} from '@\/api\/imageKey'/.test(emby))
ok('canonicalImageUrl 固定补 format=webp', /key: 'format', value: 'webp'/.test(read('../src/utils/imageUrl.ts')))

// 视频流 / 字幕 / 弹幕凭据不受影响：webPlayer 仍带 api_key，emby.ts 仍发 X-Emby-Token 头。
const webPlayer = read('../src/api/webPlayer.ts')
ok('webPlayer 播放上报仍读 emby_api_key 并带 api_key 参数', /localStorage\.getItem\('emby_api_key'\)/.test(webPlayer) && /params\.set\('api_key'/.test(webPlayer))
ok('emby.ts 接口请求仍发 X-Emby-Token 头', /'X-Emby-Token': key/.test(emby))
ok('emby.ts 读卡仍带 X-Web-Image-Key 头（多端复用同一把）', emby.includes("'X-Web-Image-Key': currentKey"))

const card = read('../src/components/stream/StreamPosterCard.vue')
ok('StreamPosterCard 接入 useInView', /useInView\(/.test(card) && /ref="posterEl"/.test(card))
ok('StreamPosterCard 真图受 inView 门控', /v-if="image && inView && !broken"/.test(card))
ok('StreamPosterCard 真图不再只靠原生 loading="lazy"', !/<img[^>]*loading="lazy"/.test(card))
ok('StreamPosterCard 地址比较用 sameImageUrl（等价不重置 loaded）', /sameImageUrl\(next, prev\)/.test(card))
const cardTpl = card.slice(card.indexOf('<template>'), card.indexOf('</template>'))
ok('StreamPosterCard 无骨架屏 / 遮罩新增（离屏保持 blurhash 占位）', !/skeleton|骨架|mask|overlay/i.test(cardTpl))

// <img> 不得带 crossorigin（否则同源图片请求不携带 Cookie）
ok('用户端 <img> 无 crossorigin 误伤', !/crossorigin|xlink:crossorigin/i.test(read('../src/components/stream/StreamPosterCard.vue')) && !/crossorigin/i.test(read('../src/components/stream/StreamLazyImg.vue')))

console.log(`\nALL PASS (${passed})`)
