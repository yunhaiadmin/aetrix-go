<script setup lang="ts">
/**
 * 搜索结果页（/search?q=，批 3 —— 参考站 搜索结果页对应面，存档第 9 节）
 * H1「『xxx』的搜索结果」36–40px；筛选 pill（全部/电影/剧集，
 * 激活白胶囊约 65×40/圆角 20）；网格与分类页同款（7 列 228×343）。
 * 数据走现行 Emby 协议搜索口 getItems(searchTerm)，与顶栏下拉同一口径。
 * 分页与分类页同口径：按 StartIndex/Limit 逐页拉取＋「加载更多」，
 * 显示总数取接口 TotalRecordCount，可达条数与总数一致（FE-16）。
 * 批 C 参考站形态：桌面端结果页头右上加搜索胶囊（回车改词重搜，
 * 「/」键聚焦）；移动端结果改为列表行（缩略图 40×62、标题 18px）。
 * 海报与片库同款：同一 StreamPosterCard size="grid"、同一 7 列网格
 * （列数/间距/容器边距与 LibraryBrowseView 逐项一致，无需另调）。
 */
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { Search } from 'lucide-vue-next'
import StreamShell from '@/components/stream/StreamShell.vue'
import StreamPosterCard from '@/components/stream/StreamPosterCard.vue'
import AxRingLoader from '@/components/ax/AxRingLoader.vue'
import { posterBlurHashOf } from '@/utils/blurhash'
import {
  embyApi as embyProtocol,
  posterUrl,
  type EmbyItem,
} from '@/api/emby'
import { embyApi, type HotSearchTerm } from '@/api'

const route = useRoute()
const router = useRouter()

const term = computed(() => String(route.query.q || '').trim())
const filter = ref<'all' | 'movie' | 'series'>('all')
const items = ref<EmbyItem[]>([])
const total = ref(0)
const loading = ref(false)
const error = ref('')
const hasMore = ref(false)
const loadingMore = ref(false)

/** 每页条数：与分类页 LibraryBrowseView 同口径 */
const PAGE = 60

/** 错误文案口径与详情页 errText 一致（FE-09）：优先拦截器挂的人话
    userMessage，不把 axios 原始英文信息直接上屏 */
function errText(err: unknown): string {
  const msg = (err as { userMessage?: string })?.userMessage
  if (msg) return msg
  if (err instanceof Error) return err.message
  return '搜索失败'
}

const FILTERS = [
  { key: 'all', label: '全部' },
  { key: 'movie', label: '电影' },
  { key: 'series', label: '剧集' },
] as const

let seq = 0
/** FE-10：在途请求真取消——新 load 先 abort 上一条，不再只靠 seq 丢弃响应 */
let loadAbort: AbortController | null = null
/** reset=true 拉第一页（换词/换筛选）；false 追加下一页（加载更多） */
async function load(reset = true) {
  const q = term.value
  if (!q) {
    loadAbort?.abort()
    items.value = []
    total.value = 0
    hasMore.value = false
    return
  }
  const my = ++seq
  loadAbort?.abort()
  const controller = new AbortController()
  loadAbort = controller
  if (reset) {
    loading.value = true
    error.value = ''
    /* #10：换词/换筛选先清旧结果与旧计数——弱网下新标题不配旧结果，
       也不先闪一帧旧总数；分页「加载更多」（reset=false）不清，不闪烁 */
    items.value = []
    total.value = 0
    hasMore.value = false
  } else {
    loadingMore.value = true
  }
  try {
    const res = await embyProtocol.getItems({
      searchTerm: q,
      includeTypes:
        filter.value === 'movie'
          ? ['Movie']
          : filter.value === 'series'
            ? ['Series']
            : ['Movie', 'Series'],
      startIndex: reset ? 0 : items.value.length,
      limit: PAGE,
      recursive: true,
      signal: controller.signal,
    })
    if (my !== seq) return
    const page = res.Items || []
    items.value = reset ? page : [...items.value, ...page]
    total.value = res.TotalRecordCount || items.value.length
    hasMore.value =
      res.HasMore !== undefined ? !!res.HasMore : items.value.length < total.value
  } catch (err) {
    if (my !== seq) return
    // 加载更多失败保留已有结果（与分类页同口径），「加载更多」仍可再点；
    // 文案走 errText 人话口径（FE-09），不直出 axios 原始信息
    if (reset) {
      items.value = []
      error.value = errText(err)
    }
  } finally {
    if (my === seq) {
      loading.value = false
      loadingMore.value = false
    }
  }
}

