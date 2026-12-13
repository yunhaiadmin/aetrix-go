// 卡片元信息省略号回归（2026-12-13 真机事故）：片库 metaOf 把时长
// 拼进左段「1975·剧情·2小时13分」，390px 三列窄卡上左段被 CSS
// ellipsis 截成「1975·剧情·…·8.4」；#334 只收了类型个数没摘时长。
// 口径：左段只放年份·首个类型，时长走 duration 尾段（唯一可截断
// 段，手机网格卡不显示）；左段与评分永不截断。
// 运行：cd user_frontend && node tests/cardMeta.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const read = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')

// 片库：metaOf 不许拼时长，时长走 :duration
const browse = read('../src/views/panel/LibraryBrowseView.vue')
const metaOf = browse.match(/function metaOf\(item: EmbyItem\): string \{([\s\S]*?)\n\}/)
assert.ok(metaOf, 'LibraryBrowseView metaOf 存在')
assert.doesNotMatch(metaOf[1], /RunTimeTicks|小时|分钟/, '片库 meta 左段不许拼时长')
assert.match(browse, /:duration=/, '片库时长走 duration 尾段')

// 日历电影卡：movieMeta 左段不许拼时长
const cal = read('../src/views/panel/ChaseCalendarView.vue')
const movieMeta = cal.match(/function movieMeta\([\s\S]*?\n\}/)
assert.ok(movieMeta, 'ChaseCalendarView movieMeta 存在')
assert.doesNotMatch(movieMeta[0], /RunTimeTicks|formatDuration/, '日历 meta 左段不许拼时长')

// 卡片组件：左段永不 ellipsis；时长尾段桌面显示、手机网格隐藏
const card = read('../src/components/stream/StreamPosterCard.vue')
const metaText = card.match(/\.sp-meta__text\s*\{([^}]*)\}/)
assert.ok(metaText, '.sp-meta__text 规则存在')
assert.doesNotMatch(metaText[1], /text-overflow:\s*ellipsis/, '左段（年份·类型）不许省略号截断')
assert.match(card, /\.sp-card--grid \.sp-meta__dur\s*\{[^}]*display:\s*none/, '手机网格卡时长尾段隐藏（窄卡只留年份·类型·评分）')

console.log('PASS card meta no ellipsis')
