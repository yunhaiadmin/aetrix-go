<script setup lang="ts">
/**
 * 片库首页（/library，批 3 —— 参考站 /stream 首页对应面）
 * 骨架：全幅 Hero 轮播 + 继续观看 16:9 卡行 + 海报横滑行（数据驱动）。
 * 数据口径全部复用现行接口，不新造：
 * - Hero / 海报行：Emby 协议口 getLatest + getViews 逐库 getItems；
 * - 继续观看：门户口径 getResume（与发现页同一只读口）；
 * - 下一集：协议口 getNextUp（2026-11-15 补齐友站同名分区）；
 * - 分区行：getHomeSections 的 recently_updated 分区（有才渲染）。
 * 播放入口：Hero「立即播放」打开 PlayerSchemeSheet（批 3 底部弹层形态：
 * 选版本 + 选线路，开始播放默认进网页播放器 /watch、第三方播放器保留），
 * 海报卡只进详情页、不挂播放入口。
 */
import { computed, onActivated, onMounted, onUnmounted, ref } from 'vue'
import { RouterLink, useRouter } from 'vue-router'
import { Clapperboard, Play, Trash2 } from 'lucide-vue-next'
import { useToast } from '@/composables/useToast'
import { useUserStore } from '@/stores/user'
import StreamShell from '@/components/stream/StreamShell.vue'
import StreamHero, { type StreamHeroItem } from '@/components/stream/StreamHero.vue'
import StreamRow from '@/components/stream/StreamRow.vue'
import StreamPosterCard from '@/components/stream/StreamPosterCard.vue'
import { posterBlurHashOf } from '@/utils/blurhash'
import PlayerSchemeSheet from '@/components/panel/PlayerSchemeSheet.vue'
import AxPullRefresh from '@/components/ax/AxPullRefresh.vue'
import { embyApi, type HomeSection, type PortalResumeItem } from '@/api'
import {
  embyApi as embyProtocol,
  backdropUrl,
  posterUrl,
  ticksToSeconds,
  type EmbyItem,
} from '@/api/emby'
import { imageAuthUrl } from '@/api/emby'
import {
  HOME_TIMEOUT_MS,
  patchHomeCache,
  readHomeCache,
  readStaleHomeCache,
  writeHomeCache,
  type HomeCachePayload,
  type HomeRawData,
} from '@/api/streamHomeCache'

interface PosterRowData {
  key: string
  title: string
  count: number | null
  moreTo?: string
  items: Array<{
    id: string
    title: string
    meta: string
    rating: number | null
    /** 电影卡元信息尾段时长（补遗13）：紧凑格式「1小时32分」，剧集为空串 */
    duration: string
    /** 今日上线角标（补遗12）：当天新入库才打 */
    isNew: boolean
    image: string
    blurHash?: string | null
  }>
}

/* KeepAlive include 按组件 name 匹配：显式声明，保活命中不靠文件名推断 */
defineOptions({ name: 'StreamHomeView' })

const toast = useToast()
const userStore = useUserStore()
const router = useRouter()

/* ---------- 渐进渲染状态：五条腿各自 pending → ready / error，先到先画 ----------
   旧版 load() 两段瀑布全 settle 才撤占位：任一条腿慢（全局超时 30s）整页
   占位最长挂约 60s，数据到手也不先画（2026-11-14 用户真机截图实锤）。
   现每条腿独立落画：hero / 继续观看 / 分区 / 逐库行数据到位各自直接出
   （加载占位已按用户口径全删，2026-11-18）；部分失败给行级重试，只有
   全部为空 / 全失败才出整页错误态。
   2026-12-08 移动端全量 pass P1（首屏白屏、五腿逐段约 1 秒落画）：
   五腿各自独立往返、冷启动无缓存可画、且缓存只在五腿全 settle 才落盘，
   三者叠加就是视频里「整屏空白 → 继续观看 → 最近更新 → 各行陆续蹦」。
   本页的改法（机制见 @/api/streamHomeCache）：
   - 首屏预热：App 启动后空闲时先拉首屏四腿写进 SWR 缓存，进站内再点
     媒体库直接秒画（静默刷新随后替换）；
   - 过期放宽绘制：TTL 外、60 分钟内的旧缓存仍先画、再静默刷新，重复
     进站不再白屏；
   - 逐腿落盘：每腿到手即并回缓存，中途切走也留半份，下次先画已到的腿。
   真冷启动（首次登录、无任何缓存）仍需等网络——无骨架口径下没有数据
   画不出内容，改动只保证「有数据就不等」，不伪造首屏。 */
type LegStatus = 'pending' | 'ready' | 'error'

interface RowEntry {
  key: string
  status: LegStatus
  /** ready 且有内容时的行数据；ready 但该库没条目为 null，不渲染 */
  row: PosterRowData | null
  /** view 行重试所需的视图对象（section 行不用） */
  view?: EmbyItem
  title?: string
}

const heroItems = ref<StreamHeroItem[]>([])
const heroStatus = ref<LegStatus>('pending')
const resumeItems = ref<PortalResumeItem[]>([])
const resumeStatus = ref<LegStatus>('pending')
/* 下一集（2026-11-15 录屏核查补齐）：友站首页在继续观看下方有独立
   「下一集」分区（f047/f056），我方此前整区缺失。数据走现行协议口
   getNextUp（Emby NextUp 口径：每部已开看剧的第一集未看完单集；已开看
   未看完的剧本轮不出现，用户 2026-12-10 亲令），
   卡形态与继续观看同模（16:9 缩略图 + 剧名 + 集信息行 + 时长行）。 */
const nextUpItems = ref<EmbyItem[]>([])
const nextUpStatus = ref<LegStatus>('pending')
const sectionRows = ref<RowEntry[]>([])
const sectionsStatus = ref<LegStatus>('pending')
const viewRows = ref<RowEntry[]>([])
/** views 腿口径：列表请求 + 逐库 items 全 settle 才离开 pending；
    列表本身失败才置 error（单库失败是 entry 级 error，不算整腿失败） */
const viewsStatus = ref<LegStatus>('pending')

const allSettled = computed(
  () =>
    heroStatus.value !== 'pending' &&
    resumeStatus.value !== 'pending' &&
    nextUpStatus.value !== 'pending' &&
    sectionsStatus.value !== 'pending' &&
    viewsStatus.value !== 'pending',
)
const hasContent = computed(
  () =>
    heroItems.value.length > 0 ||
    resumeItems.value.length > 0 ||
    nextUpItems.value.length > 0 ||
    sectionRows.value.some((r) => r.row) ||
    viewRows.value.some((r) => r.row),
)
/** 任一腿失败（五腿全 settled、无内容时才参与整页判定） */
const anyLegError = computed(
  () =>
    heroStatus.value === 'error' ||
    resumeStatus.value === 'error' ||
    nextUpStatus.value === 'error' ||
    sectionsStatus.value === 'error' ||
    viewsStatus.value === 'error',
)
/** 有失败且无内容 → 整页错误态（带重试） */
const showFatalError = computed(() => allSettled.value && !hasContent.value && anyLegError.value)
/** 五腿全部成功但库里没内容 → 空库空态（FE-04：与失败分开，不诱导重试） */
const showEmptyLibrary = computed(
  () => allSettled.value && !hasContent.value && !anyLegError.value,
)

