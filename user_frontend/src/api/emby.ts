/**
 * Emby 协议 API 客户端
 *
 * 直接复用后端内置的 Emby 兼容协议端点（/emby/*）：
 * - 浏览：Views / Items / Resume / Latest / NextUp / Favorites
 * - 详情：Items/{id} / Shows/{id}/Seasons / Shows/{id}/Episodes
 * - 互动：Rating（收藏）/ PlayedItems（已看）
 *
 * 2026-10-13 旧页面清理：播放相关 wrapper（getPlaybackInfo / reportPlaying /
 * reportProgress / reportStopped）随 WatchView 删除；网页播放走第三方客户端。
 *
 * 鉴权：EA 已删门户 JWT 回退（2026-10-25），只认 Emby token；本模块的
 * 每个请求都带账号卡下发的网页端专用 token（X-Emby-Token 头，与图片
 * api_key 同一把，见 embyAuthConfig）。axios 实例附的门户 JWT 对 EA
 * 无效，只对同源 /api/* 有意义，别再以为 JWT 能过 EA。
 */
import { ref, shallowRef } from 'vue'
import api from '@/api'
import { getEmbyApiKey, setEmbyApiKey } from '@/api/imageKey'
import { canonicalImageUrl } from '@/utils/imageUrl'
import { EMBY_UNAUTHORIZED_CODE, isEmbyProtocol401 } from '@/utils/embyAccess'
import type { HttpRequestConfig } from '@/utils/http'

/**
 * 分离部署时，门户 EM 与 Emby EA 是两个地址：
 * - /api/* 仍走当前门户域名；
 * - /emby/* 必须走账号卡里的 EA base_url。
 *
 * 以前这里无条件用同源 api，网页端就把 /emby/Users/me/Views 发给了 EM；
 * EM 已关闭 Emby 网关，全部 404，结果就是网页媒体库空白，而 iOS 直连 EA 正常。
 */
const EMBY_BASE_CACHE_KEY = 'emby_base_url'
/** EA 地址缓存有效期：1 小时。过期后下次请求会重新拉账号卡校验，避免
 *  8001→8002 这类服务端换地址后用户端一直拿旧地址连不上的问题。 */
const EMBY_BASE_TTL_MS = 60 * 60 * 1000

/**
 * 账号卡（GET /api/user/emby/server）里决定「能不能用片库」的两个字段：
 * view_permission.granted（生效订阅/团队资格，后端 viewGrant 同口径）与
 * emby_api_key（只对 granted 下发）。未开通账号 granted=false、key 为空，
 * 直接调 /emby/* 全 401 Invalid access token——这是 2026-12-27 线上「未开通
 * 用户被报登录已过期」的源头。
 */
export interface EmbyAccountCard {
  base_url?: string
  emby_api_key?: string
  view_permission?: { granted?: boolean; source?: string | null }
  [key: string]: unknown
}

/** 片库访问态：unknown=还没拉到账号卡；granted=有片库权限；denied=未开通/无权限 */
export type EmbyAccessState = 'unknown' | 'granted' | 'denied'

const embyAccessRef = shallowRef<EmbyAccessState>('unknown')
/** denied → granted 时自增：App.vue 的 KeepAlive 缓存 key 带上它，开通订阅后
 *  回到片库面会重建页面实例，不拿未开通时落的失败态/空态继续展示 */
const embyAccessEpochRef = ref(0)

function setEmbyAccess(next: EmbyAccessState) {
  const prev = embyAccessRef.value
  embyAccessRef.value = next
  if (prev === 'denied' && next === 'granted') embyAccessEpochRef.value += 1
}

/** 供页面（StreamShell 访问门禁）响应式读取片库访问态 */
export function useEmbyAccessState(): typeof embyAccessRef {
  return embyAccessRef
}

/** 片库访问态版本号（denied→granted 时自增，App.vue 缓存 key 用） */
export function useEmbyAccessEpoch(): typeof embyAccessEpochRef {
  return embyAccessEpochRef
}

export function getEmbyAccessState(): EmbyAccessState {
  return embyAccessRef.value
}

/** 读缓存：兼容旧版纯字符串格式（旧格式视为已过期，强制重新校验一次） */
function readCachedBase(): { url: string; ts: number } {
  try {
    const raw = localStorage.getItem(EMBY_BASE_CACHE_KEY) || ''
    if (!raw) return { url: '', ts: 0 }
    if (raw.startsWith('{')) {
      const parsed = JSON.parse(raw) as { u?: string; t?: number }
      return { url: (parsed.u || '').replace(/\/+$/, ''), ts: parsed.t || 0 }
    }
    return { url: raw.replace(/\/+$/, ''), ts: 0 }
  } catch {
    return { url: '', ts: 0 }
  }
}

