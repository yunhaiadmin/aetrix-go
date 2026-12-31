<script setup lang="ts">
/**
 * 追剧日历（/library/calendar —— 2026-12-09 按友站重做，月网格下线）。
 *
 * 数据口径：GET /api/user/emby/calendar 已改按 premiere_date（播出/上映日）分组
 * （后端 PR-1 #180；回填进行中时数据逐日填满，回填完成前日历偏空是预期内的）。
 * 结构、文案与数值唯一来源：
 * research_notes/friend-stream-study-20261208/calendar-measurements-20261209.md §5
 * （390px 静态代码实测）。其中两项未测得，明说：
 * - 行高 px：友站 CSS 不定义行高变量，留浏览器 normal；只有卡片标题行高 1.375 是实测值。
 * - 深色渲染：只记了深色变量值，未渲染；深色下 --cal-* 中未实测的角色沿用本站深色 token。
 * 另有两处按友站同款式推断（见行内“推断”标注）：一周影历区距 48px（与相邻两区同款）、
 * “新”角标规则（2026-12-12 批 A 改：当日有新集即标，不再只标首播）。
 * 桌面 7 列宽按等分推断：友站网格实测 min-w-[1260px] grid-cols-7；本站 ≥1024px
 * 内容宽 944px 起，原样搬 1260px 最小宽会在 1024–1340px 视口横向溢出，故改 7 等分；
 * 列头/行/展开口径与实测一致，列宽本身按等分推断。
 * “我在追”＝已收藏的剧＋正在续看的剧（友站空态文案原话：“收藏或开始观看连载中的
 * 作品后，它们的更新会排在这里”——任务书旧版转述句与友站代码不符，已按实测代码改）。
 * 占位行（未播出集，IsAnnounced，后端 W5/PR-2 未合暂无数据）：日历标“预计播出”，
 * 详情页选集区不列出（SeriesEpisodeList 的 Q2 过滤）；渲染逻辑先按标志位做好，
 * 没数据时不破版、不报错。
 */
import { computed, nextTick, onMounted, onUnmounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ArrowUp, Check, ChevronLeft, ChevronRight, Clapperboard, LayoutGrid, Play, Star } from 'lucide-vue-next'
import StreamShell from '@/components/stream/StreamShell.vue'
import {
  backdropUrl,
  embyApi,
  posterUrl,
  type EmbyItem,
} from '@/api/emby'
import {
  chaseCalendarApi,
  type ChaseCalendarDay,
  type ChaseCalendarItem,
} from '@/api/economy'

defineOptions({ name: 'ChaseCalendarView' })

const WEEKDAYS = ['周日', '周一', '周二', '周三', '周四', '周五', '周六']

