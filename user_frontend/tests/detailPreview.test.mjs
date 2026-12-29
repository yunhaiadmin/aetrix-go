// 线 C：BlurHash 按需解码 + 点海报「秒进」详情预览 + Hero 柔和淡入 + 横滑吸附（2026-12-29）
// 运行：cd user_frontend && node --experimental-strip-types --no-warnings tests/detailPreview.test.mjs
//
// 1) 真跑 detailPreview.ts：id 解析、写入/读取/清除、24 条上限按最旧淘汰、非法评分归 null。
// 2) 源码契约（.vue 的 <script>/<template>/<style> 无法直接驱动，惯例同 detailLoadRace.test.mjs）：
//    - StreamPosterCard：placeholder 仅 inView 才解码 blurHashDataUrl；@load 先 await decode()
//      再置 loaded，且带 token + sameImageUrl 竞态守卫；点击写入卡片已有字段；行卡补 scroll-snap-align。
//    - MediaDetailView：预览只在 item 未到 + loading + 预览 id 匹配路由 id 时生效，只显示卡片已有字段，
//      不虚构已看完/续看；真实 item 到达/失败/切条目/卸载清预览；Hero 图 decode 后 0.3s 淡入 + blurhash 铺底。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (rel) => readFileSync(join(ROOT, rel), 'utf8')
const stripComments = (src) =>
  src
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '')

let passed = 0
function check(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 1) detailPreview.ts 行为 ---------- */
const dp = await import('../src/utils/detailPreview.ts')

check('detailPreviewIdOf 解析 /media/123', dp.detailPreviewIdOf('/media/123') === '123')
check('detailPreviewIdOf 忽略 query/hash', dp.detailPreviewIdOf('/media/abc-9?from=home#top') === 'abc-9')
check('detailPreviewIdOf 解码 percent', dp.detailPreviewIdOf('/media/a%20b') === 'a b')
check('detailPreviewIdOf 非详情路由返回 null', dp.detailPreviewIdOf('/library/12') === null && dp.detailPreviewIdOf('') === null)

dp.clearDetailPreviews()
const sample = {
  title: '测试影片',
  meta: '2026·科幻',
  rating: 8.4,
  image: 'https://img.example/poster.webp',
  blurHash: 'L6PZfSi_.AyE_3t7t7R**0o#DgR4',
}
dp.rememberDetailPreview('42', sample)
const hit = dp.getDetailPreview('42')
check('写入后可按 itemId 取回', !!hit && hit.title === '测试影片' && hit.meta === '2026·科幻')
check('字段完整保留（rating/image/blurHash）', hit.rating === 8.4 && hit.image === sample.image && hit.blurHash === sample.blurHash)
check('未知 id 返回 null', dp.getDetailPreview('404') === null)
dp.forgetDetailPreview('42')
check('forget 后取不到', dp.getDetailPreview('42') === null)

dp.clearDetailPreviews()
for (let i = 0; i < dp.DETAIL_PREVIEW_MAX + 3; i++) {
  dp.rememberDetailPreview(`id-${i}`, { ...sample, title: `片 ${i}` })
}
check('最多保留最近 24 条', dp.DETAIL_PREVIEW_MAX === 24)
check('超限按最旧淘汰（id-0/1/2 出局，id-3 起保留）',
  dp.getDetailPreview('id-0') === null && dp.getDetailPreview('id-2') === null && dp.getDetailPreview('id-3') !== null)
check('最新写入的仍在', dp.getDetailPreview(`id-${dp.DETAIL_PREVIEW_MAX + 2}`)?.title === `片 ${dp.DETAIL_PREVIEW_MAX + 2}`)
// 命中刷新顺序：重新写入 id-3 后，最旧变成 id-4
dp.rememberDetailPreview('id-3', { ...sample, title: '片 3 刷新' })
dp.rememberDetailPreview('id-new', { ...sample, title: '新片' })
check('重复写入刷新到最新位置（淘汰的是 id-4 而不是 id-3）',
  dp.getDetailPreview('id-3')?.title === '片 3 刷新' && dp.getDetailPreview('id-4') === null)