const _cachedBase = readCachedBase()

/**
 * 同步可读的 EA 地址。图片地址是同步函数、模板里直接用，拿不到 Promise，
 * 所以解析后同时写内存和 localStorage，刷新页面也不会先闪一版错地址。
 */
let embyBaseCache: string = _cachedBase.url
let embyBaseTs: number = _cachedBase.ts
/**
 * 同一个 EA 地址的**响应式**副本：图片地址是模板 / computed 里同步拼的，
 * 第一次渲染时地址可能还没拉到（刚登录：登出时缓存已清空，App 启动时又没有 token
 * 跳过了预取）。以前拼出来的是同源 /emby/...，分离部署下 EM 不提供图片 → 整排 404，
 * 而且 computed 不会因为普通变量变化而重算，KeepAlive 的首页就一直是占位卡。
 * imageUrl 读它，地址一到，依赖它的 computed 自动重算。
 */
const embyBaseRef = shallowRef<string>(_cachedBase.url)

function setEmbyBase(base: string): string {
  embyBaseCache = (base || '').replace(/\/+$/, '')
  embyBaseRef.value = embyBaseCache
  embyBaseTs = Date.now()
  try {
    if (embyBaseCache) localStorage.setItem(EMBY_BASE_CACHE_KEY, JSON.stringify({ u: embyBaseCache, t: embyBaseTs }))
    else localStorage.removeItem(EMBY_BASE_CACHE_KEY)
  } catch {
    /* 隐私模式下写不进去无所谓，内存里还有 */
  }
  return embyBaseCache
}

/** 登出时清掉，避免下个登录用户拿到上一个人的 EA 地址与图片 key */
export function resetEmbyBaseUrl(): void {
  // 世代 +1：在途的旧账号卡请求回来后不得再落地（见 fetchAccountCard），
  // 否则登出/换号竞态下旧账号的 granted / base_url / api_key 会串进新会话。
  cardGeneration += 1
  cardPromise = null
  cardValue = null
  embyAccessRef.value = 'unknown'
  setEmbyBase('')
  setEmbyApiKey('')
}

let cardPromise: Promise<EmbyAccountCard> | null = null
let cardValue: EmbyAccountCard | null = null
let cardGeneration = 0

/**
 * 拉账号卡：并发去重；默认复用上一次结果，force 时强制重拉（购买订阅后 /
 * Emby 401 后复核权限与 token）。拿到卡同时落地 EA 地址、图片 key 与访问态。
 */
function fetchAccountCard(force = false): Promise<EmbyAccountCard> {
  if (cardPromise) return cardPromise
  if (!force && cardValue) return Promise.resolve(cardValue)
  // PA-054：同 getAccountCard，把手里那把图片 key 带回去复用（见 imageKey）。
  const currentKey = getEmbyApiKey()
  const gen = cardGeneration
  const promise = api
    .get<never, EmbyAccountCard>(
      '/api/user/emby/server',
      currentKey ? { headers: { 'X-Web-Image-Key': currentKey } } : undefined,
    )
    .then((card) => {
      const c = card || {}
      // 登出/换号后世代已变：这张卡是旧会话的，只回给原调用方，
      // 不落地访问态 / EA 地址 / api_key，不串进新会话。
      if (gen !== cardGeneration) return c
      // PA-036：账号卡同时下发图片用的 api_key，一并落地（轮换后旧图失效、
      // 响应式重拼会立刻换上新 key 的地址）
      if (c.emby_api_key) setEmbyApiKey(c.emby_api_key)
      // 未开通/已到期：账号卡不下发 key，手里旧 key 一并清掉，
      // 不再拿过期 token 打 /emby/* 或拼图片地址。
      else if (c.view_permission?.granted !== true) setEmbyApiKey('')
      setEmbyAccess(c.view_permission?.granted === true ? 'granted' : 'denied')
      setEmbyBase(c.base_url || '')
      cardValue = c
      return c
    })
    .finally(() => {
      // 只清自己：旧请求的 finally 不得清掉换号后新请求的在途标记
      if (cardPromise === promise) cardPromise = null
    })
  cardPromise = promise
  return cardPromise
}

/**
 * 强制复核片库访问态（账号卡重拉）：购买订阅后、访问门禁「刷新权限」、
 * Emby 401 归类时调用。返回 latest 访问态；账号卡拉不到时保留原状态。
 */