/** 首页读请求分级超时（毫秒）：见 @/api/streamHomeCache.HOME_TIMEOUT_MS */
/** 保活页签静默刷新阈值：切回首页超过这个时长才后台刷新（不闪占位） */
const HOME_REFRESH_TTL_MS = 5 * 60 * 1000
/** 缓存键口径（user id + sessionSeq）：与 @/api/streamHomeCache 同口径 */
const cacheUid = () => userStore.user?.id ?? 'guest'
const cacheSeq = () => userStore.sessionSeq

/** 只对超时 / 网络失败重试一次（HTTP 错误是服务端明确答复，不重试） */
function isTimeoutOrNetwork(err: unknown): boolean {
  const e = err as { code?: string; response?: unknown; message?: string } | null
  if (!e || e.response) return false
  return (
    e.code === 'ECONNABORTED' ||
    e.code === 'ERR_NETWORK' ||
    /timeout/i.test(e.message || '') ||
    e.message === 'Network Error'
  )
}
async function fetchHome<T>(fn: () => Promise<T>): Promise<T> {
  try {
    return await fn()
  } catch (e) {
    if (isTimeoutOrNetwork(e)) return fn()
    throw e
  }
}

/* ---------- 首页 SWR 缓存（见 @/api/streamHomeCache：读写 + 首屏预热） ----------
   类型与读写函数已抽到共享模块（App 预热与本页共用同一套口径，键、版本、
   TTL、过期放宽窗都在那边）；本页只留调用点。 */

const pickerOpen = ref(false)
const pickerTitle = ref('')
const pickerItemId = ref<string | number | null>(null)

function metaOf(item: EmbyItem): string {
  const parts: string[] = []
  if (item.ProductionYear) parts.push(String(item.ProductionYear))
  if (item.Genres?.length) parts.push(item.Genres.slice(0, 2).join(' / '))
  return parts.join(' · ')
}

/** 总时长紧凑格式（友站口径）：2小时23分 / 46分钟 */
function formatCompactRuntime(totalSeconds: number): string {
  if (!totalSeconds || totalSeconds <= 0) return ''
  const mins = Math.round(totalSeconds / 60)
  if (mins <= 0) return ''
  const hh = Math.floor(mins / 60)
  const mm = mins % 60
  if (hh <= 0) return `${mins}分钟`
  return mm > 0 ? `${hh}小时${mm}分` : `${hh}小时`
}

/** 「今日上线」角标规则（补遗12）：入库日期是本地自然日当天才算今日。
    多新算今日就按这个口径——当天入库的才打标，不是近几天。 */
function isAddedToday(iso?: string | null): boolean {
  if (!iso) return false
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return false
  const now = new Date()
  return (
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate()
  )
}

function toPoster(item: EmbyItem) {
  return {
    id: item.Id,
    title: item.Name,
    meta: metaOf(item),
    rating: item.CommunityRating ?? null,
    /* 电影卡元信息补时长（补遗13）；剧集行不带时长 */
    duration: item.Type === 'Movie' ? formatCompactRuntime(ticksToSeconds(item.RunTimeTicks)) : '',
    isNew: isAddedToday(item.DateCreated),
    image: posterUrl(item, 520),
    blurHash: posterBlurHashOf(item),
  }
}

function resumeTitle(m: PortalResumeItem): string {
  return m.series_name || m.name
}
/** 集名去空格（补遗9 剧集口径）：「第 1 集」→「第1集」，只动「第 N 集」形态 */
function compactEpisodeLabel(name: string): string {
  return name.replace(/第\s+(\d+)\s*集/g, '第$1集')
}
function resumeSub(m: PortalResumeItem): string {
  if (m.type === 'series') {
    /* 剧集第二行（补遗9）：S1E1 · 第1集，无空格 */
    const parts: string[] = []
    if (m.season_number != null && m.episode_number != null) {
      parts.push(`S${m.season_number}E${m.episode_number}`)
    }
    if (m.episode_name) parts.push(compactEpisodeLabel(m.episode_name))
    return parts.join(' · ')
  }
  /* 电影卡第二行是总时长（补遗9：本站把片名又重复了一遍）；无总时长
     数据时留空，不再把片名重复一遍 */
  if (m.duration_ticks) return formatCompactRuntime(ticksToSeconds(m.duration_ticks))
  return ''
}
/** 进度行（批 A Check 2026-12-08）：已看 X% · 剩余时间（参考站文案为剩余时间，
    原「已看时长/播放位置」改为剩余 = 总时长 − 已看位置；无总时长时只显百分比）。
    时码仍用 m:ss（f047 实证），不用 formatDuration 的「X分钟」粗粒度——
    22 秒会被它渲染成「0分钟」，与友站形态不符（2026-11-15 逐帧核查发现）；
    只改本行格式，不动共享 formatDuration。
    2026-12-08 移动端全量 pass 补遗9：友站剩余时间不带「剩余」二字
    （本站「剩余 36:29」→ 友站「2:30」），前缀去掉、时码不动。 */
