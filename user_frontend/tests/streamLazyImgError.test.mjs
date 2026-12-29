// StreamLazyImg 假坏图回归（2026-12-29 热修，iPhone 真机复现）：
// WebKit / iOS Safari 对「还没有 src 的 <img>」也按 HTML 规范派发原生 error；
// StreamLazyImg 在 inView 之前一直渲染 src=undefined 的 <img>，之前 @error 直接
// 透传给根 <img> → 父级 StreamHomeView 在挂载瞬间把「继续观看 / 下一集」卡片记进
// brokenResumeThumbs / brokenNextUpThumbs → 换成 Clapperboard 占位、永不发请求。
// 修复：组件声明 emits 'error'，只在「已进视口 + 已挂上非空 src」之后才转发。
// 运行：cd user_frontend && node --experimental-strip-types tests/streamLazyImgError.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const { isRealLazyImgError } = await import('../src/utils/lazyImg.ts')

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

/* ---------------- 1. 门函数：inView 之前 / 没挂 src 一律不算真失败 ---------------- */
const REAL = 'https://ea.example.com/emby/Items/x/Images/Primary?maxWidth=640&format=webp&api_key=k'

check('未进视口 + 空 img（WebKit empty-source error）→ 吞掉', isRealLazyImgError({ inView: false, src: REAL, attrSrc: null }), false)
check('未进视口 + src 属性为空串 → 吞掉', isRealLazyImgError({ inView: false, src: REAL, attrSrc: '' }), false)
check('未进视口（即便属性已被写上）→ 吞掉', isRealLazyImgError({ inView: false, src: REAL, attrSrc: REAL }), false)
check('已进视口但属性还没挂上 src → 吞掉', isRealLazyImgError({ inView: true, src: REAL, attrSrc: null }), false)
check('已进视口但 src 为空串 → 吞掉', isRealLazyImgError({ inView: true, src: '', attrSrc: REAL }), false)
check('已进视口但 src 只有空白 → 吞掉', isRealLazyImgError({ inView: true, src: '  ', attrSrc: REAL }), false)
check('已进视口 + 属性 src 只有空白 → 吞掉', isRealLazyImgError({ inView: true, src: REAL, attrSrc: ' ' }), false)
check('已进视口 + 确实挂了非空 src → 才转发（真 404 等）', isRealLazyImgError({ inView: true, src: REAL, attrSrc: REAL }), true)

/* ---------------- 2. 源码契约：StreamLazyImg 不再把 @error 透传给无 src 的 img ---------------- */
const lazy = read('../src/components/stream/StreamLazyImg.vue')
ok('StreamLazyImg 声明 emits error（父级 @error 变组件事件，不再透传给根 <img>）', /defineEmits<\{\s*error:\s*\[\]\s*\}>\(\)/.test(lazy))
ok('StreamLazyImg 根仍是 <img>（父级 scoped 样式命中），src 仍受 inView 门控', /<img[^>]*:src="inView \? src : undefined"/.test(lazy))
ok('StreamLazyImg 根 <img> 自己监听 error 走 onError 门函数', /<img[^>]*@error="onError"/.test(lazy))
ok('onError 用 isRealLazyImgError 判真实失败后才 emit', /isRealLazyImgError\(\{[^}]*inView: inView\.value[^}]*src: props\.src[^}]*attrSrc: el\.value\?\.getAttribute\('src'\)/.test(lazy))
ok('onError 里 emit(\'error\') 在门函数 return 之后', lazy.indexOf('isRealLazyImgError(') < lazy.indexOf("emit('error')"))
ok('onError 未进视口直接 return（不是直接 emit）', /if \(!isRealLazyImgError\([^\n]*\)\) return/.test(lazy))
ok('StreamLazyImg 仍接入 useInView(el)', /useInView\(el\)/.test(lazy))

/* ---------------- 3. 父级继续观看 / 下一集仍用 StreamLazyImg，真坏图仍会换占位 ---------------- */
const home = read('../src/views/panel/StreamHomeView.vue')
ok('继续观看缩略图仍走 StreamLazyImg + brokenResumeThumbs 兜底', /<StreamLazyImg[\s\S]{0,220}?@error="brokenResumeThumbs\.add\(m\.id\)"/.test(home))
ok('下一集缩略图仍走 StreamLazyImg + brokenNextUpThumbs 兜底', /<StreamLazyImg[\s\S]{0,220}?@error="brokenNextUpThumbs\.add\(m\.Id\)"/.test(home))
ok('brokenResumeThumbs / brokenNextUpThumbs 仍是响应式 Set（add 后模板重渲染换 Clapperboard）', /brokenResumeThumbs = ref\(new Set<string>\(\)\)/.test(home) && /brokenNextUpThumbs = ref\(new Set<string>\(\)\)/.test(home))

console.log(`\nALL PASS (${passed})`)