export async function refreshEmbyAccessCard(): Promise<EmbyAccessState> {
  try {
    await fetchAccountCard(true)
  } catch {
    /* 账号卡拉不到：保留现有访问态，不假造 granted */
  }
  return embyAccessRef.value
}

async function embyBaseUrl(): Promise<string> {
  // 缓存未过期直接用；过期（或没有）则拉账号卡，并发去重
  if (embyBaseCache && Date.now() - embyBaseTs <= EMBY_BASE_TTL_MS) return embyBaseCache
  try {
    await fetchAccountCard()
  } catch {
    /* 账号卡拉不到：沿用现有地址（可能为空），交给请求侧 401 兜底 */
  }
  return embyBaseCache
}

/**
 * App 启动时调用：后台重新校验一次 EA 地址与片库访问态（不阻塞首屏）。
 * 未登录时跳过，省一次 401。
 */
export function refreshEmbyBaseUrl(): void {
  try {
    if (!localStorage.getItem('access_token')) return
  } catch {
    return
  }
  fetchAccountCard().catch(() => {})
}

/**
 * 确保 EA 地址已就绪（图片地址依赖它）；拉不到（未开通 / 网络错误）时返回当前值（可能为空），不抛错。
 */
export async function ensureEmbyBase(): Promise<string> {
  try {
    return await embyBaseUrl()
  } catch {
    return embyBaseCache
  }
}

/**
 * 给 EA 请求补 Emby token 头。EA 的 get_emby_user 只认 Emby token
 * （api_key / X-Emby-Token / X-Emby-Authorization），门户 JWT 回退已删：
 * 只带 JWT 的请求一律 401「Invalid access token」——片库分类页
 * （/library/movies、/library/series）列表整体加载失败就是这条，
 * 海报更无从谈起（数据根本没到前端）。token 是账号卡下发的网页端
 * 专用 token：embyBaseUrl() 拉卡时落地到 imageKey 的 embyApiKeyRef，
 * 这里只读现值（图片请求改走同源 HttpOnly Cookie，不再使用这把 key；
 * 视频流/字幕/弹幕链路仍按原有 api_key 口径使用）；
 * 手里没 key 时原样发（行为与旧版一致，交给服务端 401 兜底）。
 * 走请求头不走 URL：不扩大 token 进日志/历史的暴露面（H2 口径）。
 */
export function embyAuthConfig(config?: HttpRequestConfig): HttpRequestConfig {
  const key = getEmbyApiKey()
  if (!key) return config ?? {}
  const c = (config ?? {}) as { headers?: Record<string, string> }
  return { ...c, headers: { ...(c.headers || {}), 'X-Emby-Token': key } }
}

/**
 * Emby 协议 401 的归类异常（不参与门户会话刷新、不显示「登录已过期」）：
 * - embyAccess='denied'：账号卡 view_permission.granted=false（未开通/无片库权限）；
 * - embyAccess='rejected'：有权限但 Emby 仍拒了 token（复核后重试一次仍 401）。
 */
export class EmbyAccessError extends Error {
  readonly isEmbyUnauthorized = true
  readonly code = EMBY_UNAUTHORIZED_CODE
  readonly embyAccess: 'denied' | 'rejected'
  userMessage: string
  constructor(embyAccess: 'denied' | 'rejected', message: string, cause?: unknown) {
    super(message)
    this.name = 'EmbyAccessError'
    this.embyAccess = embyAccess
    this.userMessage = message
    if (cause !== undefined) (this as { cause?: unknown }).cause = cause
  }
}

const EMBY_DENIED_MSG = '当前账号还没有开通订阅'
const EMBY_REJECTED_MSG = '片库暂时无法访问，请稍后重试'

/**
 * 统一包裹 Emby 请求：遇到 401 不再让门户拦截器刷新 JWT（见 api/index.ts），
 * 在这里复核账号卡——未开通直接归为 denied；有权限则重试一次（token 轮换）。
 */
