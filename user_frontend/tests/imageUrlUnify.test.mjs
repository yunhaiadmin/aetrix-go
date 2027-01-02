// 统一图片 URL 回归（2026-12-29 统一参数顺序；2026-12-30 治本：图片鉴权走
// 同源 HttpOnly Cookie，网页端图片 URL 去 api_key；2026-12-30 补齐 #564：
// 网页端图片一律走门户同源相对路径 /emby/...，不再拼账号卡 base_url 的
// cdn.aetrix.love；档位收口到后端 EMBY_THUMB_WIDTHS 阶梯 160/240/320/400/600/640/1280）。
//
// 口径：所有条目图 URL 统一为 maxWidth（吸附阶梯）→ format=webp → 其余按名排序，
// 绝不带 api_key；绝对 Emby 图片地址规整为门户同源相对路径 /emby/...。
// 外链图床原样返回。视频流/字幕/弹幕 URL 不受影响（仍带原有 api_key）。
// 运行：cd user_frontend && node --experimental-strip-types tests/imageUrlUnify.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const { canonicalImageUrl, sameImageUrl, imageUrlCompareKey, isEmbyItemImage, snapImageWidth, IMAGE_WIDTH_LADDER } =
  await import('../src/utils/imageUrl.ts')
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

const CDN = 'https://cdn.aetrix.love'
const KEY = 'web-token-abc123'

/* ---------------- 同源化：绝对 Emby 地址 → 门户同源相对路径，绝不带 api_key ---------------- */
check(
  '绝对 cdn 条目图 → 门户同源 /emby/Items/...，无 api_key',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary`, { maxWidth: 520 }),
  '/emby/Items/123/Images/Primary?maxWidth=600&format=webp',
)
ok(
  '同源输出不含 api_key 也不含 cdn 域名',
  !canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary?api_key=${KEY}`, { maxWidth: 520 }).includes('api_key') &&
    !canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary`, { maxWidth: 320 }).includes('cdn.aetrix.love'),
)
check(
  '残留旧的 api_key（前/后位置）被剥掉，规整为无 key 的同串',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary?api_key=${KEY}&maxWidth=520`, { maxWidth: 520 }),
  '/emby/Items/123/Images/Primary?maxWidth=600&format=webp',
)
check(
  '相对路径与绝对路径产出完全一致（imageUrl / imageAuthUrl 两条路径同串）',
  canonicalImageUrl(`${CDN}/emby/Items/abc/Images/Primary`, { maxWidth: 320 }),
  canonicalImageUrl('/emby/Items/abc/Images/Primary', { maxWidth: 320 }),
)
check(
  '写死的旧串（绝对 cdn + maxWidth=456）被收口到 600 档且同源',
  canonicalImageUrl(`${CDN}/emby/Items/abc/Images/Primary?maxWidth=456&format=jpg`),
  '/emby/Items/abc/Images/Primary?maxWidth=600&format=webp',
)
check(
  '无 maxWidth 时不补尺寸，仍有 format=webp',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Backdrop`),
  '/emby/Items/123/Images/Backdrop?format=webp',
)

/* ---------------- 档位收口：对齐后端阶梯 160/240/320/400/600/640/1280 ---------------- */
check('阶梯常量与后端 EMBY_THUMB_WIDTHS 默认一致', [...IMAGE_WIDTH_LADDER], [160, 240, 320, 400, 600, 640, 1280])
const snapCases = [
  [1, 160], [80, 160], [96, 160], [120, 160], [160, 160],
  [200, 240], [240, 240], [300, 320], [320, 320], [387, 400], [400, 400],
  [440, 600], [456, 600], [480, 600], [520, 600], [600, 600],
  [601, 640], [640, 640],
  [1080, 1280], [1280, 1280], [1600, 1280], [2000, 1280],
]
for (const [input, want] of snapCases) {
  check(`snapImageWidth(${input}) = ${want}`, snapImageWidth(input), want)
}
for (const w of [440, 456, 480, 520]) {
  check(
    `maxWidth=${w} 收口到 600（opts）`,
    canonicalImageUrl('/emby/Items/1/Images/Primary', { maxWidth: w }),
    '/emby/Items/1/Images/Primary?maxWidth=600&format=webp',
  )
  check(
    `maxWidth=${w} 收口到 600（既有 URL 参数）`,
    canonicalImageUrl(`/emby/Items/1/Images/Primary?maxWidth=${w}`),
    '/emby/Items/1/Images/Primary?maxWidth=600&format=webp',
  )
}
check(
  '既带 format=jpg / api_key 的地址被统一为 format=webp 且去 key',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary?format=jpg&api_key=${KEY}`, { maxWidth: 320 }),
  '/emby/Items/123/Images/Primary?maxWidth=320&format=webp',
)
check(
  '既有 maxWidth 优先（旧 withImageWidth 尊重既有档位口径）',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary?maxWidth=320`, { maxWidth: 520 }),
  '/emby/Items/123/Images/Primary?maxWidth=320&format=webp',
)
check(
  '其它参数保留并按名排序排在固定两段之后',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary?tag=z&alpha=1&api_key=${KEY}`, { maxWidth: 456 }),
  '/emby/Items/123/Images/Primary?maxWidth=600&format=webp&alpha=1&tag=z',
)
check(
  'width 取整（浮点容错）',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary`, { maxWidth: 319.6 }),
  '/emby/Items/123/Images/Primary?maxWidth=320&format=webp',
)
check(
  'hash 保留在末尾',
  canonicalImageUrl(`${CDN}/emby/Items/123/Images/Primary?a=1#frag`, { maxWidth: 100 }),
  '/emby/Items/123/Images/Primary?maxWidth=160&format=webp&a=1#frag',
)
check('空串返回空串', canonicalImageUrl('', { maxWidth: 520 }), '')

