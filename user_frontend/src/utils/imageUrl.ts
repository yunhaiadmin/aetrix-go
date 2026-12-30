/**
 * Emby 图片 URL 的统一构造与规范化。
 *
 * 2026-12-29 前端真按需加载与统一图片 URL：同一张海报曾由两条路径拼出两套参数
 * 顺序（posterUrl ?maxWidth&api_key=… / imageAuthUrl ?api_key&maxWidth），浏览器按
 * URL 全串做缓存键导致重复下载与闪烁；统一成同一套确定性参数顺序。
 *
 * 2026-12-30 治本：网页端图片鉴权改为同源 HttpOnly Cookie（后端 /api 账号卡下发，
 * Path=/emby、HttpOnly、SameSite=Lax，HTTPS 带 Secure），<img> 同源请求自动携带；
 * **图片 URL 不再附带 api_key**，公开库图片全站共享同一份 Cloudflare 边缘缓存。
 * 条目图固定口径：
 *   ?maxWidth=<宽>&format=webp[&其余参数按名排序]
 * 若输入 URL 上残留了旧的 api_key（例如历史地址或后端下发的旧串），一律剥掉。
 *
 * 例外：跨源部署（EA 在另一个域名，浏览器不会带本域 Cookie）由调用方显式传入
 * opts.apiKey 走旧口径回退（api_key 排在 format 之后），保证分离部署不裂图；
 * 同源网页端调用方（emby.ts）不传 apiKey。
 */

export interface ImageUrlOptions {
  maxWidth?: number
  /** 仅跨源（分离部署到别的域名）时显式传入；同源网页端不传 = URL 不带 api_key */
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

/** Emby 图片路由判定（条目图或人物图等 /Images/ 路径，同源请求靠 Cookie 鉴权） */
export function isEmbyImageUrl(url: string): boolean {
  const path = url.split('#')[0].split('?')[0]
  return path.includes('/Images/') && (path.includes('/Items/') || path.includes('/Persons/') || path.startsWith('/emby/'))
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
 * - 条目图：参数固定按 maxWidth → format=webp → [跨源回退时的 api_key] → 其余（按名排序）；
 *   format 恒为 webp；既有 maxWidth（原样编码值）优先，缺省用 opts.maxWidth。
 *   **同源网页端不传 opts.apiKey → 任何 api_key 参数都被剥掉**（靠 HttpOnly Cookie 鉴权）。
 * - 其它 Emby 图片（如人物图 /Persons/.../Images/...）：只剥掉/回退 api_key，不加 format / maxWidth。
 * - 外部图床（TMDB 等）：原样返回，绝不拼 api_key。
 */
export function canonicalImageUrl(rawUrl: string, opts: ImageUrlOptions = {}): string {
  if (!rawUrl) return ''
  const { path, params, hash } = splitUrl(rawUrl)

  if (!isEmbyItemImage(path)) {
    if (!isEmbyImageUrl(path)) return rawUrl
    // 非条目图的 Emby 图片（人物图等）：同源走 Cookie 剥 api_key；跨源回退补 api_key。
    const rest = params.filter((p) => p.key !== 'api_key')
    if (opts.apiKey && findParam(params, 'api_key') === undefined) {
      rest.push({ key: 'api_key', value: encodeURIComponent(opts.apiKey) })
    }
    return joinUrl(path, rest, hash)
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

  const ordered: RawParam[] = []
  if (width) ordered.push({ key: 'maxWidth', value: width })
  ordered.push({ key: 'format', value: 'webp' })
  if (opts.apiKey) {
    const apiKey = findParam(params, 'api_key') ?? encodeURIComponent(opts.apiKey)
    if (apiKey) ordered.push({ key: 'api_key', value: apiKey })
  }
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
