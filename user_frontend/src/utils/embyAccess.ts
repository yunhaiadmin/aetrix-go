/**
 * Emby 协议面（/emby/*）与门户会话面（/api/*）的 401 语义分流。
 *
 * 背景（2026-12-27 线上事故）：未开通订阅的账号没有 Emby 账号 / Emby token，
 * 账号卡（GET /api/user/emby/server）下发 `view_permission.granted=false`、
 * `emby_api_key=""`，此后所有 /emby/* 请求都回 401 `{"detail":"Invalid access token"}`。
 * 此前 api/index.ts 的响应拦截器把任何 401 都当成门户登录过期：先调
 * /api/user/auth/refresh（200，会话其实完全有效），重放再 401，最后用
 * toUserMessage(401) 显示「登录已过期，请重新登录后继续」——真因是未开通，
 * 却被误报成登录过期，而且详情页只给一个「重试」按钮。
 *
 * 本模块是纯函数（不摸 DOM、不依赖 api 模块），node 单测直接 import：
 * - isEmbyProtocolUrl：按请求 URL 识别 Emby 协议端点（相对 /emby/... 或
 *   绝对 http(s)://.../emby/...，分离部署时 EA 地址可能带前缀域名）；
 * - isEmbyUnauthorizedError：api/emby.ts 给 Emby 401 归类的兜底异常标记；
 * - classifyStreamLoadError：流媒体页加载失败 → UI 状态分类（未开通 /
 *   真·登录过期 / Emby 暂时不可用 / 其他）。
 */

/** api/emby.ts 抛出的 Emby 侧 401 归类错误码（不参与门户会话刷新） */
export const EMBY_UNAUTHORIZED_CODE = 'EMBY_UNAUTHORIZED'

/** 请求 URL 是否指向 Emby 兼容协议端点（/emby/*） */
export function isEmbyProtocolUrl(url: unknown): boolean {
  if (typeof url !== 'string' || !url) return false
  let path = url
  if (/^https?:\/\//i.test(url)) {
    try {
      path = new URL(url).pathname
    } catch {
      return false
    }
  }
  return path === '/emby' || path.startsWith('/emby/')
}

/** 请求配置是否指向 Emby 协议端点（错误对象上的 config.url） */
export function isEmbyProtocolRequest(config: unknown): boolean {
  const url = (config as { url?: unknown } | null | undefined)?.url
  return isEmbyProtocolUrl(url)
}

/** 是否是 Emby 协议 401 的错误（含 api/emby.ts 归类后的兜底异常） */
export function isEmbyProtocolError(err: unknown): boolean {
  const e = err as
    | { response?: { status?: number }; config?: unknown; code?: unknown; isEmbyUnauthorized?: unknown }
    | null
    | undefined
  if (!e) return false
  if (e.isEmbyUnauthorized === true || e.code === EMBY_UNAUTHORIZED_CODE) return true
  return e.response?.status === 401 && isEmbyProtocolRequest(e.config)
}

/** 是否是 Emby 协议 401（只看 HTTP 响应，不看兜底异常） */
export function isEmbyProtocol401(err: unknown): boolean {
  const e = err as { response?: { status?: number }; config?: unknown } | null | undefined
  return !!e && e.response?.status === 401 && isEmbyProtocolRequest(e.config)
}

/** 是否是门户 /api/* 的 401（真·会话过期判定的输入） */
export function isPortal401(err: unknown): boolean {
  const e = err as { response?: { status?: number }; config?: unknown } | null | undefined
  if (!e || e.response?.status !== 401) return false
  return !isEmbyProtocolRequest(e.config)
}

export type StreamLoadErrorKind = 'none' | 'not_subscribed' | 'session_expired' | 'emby_unavailable' | 'other'

interface EmbyClassifiedError {
  isEmbyUnauthorized?: unknown
  embyAccess?: unknown
  response?: { status?: number }
  config?: unknown
}

/**
 * 流媒体页（详情等）加载失败分类：
 * - 未开通/无片库权限：Emby 401 且账号卡 granted=false → not_subscribed；
 * - Emby 侧 token 被拒但账号卡声称有权限 → emby_unavailable（给重试，不报登录过期）；
 * - 门户 /api/* 401 → session_expired（给「重新登录」+ redirect 回原页）；
 * - 其余 → other（保留重试）。
 */
export function classifyStreamLoadError(err: unknown): StreamLoadErrorKind {
  if (!err) return 'other'
  const e = err as EmbyClassifiedError
  if (e.isEmbyUnauthorized === true || e.embyAccess != null) {
    if (e.embyAccess === 'denied') return 'not_subscribed'
    return 'emby_unavailable'
  }
  if (isPortal401(err)) return 'session_expired'
  if (isEmbyProtocolError(err)) return 'not_subscribed'
  return 'other'
}
