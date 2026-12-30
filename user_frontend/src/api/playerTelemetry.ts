/**
 * 网页播放器客户端失败诊断上报（线 5，2026-12-30）。
 *
 * 同源 POST /api/user/player/client-error（后端 internal/biz/player_client_error.go）：
 *   - 只在关键失败点报一条：L1 remux 失败回落 / 起播超时 / 15s 停滞看门狗 /
 *     fatal media error / 音频 WASM 解码扩展加载失败；
 *   - 传输优先 navigator.sendBeacon（页面即将隐藏/卸载也能发出去），返回 false
 *     或不可用时回落 fetch(..., { keepalive: true })；两条路对失败一律静默，
 *     绝不抛异常、绝不阻断播放或回落（诊断永远不挡播放）；
 *   - 同一次页面会话里，同一 (itemId, event, reason) 只报一次（去重表有上限）；
 *   - sendBeacon 带不了 Authorization 头：beacon 路把门户 access_token 放进
 *     body.token（服务端只用来鉴权、绝不落日志）；fetch 路走标准 Authorization 头；
 *   - 载荷字段严格白名单 + 截断（与后端字段表一一对应）：itemId / mediaSourceId ≤64、
 *     pipeline ∈ remux|softdecode|native|audio_transcode、
 *     event ∈ remux_fallback|start_timeout|stall_timeout|media_error|wasm_load_fail、
 *     reason ≤256、elapsedMs 夹到 [0, 1h]、appVersion ≤32、ua ≤256。
 */

export type PlayerTelemetryPipeline = 'remux' | 'softdecode' | 'native' | 'audio_transcode'

export type PlayerTelemetryEvent =
  | 'remux_fallback'
  | 'start_timeout'
  | 'stall_timeout'
  | 'media_error'
  | 'wasm_load_fail'

export const PLAYER_CLIENT_ERROR_URL = '/api/user/player/client-error'

export const PLAYER_TELEMETRY_LIMITS = {
  id: 64,
  reason: 256,
  ua: 256,
  appVersion: 32,
  elapsedMsMax: 3_600_000,
} as const

export interface PlayerClientErrorInput {
  /** 条目 id（Emby item id，不是 URL/token；可空） */
  itemId?: string | null
  /** 媒体源 id（EmbyMediaSource.Id；可空） */
  mediaSourceId?: string | null
  pipeline: PlayerTelemetryPipeline
  event: PlayerTelemetryEvent
  reason?: string | null
  elapsedMs?: number | null
  /** 缺省读 index.html 的 build-id（与 utils/versionGuard.readOwnBuildId 同一 meta 源） */
  appVersion?: string | null
}

export interface PlayerClientErrorPayload {
  itemId: string
  mediaSourceId: string
  pipeline: PlayerTelemetryPipeline
  event: PlayerTelemetryEvent
  reason: string
  elapsedMs: number
  appVersion: string
}

/** 已报过的去重键（同一次页面会话内有效） */
const reported = new Set<string>()
/** 去重表上限：一场长会话反复切集也不让它无限涨 */
const MAX_REPORTED_KEYS = 120

/** 去控制字符（含换行/制表符/U+2028 等）+ 按字符（码点）截断；与后端清洗同口径 */
function cleanText(raw: unknown, max: number): string {
  if (typeof raw !== 'string' || raw === '') return ''
  // eslint-disable-next-line no-control-regex
  const flat = raw.replace(/[\u0000-\u001f\u007f\u2028\u2029\ufeff]+/g, ' ').trim()
  const chars = Array.from(flat)
  return chars.length > max ? chars.slice(0, max).join('') : flat
}

/** elapsedMs 口径：非数字/NaN → 0；负数 → 0；超大 → 1h；四舍五入取整 */
export function clampElapsedMs(v: unknown): number {
  if (typeof v !== 'number' || !Number.isFinite(v)) return 0
  return Math.min(PLAYER_TELEMETRY_LIMITS.elapsedMsMax, Math.max(0, Math.round(v)))
}

/** 自身 build-id：与 utils/versionGuard.readOwnBuildId 同口径（读 index.html 的
 *  <meta name="build-id">，占位符未替换视同没有）。不直接 import versionGuard：
 *  让本模块零依赖（不进 chunk 拖带 chunkRecovery/useToast），node 可直测。 */
function ownAppVersion(): string {
  try {
    if (typeof document === 'undefined') return ''
    const content =
      document.querySelector('meta[name="build-id"]')?.getAttribute('content')?.trim() ?? ''
    return content === '%BUILD_ID%' ? '' : content
  } catch {
    return ''
  }
}

function ownUserAgent(): string {
  try {
    return typeof navigator !== 'undefined' && typeof navigator.userAgent === 'string'
      ? navigator.userAgent
      : ''
  } catch {
    return ''
  }
}

function accessToken(): string {
  try {
    if (typeof localStorage === 'undefined') return ''
    return localStorage.getItem('access_token') || ''
  } catch {
    return ''
  }
}