dp.clearDetailPreviews()
dp.rememberDetailPreview('bad-rating', { ...sample, rating: Number.NaN, blurHash: undefined })
const bad = dp.getDetailPreview('bad-rating')
check('NaN 评分与缺失 blurHash 归一为 null', bad.rating === null && bad.blurHash === null)
dp.clearDetailPreviews()

/* ---------- 2) StreamPosterCard 契约 ---------- */
const cardSrc = read('src/components/stream/StreamPosterCard.vue')
const cardScript = stripComments(cardSrc.slice(cardSrc.indexOf('<script'), cardSrc.indexOf('</script>')))
const cardTpl = stripComments(cardSrc.slice(cardSrc.indexOf('<template>'), cardSrc.indexOf('</template>')))
const cardCss = stripComments(cardSrc.slice(cardSrc.indexOf('<style')))

check('卡片 import detailPreview 工具', /from '@\/utils\/detailPreview'/.test(cardScript))
check('placeholder 仅 inView 为真才解码 blurHashDataUrl',
  /const placeholder = computed\(\(\) =>\s*\(?inView\.value\s*\?\s*blurHashDataUrl\(props\.blurHash\)\s*:\s*null\)?\)/.test(cardScript))
check('placeholder 在 inView 声明之后定义（声明顺序正确）',
  cardScript.indexOf('const inView = useInView') < cardScript.indexOf('const placeholder = computed'))
check('真图 @load 走 onImgLoad（先 decode 再置 loaded）',
  /@load="onImgLoad"/.test(cardTpl) && /async function onImgLoad/.test(cardScript) &&
  /typeof el\.decode === 'function'/.test(cardScript) && /await el\.decode\(\)/.test(cardScript) &&
  /loaded\.value = true/.test(cardScript))
check('decode 竞态：token + sameImageUrl 双守卫',
  /const token = \+\+loadToken/.test(cardScript) && /if \(token !== loadToken\) return/.test(cardScript) &&
  /if \(!sameImageUrl\(props\.image, url\)\) return/.test(cardScript))