function resumeProgress(m: PortalResumeItem): string {
  const parts: string[] = []
  /* 封顶 99 与详情页续看文案同口径（FE-20）：未看完不显示 100% */
  if (typeof m.progress === 'number') parts.push(`已看 ${Math.min(99, Math.round(m.progress))}%`)
  if (m.duration_ticks && m.position_ticks) {
    const remain = Math.max(
      0,
      Math.floor(ticksToSeconds(m.duration_ticks)) - Math.floor(ticksToSeconds(m.position_ticks)),
    )
    const hh = Math.floor(remain / 3600)
    const mm = Math.floor((remain % 3600) / 60)
    const ss = remain % 60
    const pad = (n: number) => String(n).padStart(2, '0')
    parts.push(`${hh > 0 ? `${hh}:${pad(mm)}:${pad(ss)}` : `${mm}:${pad(ss)}`}`)
  }
  return parts.join(' · ')
}
/** 缩略图底部进度条宽度（0–100；无进度数据时为 0，不画条） */
function resumeBarPct(m: PortalResumeItem): number {
  return typeof m.progress === 'number' ? Math.min(100, Math.max(0, Math.round(m.progress))) : 0
}
const hidingId = ref('')
/** 继续观看卡右上垃圾桶：隐藏这条（现行 hideResumeItem 口径，可在别处恢复） */
async function hideResume(m: PortalResumeItem) {
  if (hidingId.value) return
  hidingId.value = m.id
  try {
    await embyApi.hideResumeItem(m.id)
    resumeItems.value = resumeItems.value.filter((x) => x.id !== m.id)
    /* 缓存里的续看列表同步摘掉，否则下次冷启动秒画会先把这条画回来 */
    const cached = readHomeCache(cacheUid(), cacheSeq())
    if (cached?.data.resume) {
      patchHomeCache(cacheUid(), cacheSeq(), {
        resume: { items: (cached.data.resume.items || []).filter((x) => x.id !== m.id) },
      })
    }
    toast.success('已从继续观看里移除')
  } catch {
    toast.error('移除失败，请稍后再试')
  } finally {
    hidingId.value = ''
  }
}
const hidingNextUpId = ref('')
/** 下一集卡右上垃圾桶：按剧关闭下一集推送（hideNextUpItem 口径，
 * 后端按「被关那集仍是当前下一集」才排除；看了新集自动失效，可恢复） */
async function hideNextUp(m: EmbyItem) {
  if (hidingNextUpId.value) return
  hidingNextUpId.value = m.Id
  try {
    await embyApi.hideNextUpItem(m.Id)
    nextUpItems.value = nextUpItems.value.filter((x) => x.Id !== m.Id)
    /* 缓存里的下一集列表同步摘掉，否则下次冷启动秒画会先把这张卡画回来 */
    const cached = readHomeCache(cacheUid(), cacheSeq())
    if (cached?.data.nextUp) {
      patchHomeCache(cacheUid(), cacheSeq(), {
        nextUp: (cached.data.nextUp || []).filter((x) => x.Id !== m.Id),
      })
    }
    toast.success('已隐藏这部剧的下一集')
  } catch {
    toast.error('隐藏失败，请稍后再试')
  } finally {
    hidingNextUpId.value = ''
  }
}
/** FE-21：续看/下一集卡的直达播放钮——不绕详情页两跳，直进网页播放器；
 * 剧集续看播最近在看的那一集（episode_id），电影播本身；下一集播该集本身。
 * at 不传：播放器按现行契约自己读 UserData 断点续播。 */
function playResume(m: PortalResumeItem) {
  void router.push({ name: 'web-player', params: { id: m.episode_id || m.id } })
}
function playNextUp(m: EmbyItem) {
  void router.push({ name: 'web-player', params: { id: m.Id } })
}
function resumeImage(m: PortalResumeItem): string {
  return m.poster_url ? imageAuthUrl(m.poster_url, 640) : ''
}
/** 缩略图加载失败（个别条目图 404 等）的卡：撤下 img 换占位，不留浏览器裂图图标 */
const brokenResumeThumbs = ref(new Set<string>())

function onHeroPlay(item: StreamHeroItem) {
  pickerTitle.value = item.title
  pickerItemId.value = item.id
  pickerOpen.value = true
}

/* ---------- 原始响应 → 视图数据（网络与缓存共用同一套映射） ---------- */
function applyLatest(items: EmbyItem[] | undefined) {
  heroItems.value = (items || [])
    .filter((it) => it.BackdropImageTags?.length || it.ImageTags?.Primary)
    .slice(0, 5)
    .map((it) => ({
      id: it.Id,
      title: it.Name,
      meta: metaOf(it),
      rating: it.CommunityRating ?? null,
      backdrop: backdropUrl(it, 1600) || posterUrl(it, 1080),
      poster: posterUrl(it, 1080),
      overview: it.Overview || '',
    }))
}
function applyResume(res: { items: PortalResumeItem[] } | undefined) {
  resumeItems.value = res?.items || []
}
function applyNextUp(items: EmbyItem[] | undefined) {
  nextUpItems.value = items || []
}
/* 下一集卡三行（录屏 f047/f056 形态）：剧名 / 「下一集 · Sx Ex · 集名」/ 时长 */
function nextUpTitle(m: EmbyItem): string {
  return m.SeriesName || m.Name
}
function nextUpSub(m: EmbyItem): string {
  const parts: string[] = ['下一集']
  if (m.ParentIndexNumber != null && m.IndexNumber != null) {
    parts.push(`S${m.ParentIndexNumber} E${m.IndexNumber}`)
  }
  if (m.Name && m.Name !== nextUpTitle(m)) parts.push(m.Name)
  return parts.join(' · ')
}
function nextUpDuration(m: EmbyItem): string {
  /* 时长紧凑格式（补遗10 友站「46分钟」）：与电影卡元信息同一只格式化函数 */
  if (!m.RunTimeTicks) return ''
  return formatCompactRuntime(ticksToSeconds(m.RunTimeTicks))
}
function nextUpImage(m: EmbyItem): string {
  return backdropUrl(m, 640) || posterUrl(m, 640)
}
/** 下一集卡图加载失败的卡：撤下 img 换占位（与继续观看同口径） */
const brokenNextUpThumbs = ref(new Set<string>())
function applySections(res: { sections: HomeSection[] } | undefined) {
  const out: RowEntry[] = []
  for (const sec of res?.sections || []) {
    if (sec.key === 'continue_watching') continue
    const items = (sec.items || []) as Array<{
      guid?: string
      id?: number | string
      name: string
      item_type?: string
      production_year?: number | null
      /** 类型（后端 serializeCursorItem 下发，逗号串已拆成数组） */
      genres?: string[] | null
      /** 评分（后端 serializeCursorItem 下发，无评分为 null） */
      community_rating?: number | null
      /** 总时长 ticks（后端 serializeCursorItem 下发；电影卡元信息尾段用） */
      duration_ticks?: number | null
      /** 入库时间（后端 serializeCursorItem 下发；「今日上线」角标用） */
      date_added?: string | null
      poster_url?: string | null
      poster_blur_hash?: string | null
    }>
    if (!items.length) continue
    out.push({
      key: `sec-${sec.key}`,
      status: 'ready',
      row: {
        key: `sec-${sec.key}`,
        title: sec.title,
        count: null,
        items: items.slice(0, 14).map((it): PosterRowData['items'][number] => {
          /* 元信息与逐库行同口径「年份 · 类型 · 评分」（2026-12-08 移动端
             全量 pass P4：本站此前只画年份、无类型无评分）；电影卡另补
             时长尾段（补遗13），剧集不带 */
          const metaParts: string[] = []
          if (it.production_year) metaParts.push(String(it.production_year))
          if (it.genres?.length) metaParts.push(it.genres.slice(0, 2).join(' / '))
          return {
            id: String(it.guid || it.id || ''),
            title: it.name,
            meta: metaParts.join(' · '),
            rating: it.community_rating ?? null,
            duration:
              it.item_type === 'movie' && it.duration_ticks
                ? formatCompactRuntime(ticksToSeconds(it.duration_ticks))
                : '',
            isNew: isAddedToday(it.date_added),
            image: it.poster_url ? imageAuthUrl(it.poster_url, 520) : '',
            blurHash: it.poster_blur_hash ?? null,
          }
        }).filter((it) => it.id),
      },
    })
  }
  sectionRows.value = out
}
function buildViewRow(
  view: EmbyItem,
  res: { Items: EmbyItem[]; TotalRecordCount: number },
): PosterRowData | null {
  const items = (res.Items || []).map(toPoster)
  if (!items.length) return null
  return {
    key: `view-${view.Id}`,
    title: view.Name,
    count: res.TotalRecordCount || null,
    moreTo:
      view.CollectionType === 'movies'
        ? '/library/movies'
        : view.CollectionType === 'tvshows'
          ? '/library/series'
          : undefined,
    items,
  }
}
function applyViewRow(view: EmbyItem, res: { Items: EmbyItem[]; TotalRecordCount: number }) {
  const key = `view-${view.Id}`
  const entry = viewRows.value.find((r) => r.key === key)
  const row = buildViewRow(view, res)
  if (entry) {
    entry.row = row
    entry.status = 'ready'
    entry.view = view
    entry.title = view.Name
  } else {
    /* 静默刷新 / 缓存画完后的新库：直接以 ready 落位，不闪占位 */
    viewRows.value.push({ key, status: 'ready', row, view, title: view.Name })
  }
}