async function withEmbyAccess<T>(run: () => Promise<T>): Promise<T> {
  try {
    return await run()
  } catch (err) {
    if (!isEmbyProtocol401(err)) throw err
    let access = embyAccessRef.value
    if (access === 'unknown') {
      access = await refreshEmbyAccessCard()
    }
    if (access === 'granted') {
      // 已开通却 401：可能是账号卡 token 轮换（另一标签页读过卡）——复核一次再重试
      access = await refreshEmbyAccessCard()
      if (access === 'granted' && getEmbyApiKey()) {
        try {
          return await run()
        } catch (retryErr) {
          if (!isEmbyProtocol401(retryErr)) throw retryErr
          throw new EmbyAccessError('rejected', EMBY_REJECTED_MSG, retryErr)
        }
      }
    }
    // 账号卡明确说未开通/无权限 → denied；其余（有权限仍被拒、或账号卡本身拉不到）
    // 归 rejected（给重试，不冒充未开通）
    if (access === 'denied') throw new EmbyAccessError('denied', EMBY_DENIED_MSG, err)
    throw new EmbyAccessError('rejected', EMBY_REJECTED_MSG, err)
  }
}

async function embyGet<T>(path: string, config?: HttpRequestConfig): Promise<T> {
  return withEmbyAccess(() =>
    embyBaseUrl().then((base) => api.get<never, T>(`${base}${path}`, embyAuthConfig(config))),
  )
}

async function embyPost<T>(path: string, data?: unknown, config?: HttpRequestConfig): Promise<T> {
  return withEmbyAccess(() =>
    embyBaseUrl().then((base) => api.post<never, T>(`${base}${path}`, data, embyAuthConfig(config))),
  )
}

async function embyDelete<T>(path: string, config?: HttpRequestConfig): Promise<T> {
  return withEmbyAccess(() =>
    embyBaseUrl().then((base) => api.delete<never, T>(`${base}${path}`, embyAuthConfig(config))),
  )
}

// ==================== 类型 ====================

export interface EmbyUserData {
  PlaybackPositionTicks: number
  PlayCount: number
  Played: boolean
  IsFavorite: boolean
  /** 已看百分比（0-100，详情 DTO 口径） */
  PlayedPercentage?: number | null
  LastPlayedDate?: string | null
  /** 剧集未看集数（后端批量计算，电影/单集不看这个值） */
  UnplayedItemCount?: number | null
}

export interface EmbyItem {
  Id: string
  Name: string
  Type: 'Movie' | 'Series' | 'Season' | 'Episode' | string
  IsFolder: boolean
  ChildCount?: number | null
  /** 后代条目总数（剧集 = 可见集数，后端 _item_dto 下发） */
  RecursiveItemCount?: number | null
  ProductionYear?: number | null
  CommunityRating?: number | null
  OfficialRating?: string | null
  Overview?: string | null
  /** 原名（后端 _item_dto 有 original_title 才下发；弹层头图原名行用） */
  OriginalTitle?: string | null
  Genres?: string[]
  Tags?: string[]
  Studios?: string[]
  PremiereDate?: string | null
  DateCreated?: string | null
  /** 未播出占位行（日历 W5/PR-2 未合，后端暂不下发；下发后日历标“预计播出”，
      详情页选集区不列出。前端先按标志位做好渲染与过滤，没数据时不破版） */
  IsAnnounced?: boolean | null
  /** 可下载（后端 _item_dto 下发 CanDownload；前端暂无下载入口，
      字段保留与后端 DTO 对齐） */
  CanDownload?: boolean | null
  SeriesId?: string | null
  SeriesName?: string | null
  /**
   * 外部 id 来源（Tmdb / Imdb / Douban / Bangumi…），后端 `_item_dto` 按有值的才放。
   * 追新日历的 Rex deep link 靠它拿 TMDB id；没刮削过的条目这里是空对象。
   */
  ProviderIds?: Record<string, string> | null
  SeasonId?: string | null
  ParentIndexNumber?: number | null
  IndexNumber?: number | null
  ImageTags?: Record<string, string>
  BackdropImageTags?: string[]
  /** BlurHash 占位（后端落盘时算出）：Primary/Backdrop → tag → 哈希 */
  ImageBlurHashes?: {
    Primary?: Record<string, string>
    Backdrop?: Record<string, string>
  }
  UserData: EmbyUserData
  RunTimeTicks?: number | null
  /** 媒体库类型：movies / tvshows / mixed …（Views 接口返回） */
  CollectionType?: string | null
  MediaSources?: EmbyMediaSource[]
  /** 画质徽标用（后端 _item_dto 下发） */
  Width?: number | null
  Height?: number | null
  IsHD?: boolean
  /** 多版本（后端 _item_dto 下发；同目录同名 movie 才有） */
  Versions?: EmbyItemVersion[]
  /** 演职人员（详情口若下发才有；片库面详情页演职员行用，无则不渲染） */
  People?: Array<{
    Id?: string
    Name: string
    Role?: string | null
    Type?: string | null
    PrimaryImageTag?: string | null
  }>
}