function scrollTop() {
  window.scrollTo({ top: 0, behavior: 'smooth' })
}

// 热搜榜（近 7 天聚合）：只在空态展示；拉不到或没数据就整行不渲染
const hotTerms = ref<HotSearchTerm[]>([])
async function loadHot() {
  try {
    const res = await embyApi.getHotSearchTerms(10)
    hotTerms.value = res.items || []
  } catch {
    hotTerms.value = []
  }
}
function goHot(word: string) {
  void router.push({ path: '/search', query: { q: word } })
}

/** 桌面端右上搜索胶囊（批 C 参考站形态）：输入新词回车即改词重搜；
    全局「/」键聚焦（正在输入框内时不抢）。移动端不渲染胶囊
    （走底部导航搜索浮层），监听仍挂在本页内、离开即卸。 */
/* 搜索页去双份 DOM（2026-12-29 线 B）：此前桌面 `.sv-grid`（60 张海报卡）
   与手机 `.sv-list`（60 行列表）同时挂载、靠 CSS 隐一份，手机上白白建 60
   张隐藏卡。现按与 CSS 断点同口径的 matchMedia 只渲染当前视口需要的那一份
   （共用同一批 items / 同一套分页），切视口时随 change 事件切换。 */
const MOBILE_MQ = '(max-width: 767px)'
const isMobile = ref(typeof window !== 'undefined' && window.matchMedia(MOBILE_MQ).matches)
let mobileMql: MediaQueryList | null = null
function syncMobile() {
  isMobile.value = !!mobileMql?.matches
}

const boxQ = ref('')
const boxInput = ref<HTMLInputElement | null>(null)
watch(term, (q) => { boxQ.value = q }, { immediate: true })
function goBoxSearch() {
  const q = boxQ.value.trim()
  if (!q) return
  void router.push({ path: '/search', query: { q } })
  boxInput.value?.blur()
}
function onSlashKey(e: KeyboardEvent) {
  if (e.key !== '/') return
  if (e.metaKey || e.ctrlKey || e.altKey) return
  const t = e.target as HTMLElement | null
  if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT' || t.isContentEditable)) return
  e.preventDefault()
  boxInput.value?.focus()
  boxInput.value?.select()
}
onMounted(() => {
  window.addEventListener('keydown', onSlashKey)
  mobileMql = window.matchMedia(MOBILE_MQ)
  syncMobile()
  mobileMql.addEventListener('change', syncMobile)
  if (!term.value) void loadHot()
})
onUnmounted(() => {
  window.removeEventListener('keydown', onSlashKey)
  mobileMql?.removeEventListener('change', syncMobile)
  mobileMql = null
})
watch(term, (q) => {
  if (!q && hotTerms.value.length === 0) void loadHot()
})

function metaOf(item: EmbyItem): string {
  const parts: string[] = []
  parts.push(item.Type === 'Series' ? '剧集' : '电影')
  if (item.ProductionYear) parts.push(String(item.ProductionYear))
  if (item.Genres?.length) parts.push(item.Genres[0])
  return parts.join('·')
}

watch([term, filter], () => void load(), { immediate: true })
</script>