/* ---------- 分腿加载：每条腿独立 settle、独立落画 ----------
   silent = 保活切回 / 缓存秒画后的后台刷新：不重置状态、不闪占位，
   失败保留已有数据（状态已是 ready 时不降级成 error）。 */
let loadSeq = 0
let loadInFlight = false
let lastLoadedAt = 0

async function load(opts?: { silent?: boolean }) {
  if (loadInFlight) return
  loadInFlight = true
  const silent = !!opts?.silent
  const my = ++loadSeq
  if (!silent) {
    heroStatus.value = 'pending'
    resumeStatus.value = 'pending'
    nextUpStatus.value = 'pending'
    sectionsStatus.value = 'pending'
    viewsStatus.value = 'pending'
    sectionRows.value = []
    viewRows.value = []
  }
  const raw: HomeRawData = {}
  let settledLegs = 0
  const legDone = () => {
    settledLegs += 1
    if (settledLegs === 5 && my === loadSeq) {
      loadInFlight = false
      lastLoadedAt = Date.now()
      writeHomeCache(cacheUid(), cacheSeq(), raw)
    }
  }

  // Hero（Latest）
  void (async () => {
    try {
      const items = await fetchHome(() => embyProtocol.getLatest(12, { timeout: HOME_TIMEOUT_MS }))
      if (my !== loadSeq) return
      raw.latest = items
      applyLatest(items)
      heroStatus.value = 'ready'
      /* 逐腿落盘（P1）：到手即并回缓存，中途切走也留半份 */
      patchHomeCache(cacheUid(), cacheSeq(), { latest: items })
    } catch {
      if (my === loadSeq && heroStatus.value !== 'ready') heroStatus.value = 'error'
    } finally {
      if (my === loadSeq) legDone()
    }
  })()

  // 继续观看
  void (async () => {
    try {
      const res = await fetchHome(() => embyApi.getResume(12, { timeout: HOME_TIMEOUT_MS }))
      if (my !== loadSeq) return
      raw.resume = res
      applyResume(res)
      resumeStatus.value = 'ready'
      patchHomeCache(cacheUid(), cacheSeq(), { resume: res })
    } catch {
      if (my === loadSeq && resumeStatus.value !== 'ready') resumeStatus.value = 'error'
    } finally {
      if (my === loadSeq) legDone()
    }
  })()

  // 下一集（协议口 NextUp）
  void (async () => {
    try {
      const items = await fetchHome(() => embyProtocol.getNextUp(12, { timeout: HOME_TIMEOUT_MS }))
      if (my !== loadSeq) return
      raw.nextUp = items
      applyNextUp(items)
      nextUpStatus.value = 'ready'
      patchHomeCache(cacheUid(), cacheSeq(), { nextUp: items })
    } catch {
      if (my === loadSeq && nextUpStatus.value !== 'ready') nextUpStatus.value = 'error'
    } finally {
      if (my === loadSeq) legDone()
    }
  })()

  // 首页分区
  void (async () => {
    try {
      const res = await fetchHome(() => embyApi.getHomeSections({ timeout: HOME_TIMEOUT_MS }))
      if (my !== loadSeq) return
      raw.sections = res
      applySections(res)
      sectionsStatus.value = 'ready'
      patchHomeCache(cacheUid(), cacheSeq(), { sections: res })
    } catch {
      if (my === loadSeq && sectionsStatus.value !== 'ready') sectionsStatus.value = 'error'
    } finally {
      if (my === loadSeq) legDone()
    }
  })()

  // 逐库行：先拿 Views，再逐库拉 items（每库独立 settle、独立落画 / 独立重试）
  void (async () => {
    try {
      const views = await fetchHome(() =>
        embyProtocol.getViews({ timeout: HOME_TIMEOUT_MS, applyLibrarySettings: true }),
      )
      if (my !== loadSeq) return
      raw.views = views
      raw.viewItems = {}
      /* 全量成行：Views 有多少库就出多少行，不许截断（2026-12-04 用户实锤
         15 个库只露 8 行；契约 scripts/check_home_view_rows.py 守住） */
      const viewList = views || []
      if (!silent) {
        viewRows.value = viewList.map(
          (view): RowEntry => ({
            key: `view-${view.Id}`,
            status: 'pending',
            row: null,
            view,
            title: view.Name,
          }),
        )
      }
      /* views 列表本身先落盘：下次进站先画已到的腿，不必等逐库 items 全到 */
      patchHomeCache(cacheUid(), cacheSeq(), { views })
      await Promise.allSettled(
        viewList.map(async (view) => {
          try {
            const res = await fetchHome(() =>
              embyProtocol.getItems({
                parentId: view.Id,
                includeTypes: ['Movie', 'Series'],
                sortBy: 'DateCreated',
                sortOrder: 'Descending',
                limit: 14,
                timeout: HOME_TIMEOUT_MS,
              }),
            )
            if (my !== loadSeq) return
            if (raw.viewItems) raw.viewItems[view.Id] = res
            applyViewRow(view, res)
            /* 逐行落盘：raw.viewItems 是本轮已到手的全部行，每次写全量快照 */
            patchHomeCache(cacheUid(), cacheSeq(), { viewItems: { ...(raw.viewItems || {}) } })
          } catch {
            if (my !== loadSeq) return
            const entry = viewRows.value.find((r) => r.key === `view-${view.Id}`)
            if (entry && entry.status !== 'ready') entry.status = 'error'
          }
        }),
      )
      if (my !== loadSeq) return
      if (silent) {
        /* 静默刷新收尾：已下线的库行撤掉，顺序按最新 Views 对齐 */
        const order = new Map<string, number>(viewList.map((v, i) => [`view-${v.Id}`, i] as const))
        viewRows.value = viewRows.value
          .filter((r) => order.has(r.key))
          .sort((a, b) => (order.get(a.key) ?? 0) - (order.get(b.key) ?? 0))
      }
      viewsStatus.value = 'ready'
    } catch {
      if (my === loadSeq && viewsStatus.value !== 'ready') viewsStatus.value = 'error'
    } finally {
      if (my === loadSeq) legDone()
    }
  })()
}