/** 电影多版本条目 */
export interface EmbyItemVersion {
  Id: string
  Name: string
  Width?: number | null
  Height?: number | null
  SizeBytes?: number | null
  Container?: string | null
  VersionLabel: string
  IsPrimary: boolean
}

export interface EmbyMediaSource {
  Id: string
  Name?: string
  Container?: string | null
  Size?: number | null
  /** 码率（bps）与时长：选版本弹层的规格行用，服务端给了才有 */
  Bitrate?: number | null
  RunTimeTicks?: number | null
  SupportsDirectPlay?: boolean
  SupportsDirectStream?: boolean
  SupportsTranscoding?: boolean
  DirectStreamUrl?: string
  TranscodingUrl?: string
  MediaStreams?: Array<{
    Index: number
    Type: string
    Codec?: string
    Language?: string
    DisplayTitle?: string
    Width?: number | null
    Height?: number | null
    VideoRange?: string | null
    IsExternal?: boolean
    IsTextSubtitleStream?: boolean
    IsDefault?: boolean
    /** 详情页规格胶囊与播放弹层展开网格用的真实探测字段
        （后端 _stream_dto 已下发，此前前端类型没接） */
    Channels?: number | null
    ChannelLayout?: string | null
    BitRate?: number | null
    FrameRate?: number | null
    BitDepth?: number | null
    /** 编码档次与级别（后端 _stream_dto 已下发）：MSE 预检拼真实参数 mime 串用 */
    Profile?: string | null
    Level?: number | null
    Title?: string | null
    /** 字幕轨的可直取地址（服务端已附短期播放签名） */
    DeliveryUrl?: string
  }>
  DefaultSubtitleStreamIndex?: number | null
  /**
   * 章节（后端 readapi.chaptersForItem 下发）：「内容章节」是
   * MarkerType='Chapter' 的 ffprobe 节点（Name + StartPositionTicks）；
   * 另有片头/片尾标记 'IntroStart' / 'IntroEnd' / 'Credits'（media_segments，
   * 不是章节分段，播放器进度条只取 Chapter）。多数影片没打章节 → 空数组。
   */
  Chapters?: Array<{
    Name?: string | null
    StartPositionTicks?: number | null
    MarkerType?: string | null
  }> | null
  /** 默认音频轨 Index（后端 mediaSource 已下发）：解码探测以实际
      播放的轨为准（见 decodeSupport.ts）。 */
  DefaultAudioStreamIndex?: number | null
}

/** 起播预热回包（后端 handlePlaybackPrewarm） */
export interface PlaybackPrewarmResult {
  accepted: boolean
  /** 去重窗口内已预热过（仍算命中，不重复上游动作） */
  deduped?: boolean
  /** 未接受原因：disabled / no_target / busy / unavailable */
  reason?: string
  /** 点播放会播的目标集 GUID */
  target_id?: string
  /** 下一集 GUID（剧集且有下一集时） */
  next_id?: string
  /** 命中标记有效期秒 */
  ttl_sec?: number
}

export interface EmbyQuery {
  parentId?: string
  includeTypes?: string[]
  /** 按条目 Id 批量取（逗号分隔传给后端 Ids） */
  ids?: string[]
  searchTerm?: string
  genres?: string[]
  years?: number[]
  officialRatings?: string[]
  tags?: string[]
  /** 观看状态：IsFavorite / IsPlayed / IsUnplayed / IsResumable */
  filters?: string[]
  sortBy?: string
  sortOrder?: 'Ascending' | 'Descending'
  startIndex?: number
  limit?: number
  recursive?: boolean
  /**
   * 无限滚动的海报墙不需要总数：false 时后端跳过 COUNT(*)，用 HasMore 告诉
   * 前端有没有下一页（TotalRecordCount 此时为本页数量，Emby 官方从不返回 -1）。
   * 默认 true（第三方客户端行为不变）。
   */
  enableTotalRecordCount?: boolean
  /** 请求取消信号（筛选/排序快速切换时丢弃过期响应，P1 #8） */
  signal?: AbortSignal
  /** 单请求超时覆盖（毫秒；首页分级超时用，不传走全局默认） */
  timeout?: number
}

/** 筛选菜单的可选值（后端 /Items/Filters 给出，取值来自全库） */
export interface EmbyFilters {
  Genres: string[]
  Tags: string[]
  OfficialRatings: string[]
  Years: number[]
}

// 1 tick = 100ns；1000 万 tick = 1 秒
export const TICKS_PER_SECOND = 10_000_000

export function ticksToSeconds(ticks?: number | null): number {
  return Math.round((ticks || 0) / TICKS_PER_SECOND)
}