<template>
  <StreamShell>
    <div class="sv-wrap">
      <template v-if="term">
        <div class="sv-head">
          <h1 class="sv-h1">『{{ term }}』的搜索结果</h1>
          <div class="sv-searchbox">
            <Search :size="17" aria-hidden="true" />
            <input
              ref="boxInput"
              v-model="boxQ"
              class="sv-searchbox__input"
              type="search"
              placeholder="搜索电影、剧集、人物…"
              aria-label="搜索电影、剧集、人物"
              @keydown.enter.prevent="goBoxSearch"
            />
            <kbd class="sv-searchbox__kbd" aria-hidden="true">/</kbd>
          </div>
        </div>
        <div class="sv-pills" role="group" aria-label="类型筛选">
          <button
            v-for="f in FILTERS"
            :key="f.key"
            type="button"
            class="sv-pill"
            :class="{ 'sv-pill--on': filter === f.key }"
            @click="filter = f.key"
          >{{ f.label }}</button>
        </div>
        <p class="sv-count">{{ loading ? '正在搜索…' : `共找到 ${total} 条结果` }}</p>

        <!-- 加载中不渲染占位（骨架已删，2026-11-18），空态须等加载落定才出 -->
        <div v-if="error" class="sv-note">
          搜索没完成：{{ error }}<br />
          <button type="button" class="sv-back" @click="load(true)">重试</button>
        </div>
        <div v-else-if="!loading && items.length === 0" class="sv-note">没有找到和『{{ term }}』相关的片子</div>
        <template v-else>
          <!-- 只渲染当前视口需要的一份（v-if 二分，不同时挂两份结果 DOM） -->
          <div v-if="!isMobile" class="sv-grid">
            <StreamPosterCard
              v-for="item in items"
              :key="item.Id"
              size="grid"
              :title="item.Name"
              :meta="metaOf(item)"
              :rating="item.CommunityRating ?? null"
              :image="posterUrl(item, 240)"
            :image-srcset="posterUrl(item, 320) ? `${posterUrl(item, 240)} 240w, ${posterUrl(item, 320)} 320w, ${posterUrl(item, 400)} 400w` : ''"
            image-sizes="(max-width: 767px) 33vw, 228px"
              :blur-hash="posterBlurHashOf(item)"
              :to="`/media/${item.Id}`"
            />
          </div>
          <!-- 移动端列表行（批 C 参考站形态）：缩略图 40×62、标题 18px、
               整行链到详情；桌面端不渲染（走上方网格） -->
          <div v-else class="sv-list">
            <RouterLink
              v-for="item in items"
              :key="item.Id"
              class="sv-row"
              :to="`/media/${item.Id}`"
            >
              <span class="sv-row__thumb">
                <img v-if="posterUrl(item, 80)" :src="posterUrl(item, 80)" :alt="item.Name" loading="lazy" decoding="async" />
                <span v-else class="sv-row__fallback" aria-hidden="true">{{ item.Name.charAt(0) }}</span>
              </span>
              <span class="sv-row__body">
                <span class="sv-row__title">{{ item.Name }}</span>
                <span class="sv-row__meta">{{ metaOf(item) }}</span>
              </span>
            </RouterLink>
          </div>
          <div v-if="!loading" class="sv-more">
            <button
              v-if="hasMore"
              type="button"
              class="sv-more__btn"
              :disabled="loadingMore"
              @click="load(false)"
            >
              <AxRingLoader v-if="loadingMore" :size="16" />
              <span>{{ loadingMore ? '正在加载…' : '加载更多' }}</span>
            </button>
            <button type="button" class="sv-more__btn sv-more__btn--ghost" @click="scrollTop">
              回到顶部
            </button>
          </div>
        </template>
      </template>
      <template v-else>
        <h1 class="sv-h1">搜索</h1>
        <div v-if="hotTerms.length" class="sv-hot">
          <span class="sv-hot__label">热搜</span>
          <button
            v-for="h in hotTerms"
            :key="h.term"
            type="button"
            class="sv-hot__chip"
            @click="goHot(h.term)"
          >{{ h.term }}</button>
        </div>
        <p class="sv-note">用顶栏的放大镜，或手机底部的搜索按钮，输入片名开始找片。</p>
        <button type="button" class="sv-back" @click="router.push('/library')">回片库首页</button>
      </template>
    </div>
  </StreamShell>
</template>