function fmtDate(d: Date): string {
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}
function addDays(d: Date, n: number): Date {
  const c = new Date(d)
  c.setDate(c.getDate() + n)
  return c
}
function parseDay(s: string): Date | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(s)
  if (!m) return null
  const d = new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]))
  return d.getFullYear() === Number(m[1]) && d.getMonth() === Number(m[2]) - 1 && d.getDate() === Number(m[3])
    ? d
    : null
}
/** “MM-DD” */
function mdLabel(dateStr: string): string {
  const d = parseDay(dateStr)
  if (!d) return dateStr
  return `${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}
function weekdayLabel(dateStr: string): string {
  const d = parseDay(dateStr)
  return d ? WEEKDAYS[d.getDay()] : ''
}
/** “MM-DD 周X” */
function mdWeekday(dateStr: string): string {
  return `${mdLabel(dateStr)} ${weekdayLabel(dateStr)}`.trim()
}

const now = new Date()
const todayStr = fmtDate(now)
/** 一周影历窗口：昨天～今天＋5 天（友站 7 列：昨天/今天/明天/…/周一） */
const weekDates = Array.from({ length: 7 }, (_, i) => fmtDate(addDays(now, i - 1)))
const tomorrowStr = fmtDate(addDays(now, 1))

/** 带播出日的条目：播出日取后端日历分组的 day（premiere_date + 8h 口径），
    不直接解析 PremiereDate 原串（时区截取可能差一天）。 */
interface DatedItem {
  item: ChaseCalendarItem
  calDay: string
}

const route = useRoute()
const router = useRouter()
const selectedDate = ref(todayStr)
const expandedDays = reactive(new Set<string>())

const weekDays = ref<Record<string, ChaseCalendarDay>>({})
const weekLoaded = ref(false)
const weekError = ref('')
const newSeason = ref<DatedItem[]>([])
const newSeasonLoaded = ref(false)
const favSeriesIds = reactive(new Set<string>())
const resumeSeriesIds = reactive(new Set<string>())
const followsLoaded = ref(false)

const showTop = ref(false)
const favBusy = ref(false)
const brokenImgs = reactive(new Set<string>())

const followTrack = ref<HTMLElement | null>(null)
const todayTrack = ref<HTMLElement | null>(null)
const seasonTrack = ref<HTMLElement | null>(null)
type TrackKey = 'follow' | 'today' | 'season'
const trackEls: Record<TrackKey, () => HTMLElement | null> = {
  follow: () => followTrack.value,
  today: () => todayTrack.value,
  season: () => seasonTrack.value,
}
const trackFade = reactive<Record<TrackKey, { left: boolean; right: boolean }>>({
  follow: { left: false, right: false },
  today: { left: false, right: false },
  season: { left: false, right: false },
})
/* 流畅度（2027-01-01）：原实现每个 scroll 事件都读 scrollWidth/clientWidth
   强制同步布局，横滑时一帧可触发多次。改 rAF 合并：同一帧内多次滚动只量一次，
   渐隐状态至多延迟一帧，视觉不变。 */
const fadeRaf: Partial<Record<TrackKey, number>> = {}
function refreshFadeNow(key: TrackKey) {
  const el = trackEls[key]()
  if (!el) return
  trackFade[key].left = el.scrollLeft > 4
  trackFade[key].right = el.scrollLeft + el.clientWidth < el.scrollWidth - 4
}
function refreshFade(key: TrackKey) {
  if (fadeRaf[key]) return
  fadeRaf[key] = requestAnimationFrame(() => {
    fadeRaf[key] = 0
    refreshFadeNow(key)
  })
}
function refreshAllFades() {
  ;(Object.keys(trackEls) as TrackKey[]).forEach(refreshFade)
}
function scrollTrack(key: TrackKey, dir: 1 | -1) {
  const el = trackEls[key]()
  if (!el) return
  el.scrollBy({ left: dir * el.clientWidth * 0.85, behavior: 'smooth' })
}

function progressOf(it: ChaseCalendarItem): number {
  const pos = it.UserData?.PlaybackPositionTicks ?? 0
  const total = it.RunTimeTicks ?? 0
  if (!pos || !total) return 0
  return Math.min(99, Math.max(1, Math.round((pos / total) * 100)))
}
function isFollowing(item: ChaseCalendarItem): boolean {
  if (item.UserData?.IsFavorite) return true
  if (item.Type === 'Series') return favSeriesIds.has(item.Id) || resumeSeriesIds.has(item.Id)
  if (item.Type === 'Episode' && item.SeriesId) {
    return favSeriesIds.has(item.SeriesId) || resumeSeriesIds.has(item.SeriesId)
  }
  return false
}
/** 播出状态文案（日历页通用，2026-12-12 批 A 收敛两态）：
    已播出→已上线；未播出（未来日或占位行）→预计播出。
    原「待上线」第三态取消，映射：coming/announced 统一预计播出。 */
function airStatus(item: ChaseCalendarItem, calDay: string): 'online' | 'coming' {
  if (item.IsAnnounced) return 'coming'
  return calDay > todayStr ? 'coming' : 'online'
}
function airStatusText(item: ChaseCalendarItem, calDay: string): string {
  return airStatus(item, calDay) === 'coming' ? '预计播出' : '已上线'
}
function epTag(item: ChaseCalendarItem): string {
  return item.Type === 'Episode' && item.IndexNumber != null ? `E${item.IndexNumber}` : ''
}

/**
 * 同日同剧多集合并为一张卡（2026-12-12 用户真机截图：同剧 E21/E22 两张
 * 一模一样海报卡并排）。友站日历研究笔记未记录此口径，按合并口径推定：
 * 代表条目取最大集，集号标范围「E21–E22」；非连续集标「E21、E23」。
 * 只合并同剧同季的 Episode；电影/剧本体/无 SeriesId 的不合并。
 */
interface MergedDayItem {
  item: ChaseCalendarItem
  epLabel: string
}
function mergeDayItems(items: ChaseCalendarItem[]): MergedDayItem[] {
  const groups = new Map<string, ChaseCalendarItem[]>()
  const order: string[] = []
  for (const it of items) {
    const key =
      it.Type === 'Episode' && it.SeriesId
        ? `ep:${it.SeriesId}:${it.ParentIndexNumber ?? ''}`
        : `one:${it.Id}`
    if (!groups.has(key)) {
      groups.set(key, [])
      order.push(key)
    }
    groups.get(key)!.push(it)
  }
  return order.map((key) => {
    const eps = [...groups.get(key)!].sort(
      (a, b) => (a.IndexNumber ?? 0) - (b.IndexNumber ?? 0),
    )
    const rep = eps[eps.length - 1]
    const nums = eps
      .map((e) => e.IndexNumber)
      .filter((n): n is number => n != null)
    let epLabel = epTag(rep)
    if (nums.length > 1) {
      const contiguous = nums.every((n, i) => i === 0 || n === nums[i - 1] + 1)
      epLabel = contiguous
        ? `E${nums[0]}–E${nums[nums.length - 1]}`
        : nums.map((n) => `E${n}`).join('、')
    }
    return { item: rep, epLabel }
  })
}

async function loadWeek() {
  try {
    const res = await chaseCalendarApi.get({
      start: weekDates[0],
      end: weekDates[weekDates.length - 1],
    })
    const map: Record<string, ChaseCalendarDay> = {}
    for (const d of res.days || []) map[d.date] = d
    weekDays.value = map
  } catch (e) {
    weekError.value = e instanceof Error ? e.message : '加载失败'
  } finally {
    weekLoaded.value = true
    void nextTick(refreshAllFades)
  }
}
async function loadNewSeason() {
  const q = Math.floor(now.getMonth() / 3)
  const qs = new Date(now.getFullYear(), q * 3, 1)
  const qe = new Date(now.getFullYear(), q * 3 + 3, 0)
  try {
    const res = await chaseCalendarApi.get({ start: fmtDate(qs), end: fmtDate(qe), item_type: 'series' })
    const items: DatedItem[] = []
    for (const d of res.days || []) {
      for (const it of d.items || []) items.push({ item: it, calDay: d.date })
    }
    items.sort((a, b) =>
      a.calDay !== b.calDay
        ? a.calDay < b.calDay
          ? 1
          : -1
        : a.item.Name.localeCompare(b.item.Name, 'zh'),
    )
    newSeason.value = items
  } catch {
    newSeason.value = []
  } finally {
    newSeasonLoaded.value = true
    void nextTick(refreshAllFades)
  }
}
async function loadFollows() {
  try {
    const favs = await embyApi.getFavorites()
    for (const f of favs) if (f.Type === 'Series') favSeriesIds.add(f.Id)
  } catch {
    /* 收藏拉不到时“我在追”只剩续看口径，不挡页面 */
  }
  try {
    const res = await embyApi.getResume(50)
    for (const it of res) {
      if (it.Type === 'Episode' && it.SeriesId) resumeSeriesIds.add(it.SeriesId)
      else if (it.Type === 'Series') resumeSeriesIds.add(it.Id)
    }
  } catch {
    /* 同上 */
  } finally {
    followsLoaded.value = true
  }
}

interface FollowCard {
  seriesId: string
  seriesName: string
  episode: ChaseCalendarItem
  calDay: string
  badge: string
  badgeKind: 'today' | 'future' | 'past'
  playable: boolean
  media: string
  /** 元信息段：[更新到 E10 | MM-DD 周X, 状态词]，段间以“·”分隔 */
  meta: { text: string; strong: boolean }[]
}
const followingCards = computed<FollowCard[]>(() => {
  const ids = new Set<string>([...favSeriesIds, ...resumeSeriesIds])
  const cards: FollowCard[] = []
  for (const id of ids) {
    const eps: DatedItem[] = []
    for (const d of weekDates) {
      const day = weekDays.value[d]
      if (!day) continue
      for (const it of day.items || []) {
        if (it.Type === 'Episode' && it.SeriesId === id) eps.push({ item: it, calDay: d })
      }
    }
    if (!eps.length) continue
    eps.sort((a, b) =>
      a.calDay !== b.calDay
        ? a.calDay < b.calDay
          ? -1
          : 1
        : (a.item.IndexNumber ?? 0) - (b.item.IndexNumber ?? 0),
    )
    const latest = eps[eps.length - 1]
    const ep = latest.item
    const tag = epTag(ep)
    let badge = ''
    let badgeKind: 'today' | 'future' | 'past' = 'past'
    if (latest.calDay === todayStr) {
      badge = tag ? `${tag} · 已上线` : '已上线'
      badgeKind = 'today'
    } else if (latest.calDay > todayStr) {
      badgeKind = 'future'
      badge = latest.calDay === tomorrowStr ? '预计明天播出' : tag ? `${tag} 预计播出` : '预计播出'
    } else {
      badge = tag ? `${tag} · 已上线` : '已上线'
      badgeKind = 'past'
    }
    const pct = progressOf(ep)
    const unplayed = eps.filter((e) => !e.item.UserData?.Played).length
    const meta: { text: string; strong: boolean }[] = []
    if (latest.calDay > todayStr) {
      meta.push({ text: mdWeekday(latest.calDay), strong: false })
    } else {
      if (tag) meta.push({ text: `更新到 ${tag}`, strong: false })
      if (ep.UserData?.Played) meta.push({ text: '已追平', strong: false })
      else if (pct > 0) meta.push({ text: `${tag} 看到 ${pct}%`, strong: false })
      else if (unplayed > 0) meta.push({ text: `还差 ${unplayed} 集`, strong: true })
      else meta.push({ text: '已收藏', strong: false })
    }
    cards.push({
      seriesId: id,
      seriesName: ep.SeriesName || ep.Name || '',
      episode: ep,
      calDay: latest.calDay,
      badge,
      badgeKind,
      playable: latest.calDay <= todayStr,
      media: posterUrl(ep, 480) || backdropUrl(ep, 480),
      meta,
    })
  }
  cards.sort((a, b) =>
    a.calDay !== b.calDay
      ? a.calDay < b.calDay
        ? 1
        : -1
      : a.seriesName.localeCompare(b.seriesName, 'zh'),
  )
  return cards
})

interface TodayCard {
  item: ChaseCalendarItem
  calDay: string
  epLabel: string
}
const todayItems = computed<TodayCard[]>(() => {
  const day = weekDays.value[todayStr]
  if (!day) return []
  return mergeDayItems(day.items || []).map((m) => ({
    item: m.item,
    calDay: todayStr,
    epLabel: m.epLabel,
  }))
})

interface WeekRow {
  item: ChaseCalendarItem
  calDay: string
  following: boolean
  /** 同日同剧多集合并后的集号标（E21–E22）；单集为 E21 */
  epLabel: string
  /** 当日有新集/新片即标新（2026-12-12 批 A：不再只标首播；未来日不标） */
  isNew: boolean
  label: string
  labelKind: 'online' | 'coming'
}
function weekRows(date: string): WeekRow[] {
  const day = weekDays.value[date]
  if (!day) return []
  const rows: WeekRow[] = mergeDayItems(day.items || []).map(({ item, epLabel }) => {
    const following = isFollowing(item)
    const isNew = date <= todayStr
    const kind = airStatus(item, date)
    const label = kind === 'coming' ? '预计播出' : '已上线'
    return { item, calDay: date, following, epLabel, isNew, label, labelKind: kind }
  })
  rows.sort((a, b) => {
    if (a.following !== b.following) return a.following ? -1 : 1
    const at = a.item.PremiereDate ? new Date(a.item.PremiereDate).getTime() : 0
    const bt = b.item.PremiereDate ? new Date(b.item.PremiereDate).getTime() : 0
    if (at !== bt) return at - bt
    return a.item.Name.localeCompare(b.item.Name, 'zh')
  })
  return rows
}
/** 单日初始显示＝“在追”条数＋6（友站 ce=6；页签面板与 7 列网格共用） */
function limitRows(rows: WeekRow[]): WeekRow[] {
  const followed = rows.filter((r) => r.following)
  const others = rows.filter((r) => !r.following)
  return [...followed, ...others.slice(0, 6)]
}
const selectedRows = computed(() => weekRows(selectedDate.value))
const visibleRows = computed(() => {
  const rows = selectedRows.value
  return expandedDays.has(selectedDate.value) ? rows : limitRows(rows)
})
const hiddenCount = computed(() => selectedRows.value.length - visibleRows.value.length)

/** 7 列网格的列数据（≥1024px）：每列＝一天的全部行＋初始可见行＋隐藏数 */
interface WeekColumn {
  date: string
  rows: WeekRow[]
  visible: WeekRow[]
  hidden: number
}
const weekColumns = computed<WeekColumn[]>(() =>
  weekDates.map((date) => {
    const rows = weekRows(date)
    const visible = expandedDays.has(date) ? rows : limitRows(rows)
    return { date, rows, visible, hidden: rows.length - visible.length }
  }),
)

function movieMeta(item: ChaseCalendarItem): { text: string; rating: number | null } {
  const parts: string[] = []
  if (item.ProductionYear) parts.push(String(item.ProductionYear))
  const genre = item.Genres?.[0]
  if (genre) parts.push(genre)
  // 时长不拼进左段：窄卡会被截成「年份·类型·…·评分」（同片库 2026-12-13 事故）
  return { text: parts.join('·'), rating: item.CommunityRating ?? null }
}
function itemImage(item: EmbyItem, width: number): string {
  return posterUrl(item, width) || backdropUrl(item, width)
}
function detailTo(item: ChaseCalendarItem): string {
  return `/media/${item.Id}`
}
function playLabel(card: FollowCard): string {
  const tag = epTag(card.episode)
  if (!tag) return '播放'
  return progressOf(card.episode) > 0 ? `续 ${tag}` : tag
}

function patchFavState(id: string, isFav: boolean) {
  const patch = (it: ChaseCalendarItem) => {
    if (it.Id === id && it.UserData) it.UserData = { ...it.UserData, IsFavorite: isFav }
  }
  for (const d of Object.values(weekDays.value)) for (const it of d.items || []) patch(it)
  for (const d of newSeason.value) patch(d.item)
}
async function toggleFav(item: ChaseCalendarItem) {
  if (favBusy.value) return
  const next = !item.UserData?.IsFavorite
  favBusy.value = true
  try {
    const ud = await embyApi.setFavorite(item.Id, next)
    patchFavState(item.Id, ud.IsFavorite)
    if (item.Type === 'Series') {
      if (ud.IsFavorite) favSeriesIds.add(item.Id)
      else favSeriesIds.delete(item.Id)
    }
  } catch {
    /* 收藏切换失败不打断浏览；状态保持原样 */
  } finally {
    favBusy.value = false
  }
}

function retryWeek() {
  weekError.value = ''
  weekLoaded.value = false
  void loadWeek()
}

function pickDay(date: string) {
  if (selectedDate.value === date) return
  selectedDate.value = date
  void router.replace({ query: { ...route.query, d: date } })
}
function onTabsKeydown(e: KeyboardEvent) {
  const idx = weekDates.indexOf(selectedDate.value)
  if (e.key === 'ArrowLeft' && idx > 0) pickDay(weekDates[idx - 1])
  else if (e.key === 'ArrowRight' && idx < weekDates.length - 1) pickDay(weekDates[idx + 1])
  else if (e.key === 'Home') pickDay(weekDates[0])
  else if (e.key === 'End') pickDay(weekDates[weekDates.length - 1])
  else return
  e.preventDefault()
}
function onWindowScroll() {
  showTop.value = window.scrollY > 600
}
function scrollToTop() {
  window.scrollTo({ top: 0, behavior: 'smooth' })
}
function onImgError(id: string) {
  brokenImgs.add(id)
}

/* ---------- VITE_FIXTURE=1 夹具（390px 自验用，与旧版同口径） ---------- */
function fixtureItem(partial: Partial<ChaseCalendarItem> & { Id: string; Name: string }): ChaseCalendarItem {
  return {
    Type: 'Episode',
    IsFolder: false,
    UserData: { IsFavorite: false, Played: false, PlaybackPositionTicks: 0, PlayCount: 0 },
    ...partial,
  } as ChaseCalendarItem
}
function loadFixture() {
  const s1 = 'fx-s1'
  const s2 = 'fx-s2'
  const d = (offset: number) => fmtDate(addDays(now, offset))
  const ep = (
    id: string,
    seriesId: string,
    seriesName: string,
    season: number,
    num: number,
    name: string,
    played: boolean,
    pct: number,
    fav: boolean,
  ): ChaseCalendarItem =>
    fixtureItem({
      Id: id,
      Name: name,
      Type: 'Episode',
      SeriesId: seriesId,
      SeriesName: seriesName,
      ParentIndexNumber: season,
      IndexNumber: num,
      ProductionYear: 2026,
      Genres: ['剧情'],
      CommunityRating: 9.0,
      RunTimeTicks: 42 * 60 * 10000000,
      UserData: {
        IsFavorite: fav,
        Played: played,
        PlaybackPositionTicks: pct > 0 ? Math.round(42 * 60 * 10000000 * pct) : 0,
        PlayCount: played ? 1 : 0,
      },
    })
  const days: Record<string, ChaseCalendarDay> = {}
  const mk = (date: string, items: ChaseCalendarItem[]): ChaseCalendarDay => ({
    date,
    count: items.length,
    items,
  })
  days[d(-1)] = mk(d(-1), [
    ep('fx-e9', s1, '追光者', 1, 9, '第 9 集', true, 0, false),
    fixtureItem({ Id: 'fx-m1', Name: '夹具电影甲', Type: 'Movie', ProductionYear: 2025, Genres: ['剧情'], CommunityRating: 8.2, RunTimeTicks: 102 * 60 * 10000000 }),
  ])
  days[d(0)] = mk(d(0), [
    ep('fx-e10', s1, '追光者', 1, 10, '第 10 集', false, 0, false),
    ep('fx-e10b', s1, '追光者', 1, 11, '第 11 集', false, 0, false),
    ep('fx-e5', s2, '长安长安', 1, 5, '第 5 集', false, 50, false),
    fixtureItem({ Id: 'fx-s3', Name: '新剧甲', Type: 'Series', ProductionYear: 2026, Genres: ['剧情'], CommunityRating: 9.0 }),
    fixtureItem({ Id: 'fx-m2', Name: '夹具电影乙', Type: 'Movie', ProductionYear: 2026, Genres: ['动画'], CommunityRating: 8.8, RunTimeTicks: 96 * 60 * 10000000, UserData: { IsFavorite: true, Played: false, PlaybackPositionTicks: 0, PlayCount: 0 } }),
  ])
  days[d(1)] = mk(d(1), [
    ep('fx-e11', s1, '追光者', 1, 11, '第 11 集', false, 0, false),
    fixtureItem({ Id: 'fx-m3', Name: '夹具电影丙', Type: 'Movie', ProductionYear: 2026, Genres: ['动画'], CommunityRating: 7.6, RunTimeTicks: 88 * 60 * 10000000, IsAnnounced: true }),
  ])
  days[d(2)] = mk(d(2), [
    fixtureItem({ Id: 'fx-m5', Name: '夹具电影戊', Type: 'Movie', ProductionYear: 2026, Genres: ['剧情'], CommunityRating: 8.1, RunTimeTicks: 104 * 60 * 10000000 }),
  ])
  days[d(3)] = mk(d(3), [])
  days[d(4)] = mk(d(4), [
    fixtureItem({ Id: 'fx-m4', Name: '夹具电影丁', Type: 'Movie', ProductionYear: 2026, Genres: ['剧情'], CommunityRating: 8.0, RunTimeTicks: 110 * 60 * 10000000 }),
  ])
  days[d(5)] = mk(d(5), [ep('fx-e12', s1, '追光者', 1, 12, '第 12 集', false, 0, false)])
  weekDays.value = days
  weekLoaded.value = true
  newSeason.value = [
    { item: fixtureItem({ Id: 'fx-s3', Name: '新剧甲', Type: 'Series', ProductionYear: 2026, Genres: ['剧情'], CommunityRating: 9.0 }), calDay: d(0) },
    { item: fixtureItem({ Id: 'fx-s4', Name: '新剧乙', Type: 'Series', ProductionYear: 2026, Genres: ['动画'], CommunityRating: 8.4 }), calDay: d(-10) },
    { item: fixtureItem({ Id: 'fx-s5', Name: '新剧丙', Type: 'Series', ProductionYear: 2026, Genres: ['剧情'], CommunityRating: 7.9 }), calDay: d(20) },
  ]
  newSeasonLoaded.value = true
  favSeriesIds.add(s1)
  favSeriesIds.add(s2)
  resumeSeriesIds.add(s2)
  followsLoaded.value = true
}

onMounted(() => {
  const qd = route.query.d
  const dStr = typeof qd === 'string' ? qd : ''
  if (dStr && weekDates.includes(dStr)) selectedDate.value = dStr
  window.addEventListener('scroll', onWindowScroll, { passive: true })
  window.addEventListener('resize', refreshAllFades)
  onWindowScroll()
  if (import.meta.env.VITE_FIXTURE === '1') {
    loadFixture()
    void nextTick(refreshAllFades)
    return
  }
  void loadWeek()
  void loadNewSeason()
  void loadFollows()
})
onUnmounted(() => {
  window.removeEventListener('scroll', onWindowScroll)
  window.removeEventListener('resize', refreshAllFades)
  ;(Object.values(fadeRaf) as number[]).forEach((id) => id && cancelAnimationFrame(id))
})
</script>

<template>
  <StreamShell>
    <div class="cal-wrap">
      <header class="cal-head">
        <div>
          <h1 class="cal-h1">追剧日历</h1>
          <p class="cal-sub">{{ mdWeekday(todayStr) }}</p>
        </div>
        <RouterLink class="cal-all" to="/library/series?sort=updated">
          <LayoutGrid :size="16" aria-hidden="true" />全部追新
        </RouterLink>
      </header>

      <template v-if="weekLoaded && !weekError">
        <!-- 我在追 -->
        <section v-if="followsLoaded" class="cal-sec cal-sec--first" aria-label="我在追">
          <div class="cal-sec-head">
            <h2 class="cal-h2">我在追</h2>
            <span class="cal-count">{{ followingCards.length }} 部</span>
          </div>
          <p v-if="!followingCards.length" class="cal-empty">
            本周没有你在追的更新。收藏或开始观看连载中的作品后，它们的更新会排在这里。
          </p>
          <div v-else class="cal-trackwrap cal-trackwrap--follow">
            <div ref="followTrack" class="cal-hscroll cal-hscroll--snap" @scroll="refreshFade('follow')">
              <article v-for="card in followingCards" :key="card.seriesId" class="cal-fcard">
                <div class="cal-fcard__media">
                  <img
                    v-if="card.media && !brokenImgs.has(card.episode.Id)"
                    :src="card.media"
                    alt=""
                    loading="lazy" decoding="async"
                    @error="onImgError(card.episode.Id)"
                  />
                  <span v-else class="cal-fcard__ph">
                    <Clapperboard :size="30" :stroke-width="1.5" aria-hidden="true" />
                  </span>
                  <span class="cal-fcard__grad" aria-hidden="true"></span>
                  <span class="cal-fcard__badge" :class="`cal-fcard__badge--${card.badgeKind}`">
                    {{ card.badge }}
                  </span>
                  <span
                    class="cal-fcard__title"
                    :class="{ 'cal-fcard__title--with-play': card.playable }"
                  >
                    {{ card.seriesName }}
                  </span>
                  <RouterLink
                    v-if="card.playable"
                    class="cal-fcard__play"
                    :to="detailTo(card.episode)"
                  >
                    <Play :size="14" aria-hidden="true" />{{ playLabel(card) }}
                  </RouterLink>
                </div>
                <p class="cal-fcard__meta">
                  <template v-for="(seg, i) in card.meta" :key="i">
                    <span v-if="i > 0" class="cal-sep" aria-hidden="true">·</span>
                    <b v-if="seg.strong">{{ seg.text }}</b>
                    <span v-else>{{ seg.text }}</span>
                  </template>
                </p>
              </article>
              <span class="cal-endpad" aria-hidden="true"></span>
            </div>
            <span
              class="cal-fade cal-fade--l"
              :class="{ 'cal-fade--on': trackFade.follow.left }"
              aria-hidden="true"
            ></span>
            <span
              class="cal-fade cal-fade--r"
              :class="{ 'cal-fade--on': trackFade.follow.right }"
              aria-hidden="true"
            ></span>
            <button type="button" class="cal-arrow cal-arrow--l" aria-label="上一组" @click="scrollTrack('follow', -1)">
              <ChevronLeft :size="20" :stroke-width="1.75" aria-hidden="true" />
            </button>
            <button type="button" class="cal-arrow cal-arrow--r" aria-label="下一组" @click="scrollTrack('follow', 1)">
              <ChevronRight :size="20" :stroke-width="1.75" aria-hidden="true" />
            </button>
          </div>
        </section>

        <!-- 今天更新 -->
        <section class="cal-sec" aria-label="今天更新">
          <div class="cal-sec-head">
            <h2 class="cal-h2">今天更新</h2>
            <span class="cal-count">{{ todayItems.length }} 部</span>
          </div>
          <p v-if="!todayItems.length" class="cal-empty">今天没有播出日程。</p>
          <div v-else class="cal-trackwrap">
            <div ref="todayTrack" class="cal-hscroll" @scroll="refreshFade('today')">
              <div v-for="d in todayItems" :key="d.item.Id" class="cal-mcard">
                <div class="cal-mcard__posterwrap">
                  <RouterLink class="cal-mcard__posterlink" :to="detailTo(d.item)">
                    <img
                      v-if="itemImage(d.item, 300) && !brokenImgs.has(d.item.Id)"
                      :src="itemImage(d.item, 300)"
                      alt=""
                      loading="lazy" decoding="async"
                      @error="onImgError(d.item.Id)"
                    />
                    <span v-else class="cal-mcard__ph">
                      <Clapperboard :size="30" :stroke-width="1.5" aria-hidden="true" />
                    </span>
                  </RouterLink>
                  <span
                    v-if="d.item.UserData?.IsFavorite || d.item.UserData?.Played"
                    class="cal-mcard__corner"
                  >
                    <button
                      v-if="d.item.UserData?.IsFavorite"
                      type="button"
                      class="cal-mcard__chip"
                      aria-label="取消收藏"
                      @click.stop="toggleFav(d.item)"
                    >
                      <Star :size="14" fill="currentColor" aria-hidden="true" />
                    </button>
                    <span v-if="d.item.UserData?.Played" class="cal-mcard__chip cal-mcard__chip--ind">
                      <Check :size="14" aria-hidden="true" />
                    </span>
                  </span>
                </div>
                <RouterLink class="cal-mcard__textlink" :to="detailTo(d.item)">
                  <span class="cal-mcard__title">{{ d.item.SeriesName || d.item.Name }}</span>
                  <span class="cal-mcard__meta">
                    <span class="cal-mcard__metatext">{{ movieMeta(d.item).text }}</span>
                    <b v-if="movieMeta(d.item).rating" class="cal-mcard__rating">
                      {{ movieMeta(d.item).text ? '·' : '' }}{{ movieMeta(d.item).rating!.toFixed(1) }}
                    </b>
                  </span>
                  <span class="cal-mcard__label">
                    <span v-if="isFollowing(d.item)" class="cal-chip">在追</span>
                    <span v-if="d.epLabel" class="cal-mcard__ep">{{ d.epLabel }}</span>
                    <span :class="airStatus(d.item, d.calDay) === 'online' ? 'cal-mcard__status--online' : 'cal-mcard__status--muted'">
                      {{ airStatusText(d.item, d.calDay) }}
                    </span>
                  </span>
                </RouterLink>
              </div>
              <span class="cal-endpad" aria-hidden="true"></span>
            </div>
            <span
              class="cal-fade cal-fade--l"
              :class="{ 'cal-fade--on': trackFade.today.left }"
              aria-hidden="true"
            ></span>
            <span
              class="cal-fade cal-fade--r"
              :class="{ 'cal-fade--on': trackFade.today.right }"
              aria-hidden="true"
            ></span>
            <button type="button" class="cal-arrow cal-arrow--l" aria-label="上一组" @click="scrollTrack('today', -1)">
              <ChevronLeft :size="20" :stroke-width="1.75" aria-hidden="true" />
            </button>
            <button type="button" class="cal-arrow cal-arrow--r" aria-label="下一组" @click="scrollTrack('today', 1)">
              <ChevronRight :size="20" :stroke-width="1.75" aria-hidden="true" />
            </button>
          </div>
        </section>

        <!-- 本季新剧 -->
        <section v-if="newSeasonLoaded" class="cal-sec" aria-label="本季新剧">
          <div class="cal-sec-head">
            <h2 class="cal-h2">本季新剧</h2>
            <span class="cal-count">{{ newSeason.length }} 部</span>
          </div>
          <p v-if="!newSeason.length" class="cal-empty">本季暂无新剧开播。</p>
          <div v-else class="cal-trackwrap">
            <div ref="seasonTrack" class="cal-hscroll" @scroll="refreshFade('season')">
              <div v-for="d in newSeason" :key="d.item.Id" class="cal-mcard">
                <div class="cal-mcard__posterwrap">
                  <RouterLink class="cal-mcard__posterlink" :to="detailTo(d.item)">
                    <img
                      v-if="itemImage(d.item, 300) && !brokenImgs.has(d.item.Id)"
                      :src="itemImage(d.item, 300)"
                      alt=""
                      loading="lazy" decoding="async"
                      @error="onImgError(d.item.Id)"
                    />
                    <span v-else class="cal-mcard__ph">
                      <Clapperboard :size="30" :stroke-width="1.5" aria-hidden="true" />
                    </span>
                  </RouterLink>
                  <span
                    v-if="d.item.UserData?.IsFavorite || d.item.UserData?.Played"
                    class="cal-mcard__corner"
                  >
                    <button
                      v-if="d.item.UserData?.IsFavorite"
                      type="button"
                      class="cal-mcard__chip"
                      aria-label="取消收藏"
                      @click.stop="toggleFav(d.item)"
                    >
                      <Star :size="14" fill="currentColor" aria-hidden="true" />
                    </button>
                    <span v-if="d.item.UserData?.Played" class="cal-mcard__chip cal-mcard__chip--ind">
                      <Check :size="14" aria-hidden="true" />
                    </span>
                  </span>
                </div>
                <RouterLink class="cal-mcard__textlink" :to="detailTo(d.item)">
                  <span class="cal-mcard__title">{{ d.item.Name }}</span>
                  <span class="cal-mcard__meta">
                    <span class="cal-mcard__metatext">{{ movieMeta(d.item).text }}</span>
                    <b v-if="movieMeta(d.item).rating" class="cal-mcard__rating">
                      {{ movieMeta(d.item).text ? '·' : '' }}{{ movieMeta(d.item).rating!.toFixed(1) }}
                    </b>
                  </span>
                  <span class="cal-mcard__label">
                    <span class="cal-chip">新剧</span>
                    <span class="cal-mcard__status--muted">
                      {{ d.calDay > todayStr ? `${mdLabel(d.calDay)} 即将开播` : `${mdLabel(d.calDay)} 开播` }}
                    </span>
                  </span>
                </RouterLink>
              </div>
              <span class="cal-endpad" aria-hidden="true"></span>
            </div>
            <span
              class="cal-fade cal-fade--l"
              :class="{ 'cal-fade--on': trackFade.season.left }"
              aria-hidden="true"
            ></span>
            <span
              class="cal-fade cal-fade--r"
              :class="{ 'cal-fade--on': trackFade.season.right }"
              aria-hidden="true"
            ></span>
            <button type="button" class="cal-arrow cal-arrow--l" aria-label="上一组" @click="scrollTrack('season', -1)">
              <ChevronLeft :size="20" :stroke-width="1.75" aria-hidden="true" />
            </button>
            <button type="button" class="cal-arrow cal-arrow--r" aria-label="下一组" @click="scrollTrack('season', 1)">
              <ChevronRight :size="20" :stroke-width="1.75" aria-hidden="true" />
            </button>
          </div>
        </section>

        <!-- 一周影历 -->
        <section class="cal-sec cal-week" aria-label="一周影历">
          <div class="cal-sec-head cal-week__head">
            <h2 class="cal-h2">一周影历</h2>
          </div>
          <div class="cal-tabs" role="tablist" aria-label="选择日期" @keydown="onTabsKeydown">
            <button
              v-for="date in weekDates"
              :key="date"
              type="button"
              role="tab"
              class="cal-tab"
              :class="{
                'cal-tab--on': selectedDate === date,
                'cal-tab--past': date < todayStr && selectedDate !== date,
              }"
              :aria-selected="selectedDate === date"
              @click="pickDay(date)"
            >
              <span class="cal-tab__wd">
                {{
                  date === todayStr
                    ? '今天'
                    : date === tomorrowStr
                      ? '明天'
                      : date === weekDates[0]
                        ? '昨天'
                        : weekdayLabel(date)
                }}
              </span>
              <span class="cal-tab__dt">{{ mdLabel(date) }}</span>
            </button>
          </div>
          <div class="cal-panel">
            <template v-if="selectedRows.length">
              <div
                v-for="row in visibleRows"
                :key="row.item.Id"
                class="cal-weekrow"
                :class="{ 'cal-weekrow--follow': row.following }"
                role="link"
                tabindex="0"
                @click="router.push(detailTo(row.item))"
                @keydown.enter="router.push(detailTo(row.item))"
              >
                <span class="cal-weekrow__thumb">
                  <img
                    v-if="itemImage(row.item, 72) && !brokenImgs.has(row.item.Id)"
                    :src="itemImage(row.item, 72)"
                    alt=""
                    loading="lazy" decoding="async"
                    @error="onImgError(row.item.Id)"
                  />
                  <Clapperboard v-else :size="16" :stroke-width="1.5" class="cal-weekrow__ph" aria-hidden="true" />
                  <span v-if="row.following" class="cal-weekrow__follow">追</span>
                </span>
                <span class="cal-weekrow__body">
                  <span class="cal-weekrow__title">{{ row.item.SeriesName || row.item.Name }}</span>
                  <span class="cal-weekrow__label">
                    <span v-if="row.isNew" class="cal-weekrow__new">新</span>
                    <span
                      v-if="row.epLabel"
                      class="cal-weekrow__ep"
                    >
                      {{ row.epLabel }}
                    </span>
                    <span
                      v-if="row.labelKind === 'online'"
                      class="cal-weekrow__dot cal-weekrow__dot--solid"
                      aria-hidden="true"
                    ></span>
                    <span
                      v-else-if="row.labelKind === 'coming'"
                      class="cal-weekrow__dot cal-weekrow__dot--hollow"
                      aria-hidden="true"
                    ></span>
                    <span :class="row.labelKind === 'online' ? 'cal-weekrow__online' : ''">{{ row.label }}</span>
                  </span>
                </span>
                <button
                  type="button"
                  class="cal-weekfav"
                  :class="{ 'cal-weekfav--on': row.item.UserData?.IsFavorite }"
                  :aria-label="row.item.UserData?.IsFavorite ? '取消收藏' : '收藏'"
                  :aria-pressed="!!row.item.UserData?.IsFavorite"
                  @click.stop="toggleFav(row.item)"
                >
                  <Star
                    :size="16"
                    :fill="row.item.UserData?.IsFavorite ? 'currentColor' : 'none'"
                    aria-hidden="true"
                  />
                </button>
              </div>
              <button
                v-if="hiddenCount > 0 || expandedDays.has(selectedDate)"
                type="button"
                class="cal-more"
                @click="
                  expandedDays.has(selectedDate)
                    ? expandedDays.delete(selectedDate)
                    : expandedDays.add(selectedDate)
                "
              >
                {{ expandedDays.has(selectedDate) ? '收起' : `还有 ${hiddenCount} 部` }}
              </button>
            </template>
            <p v-else class="cal-dayempty">这天没有播出日程</p>
          </div>
          <!-- 7 列网格（仅 ≥1024px；<1024px 用上面页签＋单日面板） -->
          <div class="cal-weekgrid">
            <div
              v-for="col in weekColumns"
              :key="col.date"
              class="cal-weekcol"
              :class="{
                'cal-weekcol--today': col.date === todayStr,
                'cal-weekcol--past': col.date < todayStr,
              }"
            >
              <div class="cal-weekcol__head">
                <span class="cal-weekcol__wd">{{ weekdayLabel(col.date) }}</span>
                <span class="cal-weekcol__dt">{{ mdLabel(col.date) }}</span>
                <span class="cal-weekcol__ct">{{ col.rows.length }} 部</span>
              </div>
              <div class="cal-weekcol__body">
                <template v-if="col.rows.length">
                  <div
                    v-for="row in col.visible"
                    :key="row.item.Id"
                    class="cal-weekrow"
                    :class="{ 'cal-weekrow--follow': row.following }"
                    role="link"
                    tabindex="0"
                    @click="router.push(detailTo(row.item))"
                    @keydown.enter="router.push(detailTo(row.item))"
                  >
                    <span class="cal-weekrow__thumb">
                      <img
                        v-if="itemImage(row.item, 72) && !brokenImgs.has(row.item.Id)"
                        :src="itemImage(row.item, 72)"
                        alt=""
                        loading="lazy" decoding="async"
                        @error="onImgError(row.item.Id)"
                      />
                      <Clapperboard v-else :size="16" :stroke-width="1.5" class="cal-weekrow__ph" aria-hidden="true" />
                      <span v-if="row.following" class="cal-weekrow__follow">追</span>
                    </span>
                    <span class="cal-weekrow__body">
                      <span class="cal-weekrow__title">{{ row.item.SeriesName || row.item.Name }}</span>
                      <span class="cal-weekrow__label">
                        <span v-if="row.isNew" class="cal-weekrow__new">新</span>
                        <span
                          v-if="row.epLabel"
                          class="cal-weekrow__ep"
                        >
                          {{ row.epLabel }}
                        </span>
                        <span
                          v-if="row.labelKind === 'online'"
                          class="cal-weekrow__dot cal-weekrow__dot--solid"
                          aria-hidden="true"
                        ></span>
                        <span
                          v-else-if="row.labelKind === 'coming'"
                          class="cal-weekrow__dot cal-weekrow__dot--hollow"
                          aria-hidden="true"
                        ></span>
                        <span :class="row.labelKind === 'online' ? 'cal-weekrow__online' : ''">{{ row.label }}</span>
                      </span>
                    </span>
                    <button
                      type="button"
                      class="cal-weekfav"
                      :class="{ 'cal-weekfav--on': row.item.UserData?.IsFavorite }"
                      :aria-label="row.item.UserData?.IsFavorite ? '取消收藏' : '收藏'"
                      :aria-pressed="!!row.item.UserData?.IsFavorite"
                      @click.stop="toggleFav(row.item)"
                    >
                      <Star
                        :size="16"
                        :fill="row.item.UserData?.IsFavorite ? 'currentColor' : 'none'"
                        aria-hidden="true"
                      />
                    </button>
                  </div>
                  <button
                    v-if="col.hidden > 0 || expandedDays.has(col.date)"
                    type="button"
                    class="cal-more"
                    @click="
                      expandedDays.has(col.date)
                        ? expandedDays.delete(col.date)
                        : expandedDays.add(col.date)
                    "
                  >
                    {{ expandedDays.has(col.date) ? '收起' : `还有 ${col.hidden} 部` }}
                  </button>
                </template>
                <p v-else class="cal-dayempty">这天没有播出日程</p>
              </div>
            </div>
          </div>
        </section>
      </template>

      <div v-if="weekLoaded && weekError" class="cal-error">
        日历没加载出来：{{ weekError }}<br />
        <button type="button" class="cal-retry" @click="retryWeek()">重试</button>
      </div>

      <button
        type="button"
        class="cal-top"
        :class="{ 'cal-top--show': showTop }"
        aria-label="回到顶部"
        @click="scrollToTop"
      >
        <ArrowUp :size="20" :stroke-width="2" aria-hidden="true" />
      </button>
    </div>
  </StreamShell>
</template>

<style scoped>
/* --cal-* 令牌定义见 styles/ax-tokens.css（令牌契约只认样式表定义，不认组件内定义）。 */
.cal-wrap {
  max-width: 1800px;
  margin: 0 auto;
  /* 友站 main pt＝72＋16＝88px；本站顶栏 56px，故内容上 padding 取 32px */
  padding: 32px var(--cal-px) 128px;
}

.cal-head {
  margin: 0;
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: 16px;
}
.cal-all {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 36px;
  padding: 0 14px;
  border-radius: 9999px;
  border: 1px solid var(--cal-wash22);
  background: var(--cal-wash8);
  color: var(--cal-strong);
  font-size: 14px;
  font-weight: 600;
  text-decoration: none;
}
.cal-h1 {
  margin: 0;
  font-family: var(--ax-font-display);
  font-size: 34px;
  font-weight: 800;
  color: var(--cal-strong);
}
.cal-sub {
  margin: 4px 0 0;
  font-size: 14px;
  color: var(--cal-tertiary);
}

.cal-sec {
  margin-top: 48px;
}
.cal-sec--first {
  margin-top: 32px;
}
.cal-sec-head {
  display: flex;
  align-items: baseline;
  gap: 12px;
  margin-bottom: 20px;
}
.cal-h2 {
  margin: 0;
  font-family: var(--ax-font-display);
  font-size: 22px;
  font-weight: 700;
  color: var(--cal-strong);
}
@media (min-width: 640px) {
  .cal-h2 { font-size: 28px; }
}
.cal-count {
  font-size: 14px;
  font-weight: 500;
  color: var(--cal-muted);
}
.cal-empty {
  margin: 0;
  font-size: 14px;
  color: var(--cal-muted);
}
.cal-sep {
  color: var(--cal-faint);
}

/* ---------- 横滑行（三个轮播区共用） ---------- */
.cal-trackwrap {
  position: relative;
}
.cal-hscroll {
  display: flex;
  gap: 12px;
  overflow-x: auto;
  overscroll-behavior-x: contain;
  padding-bottom: 16px;
  scrollbar-width: none;
  -ms-overflow-style: none;
}
.cal-hscroll::-webkit-scrollbar {
  display: none;
}
.cal-hscroll--snap {
  scroll-snap-type: x mandatory;
}
.cal-hscroll--snap > * {
  scroll-snap-align: start;
}
.cal-endpad {
  flex: none;
  width: 8px;
}
.cal-fade {
  position: absolute;
  top: 0;
  bottom: 0;
  width: 48px;
  pointer-events: none;
  z-index: 10;
  opacity: 0;
  transition: opacity 0.2s ease;
}
.cal-fade--on {
  opacity: 1;
}
.cal-fade--l {
  left: 0;
  background: linear-gradient(to right, var(--ax-s-bg), transparent);
}
.cal-fade--r {
  right: 0;
  background: linear-gradient(to left, var(--ax-s-bg), transparent);
}
@media (min-width: 1024px) {
  .cal-fade { width: 80px; }
}
/* 轮播箭头：390px 不显示，只在 ≥1024px 且行悬停时出现（友站 hidden lg:grid） */
.cal-arrow {
  display: none;
}
@media (min-width: 1024px) and (hover: hover) {
  .cal-arrow {
    position: absolute;
    top: 34%;
    z-index: 20;
    display: grid;
    place-items: center;
    width: 44px;
    height: 44px;
    border-radius: 9999px;
    border: 1px solid rgba(0, 0, 0, 0.1);
    background: rgba(255, 255, 255, 0.08);
    backdrop-filter: blur(2px) saturate(160%);
    box-shadow: 0 6px 16px -10px rgba(20, 22, 28, 0.28);
    color: var(--cal-strong);
    cursor: pointer;
    opacity: 0;
    transform: translateY(-50%);
    transition: opacity 0.2s ease;
  }
  .cal-trackwrap:hover .cal-arrow {
    opacity: 1;
  }
  .cal-arrow--l { left: 12px; }
  .cal-arrow--r { right: 12px; }
  .cal-trackwrap--follow .cal-arrow { top: 38%; }
}

/* ---------- “我在追”卡片 ---------- */
.cal-fcard {
  flex: none;
  width: 240px;
}
@media (min-width: 640px) {
  .cal-fcard { width: 300px; }
}
@media (min-width: 1024px) {
  .cal-fcard { width: 340px; }
}
.cal-fcard__media {
  position: relative;
  aspect-ratio: 16 / 9;
  border-radius: 13.6px;
  overflow: hidden;
  background: var(--cal-surface-high);
  box-shadow: var(--cal-shadow-card);
  transition: box-shadow 0.2s ease;
}
.cal-fcard__media img {
  width: 100%;
  height: 100%;
  object-fit: cover;
  transition: transform 0.2s ease;
}
@media (hover: hover) {
  .cal-fcard:hover .cal-fcard__media {
    box-shadow: var(--cal-shadow-card-hover);
  }
  .cal-fcard:hover .cal-fcard__media img {
    transform: scale(1.03);
  }
}
.cal-fcard__ph {
  position: absolute;
  inset: 0;
  display: grid;
  place-items: center;
  color: var(--cal-muted);
}
.cal-fcard__grad {
  position: absolute;
  inset: 0;
  background: linear-gradient(to top, rgba(0, 0, 0, 0.7), rgba(0, 0, 0, 0.1) 50%, transparent);
  pointer-events: none;
}
.cal-fcard__badge {
  position: absolute;
  left: 12px;
  top: 12px;
  border-radius: 9999px;
  padding: 2px 10px;
  font-size: 13px;
  font-weight: 600;
}
.cal-fcard__badge--today {
  background: var(--cal-brand);
  color: var(--cal-on-brand);
}
.cal-fcard__badge--future {
  background: rgba(0, 0, 0, 0.6);
  color: #fbfaf7;
}
.cal-fcard__badge--past {
  background: #fbfaf7;
  color: #06070a;
}
.cal-fcard__title {
  position: absolute;
  left: 12px;
  bottom: 10px;
  max-width: calc(100% - 24px);
  font-size: 17px;
  font-weight: 700;
  color: #fbfaf7;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.cal-fcard__title--with-play {
  right: 96px;
  max-width: calc(100% - 108px);
}
.cal-fcard__play {
  position: absolute;
  right: 12px;
  bottom: 8px;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 36px;
  padding: 0 12px;
  border-radius: 9999px;
  background: rgba(20, 22, 28, 0.56);
  color: #fff;
  font-size: 13px;
  font-weight: 600;
  text-decoration: none;
}
.cal-fcard__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 0 8px;
  margin: 8px 0 0;
  font-size: 13px;
  color: var(--cal-tertiary);
}
.cal-fcard__meta b {
  font-weight: 600;
  color: var(--cal-strong);
}

/* ---------- 海报卡片（今天更新 / 本季新剧共用） ---------- */
.cal-mcard {
  flex: none;
  width: 150px;
}
@media (min-width: 640px) {
  .cal-mcard { width: 190px; }
}
@media (min-width: 1024px) {
  .cal-mcard { width: 220px; }
}
.cal-mcard__posterwrap {
  position: relative;
  aspect-ratio: 2 / 3;
  border-radius: 13.6px;
  overflow: hidden;
  background: var(--cal-surface-high);
  box-shadow: var(--cal-shadow-card);
  transition: box-shadow 0.2s ease;
}
@media (hover: hover) {
  .cal-mcard:hover .cal-mcard__posterwrap {
    box-shadow: var(--cal-shadow-card-hover);
  }
}
.cal-mcard__posterlink {
  display: block;
  width: 100%;
  height: 100%;
}
.cal-mcard__posterlink img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}
.cal-mcard__ph {
  display: grid;
  place-items: center;
  width: 100%;
  height: 100%;
  color: var(--cal-muted);
}
.cal-mcard__corner {
  position: absolute;
  right: 8px;
  top: 8px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.cal-mcard__chip {
  width: 28px;
  height: 28px;
  border-radius: 9999px;
  border: 0;
  display: grid;
  place-items: center;
  background: rgba(20, 22, 28, 0.56);
  color: #fff;
  cursor: pointer;
  padding: 0;
}
.cal-mcard__chip--ind {
  cursor: default;
}
.cal-mcard__textlink {
  display: block;
  text-decoration: none;
}
.cal-mcard__title {
  display: block;
  margin-top: 8px;
  padding: 0 2px;
  font-size: 15px;
  font-weight: 700;
  line-height: 1.375;
  color: var(--cal-strong);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.cal-mcard__meta {
  display: flex;
  margin-top: 2px;
  padding: 0 2px;
  font-size: 13px;
  color: var(--cal-tertiary);
  white-space: nowrap;
  overflow: hidden;
}
.cal-mcard__metatext {
  /* 年份·类型永不截断（2026-12-13 片库同款事故） */
  flex: none;
}
.cal-mcard__rating {
  flex: none;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  color: var(--cal-brand);
}
.cal-mcard__label {
  display: flex;
  flex-wrap: wrap;
  gap: 2px 6px;
  min-height: 20px;
  margin-top: 6px;
  padding: 0 4px;
  font-size: 12px;
  align-items: center;
}
@media (min-width: 640px) {
  .cal-mcard__label { font-size: 13px; }
}
.cal-chip {
  border-radius: 4px;
  padding: 0 6px;
  font-weight: 600;
  color: var(--cal-strong);
  background: var(--cal-wash8);
}
.cal-mcard__ep {
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  color: var(--cal-secondary);
}
.cal-mcard__status--online {
  color: var(--cal-strong);
}
.cal-mcard__status--muted {
  color: var(--cal-muted);
}

/* ---------- 一周影历（<1024px：日期页签＋单日列表；≥1024px：7 列网格） ---------- */
.cal-week {
  margin-inline: calc(var(--cal-px) * -1);
}
.cal-week__head {
  padding-inline: 16px;
}
.cal-tabs {
  display: flex;
  gap: 6px;
  overflow-x: auto;
  overscroll-behavior-x: contain;
  padding: 0 16px 12px;
  scrollbar-width: none;
  -ms-overflow-style: none;
}
.cal-tabs::-webkit-scrollbar {
  display: none;
}
.cal-tab {
  flex: none;
  min-width: 60px;
  padding: 6px 10px;
  border-radius: 17.6px;
  border: 1px solid transparent;
  background: transparent;
  display: flex;
  flex-direction: column;
  align-items: center;
  font-family: inherit;
  color: var(--cal-tertiary);
  cursor: pointer;
}
.cal-tab__wd {
  font-size: 13px;
  font-weight: 600;
}
.cal-tab__dt {
  font-size: 12px;
  opacity: 0.8;
  font-variant-numeric: tabular-nums;
}
.cal-tab--past {
  opacity: 0.6;
}
.cal-tab--on {
  background: var(--cal-wash8);
  border-color: var(--cal-wash22);
  color: var(--cal-strong);
  opacity: 1;
}
.cal-panel {
  padding: 0 10px;
}
@media (min-width: 640px) {
  .cal-panel { padding: 0 18px; }
}
.cal-weekrow {
  position: relative;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 6px 40px 6px 6px;
  border-radius: 13.6px;
  cursor: pointer;
}
.cal-weekrow:hover {
  background: var(--cal-wash6);
}
.cal-weekrow--follow {
  background: var(--cal-wash5);
}
.cal-weekrow__thumb {
  position: relative;
  flex: none;
  width: 36px;
  aspect-ratio: 2 / 3;
  border-radius: 11.6px;
  overflow: hidden;
  background: var(--cal-surface-high);
  box-shadow: var(--cal-shadow-card);
  display: grid;
  place-items: center;
}
.cal-weekrow__thumb img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}
.cal-weekrow__ph {
  color: var(--cal-muted);
}
.cal-weekrow__follow {
  position: absolute;
  left: 0;
  top: 0;
  border-radius: 0 0 11.6px 0;
  background: var(--cal-brand);
  color: var(--cal-on-brand);
  padding: 0 4px;
  font-size: 10px;
  font-weight: 700;
  line-height: 16px;
}
.cal-weekrow__body {
  min-width: 0;
  flex: 1;
}
.cal-weekrow__title {
  display: block;
  font-size: 14px;
  color: var(--cal-secondary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.cal-weekrow--follow .cal-weekrow__title {
  font-weight: 600;
  color: var(--cal-strong);
}
.cal-weekrow:hover .cal-weekrow__title {
  color: var(--cal-brand);
}
.cal-weekrow__label {
  display: flex;
  flex-wrap: wrap;
  gap: 2px 6px;
  margin-top: 2px;
  font-size: 13px;
  color: var(--cal-muted);
  align-items: center;
}
.cal-weekrow__new {
  font-weight: 600;
  color: var(--cal-secondary);
}
.cal-weekrow__ep {
  font-variant-numeric: tabular-nums;
}
.cal-weekrow__dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex: none;
}
.cal-weekrow__dot--solid {
  background: var(--cal-strong);
}
.cal-weekrow__dot--hollow {
  border: 1px solid var(--cal-muted);
  background: transparent;
}
.cal-weekrow__online {
  color: var(--cal-secondary);
}
.cal-weekfav {
  position: absolute;
  right: 6px;
  top: 50%;
  transform: translateY(-50%);
  width: 32px;
  height: 32px;
  border-radius: 9999px;
  border: 0;
  display: grid;
  place-items: center;
  background: transparent;
  color: var(--cal-tertiary);
  cursor: pointer;
  opacity: 0;
  padding: 0;
}
.cal-weekfav--on {
  color: var(--cal-brand);
  opacity: 1;
}
@media (hover: hover) {
  .cal-weekrow:hover .cal-weekfav {
    opacity: 1;
  }
}
@media (hover: none) {
  .cal-weekfav {
    opacity: 1;
  }
}
.cal-more {
  margin-top: 4px;
  width: 100%;
  border-radius: 13.6px;
  border: 0;
  padding: 6px;
  text-align: left;
  font-family: inherit;
  font-size: 13px;
  font-weight: 500;
  color: var(--cal-tertiary);
  background: transparent;
  cursor: pointer;
}
.cal-more:hover {
  background: var(--cal-wash6);
  color: var(--cal-strong);
}
.cal-dayempty {
  margin: 0;
  padding: 6px;
  font-size: 13px;
  color: var(--cal-faint);
}

/* ---------- 一周影历 7 列网格（仅 ≥1024px；<1024px 用页签＋单日面板） ---------- */
/* 桌面列宽推断：友站网格实测 min-w-[1260px] grid-cols-7；本站 ≥1024px 内容宽
   944px 起，原样搬 1260px 最小宽会在 1024–1340px 视口横向溢出，故改 7 等分；
   列头/行/展开口径与实测一致，列宽本身按等分推断。 */
.cal-weekgrid {
  display: none;
}
@media (min-width: 1024px) {
  .cal-tabs,
  .cal-panel {
    display: none;
  }
  .cal-weekgrid {
    display: grid;
    grid-template-columns: repeat(7, minmax(0, 1fr));
    border-top: 1px solid rgba(0, 0, 0, 0.1);
  }
}
.cal-weekcol {
  min-width: 0;
}
.cal-weekcol--today {
  background: rgba(0, 0, 0, 0.04);
  box-shadow: inset 0 2px 0 var(--cal-strong);
}
.cal-weekcol--past {
  opacity: 0.7;
}
.cal-weekcol__head {
  padding: 12px 12px 10px;
}
.cal-weekcol__wd {
  display: block;
  font-family: var(--ax-font-display);
  font-size: 17px;
  font-weight: 700;
  color: var(--cal-strong);
}
.cal-weekcol__dt {
  display: block;
  font-size: 13px;
  font-variant-numeric: tabular-nums;
  color: var(--cal-muted);
}
.cal-weekcol__ct {
  display: block;
  margin-top: 2px;
  font-size: 12px;
  color: var(--cal-muted);
}
.cal-weekcol__body {
  padding: 0 6px 12px;
}

/* ---------- 回到顶部 ---------- */
.cal-top {
  position: fixed;
  right: 16px;
  bottom: calc(68px + env(safe-area-inset-bottom, 0px));
  z-index: 40;
  width: 44px;
  height: 44px;
  border-radius: 9999px;
  border: 1px solid rgba(0, 0, 0, 0.1);
  background: rgba(255, 255, 255, 0.08);
  backdrop-filter: blur(2px) saturate(160%);
  box-shadow: 0 6px 16px -10px rgba(20, 22, 28, 0.28);
  color: var(--cal-strong);
  display: grid;
  place-items: center;
  cursor: pointer;
  padding: 0;
  opacity: 0;
  transform: translateY(8px);
  pointer-events: none;
  transition:
    opacity 0.2s ease,
    transform 0.2s ease;
}
.cal-top--show {
  opacity: 1;
  transform: none;
  pointer-events: auto;
}
@media (min-width: 768px) {
  .cal-top {
    right: 24px;
    bottom: 24px;
  }
}

/* ---------- 加载失败 ---------- */
.cal-error {
  margin-top: 28px;
  font-size: 14px;
  color: var(--cal-tertiary);
}
.cal-retry {
  margin-top: 10px;
  height: 36px;
  padding: 0 16px;
  border-radius: 18px;
  border: 1px solid var(--ax-s-pill-border);
  background: var(--ax-s-pill-bg);
  color: var(--ax-s-text);
  font-size: 14px;
  font-family: inherit;
  cursor: pointer;
}
</style>