export function secondsToTicks(seconds: number): number {
  return Math.round(seconds * TICKS_PER_SECOND)
}

export function formatDuration(seconds: number): string {
  if (!seconds || seconds <= 0) return '--'
  const h = Math.floor(seconds / 3600)
  const m = Math.round((seconds % 3600) / 60)
  return h > 0 ? `${h}小时${m}分钟` : `${m}分钟`
}

// ==================== 端点封装 ====================

const USER_ITEMS = '/emby/Users/me/Items'

/** Views 5 分钟内存缓存：媒体库首页和列表页各拉一次纯属浪费。
    后端全出口按用户媒体库设置过滤/排序（隐藏含第三方口径一致），
    所有页面同一份结果、单键缓存 */
let viewsCache: { items: EmbyItem[]; ts: number } | null = null
const VIEWS_TTL_MS = 5 * 60 * 1000

/** 条目详情共享内存缓存：详情页 / 播放页不再重复拉同一条 */
const itemCache = new Map<string, { item: EmbyItem; ts: number }>()
const ITEM_TTL_MS = 2 * 60 * 1000
const ITEM_CACHE_MAX = 200

function cacheItem(item: EmbyItem): void {
  itemCache.set(item.Id, { item, ts: Date.now() })
  if (itemCache.size > ITEM_CACHE_MAX) {
    const oldest = itemCache.keys().next().value
    if (oldest) itemCache.delete(oldest)
  }
}

