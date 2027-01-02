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
 * 2026-12-30 补齐：网页端图片 URL 一律走门户同源相对路径 `/emby/...`（不拼账号卡
 * base_url 的 cdn.aetrix.love 之类的公网 Emby 域名），绝对地址只取 pathname 规整为
 * 相对路径，同源 Cookie 才能真正带上。
 * 条目图固定口径：
 *   ?maxWidth=<档位>&format=webp[&其余参数按名排序]
 * 若输入 URL 上残留了旧的 api_key（例如历史地址或后端下发的旧串），一律剥掉。
 *
 * 2026-12-30 档位收口：maxWidth 统一吸附到后端 EMBY_THUMB_WIDTHS 默认阶梯
 * （160/240/320/400/600/640/1280，同 internal/readapi/imageops.go snapWidth），
 * 消灭 440/456/480/520 等各占一个 URL/CF 缓存键的碎片。
 */

export interface ImageUrlOptions {
  maxWidth?: number
  /**
   * 图片版本 tag（库封面的 mtime / 虚拟 vb- tag）：带上后封面轮换
   * 换新 URL，浏览器/CF 不再拿旧缓存图（库封面 URL 本身稳定且
   * public max-age=86400）。条目图 tag='1' 由调用方不传，避免全站
   * URL 变更。输出位置固定在 maxWidth/format 之后与其余参数按名
   * 排序；与 URL 里既有 tag 冲突时以 opts.tag 为准（只留一个）。
   */
  tag?: string
}

/** 图片宽度档位：与后端 EMBY_THUMB_WIDTHS 默认阶梯逐字对齐 */
export const IMAGE_WIDTH_LADDER: readonly number[] = [160, 240, 320, 400, 600, 640, 1280]

/**
 * 把请求宽度吸附到后端阶梯：取 ≥ 请求宽度的最小档，超过最大档取最大档
 * （与 internal/readapi/imageops.go snapWidth 同口径）。非正数返回 0（不输出 maxWidth）。
 */
export function snapImageWidth(width: number): number {
  const v = Math.round(width)
  if (!(v > 0)) return 0
  for (const w of IMAGE_WIDTH_LADDER) {
    if (w >= v) return w
  }
  return IMAGE_WIDTH_LADDER[IMAGE_WIDTH_LADDER.length - 1]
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

/**
 * 把跨源 Emby 图片地址规整为门户同源相对路径：网页端图片必须打当前门户域名
 * 才能带上 Path=/emby 的 HttpOnly Cookie（以及共享 CF 边缘缓存）。
 *
 * 兼容的输入形态：
 *   - 绝对地址 `https://<host>/emby/...` → `/emby/...`
 *   - 绝对地址 `https://<host>/Items/...`、`https://<host>/Persons/...`（无 /emby 前缀）
 *     → 裸根相对路径，nginx 裸根 readapi 正则同样可用
 *   - 协议相对 `//<host>/emby/...`（或 `//<host>/Items|Persons/...`）→ 同源相对路径
 * 其它外链（TMDB 等）与非法 URL 原样返回，交给调用方兜底。
 */
function sameOriginEmbyPath(path: string): string {
  let candidate = ''
  if (/^https?:\/\//i.test(path)) {
    try {
      candidate = new URL(path).pathname
    } catch {
      /* 非法 URL 原样返回，交给调用方兜底 */
      return path
    }
  } else if (path.startsWith('//')) {
    try {
      candidate = new URL(`https:${path}`).pathname
    } catch {
      return path
    }
  } else {
    return path
  }
  if (candidate.startsWith('/emby/')) return candidate
  if (isEmbyImageUrl(candidate)) return candidate
  return path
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
 * - Emby 图片：绝对地址的 `/emby/...` 部分一律改走门户同源相对路径；
 *   任何 `api_key` 参数都被剥掉（靠同源 HttpOnly Cookie 鉴权）。
 * - 条目图：参数固定按 maxWidth → format=webp → 其余（按名排序）；
 *   format 恒为 webp；既有 maxWidth 优先，缺省用 opts.maxWidth；两者都先
 *   吸附到后端阶梯（160/240/320/400/600/640/1280）再输出。
 * - 其它 Emby 图片（如人物图 /Persons/.../Images/...）：只规整同源路径、剥掉
 *   api_key，不加 format / maxWidth。
 * - 外部图床（TMDB 等）：原样返回，绝不拼 api_key。
 */
export function canonicalImageUrl(rawUrl: string, opts: ImageUrlOptions = {}): string {
  if (!rawUrl) return ''
  const split = splitUrl(rawUrl)
  const path = sameOriginEmbyPath(split.path)
  const { params, hash } = split

  if (!isEmbyItemImage(path)) {
    if (!isEmbyImageUrl(path)) return rawUrl
    // 非条目图的 Emby 图片（人物图等）：同源路径 + 剥 api_key，不加 format / maxWidth。
    const rest = params.filter((p) => p.key !== 'api_key')
    return joinUrl(path, rest, hash)
  }

  const existingWidth = findParam(params, 'maxWidth')
  const existingWidthNum = existingWidth !== undefined && existingWidth !== '' ? Number(existingWidth) : NaN
  const optWidth = opts.maxWidth && opts.maxWidth > 0 ? opts.maxWidth : 0
  const rawWidth =
    Number.isFinite(existingWidthNum) && existingWidthNum > 0 ? existingWidthNum : optWidth
  const snappedWidth = rawWidth > 0 ? snapImageWidth(rawWidth) : 0
  const width = snappedWidth > 0 ? String(snappedWidth) : ''

  const ordered: RawParam[] = []
  if (width) ordered.push({ key: 'maxWidth', value: width })
  ordered.push({ key: 'format', value: 'webp' })
  const rest = params.filter(
    (p) =>
      p.key !== 'maxWidth' &&
      p.key !== 'format' &&
      p.key !== 'api_key' &&
      !(opts.tag && p.key === 'tag'),
  )
  if (opts.tag) rest.push({ key: 'tag', value: encodeURIComponent(opts.tag) })
  rest.sort(compareParams)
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