<style scoped>
.sv-wrap {
  padding: 30px clamp(16px, 5vw, 96px) 56px;
}
.sv-h1 {
  margin: 0;
  font-size: 38px;
  font-weight: var(--ax-fw-extrabold);
  color: var(--ax-s-text);
  letter-spacing: -0.01em;
}
/* 桌面端结果页头：标题左、搜索胶囊右（批 C 参考站形态） */
.sv-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 24px;
}
.sv-searchbox {
  flex: none;
  display: flex;
  align-items: center;
  gap: 8px;
  width: 320px;
  height: 44px;
  padding: 0 10px 0 16px;
  border-radius: 22px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-text-2);
}
.sv-searchbox__input {
  flex: 1;
  min-width: 0;
  border: none;
  outline: none;
  background: transparent;
  color: var(--ax-s-text);
  font: inherit;
  font-size: 15px;
}
.sv-searchbox__input::placeholder { color: var(--ax-s-text-2); }
.sv-searchbox__kbd {
  flex: none;
  min-width: 24px;
  height: 24px;
  padding: 0 6px;
  border-radius: 6px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-card-soft);
  color: var(--ax-s-text-2);
  font: inherit;
  font-size: 13px;
  line-height: 22px;
  text-align: center;
}
/* 移动端列表行（批 C 参考站形态）：桌面端不渲染 */
.sv-list {
  display: none;
}
.sv-row {
  display: flex;
  align-items: center;
  gap: 14px;
  min-height: 70px;
  padding: 4px 0;
  border-bottom: 1px solid var(--ax-s-divider, #eeeeee);
  text-decoration: none;
  color: var(--ax-s-text);
  /* 长列表瘦身（2026-12-29 线 B）：手机结果列表的屏外行跳过渲染与绘制；
     估高=上下 4＋缩略图 62＋底边线 1（≈71）；渲染过一次后 auto 记住真实高度。 */
  content-visibility: auto;
  contain-intrinsic-size: auto 71px;
}
.sv-row__thumb {
  flex: none;
  width: 40px;
  height: 62px;
  border-radius: 6px;
  overflow: hidden;
  background: var(--ax-s-card-soft, #f5f5f5);
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--ax-s-text-2);
  font-size: 20px;
  font-weight: 700;
}
.sv-row__thumb img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}
.sv-row__body {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.sv-row__title {
  font-size: 18px;
  font-weight: 600;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sv-row__meta {
  font-size: 14px;
  color: var(--ax-s-text-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sv-pills {
  display: flex;
  gap: 8px;
  margin-top: 20px;
}
.sv-pill {
  min-width: 65px;
  height: 40px;
  padding: 0 18px;
  border-radius: 20px;
  border: 1px solid transparent;
  background: transparent;
  color: var(--ax-s-text-2);
  font-size: 15px;
  font-family: inherit;
  cursor: pointer;
}
.sv-pill--on {
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-pill-active-text);
  font-weight: var(--ax-fw-semibold);
  box-shadow: var(--ax-shadow-seg);
  border-color: var(--ax-s-pill-border);
}
.sv-count {
  margin: 14px 0 0;
  font-size: 14px;
  color: var(--ax-s-text-2);
}
.sv-grid {
  display: grid;
  grid-template-columns: repeat(7, 1fr);
  gap: 34px 21px;
  margin-top: 22px;
}
@media (max-width: 1599px) {
  .sv-grid { grid-template-columns: repeat(6, 1fr); }
}
@media (max-width: 1279px) {
  .sv-grid { grid-template-columns: repeat(5, 1fr); }
}
@media (max-width: 1023px) {
  .sv-grid { grid-template-columns: repeat(4, 1fr); }
}
@media (max-width: 767px) {
  .sv-h1 { font-size: 30px; }
  /* 移动端：网格换列表行，右上胶囊不渲染（走底部导航搜索浮层） */
  .sv-grid { display: none; }
  .sv-list { display: block; margin-top: 18px; }
  .sv-searchbox { display: none; }
}
.sv-loading {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-top: 40px;
  font-size: 14px;
  color: var(--ax-s-text-2);
}
.sv-spinner {
  width: 18px;
  height: 18px;
  border-radius: 50%;
  border: 2px solid var(--ax-s-border);
  border-top-color: var(--ax-s-text);
  animation: ax-spin 0.8s linear infinite;
}
.sv-note {
  margin-top: 28px;
  font-size: 15px;
  color: var(--ax-s-text-2);
}
.sv-hot {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-top: 22px;
}
.sv-hot__label {
  font-size: 14px;
  font-weight: var(--ax-fw-semibold);
  color: var(--ax-s-text-2);
  margin-right: 2px;
}
.sv-hot__chip {
  height: 34px;
  padding: 0 14px;
  border-radius: 17px;
  border: 1px solid var(--ax-s-pill-border);
  background: var(--ax-s-card-soft);
  color: var(--ax-s-text);
  font-size: 14px;
  font-family: inherit;
  cursor: pointer;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sv-back {
  margin-top: 18px;
  height: 44px;
  padding: 0 24px;
  border-radius: 22px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-text);
  font-size: 15px;
  font-weight: var(--ax-fw-semibold);
  font-family: inherit;
  cursor: pointer;
}

/* 加载更多行：与分类页 .lb-more 同形态 */
.sv-more {
  display: flex;
  justify-content: center;
  gap: 12px;
  margin-top: 44px;
}
.sv-more__btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  height: 44px;
  padding: 0 26px;
  border-radius: 22px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-text);
  font-size: 15px;
  font-weight: var(--ax-fw-semibold);
  font-family: inherit;
  cursor: pointer;
}
.sv-more__btn--ghost {
  background: transparent;
  color: var(--ax-s-text-2);
}
</style>