export const embyApi = {
  /** 媒体库列表（Views）；opts.timeout 为单请求超时覆盖，不传走全局默认。
      后端按用户媒体库设置呈现（隐藏过滤＋排序，全出口一致） */
  async getViews(opts?: { timeout?: number }): Promise<EmbyItem[]> {
    if (viewsCache && Date.now() - viewsCache.ts < VIEWS_TTL_MS) return viewsCache.items
    const res = await embyGet<{ Items: EmbyItem[] }>(
      '/emby/Users/me/Views',
      opts?.timeout ? { timeout: opts.timeout } : undefined,
    )
    const items = res?.Items || []
    viewsCache = { items, ts: Date.now() }
    return items
  },

  /** 通用条目查询（浏览/搜索/筛选/分页） */
  async getItems(q: EmbyQuery = {}): Promise<{ Items: EmbyItem[]; TotalRecordCount: number; HasMore?: boolean }> {
    const params: Record<string, string | number> = {
      StartIndex: q.startIndex ?? 0,
      Limit: q.limit ?? 30,
      SortBy: q.sortBy || 'SortName',
      SortOrder: q.sortOrder || 'Ascending',
    }
    if (q.enableTotalRecordCount === false) params.EnableTotalRecordCount = 'false'
    if (q.parentId) params.ParentId = q.parentId
    if (q.recursive !== false) params.Recursive = 'true'
    if (q.includeTypes?.length) params.IncludeItemTypes = q.includeTypes.join(',')
    if (q.ids?.length) params.Ids = q.ids.join(',')
    if (q.searchTerm) params.SearchTerm = q.searchTerm
    if (q.genres?.length) params.Genres = q.genres.join('|')
    if (q.years?.length) params.Years = q.years.join(',')
    if (q.officialRatings?.length) params.OfficialRatings = q.officialRatings.join(',')
    if (q.tags?.length) params.Tags = q.tags.join('|')
    if (q.filters?.length) params.Filters = q.filters.join(',')
    return embyGet<{ Items: EmbyItem[]; TotalRecordCount: number; HasMore?: boolean }>(USER_ITEMS, {
      params,
      ...(q.signal ? { signal: q.signal } : {}),
      ...(q.timeout ? { timeout: q.timeout } : {}),
    })
  },

  /** 筛选菜单的可选值（分类 / 标签 / 分级 / 年份） */
  async getFilters(): Promise<EmbyFilters> {
    const res = await embyGet<Partial<EmbyFilters>>('/emby/Items/Filters')
    return {
      Genres: res?.Genres || [],
      Tags: res?.Tags || [],
      OfficialRatings: res?.OfficialRatings || [],
      Years: res?.Years || [],
    }
  },

  /** 续看列表（有播放进度未看完） */
  async getResume(limit = 12): Promise<EmbyItem[]> {
    const res = await embyGet<{ Items: EmbyItem[] }>(`${USER_ITEMS}/Resume`, { params: { Limit: limit } })
    return res?.Items || []
  },

  /** 最新添加；opts.timeout 为单请求超时覆盖，不传走全局默认 */
  async getLatest(limit = 16, opts?: { timeout?: number }): Promise<EmbyItem[]> {
    return embyGet<EmbyItem[]>(`${USER_ITEMS}/Latest`, {
      params: { Limit: limit },
      ...(opts?.timeout ? { timeout: opts.timeout } : {}),
    })
  },

  /** 剧集 NextUp；opts.timeout 为单请求超时覆盖，不传走全局默认（与 getLatest 同口径） */
  async getNextUp(limit = 12, opts?: { timeout?: number }): Promise<EmbyItem[]> {
    const res = await embyGet<{ Items: EmbyItem[] }>('/emby/Shows/NextUp', {
      params: { Limit: limit },
      ...(opts?.timeout ? { timeout: opts.timeout } : {}),
    })
    return res?.Items || []
  },

  /** 收藏列表 */
  async getFavorites(): Promise<EmbyItem[]> {
    const res = await embyGet<{ Items: EmbyItem[] }>('/emby/Users/me/FavoriteItems')
    return res?.Items || []
  },

  /** 条目详情（full，含 MediaSources）：2 分钟共享缓存，详情页/播放页共用 */
  async getItem(itemId: string): Promise<EmbyItem> {
    const hit = itemCache.get(itemId)
    if (hit && Date.now() - hit.ts < ITEM_TTL_MS) return hit.item
    const item = await embyGet<EmbyItem>(`/emby/Items/${itemId}`)
    cacheItem(item)
    return item
  },

  /**
   * 起播预热（详情打开时异步预解析，后端 s5_prewarm.go）：只做
   * resolve+轻探测+签名/基础体预备，不拉视频字节；与 PlaybackInfo
   * 同鉴权同门禁（无订阅/线路不符直接被拒）。回包 target_id 是
   * 点播放会播的目标集、next_id 是下一集（供预拉弹幕首窗）。
   * 失败静默由调用方处理，绝不挡详情渲染。
   */
  async prewarmPlayback(itemId: string): Promise<PlaybackPrewarmResult> {
    return embyPost<PlaybackPrewarmResult>(
      `/emby/Items/${encodeURIComponent(itemId)}/PlaybackPrewarm`,
      {},
    )
  },

  /** 剧集的季列表 */
  async getSeasons(seriesId: string): Promise<EmbyItem[]> {
    const res = await embyGet<{ Items: EmbyItem[] }>(`/emby/Shows/${seriesId}/Seasons`)
    return res?.Items || []
  },

  /** 剧集/季的集列表 */
  async getEpisodes(seriesId: string, seasonId?: string): Promise<EmbyItem[]> {
    const res = await embyGet<{ Items: EmbyItem[] }>(`/emby/Shows/${seriesId}/Episodes`, {
      params: seasonId ? { SeasonId: seasonId } : {},
    })
    return res?.Items || []
  },

  /** 切换收藏 */
  async setFavorite(itemId: string, isFavorite: boolean): Promise<EmbyUserData> {
    const ud = await embyPost<EmbyUserData>(`/emby/Users/me/Items/${itemId}/Rating`, { IsFavorite: isFavorite })
    const hit = itemCache.get(itemId)
    if (hit) hit.item.UserData = { ...hit.item.UserData, ...ud }
    return ud
  },

  /** 标记已看 / 未看 */
  async setPlayed(itemId: string, played: boolean): Promise<EmbyUserData> {
    const ud = played
      ? await embyPost<EmbyUserData>(`/emby/Users/me/PlayedItems/${itemId}`)
      : await embyDelete<EmbyUserData>(`/emby/Users/me/PlayedItems/${itemId}`)
    const hit = itemCache.get(itemId)
    if (hit) hit.item.UserData = { ...hit.item.UserData, ...ud }
    return ud
  },

  // 2026-10-13 旧页面清理：getPlaybackInfo / reportPlaying / reportProgress / reportStopped
  // 是 WatchView 专用 wrapper（全仓唯一调用者），随页面删除一并移除。
  // 保留 setPlayed / getItem 等（仍有其他调用者）。
  // 2026-11-13：网页播放器另有专人单（不在批 3），PlaybackInfo/上报 wrapper
  // 由该单在 emby.ts 补回，批 3 不动这块，避免两路撞文件。
}

function positionTicks() {
  return 0
}

// ==================== 图片与播放地址工具 ====================