/** 左下悬浮钮：回到顶部（站内现有口径，同 LibraryBrowseView「回到顶部」幽灵钮） */
function scrollToTop() {
  window.scrollTo({ top: 0, behavior: 'smooth' })
}

/* 左下悬浮钮只在滚出一段后出现（2026-12-11 用户截图：常驻会压住首屏
   下一集副标题“下一集 ·”前缀；回到顶部在顶部本就无意义）。
   阈值与日历页回到顶部（ChaseCalendarView showTop）同口径：scrollY > 600。 */
const showFab = ref(false)
function onWindowScroll() {
  showFab.value = window.scrollY > 600
}

function reloadAll() {
  void load()
}

/* ---------- 行级重试（只重跑失败的那条腿 / 那一行） ---------- */
async function retryHero() {
  heroStatus.value = 'pending'
  try {
    const items = await fetchHome(() => embyProtocol.getLatest(12, { timeout: HOME_TIMEOUT_MS }))
    applyLatest(items)
    heroStatus.value = 'ready'
    patchHomeCache(cacheUid(), cacheSeq(), { latest: items })
  } catch {
    heroStatus.value = 'error'
  }
}
async function retryResume() {
  resumeStatus.value = 'pending'
  try {
    const res = await fetchHome(() => embyApi.getResume(12, { timeout: HOME_TIMEOUT_MS }))
    applyResume(res)
    resumeStatus.value = 'ready'
    patchHomeCache(cacheUid(), cacheSeq(), { resume: res })
  } catch {
    resumeStatus.value = 'error'
  }
}
async function retryNextUp() {
  nextUpStatus.value = 'pending'
  try {
    const items = await fetchHome(() => embyProtocol.getNextUp(12, { timeout: HOME_TIMEOUT_MS }))
    applyNextUp(items)
    nextUpStatus.value = 'ready'
    patchHomeCache(cacheUid(), cacheSeq(), { nextUp: items })
  } catch {
    nextUpStatus.value = 'error'
  }
}
async function retrySections() {
  sectionsStatus.value = 'pending'
  try {
    const res = await fetchHome(() => embyApi.getHomeSections({ timeout: HOME_TIMEOUT_MS }))
    applySections(res)
    sectionsStatus.value = 'ready'
    patchHomeCache(cacheUid(), cacheSeq(), { sections: res })
  } catch {
    sectionsStatus.value = 'error'
  }
}
async function retryViews() {
  /* 列表腿整体重跑：走一次非静默 load（其余腿已 ready 的数据会被重新
     拉取并覆盖为最新，行为与整页重试一致但不撤已有画面） */
  viewsStatus.value = 'pending'
  viewRows.value = viewRows.value.filter((r) => r.status === 'ready')
  try {
    const views = await fetchHome(() =>
      embyProtocol.getViews({ timeout: HOME_TIMEOUT_MS, applyLibrarySettings: true }),
    )
    const viewList = views || []
    const pending = viewList.filter(
      (v) => !viewRows.value.some((r) => r.key === `view-${v.Id}` && r.status === 'ready'),
    )
    for (const view of pending) {
      viewRows.value.push({
        key: `view-${view.Id}`,
        status: 'pending',
        row: null,
        view,
        title: view.Name,
      })
    }
    const viewItems: Record<string, { Items: EmbyItem[]; TotalRecordCount: number }> = {}
    await Promise.allSettled(
      pending.map(async (view) => {
        try {
          const res = await fetchHome(() =>
            embyProtocol.getItems({
              parentId: view.Id,
              includeTypes: ['Movie', 'Series'],
              sortBy: 'DateCreated',
              sortOrder: 'Descending',
              limit: 14,
              timeout: HOME_TIMEOUT_MS,
            }),
          )
          viewItems[view.Id] = res
          applyViewRow(view, res)
        } catch {
          const entry = viewRows.value.find((r) => r.key === `view-${view.Id}`)
          if (entry && entry.status !== 'ready') entry.status = 'error'
        }
      }),
    )
    viewsStatus.value = 'ready'
    patchHomeCache(cacheUid(), cacheSeq(), { views, viewItems })
  } catch {
    viewsStatus.value = 'error'
  }
}
async function retryViewRow(entry: RowEntry) {
  if (!entry.view) return
  const view = entry.view
  entry.status = 'pending'
  try {
    const res = await fetchHome(() =>
      embyProtocol.getItems({
        parentId: view.Id,
        includeTypes: ['Movie', 'Series'],
        sortBy: 'DateCreated',
        sortOrder: 'Descending',
        limit: 14,
        timeout: HOME_TIMEOUT_MS,
      }),
    )
    entry.row = buildViewRow(view, res)
    entry.status = 'ready'
    const cur = readHomeCache(cacheUid(), cacheSeq())
    if (cur) {
      patchHomeCache(cacheUid(), cacheSeq(), {
        viewItems: { ...(cur.data.viewItems || {}), [view.Id]: res },
      })
    }
  } catch {
    entry.status = 'error'
  }
}