/* ---------------- 非条目图 ---------------- */
const PERSON = '/emby/Persons/张三/Images/Primary'
check('人物图同源：剥掉 api_key，不加 format / maxWidth', canonicalImageUrl(`${PERSON}?api_key=${KEY}`), PERSON)
check(
  '人物图绝对 cdn 地址 → 同源相对路径且去 key',
  canonicalImageUrl(`${CDN}/emby/Persons/Alice/Images/Primary?api_key=${KEY}`),
  '/emby/Persons/Alice/Images/Primary',
)
/* ---------------- sameOriginEmbyPath 新形态（包 C）：裸 /Items/、/Persons/ 与协议相对 // ---------------- */
check(
  '绝对地址无 /emby 前缀的 /Items/ 条目图 → 同源根相对路径 + 阶梯吸附 + 去 key',
  canonicalImageUrl(`${CDN}/Items/123/Images/Primary?api_key=${KEY}`, { maxWidth: 520 }),
  '/Items/123/Images/Primary?maxWidth=600&format=webp',
)
check(
  '绝对地址无 /emby 前缀的 /Persons/ 人物图 → 同源根相对路径，不加 format / maxWidth',
  canonicalImageUrl(`${CDN}/Persons/Alice/Images/Primary?api_key=${KEY}`),
  '/Persons/Alice/Images/Primary',
)
check(
  '协议相对 //cdn/emby/... → 同源 /emby/... 相对路径 + 阶梯吸附',
  canonicalImageUrl(`//cdn.aetrix.love/emby/Items/123/Images/Primary?maxWidth=456&api_key=${KEY}`),
  '/emby/Items/123/Images/Primary?maxWidth=600&format=webp',
)
check(
  '协议相对 //cdn/Items/... → 同源根相对路径',
  canonicalImageUrl('//cdn.aetrix.love/Items/abc/Images/Backdrop'),
  '/Items/abc/Images/Backdrop?format=webp',
)
check('协议相对外链（非 Emby 路径）原样返回', canonicalImageUrl('//image.tmdb.org/t/p/w500/poster.jpg'), '//image.tmdb.org/t/p/w500/poster.jpg')
check('其它域名下的无关路径原样返回', canonicalImageUrl('https://example.com/foo/bar.jpg'), 'https://example.com/foo/bar.jpg')
check('已带 /emby/ 的相对路径不受影响', canonicalImageUrl('/emby/Items/1/Images/Primary', { maxWidth: 320 }), '/emby/Items/1/Images/Primary?maxWidth=320&format=webp')