/**
 * 海报地址：同源相对路径 /emby/Items/{id}/Images/Primary（可直接给 <img> 使用）
 *
 * 2026-12-30 补齐 #564：网页端图片一律打门户同源 /emby/...（不拼账号卡 base_url
 * 的 cdn.aetrix.love）；同源请求自动带 Path=/emby 的 HttpOnly Cookie
 * aetrix_img_token，URL 不再需要 api_key，公开库图可共享 CF 边缘缓存。
 */
export function posterUrl(item: EmbyItem, maxWidth = 320): string {
  const tag = item.ImageTags?.Primary
  if (!tag) return ''
  // 库封面的 Primary tag 是封面文件 mtime / 虚拟 vb- tag：带进 URL
  // 后每日轮换即换新 URL，浏览器/CF 不再留旧图（库封面 URL 稳定且
  // public max-age=86400，不带 tag 最长 24h 显示旧封面）。普通条目
  // tag 恒为 '1'，不带，避免全站海报 URL 无谓变更、缓存全失效。
  return imageUrl(item.Id, 'Primary', maxWidth, tag !== '1' ? tag : undefined)
}

/** 背景图地址 */
export function backdropUrl(item: EmbyItem, maxWidth = 1280): string {
  if (!item.BackdropImageTags?.length) return ''
  return imageUrl(item.Id, 'Backdrop', maxWidth)
}

/**
 * 条目图片地址。maxWidth <= 0 表示要原图（不带 maxWidth）。
 *
 * 2026-12-30 补齐 #564：同源图片鉴权改由 HttpOnly Cookie 承担（后端账号卡
 * 下发，Path=/emby，<img> 同源请求自动携带），网页端图片走门户同源相对路径
 * /emby/Items/...（不拼账号卡 base_url 的 cdn.aetrix.love）；URL 不再拼
 * api_key —— 公开库图全站共享同一份 Cloudflare 缓存，URL 也不再进日志 /
 * 历史 / CF 缓存键。账号卡 base_url / embyBaseRef 仍服务 Emby 协议 API 请求
 * 与第三方客户端，不是网页图片入口。参数顺序 / format=webp / 宽度阶梯吸附
 * 统一由 canonicalImageUrl 决定，与 imageAuthUrl() 完全同串。
 *
 * 缩略图串图（服务端缩略图缓存曾按「原图文件名」命名，外挂 poster.jpg / fanart.jpg 全库同名）
 * 已在服务端修复（缩略图按「绝对路径 + mtime + 大小」的 sha1 命名，见 image_store），
 * 所以列表 / 横滑行可以放心带 maxWidth，不必为了避开串图去拉几 MB 的原图。
 *
 * Thumb：服务端按横版背景图（Backdrop 链）出图，用作海报缺失时的兜底。
 */
export function imageUrl(
  itemId: string,
  kind: 'Primary' | 'Backdrop' | 'Thumb',
  maxWidth = 0,
  tag?: string,
): string {
  const url = `/emby/Items/${encodeURIComponent(itemId)}/Images/${kind}`
  return canonicalImageUrl(url, {
    maxWidth: maxWidth > 0 ? maxWidth : undefined,
    tag,
  })
}

/**
 * 规范化后端下发的图片地址：门户接口给的 poster_url 是相对地址
 * （/emby/Items/{guid}/Images/Primary），直接走同源；即便传入绝对地址
 * （如旧数据带的 https://cdn.aetrix.love/emby/...），canonicalImageUrl 也会
 * 规整为门户同源相对路径 /emby/...，靠同源 HttpOnly Cookie 鉴权、不带
 * api_key（2026-12-30 补齐）。非 Emby 外链（TMDB 等）原样返回。
 *
 * maxWidth > 0 时补尺寸档位（服务端按标准 Emby 参数出缩略图，并按后端
 * 阶梯 160/320/600/640/1280 收口）；不传（默认 0）保持裸地址 + format=webp。
 */
export function imageAuthUrl(url: string, maxWidth = 0): string {
  // 与 imageUrl() 共用 canonicalImageUrl（同一套参数顺序 / 同源化 /
  // format=webp / 档位吸附），同一张海报经门户裸地址与 Emby 直拼两条
  // 路径得到同一串相对 URL，浏览器缓存命中且同源 Cookie 生效。
  return canonicalImageUrl(url, {
    maxWidth: maxWidth > 0 ? maxWidth : undefined,
  })
}

/* 进度百分比口径（FE-20 收口）：全站统一「未看完最高显示 99%」——
   首页继续观看与详情页续看文案各自按数据源（门户 progress / ticks）现算并
   在展示处封顶 99，不再留独立的 ticks 口径函数（旧 progressPercent 无调用方已删）。 */