/* ---------- 缓存秒画：先把缓存 DTO 按同一套映射落画 ---------- */
function paintFromCache(payload: HomeCachePayload) {
  const d = payload.data
  if (d.latest) {
    applyLatest(d.latest)
    heroStatus.value = 'ready'
    /* FE-24：缓存秒画后顺手预热首张 Hero 图——静默刷新会用同地址再渲染一遍，
       图先进浏览器缓存，替换时不再等网络（只预热运行时地址，不落任何存储） */
    const firstBackdrop = heroItems.value[0]?.backdrop
    if (firstBackdrop) {
      const pre = new Image()
      pre.src = firstBackdrop
    }
  }
  if (d.resume) {
    applyResume(d.resume)
    resumeStatus.value = 'ready'
  }
  if (d.nextUp) {
    applyNextUp(d.nextUp)
    nextUpStatus.value = 'ready'
  }
  if (d.sections) {
    applySections(d.sections)
    sectionsStatus.value = 'ready'
  }
  if (d.views) {
    viewRows.value = d.views.map((view) => {
      const res = d.viewItems?.[view.Id]
      return res
        ? {
            key: `view-${view.Id}`,
            status: 'ready' as LegStatus,
            row: buildViewRow(view, res),
            view,
            title: view.Name,
          }
        : {
            key: `view-${view.Id}`,
            status: 'pending' as LegStatus,
            row: null,
            view,
            title: view.Name,
          }
    })
    viewsStatus.value = viewRows.value.every((r) => r.status !== 'pending') ? 'ready' : 'pending'
  }
  lastLoadedAt = payload.ts
}

/** 下拉刷新：走既有静默重拉路径（不重置状态、不闪占位），等五条腿全 settle */
async function refreshForPull(): Promise<void> {
  if (!loadInFlight) void load({ silent: true })
  const began = Date.now()
  while (loadInFlight && Date.now() - began < 35_000) {
    await new Promise((r) => setTimeout(r, 100))
  }
}

onMounted(() => {
  /* SWR：缓存先秒画，后台静默刷新替换；过期 60 分钟内的旧缓存也先画
     （P1：重复进站不再白屏，旧缓存先画、静默刷新随后替换） */
  const cached = readHomeCache(cacheUid(), cacheSeq()) ?? readStaleHomeCache(cacheUid(), cacheSeq())
  if (cached) {
    paintFromCache(cached)
    void load({ silent: true })
  } else {
    void load()
  }

  /* 悬浮钮显隐跟随滚动（见 onWindowScroll；卸载时摘掉监听） */
  onWindowScroll()
  window.addEventListener('scroll', onWindowScroll, { passive: true })
})

onUnmounted(() => {
  window.removeEventListener('scroll', onWindowScroll)
})

/* 保活切回：数据还新鲜（< 5 分钟）就不重拉；过期才静默刷新，不闪占位 */
onActivated(() => {
  if (loadInFlight) return
  if (lastLoadedAt && Date.now() - lastLoadedAt > HOME_REFRESH_TTL_MS) {
    void load({ silent: true })
  }
})
</script>

