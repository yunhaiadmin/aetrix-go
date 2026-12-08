/**
 * 片库首页 SWR 缓存 + 首屏预热（与 StreamHomeView.vue 共用同一套口径）。
 *
 * 2026-12-08 移动端全量 pass P1：首页打开整屏白、五条腿逐段约 1 秒落画。
 * 根因（见 StreamHomeView.vue 头部注释）：五腿各自独立往返、冷启动无缓存
 * 可画、且缓存只在五腿全 settle 才落盘——中途切走连半份缓存都留不下。
 * 本模块把缓存读写抽出来，让 App 启动后（登录态、非片库路由）能在空闲时
 * 先把首屏四腿（Hero / 继续观看 / 下一集 / 分区）拉好写进缓存；用户随后
 * 点进媒体库直接秒画，静默刷新再替换。逐库行在首屏以下，不参与预热。
 */
import { embyApi } from '@/api'
import { embyApi as embyProtocol, type EmbyItem } from '@/api/emby'
import type { HomeSection, PortalResumeItem } from '@/api'

/** 首页 SWR 缓存里的原始 DTO（只存响应，不存拼好的图片地址：地址里带
    图片凭据，凭据不许进缓存——与 StreamHomeView 原口径一致）。 */
export interface HomeRawData {
  latest?: EmbyItem[]
  resume?: { items: PortalResumeItem[] }
  nextUp?: EmbyItem[]
  sections?: { sections: HomeSection[] }
  views?: EmbyItem[]
  viewItems?: Record<string, { Items: EmbyItem[]; TotalRecordCount: number }>
}

export interface HomeCachePayload {
  v: number
  ts: number
  userId: number | string
  seq: number
  data: HomeRawData
}

/* v3：首页 Views 改带 ApplyLibrarySettings（按用户设置呈现），旧版缓存里
   的全量 views 不许再被秒画路径画出来，升版整体作废 */
export const HOME_CACHE_VERSION = 3
/** 首页 SWR 缓存有效期：超过即丢弃走冷加载 */
export const HOME_CACHE_TTL_MS = 10 * 60 * 1000
/** 过期缓存的放宽绘制窗：超过 TTL 但在此窗内仍可先画旧数据、再静默刷新
    替换（重复进站不再白屏；数据本身仍以静默刷新的最新值为准）。 */
export const HOME_CACHE_STALE_MS = 60 * 60 * 1000
/** 首页读请求分级超时（毫秒）：全局 axios 默认 30s 不动，只在本页调用点覆盖 */
export const HOME_TIMEOUT_MS = 10_000

/** 与 App.vue viewCacheKey 同口径（user id + sessionSeq）：登出 / 换号 /
    重新登录后 seq 递增，旧键不再命中 */
export function homeCacheKey(userId: number | string, seq: number): string {
  return `aetrix:stream-home:v${HOME_CACHE_VERSION}:${userId}#${seq}`
}

/** 只校验版本 / 归属 / 形状，不做时效判断（时效由调用方按 TTL / STALE 分层）。 */
function readHomeCachePayload(
  userId: number | string,
  seq: number,
): HomeCachePayload | null {
  try {
    const rawText = sessionStorage.getItem(homeCacheKey(userId, seq))
    if (!rawText) return null
    const parsed = JSON.parse(rawText) as HomeCachePayload
    if (
      parsed?.v !== HOME_CACHE_VERSION ||
      parsed.userId !== userId ||
      parsed.seq !== seq ||
      typeof parsed.ts !== 'number' ||
      !parsed.data
    ) {
      sessionStorage.removeItem(homeCacheKey(userId, seq))
      return null
    }
    return parsed
  } catch {
    return null
  }
}

/** 新鲜缓存（TTL 内）；过期返回 null。 */
export function readHomeCache(
  userId: number | string,
  seq: number,
): HomeCachePayload | null {
  const payload = readHomeCachePayload(userId, seq)
  if (!payload) return null
  if (Date.now() - payload.ts > HOME_CACHE_TTL_MS) return null
  return payload
}

/** 过期但仍在放宽窗内的缓存（TTL 外、STALE 内）：可先画、再静默刷新。 */
export function readStaleHomeCache(
  userId: number | string,
  seq: number,
): HomeCachePayload | null {
  const payload = readHomeCachePayload(userId, seq)
  if (!payload) return null
  if (Date.now() - payload.ts > HOME_CACHE_STALE_MS) {
    sessionStorage.removeItem(homeCacheKey(userId, seq))
    return null
  }
  return payload
}

export function writeHomeCache(
  userId: number | string,
  seq: number,
  data: HomeRawData,
): void {
  try {
    const payload: HomeCachePayload = {
      v: HOME_CACHE_VERSION,
      ts: Date.now(),
      userId,
      seq,
      data,
    }
    sessionStorage.setItem(homeCacheKey(userId, seq), JSON.stringify(payload))
  } catch {
    /* 配额满 / 隐私模式：缓存写不进不影响页面 */
  }
}

/** 单条腿落盘后把新数据并回缓存，避免下次冷启动又画旧的。
    已新鲜的缓存保留原 ts（只换数据）；过期缓存被并入时以现在为新起点。 */
export function patchHomeCache(
  userId: number | string,
  seq: number,
  patch: Partial<HomeRawData>,
): void {
  const cur = readHomeCachePayload(userId, seq)
  const ts =
    cur && Date.now() - cur.ts <= HOME_CACHE_TTL_MS ? cur.ts : Date.now()
  try {
    const payload: HomeCachePayload = {
      v: HOME_CACHE_VERSION,
      ts,
      userId,
      seq,
      data: { ...(cur?.data || {}), ...patch },
    }
    sessionStorage.setItem(homeCacheKey(userId, seq), JSON.stringify(payload))
  } catch {
    /* 配额满 / 隐私模式：缓存写不进不影响页面 */
  }
}

let prefetchInFlight: Promise<void> | null = null

/**
 * 首屏预热：后台拉首屏四腿（Hero Latest / 继续观看 / 下一集 / 分区），
 * 每腿到手即并回 SWR 缓存。调用方（App 启动后空闲时）保证登录态与非片库
 * 路由；并发去重；任何失败都静默（组件挂载时的静默刷新会补齐），永不抛错。
 */
export function prefetchStreamHomeFirstScreen(
  userId: number | string,
  seq: number,
): Promise<void> {
  if (prefetchInFlight) return prefetchInFlight
  const timeout = HOME_TIMEOUT_MS
  prefetchInFlight = Promise.allSettled([
    embyProtocol
      .getLatest(12, { timeout })
      .then((latest) => patchHomeCache(userId, seq, { latest }))
      .catch(() => {}),
    embyApi
      .getResume(12, { timeout })
      .then((resume) => patchHomeCache(userId, seq, { resume }))
      .catch(() => {}),
    embyProtocol
      .getNextUp(12, { timeout })
      .then((nextUp) => patchHomeCache(userId, seq, { nextUp }))
      .catch(() => {}),
    embyApi
      .getHomeSections({ timeout })
      .then((sections) => patchHomeCache(userId, seq, { sections }))
      .catch(() => {}),
  ])
    .then(() => {})
    .finally(() => {
      prefetchInFlight = null
    })
  return prefetchInFlight
}
