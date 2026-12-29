/**
 * Emby 图片 URL 的统一构造与规范化（2026-12-29 前端真按需加载与统一图片 URL）。
 *
 * 线上实测同一张海报曾由两条路径拼出两套参数顺序：
 *   posterUrl()    → ?maxWidth=520&api_key=…
 *   imageAuthUrl() → ?api_key=…&maxWidth=520
 * 浏览器按 URL 全串做缓存键，同一张图被当成两张重复下载（实测 11 张 / 727 KB），
 * 且地址一变 StreamPosterCard 就把 loaded 复位、从真图闪回 blurhash。
 *
 * 本模块把所有条目图（路径含 /Items/{id}/Images/）收成同一套确定性参数顺序：
 *   ?maxWidth=<宽>&format=webp&api_key=<key>[&其余参数按名排序]
 * format=webp 固定补上：后端 readapi 对带 maxWidth 的请求统一落 jpg 变体
 * （resizedVariant 强制 jpg，Content-Type 照实写），不受影响；URL 口径统一后
 * 浏览器 / CDN 缓存同键，不再同图两串。
 *
 * 非条目图地址（外链图床、合集拼贴等自有路由）语义未知，不加 format / maxWidth，
 * 仅在缺 api_key 时按旧口径补上。
 */

export interface ImageUrlOptions {
  maxWidth?: number
  apiKey?: string
}

interface RawParam {
  key: string
  value: string
}

/** 条目图路由判定：与旧 withImageWidth 的守卫同口径（路径含 /Items/ 与 /Images/） */
export function isEmbyItemImage(url: string): boolean {
  return url.includes('/Items/') && url.includes('/Images/')
}

function splitUrl(raw: string): { path: string; params: RawParam[]; hash: string } {
  let hash = ''
  let rest = raw
  const hi = rest.indexOf('#')
  if (hi >= 0) {
    hash = rest.slice(hi)
    rest = rest.slice(0, hi)
  }
  let query = ''
  const qi = rest.indexOf('?')
  if (qi >= 0) {
    query = rest.slice(qi + 1)
    rest = rest.slice(0, qi)
  }
  const params: RawParam[] = []
  for (const part of query.split('&')) {
    if (!part) continue
    const ei = part.indexOf('=')
    params.push(ei >= 0 ? { key: part.slice(0, ei), value: part.slice(ei + 1) } : { key: part, value: '' })
  }
  return { path: rest, params, hash }
}

function joinUrl(path: string, params: RawParam[], hash: string): string {
  const q = params.map((p) => `${p.key}=${p.value}`).join('&')
  return `${path}${q ? `?${q}` : ''}${hash}`
}

function findParam(params: RawParam[], key: string): string | undefined {
  const hit = params.find((p) => p.key === key)
  return hit ? hit.value : undefined
}

function compareParams(a: RawParam, b: RawParam): number {
  if (a.key !== b.key) return a.key < b.key ? -1 : 1
  if (a.value === b.value) return 0
  return a.value < b.value ? -1 : 1
}

/**
 * 把一条图片地址规整成统一的确定性形态。
 *
 * - 条目图：参数固定按 maxWidth → format → api_key → 其余（按名排序）排列；
 *   format 恒为 webp；既有 maxWidth / api_key（原样编码值）优先，缺省才用 opts 补。
 *   既有 maxWidth 优先是旧 withImageWidth「尊重既有档位不覆盖」的口径。
 * - 非条目图：原样返回（缺 api_key 且给了 opts.apiKey 时补在末尾）。
 */
export function canonicalImageUrl(rawUrl: string, opts: ImageUrlOptions = {}): string {
  if (!rawUrl) return ''
  const { path, params, hash } = splitUrl(rawUrl)
  if (!isEmbyItemImage(path)) {
    if (!opts.apiKey || findParam(params, 'api_key') !== undefined) return rawUrl
    return joinUrl(path, [...params, { key: 'api_key', value: encodeURIComponent(opts.apiKey) }], hash)
  }

  const existingWidth = findParam(params, 'maxWidth')
  const existingWidthNum = existingWidth !== undefined && existingWidth !== '' ? Number(existingWidth) : NaN
  const optWidth = opts.maxWidth && opts.maxWidth > 0 ? Math.round(opts.maxWidth) : 0
  const width =
    Number.isFinite(existingWidthNum) && existingWidthNum > 0
      ? String(Math.round(existingWidthNum))
      : optWidth > 0
        ? String(optWidth)
        : ''
  const apiKey = findParam(params, 'api_key') ?? (opts.apiKey ? encodeURIComponent(opts.apiKey) : '')

  const ordered: RawParam[] = []
  if (width) ordered.push({ key: 'maxWidth', value: width })
  ordered.push({ key: 'format', value: 'webp' })
  if (apiKey) ordered.push({ key: 'api_key', value: apiKey })
  const rest = params
    .filter((p) => p.key !== 'maxWidth' && p.key !== 'format' && p.key !== 'api_key')
    .sort(compareParams)
  ordered.push(...rest)
  return joinUrl(path, ordered, hash)
}

/** 比较用的规范化键：去掉首尾空白，所有查询参数按名排序（只看「是不是同一张图」） */
export function imageUrlCompareKey(rawUrl: string | null | undefined): string {
  const s = (rawUrl || '').trim()
  if (!s) return ''
  const { path, params, hash } = splitUrl(s)
  return joinUrl(path, [...params].sort(compareParams), hash)
}

/**
 * 两条图片地址是否指向同一资源（忽略首尾空白与参数顺序差异）。
 * StreamPosterCard 的 watch(props.image) 靠它判断「地址没实质变化就不复位 loaded」。
 */
export function sameImageUrl(a: string | null | undefined, b: string | null | undefined): boolean {
  return imageUrlCompareKey(a) === imageUrlCompareKey(b)
}