<template>
  <StreamShell>
    <!-- 加载中不渲染任何占位（骨架屏已按用户口径删除，2026-11-18）：
         五条腿各自数据到位各自出，失败给行级重试（不挡其他行） -->
    <AxPullRefresh :on-refresh="refreshForPull">
    <div class="sl-content">
      <StreamHero v-if="heroItems.length" :items="heroItems" @play="onHeroPlay" />
      <div v-else-if="heroStatus === 'error' && !showFatalError" class="sl-rowerror">
        <span>推荐内容加载失败</span>
        <button type="button" class="sl-retry" @click="retryHero">重试</button>
      </div>

      <!-- 继续观看：16:9 卡约 340×191、圆角 12、无进度条（存档第 3 节）；
           录屏补充：标题带总数、卡面右上垃圾桶（隐藏）、进度文字行 -->
      <section v-if="resumeItems.length" class="sl-continue">
        <div class="sl-continue__head">
          <h2 class="sl-continue__title">
            继续观看 <span class="sl-continue__count">{{ resumeItems.length }} 部</span>
          </h2>
        </div>
        <div class="sl-continue__track">
          <RouterLink
            v-for="m in resumeItems"
            :key="m.id"
            class="sl-ccard"
            :to="{ name: 'media-detail', params: { id: m.id } }"
          >
            <span class="sl-ccard__thumb">
              <img
                v-if="resumeImage(m) && !brokenResumeThumbs.has(m.id)"
                :src="resumeImage(m)"
                alt=""
                loading="lazy"
                @error="brokenResumeThumbs.add(m.id)"
              />
              <Clapperboard
                v-else
                :size="30"
                :stroke-width="1.5"
                class="sl-ccard__fallback"
                aria-hidden="true"
              />
              <button
                type="button"
                class="sl-ccard__trash"
                :disabled="hidingId === m.id"
                aria-label="从继续观看移除"
                title="从继续观看移除"
                @click.prevent.stop="hideResume(m)"
              >
                <Trash2 :size="17" />
              </button>
              <button
                type="button"
                class="sl-ccard__play"
                aria-label="直接播放"
                title="直接播放"
                @click.prevent.stop="playResume(m)"
              >
                <Play :size="16" />
              </button>
              <!-- 缩略图底部进度条（批 A Check）：有进度数据时画 3px 彩虹条 -->
              <span v-if="typeof m.progress === 'number'" class="sl-ccard__bar" aria-hidden="true"><span class="sl-ccard__barfill" :style="{ width: `${resumeBarPct(m)}%` }"></span></span>
            </span>
            <span class="sl-ccard__title">{{ resumeTitle(m) }}</span>
            <span class="sl-ccard__sub">{{ resumeSub(m) }}</span>
            <span v-if="resumeProgress(m)" class="sl-ccard__prog">{{ resumeProgress(m) }}</span>
          </RouterLink>
        </div>
      </section>
      <div v-if="resumeStatus === 'error' && !showFatalError" class="sl-rowerror">
        <span>继续观看加载失败</span>
        <button type="button" class="sl-retry" @click="retryResume">重试</button>
      </div>

      <section v-if="nextUpItems.length" class="sl-continue sl-nextup">
        <div class="sl-continue__head">
          <h2 class="sl-continue__title">
            下一集 <span class="sl-continue__count">{{ nextUpItems.length }} 部</span>
          </h2>
        </div>
        <div class="sl-continue__track">
          <RouterLink
            v-for="m in nextUpItems"
            :key="m.Id"
            class="sl-ccard"
            :to="{ name: 'media-detail', params: { id: m.SeriesId || m.Id } }"
          >
            <span class="sl-ccard__thumb">
              <img
                v-if="nextUpImage(m) && !brokenNextUpThumbs.has(m.Id)"
                :src="nextUpImage(m)"
                alt=""
                loading="lazy"
                @error="brokenNextUpThumbs.add(m.Id)"
              />
              <Clapperboard
                v-else
                :size="30"
                :stroke-width="1.5"
                class="sl-ccard__fallback"
                aria-hidden="true"
              />
              <button
                type="button"
                class="sl-ccard__trash"
                :disabled="hidingNextUpId === m.Id"
                aria-label="隐藏这部剧的下一集"
                title="隐藏这部剧的下一集"
                @click.prevent.stop="hideNextUp(m)"
              >
                <Trash2 :size="17" />
              </button>
              <button
                type="button"
                class="sl-ccard__play"
                aria-label="直接播放"
                title="直接播放"
                @click.prevent.stop="playNextUp(m)"
              >
                <Play :size="16" />
              </button>
            </span>
            <span class="sl-ccard__title">{{ nextUpTitle(m) }}</span>
            <span class="sl-ccard__sub">{{ nextUpSub(m) }}</span>
            <span v-if="nextUpDuration(m)" class="sl-ccard__prog">{{ nextUpDuration(m) }}</span>
          </RouterLink>
        </div>
      </section>
      <div v-if="nextUpStatus === 'error' && !showFatalError" class="sl-rowerror">
        <span>下一集加载失败</span>
        <button type="button" class="sl-retry" @click="retryNextUp">重试</button>
      </div>

      <!-- 分区行：失败给行级重试 -->
      <template v-if="sectionsStatus === 'ready'">
        <template v-for="entry in sectionRows" :key="entry.key">
          <StreamRow
            v-if="entry.row"
            :title="entry.row.title"
            :count="entry.row.count"
            :more-to="entry.row.moreTo"
          >
            <StreamPosterCard
              v-for="item in entry.row.items"
              :key="item.id"
              :title="item.title"
              :meta="item.meta"
              :rating="item.rating"
              :duration="item.duration"
              :is-new="item.isNew"
              :image="item.image"
              :blur-hash="item.blurHash ?? null"
              :to="`/media/${item.id}`"
            />
          </StreamRow>
        </template>
      </template>
      <div v-if="sectionsStatus === 'error' && !showFatalError" class="sl-rowerror">
        <span>分区内容加载失败</span>
        <button type="button" class="sl-retry" @click="retrySections">重试</button>
      </div>

      <!-- 逐库行：每库一行，各自内容 / 重试 -->
      <template v-for="entry in viewRows" :key="entry.key">
        <StreamRow
          v-if="entry.status === 'ready' && entry.row"
          :title="entry.row.title"
          :count="entry.row.count"
          :more-to="entry.row.moreTo"
        >
          <StreamPosterCard
            v-for="item in entry.row.items"
            :key="item.id"
            :title="item.title"
            :meta="item.meta"
            :rating="item.rating"
            :duration="item.duration"
            :is-new="item.isNew"
            :image="item.image"
            :blur-hash="item.blurHash ?? null"
            :to="`/media/${item.id}`"
          />
        </StreamRow>
        <div v-else-if="entry.status === 'error' && !showFatalError" class="sl-rowerror">
          <span>「{{ entry.title }}」加载失败</span>
          <button type="button" class="sl-retry" @click="retryViewRow(entry)">重试</button>
        </div>
      </template>
      <div v-if="viewsStatus === 'error' && !showFatalError" class="sl-rowerror">
        <span>片库列表加载失败</span>
        <button type="button" class="sl-retry" @click="retryViews">重试</button>
      </div>

      <!-- 有失败且无内容才出整页错误态 -->
      <div v-if="showFatalError" class="sl-error">
        片库暂时没有拉到内容<br />
        <button type="button" class="sl-retry" @click="reloadAll">重试</button>
      </div>
      <!-- 五腿全部成功但库里没内容：空库空态（不是失败，不给重试，给去处） -->
      <div v-if="showEmptyLibrary" class="sl-error">
        片库里暂时还没有内容<br />
        <span class="sl-empty__hint">先去分类里逛逛，或者求一部想看的片</span><br />
        <RouterLink to="/library/movies" class="sl-retry sl-empty__link">逛逛分类</RouterLink>
        <RouterLink to="/want" class="sl-retry sl-empty__link">去求片</RouterLink>
      </div>
      <div style="height: 40px"></div>
    </div>
    </AxPullRefresh>

    <!-- 左下悬浮钮（2026-12-08 移动端全量 pass 补遗14）：友站左下角半透明
         圆形悬浮钮（U 标志）滚动中常驻；本站用品牌字母 A（底坞首页签即 A），
         功能按站内现有口径定为回到顶部（同 LibraryBrowseView「回到顶部」
         幽灵钮的 window.scrollTo 平滑回顶）。放 AxPullRefresh 外面：
         其 .ax-pull__body 有 will-change: transform，会把 fixed 按钮的
         定位基准吸到容器上；放外面才相对视口固定。仅移动端显示。
         2026-12-11：顶部常驻会压住首屏下一集副标题，改为滚出 600px 后
         才出现（同日历页 showTop 口径），顶部不出现。 -->
    <button
      type="button"
      class="sl-fab"
      :class="{ 'sl-fab--show': showFab }"
      aria-label="回到顶部"
      title="回到顶部"
      @click="scrollToTop"
    >
      A
    </button>

    <PlayerSchemeSheet v-model:open="pickerOpen" :title="pickerTitle" :item-id="pickerItemId" />
  </StreamShell>
</template>

<style scoped>
/* 内容不做整块入场淡入：0.45s 的半透明中间帧会被看成封面重影
   （2026-11-13 录屏逐帧实证），数据到手直接出、不做淡入。
   契约 scripts/check_no_ghost_entrance.py 守住，不许加回。 */
