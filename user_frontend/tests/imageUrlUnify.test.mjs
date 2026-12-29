// 统一图片 URL 回归（2026-12-29，前端真按需加载 + 统一图片 URL）：
// 线上实测同一张海报被两条路径拼出两套参数顺序
//   posterUrl()    → ?maxWidth=520&api_key=…
//   imageAuthUrl() → ?api_key=…&maxWidth=520
// 浏览器按整串缓存 → 同图重复下载（11 张 / 727 KB）+ loaded 复位闪烁。
// 口径：所有条目图 URL 统一为 maxWidth → format=webp → api_key → 其余按名排序。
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

/* ---------------- 确定性参数顺序：maxWidth → format=webp → api_key ---------------- */
check(
  '条目图裸地址补 maxWidth + format=webp + api_key',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 520, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=520&format=webp&api_key=${KEY}`,
)
check(
  'api_key 在前 / maxWidth 在后的旧串被规整为同一串',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?api_key=${KEY}&maxWidth=520`, { maxWidth: 520, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=520&format=webp&api_key=${KEY}`,
)
check(
  'posterUrl 与 imageAuthUrl 两条路径产出完全一致（同 id、同宽、同 key）',
  canonicalImageUrl(`${BASE}/emby/Items/abc/Images/Primary`, { maxWidth: 520, apiKey: KEY }),
  canonicalImageUrl(`/emby/Items/abc/Images/Primary`, { maxWidth: 520, apiKey: KEY }).replace(/^\/emby/, `${BASE}/emby`),
)
check(
  '无 maxWidth 时不补尺寸，但仍有 format=webp + api_key',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Backdrop`, { apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Backdrop?format=webp&api_key=${KEY}`,
)
check(
  '既带 format=jpg 的地址也被统一为 format=webp（单一口径）',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?format=jpg&api_key=${KEY}`, { maxWidth: 320 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=320&format=webp&api_key=${KEY}`,
)
check(
  '既有 maxWidth 优先（旧 withImageWidth 尊重既有档位口径）',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?maxWidth=320`, { maxWidth: 520, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=320&format=webp&api_key=${KEY}`,
)
check(
  '既有 api_key 原样保留且优先于 opts',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?api_key=oldKey`, { maxWidth: 240, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=240&format=webp&api_key=oldKey`,
)
check(
  'api_key 特殊字符按 encodeURIComponent 编码',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 240, apiKey: 'a+b/c=d' }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=240&format=webp&api_key=${encodeURIComponent('a+b/c=d')}`,
)
check(
  '其它参数保留并按名排序排在固定三段之后',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?tag=z&alpha=1&api_key=${KEY}`, { maxWidth: 456 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=456&format=webp&api_key=${KEY}&alpha=1&tag=z`,
)
check(
  'width 取整（浮点容错）',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 319.6, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=320&format=webp&api_key=${KEY}`,
)
check(
  'hash 保留在末尾',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary?a=1#frag`, { maxWidth: 100, apiKey: KEY }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=100&format=webp&api_key=${KEY}&a=1#frag`,
)
check('空串返回空串', canonicalImageUrl('', { maxWidth: 520, apiKey: KEY }), '')
check(
  '无 key 时不出空 api_key 参数',
  canonicalImageUrl(`${BASE}/emby/Items/123/Images/Primary`, { maxWidth: 520 }),
  `${BASE}/emby/Items/123/Images/Primary?maxWidth=520&format=webp`,
)

/* ---------------- 非条目图：语义未知，不碰 format / maxWidth ---------------- */
const EXT = 'https://image.tmdb.org/t/p/w500/poster.jpg'
check('外链图不加 format / maxWidth', canonicalImageUrl(EXT, { maxWidth: 520 }), EXT)
check(
  '外链图缺 key 时按旧口径补 api_key（不加 format）',
  canonicalImageUrl(EXT, { maxWidth: 520, apiKey: KEY }),
  `${EXT}?api_key=${KEY}`,
)
ok('条目图路由判定', isEmbyItemImage(`${BASE}/emby/Items/1/Images/Primary`) && !isEmbyItemImage(EXT))

/* ---------------- sameImageUrl：规范化后比较 ---------------- */
check('同图两套顺序 → sameImageUrl 为 true',
  sameImageUrl(`${BASE}/emby/Items/1/Images/Primary?maxWidth=520&api_key=k`, `${BASE}/emby/Items/1/Images/Primary?api_key=k&maxWidth=520`), true)
check('首尾空白差异 → true', sameImageUrl(` ${BASE}/emby/Items/1/Images/Primary?maxWidth=520 `, `${BASE}/emby/Items/1/Images/Primary?maxWidth=520`), true)
check('空串 vs 非空 → false', sameImageUrl(`${BASE}/emby/Items/1/Images/Primary?maxWidth=520`, '  '), false)
check('不同尺寸档 → false', sameImageUrl(`${BASE}/emby/Items/1/Images/Primary?maxWidth=240`, `${BASE}/emby/Items/1/Images/Primary?maxWidth=456`), false)
check('不同 api_key → false', sameImageUrl(`${BASE}/emby/Items/1/Images/Primary?maxWidth=240&api_key=a`, `${BASE}/emby/Items/1/Images/Primary?maxWidth=240&api_key=b`), false)
check('空串与空值 → true', sameImageUrl('', null), true)
check('重排键稳定', imageUrlCompareKey(`${BASE}/emby/Items/1/Images/Primary?b=2&a=1`), `${BASE}/emby/Items/1/Images/Primary?a=1&b=2`)

/* ---------------- imageKey 旧入口也走同一口径 ---------------- */
setEmbyApiKey(KEY)
check(
  'withImageKey + withImageWidth 与 canonicalImageUrl 同串',
  withImageWidth(withImageKey('/emby/Items/9/Images/Primary'), 320),
  canonicalImageUrl('/emby/Items/9/Images/Primary', { maxWidth: 320, apiKey: KEY }),
)
check(
  'withImageKey 对条目图也带 format=webp',
  withImageKey('/emby/Items/9/Images/Primary'),
  `/emby/Items/9/Images/Primary?format=webp&api_key=${KEY}`,
)
setEmbyApiKey('')

/* ---------------- 源码契约：两个构造入口都走 canonicalImageUrl ---------------- */
const emby = read('../src/api/emby.ts')
const imageUrlBody = emby.match(/export function imageUrl\([^)]*\): string \{([\s\S]*?)\n\}/)
ok('emby.ts imageUrl 存在', !!imageUrlBody)
ok('imageUrl 走 canonicalImageUrl', /canonicalImageUrl\(/.test(imageUrlBody[1]))
ok('imageUrl 不再手工拼 maxWidth / api_key 参数', !/params\.push|api_key=/.test(imageUrlBody[1]))
const authBody = emby.match(/export function imageAuthUrl\([^)]*\): string \{([\s\S]*?)\n\}/)
ok('imageAuthUrl 存在且走 canonicalImageUrl', !!authBody && /canonicalImageUrl\(/.test(authBody[1]))
ok('imageAuthUrl 不再单独调用 withImageWidth/withImageKey', !!authBody && !/withImageWidth|withImageKey/.test(authBody[1]))
ok('emby.ts 不再引入 withImageKey/withImageWidth', !/import \{[^}]*withImage(Key|Width)[^}]*\} from '@\/api\/imageKey'/.test(emby))
ok('canonicalImageUrl 固定补 format=webp', /key: 'format', value: 'webp'/.test(read('../src/utils/imageUrl.ts')))

const card = read('../src/components/stream/StreamPosterCard.vue')
ok('StreamPosterCard 接入 useInView', /useInView\(/.test(card) && /ref="posterEl"/.test(card))
ok('StreamPosterCard 真图受 inView 门控', /v-if="image && inView && !broken"/.test(card))
ok('StreamPosterCard 真图不再只靠原生 loading="lazy"', !/<img[^>]*loading="lazy"/.test(card))
ok('StreamPosterCard 地址比较用 sameImageUrl（等价不重置 loaded）', /sameImageUrl\(next, prev\)/.test(card))
const cardTpl = card.slice(card.indexOf('<template>'), card.indexOf('</template>'))
ok('StreamPosterCard 无骨架屏 / 遮罩新增（离屏保持 blurhash 占位）', !/skeleton|骨架|mask|overlay/i.test(cardTpl))

console.log(`\nALL PASS (${passed})`)