const EXT = 'https://image.tmdb.org/t/p/w500/poster.jpg'
check('外链图不加 format / maxWidth / api_key', canonicalImageUrl(EXT, { maxWidth: 520 }), EXT)
ok('条目图路由判定', isEmbyItemImage(`${CDN}/emby/Items/1/Images/Primary`) && !isEmbyItemImage(EXT))

/* ---------------- sameImageUrl：规范化后比较 ---------------- */
check('同图两套顺序 → sameImageUrl 为 true',
  sameImageUrl(`${CDN}/emby/Items/1/Images/Primary?maxWidth=520&api_key=k`, `${CDN}/emby/Items/1/Images/Primary?api_key=k&maxWidth=520`), true)
check('首尾空白差异 → true', sameImageUrl(` ${CDN}/emby/Items/1/Images/Primary?maxWidth=520 `, `${CDN}/emby/Items/1/Images/Primary?maxWidth=520`), true)
check('空串 vs 非空 → false', sameImageUrl(`${CDN}/emby/Items/1/Images/Primary?maxWidth=520`, '  '), false)
check('不同尺寸档 → false', sameImageUrl(`${CDN}/emby/Items/1/Images/Primary?maxWidth=320`, `${CDN}/emby/Items/1/Images/Primary?maxWidth=600`), false)
check('空串与空值 → true', sameImageUrl('', null), true)
check('重排键稳定', imageUrlCompareKey(`${CDN}/emby/Items/1/Images/Primary?b=2&a=1`), `${CDN}/emby/Items/1/Images/Primary?a=1&b=2`)

/* ---------------- imageKey 旧入口也走同一口径（无 api_key + 同源 + 收口） ---------------- */
setEmbyApiKey(KEY)
check(
  'withImageKey + withImageWidth 与 canonicalImageUrl 同串（无 api_key）',
  withImageWidth(withImageKey('/emby/Items/9/Images/Primary'), 320),
  '/emby/Items/9/Images/Primary?maxWidth=320&format=webp',
)
check(
  'withImageWidth 对绝对 cdn 地址也规整同源并收口到阶梯（520 → 600）',
  withImageWidth(`${CDN}/emby/Items/9/Images/Primary`, 520),
  '/emby/Items/9/Images/Primary?maxWidth=600&format=webp',
)
check(
  'withImageKey 对条目图带 format=webp 且不带 api_key',
  withImageKey('/emby/Items/9/Images/Primary'),
  '/emby/Items/9/Images/Primary?format=webp',
)
setEmbyApiKey('')