.sl-continue {
  margin-top: 8px;
}
.sl-continue__head {
  padding: 0 clamp(16px, 5vw, 96px);
}
.sl-continue__title {
  margin: 0;
  font-size: 29px;
  font-weight: var(--ax-fw-extrabold);
  color: var(--ax-s-text);
}
.sl-continue__track {
  display: flex;
  /* 卡间距：友站真机截图实测约 12（初版 20 偏空） */
  gap: 12px;
  margin-top: 18px;
  padding: 0 clamp(16px, 5vw, 96px) 8px;
  overflow-x: auto;
  scrollbar-width: none;
  /* 两端渐隐：与海报横滑行同口径（mask 淡出到页面底色） */
  -webkit-mask-image: linear-gradient(to right, transparent 0, #000 36px, #000 calc(100% - 36px), transparent 100%);
  mask-image: linear-gradient(to right, transparent 0, #000 36px, #000 calc(100% - 36px), transparent 100%);
}
.sl-continue__track::-webkit-scrollbar {
  display: none;
}
.sl-ccard {
  flex: 0 0 340px;
  width: 340px;
  text-decoration: none;
  color: var(--ax-s-text);
  /* 按压（2026-12-04 晚实测对齐）：卡片按压无缩放反馈，
     第二批的 0.97 :active scale 已撤，不许再加 */
}
.sl-ccard__thumb {
  position: relative;
  display: block;
  aspect-ratio: 16 / 9;
  border-radius: 12px;
  overflow: hidden;
  background: var(--ax-s-card-soft);
}
/* 卡面右上垃圾桶（录屏形态）：半透明深色圆钮，Ø 按 f047 量测收至 34 */
.sl-ccard__trash {
  position: absolute;
  top: 8px;
  right: 8px;
  width: 34px;
  height: 34px;
  border: none;
  border-radius: 50%;
  background: rgba(0, 0, 0, 0.45);
  color: #ffffff;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
}
.sl-ccard__trash:disabled {
  opacity: 0.5;
}
/* 卡面左下直达播放钮（FE-21）：与垃圾桶同模的半透明深色圆钮 */
.sl-ccard__play {
  position: absolute;
  left: 8px;
  bottom: 8px;
  width: 34px;
  height: 34px;
  border: none;
  border-radius: 50%;
  background: rgba(0, 0, 0, 0.45);
  color: #ffffff;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
}
/* 缩略图底部进度条（批 A Check）：3px 彩虹填充 + 半透白轨，贴缩略图底边；
   播放钮在左下 8px 处，条在 0–3px，不重叠 */
.sl-ccard__bar {
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  height: 3px;
  background: rgba(255, 255, 255, 0.35);
}
.sl-ccard__barfill {
  display: block;
  height: 100%;
  background: var(--ax-rainbow-fill);
}
.sl-continue__count {
  font-size: 14px;
  font-weight: var(--ax-fw-regular);
  color: var(--ax-s-text-2);
}
.sl-ccard__prog {
  display: block;
  margin-top: 2px;
  font-size: 13px;
  color: var(--ax-s-text-2);
}
.sl-ccard__thumb img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}
/* 无图 / 加载失败占位（与详情页、海报卡同款 Clapperboard，居中落在底色上） */
.sl-ccard__fallback {
  position: absolute;
  inset: 0;
  margin: auto;
  color: var(--ax-s-text-2);
}
.sl-ccard__title {
  display: block;
  margin-top: 12px;
  font-size: 17px;
  font-weight: var(--ax-fw-bold);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sl-ccard__sub {
  display: block;
  margin-top: 3px;
  font-size: 14px;
  color: var(--ax-s-text-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sl-error {
  margin: 60px clamp(16px, 5vw, 96px);
  font-size: 15px;
  color: var(--ax-s-text-2);
  text-align: center;
}
.sl-retry {
  margin-top: 12px;
  padding: 8px 22px;
  border-radius: 999px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-text);
  font-size: 14px;
  cursor: pointer;
}
/* 空库空态（FE-04）：引导文案小一档，动作用链接胶囊（与 .sl-retry 同形） */
.sl-empty__hint {
  font-size: 13.5px;
}
.sl-empty__link {
  display: inline-block;
  margin-right: 10px;
  text-decoration: none;
}
/* 渐进渲染：行级错误（单条腿失败时只占自己那一行，不再整页遮挡） */
.sl-rowerror {
  margin: 26px clamp(16px, 5vw, 96px) 0;
  display: flex;
  align-items: center;
  gap: 12px;
  font-size: 14px;
  color: var(--ax-s-text-2);
}
.sl-rowerror .sl-retry {
  margin-top: 0;
}
/* 左下悬浮钮只在移动端出现（桌面端 display:none；移动端媒体查询里再打开） */
.sl-fab {
  display: none;
}
@media (max-width: 767px) {
  .sl-rowerror {
    margin-left: 16px;
    margin-right: 16px;
  }
}
@media (max-width: 767px) {
  /* 内容左右内距：友站实测 16（clamp 在 390 宽下给 19.5，偏大） */
  .sl-continue__head {
    padding: 0 16px;
  }
  .sl-continue__track {
    padding: 0 16px 8px;
  }
  .sl-continue__title {
    font-size: 22px;
  }
  /* D2-06 复核：录屏帧实测原站继续观看卡约占屏宽 55%（≈216pt@390），取 220 */
  .sl-ccard {
    flex-basis: 220px;
    width: 220px;
  }
  /* 字号收小一号（2026-11-15 逐帧核查，f047 量级）：卡标题 15 / 副行 13 /
     进度行 12.5（此前 17/14/13 全面偏大一号）；下一集卡共用同组类名同口径 */
  .sl-ccard__title {
    font-size: 15px;
  }
  .sl-ccard__sub {
    font-size: 13px;
  }
  .sl-ccard__prog {
    font-size: 12.5px;
  }

  /* ---------- 移动端全量 pass 2026-12-08：下一集纯文字卡 + 左下悬浮钮 ---------- */
  /* 下一集海报（2026-12-10 用户亲令）：补遗 10 按友站纯文字卡量测
     （无海报图）把移动端图藏掉；用户现令下一集要显示海报，与补遗 10
     冲突处按用户最新令做——恢复 16:9 图卡（与继续观看同款，图上垃圾桶/
     播放钮随图一起回来）。三行文字仍可换行、不截断（补遗 10 后半句保留） */
  .sl-nextup .sl-ccard__title,
  .sl-nextup .sl-ccard__sub,
  .sl-nextup .sl-ccard__prog {
    white-space: normal;
    overflow: visible;
    text-overflow: clip;
  }
  /* 左下悬浮钮（补遗14）：56×56 圆钮，与右上搜索钮同尺寸；pill 玻璃底
     （与 DetailTopPill 同口径：--ax-s-pill-border / --ax-s-pill-bg /
     --ax-glass-filter）；底坞高约 58、底距 safe+10，钮底 safe+80 避开底坞；
     z-index 64 在底坞 65 与搜索弹窗 70 之下。
     2026-12-11：默认隐藏，只在滚出 600px 后出现（showFab，见脚本
     onWindowScroll；阈值与日历页 showTop 同口径），顶部不压首屏内容；
     显隐形态同日历页 .cal-top（淡入＋上浮 8px）。 */
  .sl-fab {
    position: fixed;
    left: 16px;
    bottom: calc(env(safe-area-inset-bottom, 0px) + 80px);
    z-index: 64;
    display: flex;
    align-items: center;
    justify-content: center;
    width: 56px;
    height: 56px;
    border-radius: 50%;
    border: 1px solid var(--ax-s-pill-border);
    background: var(--ax-s-pill-bg);
    backdrop-filter: var(--ax-glass-filter);
    -webkit-backdrop-filter: var(--ax-glass-filter);
    color: var(--ax-s-text);
    font-size: 24px;
    font-weight: var(--ax-fw-extrabold);
    cursor: pointer;
    opacity: 0;
    transform: translateY(8px);
    pointer-events: none;
    transition:
      opacity 0.2s ease,
      transform 0.2s ease;
  }
  .sl-fab--show {
    opacity: 1;
    transform: none;
    pointer-events: auto;
  }
}
</style>