check('换图复位时作废旧 token', /loadToken \+= 1/.test(cardScript.slice(cardScript.indexOf('watch('))))
check('真图 @error 走 onImgError（撤下裂图）', /@error="onImgError"/.test(cardTpl) && /function onImgError/.test(cardScript))
check('点击写入预览：只写卡片已有字段',
  /@click="onCardClick"/.test(cardTpl) && /rememberDetailPreview\(id, \{/.test(cardScript) &&
  /title: props\.title/.test(cardScript) && /meta: props\.meta/.test(cardScript) &&
  /rating: props\.rating/.test(cardScript) && /image: props\.image/.test(cardScript) &&
  /blurHash: props\.blurHash/.test(cardScript))
check('点击不改 to 类型 / 不改路由（无 router.push / state）',
  !/router\.push|location\.state|history\.state/.test(cardScript))
check('行卡补 scroll-snap-align: start', /\.sp-card--row\s*\{[^}]*scroll-snap-align:\s*start/.test(cardCss))
check('行卡 scroll-margin 与 .sr-track 内边距对齐（桌面 clamp / 手机 16px）',
  /scroll-margin-inline-start:\s*clamp\(16px,\s*5vw,\s*96px\)/.test(cardCss) &&
  /scroll-margin-inline-start:\s*16px/.test(cardCss))

/* ---------- 3) MediaDetailView 契约 ---------- */
const detailSrc = read('src/views/panel/MediaDetailView.vue')
const detailScript = stripComments(detailSrc.slice(detailSrc.indexOf('<script'), detailSrc.indexOf('</script>')))
const detailTpl = stripComments(detailSrc.slice(detailSrc.indexOf('<template>'), detailSrc.indexOf('<style')))
const detailCss = stripComments(detailSrc.slice(detailSrc.indexOf('<style')))

check('详情页 import detailPreview 与 blurHashDataUrl',
  /from '@\/utils\/detailPreview'/.test(detailScript) && /blurHashDataUrl/.test(detailScript))
const previewComputed = detailScript.match(/const preview = computed<DetailPreview \| null>\(\(\) => \{([\s\S]*?)\n\}\)/)
check('预览仅在 item 未到 + loading 时读取，并按当前路由 id 匹配',
  !!previewComputed && /if \(item\.value \|\| !loading\.value\) return null/.test(previewComputed[1]) &&
  /getDetailPreview\(itemId\.value\)/.test(previewComputed[1]))
check('预览 meta 只拼卡片已有 meta 与 rating', /parts\.push\(p\.meta\)/.test(detailScript) && /p\.rating\.toFixed\(1\)/.test(detailScript))

// 预览块独立于 item 块：取 `<template v-else-if="preview">` 到下一个 `</template>` 的整段
const pStart = detailTpl.indexOf('<template v-else-if="preview">')
assert.ok(pStart !== -1, '找不到预览模板块')
const pEnd = detailTpl.indexOf('</template>', pStart)
const previewBlock = detailTpl.slice(pStart, pEnd)
check('预览块渲染 blurhash 铺底 + 已有海报 + 标题 + 元信息',
  /md-hero__img--blur/.test(previewBlock) && /preview\.image/.test(previewBlock) &&
  /class="md-title"/.test(previewBlock) && /preview\.title/.test(previewBlock) &&
  /previewMeta/.test(previewBlock))
check('预览块不虚构状态/操作（无 UserData/Played/续看/播放钮/收藏钮）',
  !/UserData|Played|resume|md-btn|sheetOpen|followVisible/.test(previewBlock))
check('预览模板在 item 块之前渲染', detailTpl.indexOf('<template v-else-if="preview">') < detailTpl.indexOf('<template v-else-if="item">'))

check('真实 item 到达后清预览', /item\.value = it\s*\n\s*forgetDetailPreview\(itemId\.value\)/.test(detailScript))
check('加载失败也清预览（照常走错误态）', /item\.value = null\s*\n\s*forgetDetailPreview\(itemId\.value\)/.test(detailScript))
const watchItem = detailScript.slice(detailScript.indexOf('watch(itemId,'))
check('切条目清旧条目预览', /forgetDetailPreview\(lastDetailId\)/.test(watchItem) && /lastDetailId = itemId\.value/.test(watchItem))
check('watch(itemId) 保持原签名与 void load() 入口（detailLoadRace 契约）',
  /watch\(itemId, \(\) => \{/.test(detailScript) && watchItem.slice(0, 320).includes('void load()'))
check('卸载清当前条目预览', /onBeforeUnmount\(\(\) => \{[\s\S]*?forgetDetailPreview\(itemId\.value\)[\s\S]*?\}\)/.test(detailScript))

check('Hero 真图 load → decode() 后淡入', /@load="onHeroLoad"/.test(detailTpl) && /async function onHeroLoad/.test(detailScript) &&
  /await el\.decode\(\)/.test(detailScript))
check('Hero decode 竞态用 token 守卫', /const token = \+\+heroLoadToken/.test(detailScript) && /if \(token !== heroLoadToken\) return/.test(detailScript))
check('Hero 真图由 0.3s 过渡淡入（opacity 0 → 1）',
  /\.md-hero__img--hero\s*\{[^}]*opacity:\s*0[^}]*transition:\s*opacity\s+0\.3s/.test(detailCss) &&
  /\.md-hero__img--in\s*\{[^}]*opacity:\s*1/.test(detailCss) && /'md-hero__img--in': heroLoaded/.test(detailTpl))
check('Hero 底层铺 posterBlurHashOf(item) 的 blurhash',
  /const heroBlur = computed\(\(\) => \{[\s\S]*?posterBlurHashOf\(item\.value\)[\s\S]*?blurHashDataUrl\(hash\)/.test(detailScript) &&
  /md-hero__img--blur/.test(detailTpl))
check('heroStage 二段兜底链保持（0→1 换 poster，error 推进）',
  /if \(heroStage\.value === 0\) return backdrop\.value \|\| poster\.value/.test(detailScript) &&
  /if \(heroStage\.value === 1\)/.test(detailScript) && /heroStage\.value \+= 1/.test(detailScript))
check('未加回骨架屏/转圈（无 skeleton / spinner 新块）', !/skeleton|md-spinner/.test(previewBlock))

console.log(`\nRESULT: PASS (${passed} 项)`)