/* ---------------- 源码契约：同源相对路径、无 api_key、视频流不受影响 ---------------- */
const emby = read('../src/api/emby.ts')
const imageUrlBody = emby.match(/export function imageUrl\([^)]*\): string \{([\s\S]*?)\n\}/)
ok('emby.ts imageUrl 存在', !!imageUrlBody)
ok('imageUrl 走 canonicalImageUrl', /canonicalImageUrl\(/.test(imageUrlBody[1]))
ok('imageUrl 不再手工拼 maxWidth / api_key 参数', !/params\.push|api_key=/.test(imageUrlBody[1]))
ok(
  'imageUrl 构造门户同源相对路径 /emby/Items/...（不拼 embyBaseRef）',
  /`\/emby\/Items\/\$\{encodeURIComponent\(itemId\)\}\/Images\/\$\{kind\}`/.test(imageUrlBody[1]) &&
    !/embyBase|embyApiKeyRef|isCrossOriginUrl|apiKey/.test(imageUrlBody[1]),
)
const authBody = emby.match(/export function imageAuthUrl\([^)]*\): string \{([\s\S]*?)\n\}/)
ok('imageAuthUrl 存在且走 canonicalImageUrl', !!authBody && /canonicalImageUrl\(/.test(authBody[1]))
ok('imageAuthUrl 不再单独调用 withImageWidth/withImageKey', !!authBody && !/withImageWidth|withImageKey/.test(authBody[1]))
ok(
  'imageAuthUrl 不再拼 EA/cdn 前缀、不传 apiKey',
  !!authBody && !/withEmbyBase|embyBase|isCrossOriginUrl|apiKey|api_key/.test(authBody[1]),
)
ok('emby.ts 移除 isCrossOriginUrl / withEmbyBase 跨源回退', !/function isCrossOriginUrl|function withEmbyBase/.test(emby))
ok(
  'emby.ts 不再引入/使用 embyApiKeyRef（图片 URL 不用 key）',
  !/import \{[^}]*\bembyApiKeyRef\b[^}]*\} from '@\/api\/imageKey'/.test(emby) && !/embyApiKeyRef\.value/.test(emby),
)
ok('emby.ts 不再引入 withImageKey/withImageWidth', !/import \{[^}]*withImage(Key|Width)[^}]*\} from '@\/api\/imageKey'/.test(emby))
const imgUtil = read('../src/utils/imageUrl.ts')
ok('canonicalImageUrl 固定补 format=webp', /key: 'format', value: 'webp'/.test(imgUtil))
ok('canonicalImageUrl 做同源化与阶梯吸附', /sameOriginEmbyPath\(/.test(imgUtil) && /snapImageWidth\(/.test(imgUtil))
ok(
  'canonicalImageUrl 不再输出 api_key 参数',
  !/key: 'api_key'|opts\.apiKey|apiKey/.test(imgUtil.slice(imgUtil.indexOf('export function canonicalImageUrl'))),
)

// 列表/搜索海报 srcset 描述符与收口后的档位一致（240w / 320w / 400w）
for (const p of ['../src/views/panel/SearchView.vue', '../src/views/panel/LibraryBrowseView.vue']) {
  const src = read(p)
  ok(`${p} srcset 档位对齐 240w/320w/400w`, src.includes('posterUrl(item, 240)') && src.includes('posterUrl(item, 320)') && src.includes('posterUrl(item, 400)') && !src.includes('posterUrl(item, 600)'))
}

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

/* ---------------- 库封面版本 tag（2027-01-01 一致化） ----------------
   库封面 Primary tag = mtime / vb- 虚拟 tag，必须进 URL 换缓存键；
   条目 tag='1' 不带。canonical 保留 tag 且顺序确定（maxWidth →
   format → 其余按名排序），opts.tag 与既有 tag 冲突时以 opts 为准。 */
check(
  'canonical 带 tag：maxWidth → format → tag 顺序确定',
  canonicalImageUrl('/emby/Items/lib1/Images/Primary', { maxWidth: 320, tag: 'vb-abc123' }),
  '/emby/Items/lib1/Images/Primary?maxWidth=320&format=webp&tag=vb-abc123',
)
check(
  'canonical 既有 tag 参数保留（imageAuthUrl 路径）',
  canonicalImageUrl('/emby/Items/lib1/Images/Primary?tag=1735689600', { maxWidth: 600 }),
  '/emby/Items/lib1/Images/Primary?maxWidth=600&format=webp&tag=1735689600',
)
check(
  'opts.tag 覆盖既有 tag 且只留一个',
  canonicalImageUrl('/emby/Items/lib1/Images/Primary?tag=old', { maxWidth: 320, tag: 'new' }),
  '/emby/Items/lib1/Images/Primary?maxWidth=320&format=webp&tag=new',
)
check(
  '不传 tag 时 URL 与旧口径逐字一致（条目图缓存不失效）',
  canonicalImageUrl('/emby/Items/1/Images/Primary', { maxWidth: 320 }),
  '/emby/Items/1/Images/Primary?maxWidth=320&format=webp',
)
const posterBody = emby.match(/export function posterUrl\([^)]*\): string \{([\s\S]*?)\n\}/)
ok('posterUrl 存在', !!posterBody)
ok(
  "posterUrl：Primary tag 存在且 != '1' 时带 tag，='1' 不带",
  !!posterBody && /tag !== '1' \? tag : undefined/.test(posterBody[1]),
)
ok('imageUrl 透传 tag 给 canonicalImageUrl', /tag,\n  \}\)/.test(imageUrlBody[1]) || /\btag\b/.test(imageUrlBody[1]))

console.log(`\nALL PASS (${passed})`)