/** 载荷构造（纯函数）：白名单字段 + 清洗 + 截断。 */
export function buildPlayerClientErrorPayload(
  input: PlayerClientErrorInput,
): PlayerClientErrorPayload {
  return {
    itemId: cleanText(input.itemId, PLAYER_TELEMETRY_LIMITS.id),
    mediaSourceId: cleanText(input.mediaSourceId, PLAYER_TELEMETRY_LIMITS.id),
    pipeline: input.pipeline,
    event: input.event,
    reason: cleanText(input.reason, PLAYER_TELEMETRY_LIMITS.reason),
    elapsedMs: clampElapsedMs(input.elapsedMs),
    appVersion: cleanText(
      input.appVersion ?? ownAppVersion(),
      PLAYER_TELEMETRY_LIMITS.appVersion,
    ),
  }
}

/** 去重键：同一次播放同一 (itemId, event, reason) 只报一次 */
export function playerTelemetryDedupeKey(
  p: Pick<PlayerClientErrorPayload, 'itemId' | 'event' | 'reason'>,
): string {
  return `${p.itemId}\u0000${p.event}\u0000${p.reason}`
}

function sendWithFetch(body: Record<string, unknown>, token: string): boolean {
  try {
    if (typeof fetch !== 'function') return false
    const headers: Record<string, string> = { 'Content-Type': 'application/json' }
    if (token) headers.Authorization = `Bearer ${token}`
    const p = fetch(PLAYER_CLIENT_ERROR_URL, {
      method: 'POST',
      keepalive: true,
      headers,
      body: JSON.stringify(body),
    })
    // 网络失败/5xx 一律吞掉：诊断不挡播放（避免未处理的 Promise 拒绝）
    if (p && typeof p.catch === 'function') p.catch(() => {})
    return true
  } catch {
    return false
  }
}

/**
 * 上报一条播放器客户端失败。返回值只表示「这次是否真的发出了一条」（被去重 /
 * 被拦掉为 false），调用方不需要、也不应该据此改播放行为。绝不抛异常。
 */
export function reportPlayerClientError(input: PlayerClientErrorInput): boolean {
  try {
    const payload = buildPlayerClientErrorPayload(input)
    const key = playerTelemetryDedupeKey(payload)
    if (reported.has(key)) return false
    if (reported.size >= MAX_REPORTED_KEYS) reported.clear()
    reported.add(key)

    const token = accessToken()
    // beacon 路：token 进 body（sendBeacon 不能带自定义头），服务端只鉴权不记日志。
    const beaconBody = JSON.stringify({
      ...payload,
      ua: cleanText(ownUserAgent(), PLAYER_TELEMETRY_LIMITS.ua),
      ...(token ? { token } : {}),
    })
    try {
      if (
        typeof navigator !== 'undefined' &&
        typeof navigator.sendBeacon === 'function' &&
        typeof Blob !== 'undefined'
      ) {
        const blob = new Blob([beaconBody], { type: 'application/json' })
        if (navigator.sendBeacon(PLAYER_CLIENT_ERROR_URL, blob)) return true
      }
    } catch {
      /* beacon 失败落 fetch 路 */
    }
    // fetch keepalive 路：token 回标准 Authorization 头，body 不带 token。
    return sendWithFetch({ ...payload, ua: cleanText(ownUserAgent(), PLAYER_TELEMETRY_LIMITS.ua) }, token)
  } catch {
    return false
  }
}

/** 仅测试用：清空去重表（模拟新一次页面会话）。 */
export function __resetPlayerTelemetryForTest(): void {
  reported.clear()
}

// ———— 失败归类（纯函数，视图层据此选 event） ————

/** 音频 WASM 解码扩展（@mediabunny/ac3|dts|truehd）加载/初始化失败：
 *  mseRemuxPlayer → audioWasmDecoders 抛出的错误文本带「音频解码扩展」/「@mediabunny/」。 */
export function isAudioWasmLoadFailure(reason: string): boolean {
  return /音频解码扩展|@mediabunny\//.test(reason || '')
}

/** 起播超时类原因：remux 的「起播超时（30s）/ MediaSource 打开超时」、
 *  软解首帧 deadline（原始错误带 timeout）、原生 30s 探测等。 */
export function isStartTimeoutReason(reason: string): boolean {
  return /超时|timeout/i.test(reason || '')
}

/** L1 remux 回落归类：WASM 解码扩展加载失败 > 15s 停滞看门狗 > 起播超时 > 普通回落。 */
export function classifyRemuxFailure(
  stage: 'start' | 'mid' | 'stall',
  reason: string,
): PlayerTelemetryEvent {
  if (isAudioWasmLoadFailure(reason)) return 'wasm_load_fail'
  if (stage === 'stall') return 'stall_timeout'
  if (stage === 'start' && isStartTimeoutReason(reason)) return 'start_timeout'
  return 'remux_fallback'
}

/** 把 <video>.error 收敛成一行可上报的 reason（MEDIA_ERR code=N + message） */
export function mediaErrorReason(err: { code?: number; message?: string } | null | undefined): string {
  if (!err) return ''
  const code = typeof err.code === 'number' ? err.code : 0
  const msg = typeof err.message === 'string' ? err.message.trim() : ''
  return msg ? `MEDIA_ERR code=${code} ${msg}` : `MEDIA_ERR code=${code}`
}
