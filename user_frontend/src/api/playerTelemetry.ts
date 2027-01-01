/**
 * 网页播放器客户端失败诊断上报（线 5，2026-12-30）+ 播放量测
 * （包 A，2026-12-31，落库与门槛见后端 internal/biz/player_gate.go）。
 *
 * 同源 POST /api/user/player/client-error（后端 internal/biz/player_client_error.go）：
 *   - legacy 诊断只在关键失败点报一条：L1 remux 失败回落 / 起播超时 /
 *     15s 停滞看门狗 / fatal media error / 音频 WASM 解码扩展加载失败；
 *   - 量测以 attempt 为单位：attempt_started + 唯一终态
 *     success/failure/abandoned/gate_blocked，attemptId 串联；
 *     success 口径 = 首帧已呈现 + playing + 播放时钟真实前进 ≥0.5s
 *     （PlayerAttemptTracker 钉死，seek 跳变不计）；audioOk /
 *     frameSource 单列，不参与 success 判定；
 *   - 传输优先 navigator.sendBeacon（页面即将隐藏/卸载也能发出去），返回 false
 *     或不可用时回落 fetch(..., { keepalive: true })；两条路对失败一律静默，
 *     绝不抛异常、绝不阻断播放或回落（诊断永远不挡播放）；
 *   - 同一次页面会话里，同一 (itemId, event, reason) 只报一次（去重表有上限）；
 *   - sendBeacon 带不了 Authorization 头：beacon 路把门户 access_token 放进
 *     body.token（服务端只用来鉴权、绝不落日志）；fetch 路走标准 Authorization 头；
 *   - 载荷字段严格白名单 + 截断（与后端字段表一一对应）：itemId / mediaSourceId ≤64、
 *     pipeline ∈ remux|softdecode|native|audio_transcode（量测事件另许
 *     unknown = 管线未定）、
 *     event ∈ remux_fallback|start_timeout|stall_timeout|media_error|wasm_load_fail
 *     ∪ attempt_started|success|failure|abandoned|gate_blocked、
 *     reason ≤256、elapsedMs 夹到 [0, 1h]、appVersion ≤32、ua ≤256；
 *     量测字段 attemptId（8..64 URL 安全字符）/ firstFrameMs /
 *     audioOk（可空=未知）/ frameSource 只在带值时进载荷，
 *     legacy 载荷形状不变。
 */
import { checkPlaybackPrewarmHit } from '@/utils/playbackPrewarm'

/** unknown 只许量测事件用（attempt_started 时管线未定，后端把关） */
export type PlayerTelemetryPipeline =
  | 'remux'
  | 'softdecode'
  | 'native'
  | 'audio_transcode'
  | 'unknown'

export type PlayerTelemetryEvent =
  | 'remux_fallback'
  | 'start_timeout'
  | 'stall_timeout'
  | 'media_error'
  | 'wasm_load_fail'

/** 量测事件：attempt_started 非终态，其余为唯一终态 */
export type PlayerAttemptEvent =
  | 'attempt_started'
  | 'success'
  | 'failure'
  | 'abandoned'
  | 'gate_blocked'

export type PlayerAnyTelemetryEvent = PlayerTelemetryEvent | PlayerAttemptEvent

/** 首帧信号来源（单列统计，不参与 success 判定） */
export type PlayerFrameSource = 'rvfc' | 'ready_state' | 'soft_first_video' | 'unknown'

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
  event: PlayerAnyTelemetryEvent
  reason?: string | null
  elapsedMs?: number | null
  /** 缺省读 index.html 的 build-id（与 utils/versionGuard.readOwnBuildId 同一 meta 源） */
  appVersion?: string | null
  /** 量测 attempt 串联 id（量测事件必填；legacy 带上则诊断挂到 attempt 行） */
  attemptId?: string | null
  /** 首帧耗时 ms（attempt 开始 → 首帧呈现；success 必带） */
  firstFrameMs?: number | null
  /** 音频是否正常：true/false/未知（null 或缺省 = 无法判定） */
  audioOk?: boolean | null
  frameSource?: PlayerFrameSource | null
  /** 起播预热是否命中（详情打开预热 accepted 且目标集一致；
   *  量测事件恒带 true/false 做对照，legacy 不带 = 未知） */
  prewarmHit?: boolean | null
}

export interface PlayerClientErrorPayload {
  itemId: string
  mediaSourceId: string
  pipeline: PlayerTelemetryPipeline
  event: PlayerAnyTelemetryEvent
  reason: string
  elapsedMs: number
  appVersion: string
  attemptId?: string
  firstFrameMs?: number
  audioOk?: boolean
  frameSource?: PlayerFrameSource
  prewarmHit?: boolean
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

/** attemptId 形状（与后端 playerAttemptIDRe 同口径） */
const ATTEMPT_ID_RE = /^[A-Za-z0-9_-]{8,64}$/

/** 载荷构造（纯函数）：白名单字段 + 清洗 + 截断。量测字段只在
 *  带合法值时进载荷，legacy 载荷形状与量测上线前逐字一致。 */
export function buildPlayerClientErrorPayload(
  input: PlayerClientErrorInput,
): PlayerClientErrorPayload {
  const payload: PlayerClientErrorPayload = {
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
  const attemptId = cleanText(input.attemptId, PLAYER_TELEMETRY_LIMITS.id)
  if (ATTEMPT_ID_RE.test(attemptId)) payload.attemptId = attemptId
  if (typeof input.firstFrameMs === 'number' && Number.isFinite(input.firstFrameMs)) {
    payload.firstFrameMs = clampElapsedMs(input.firstFrameMs)
  }
  if (typeof input.audioOk === 'boolean') payload.audioOk = input.audioOk
  if (typeof input.prewarmHit === 'boolean') payload.prewarmHit = input.prewarmHit
  if (
    input.frameSource === 'rvfc' ||
    input.frameSource === 'ready_state' ||
    input.frameSource === 'soft_first_video' ||
    input.frameSource === 'unknown'
  ) {
    payload.frameSource = input.frameSource
  }
  return payload
}

/** 去重键：legacy 同 (itemId, event, reason) 只报一次；带
 *  attemptId 时按 attempt 隔离——同片重播是新 attempt，不许被
 *  上一次的同名事件去重掉（否则门槛样本系统性少计）。 */
export function playerTelemetryDedupeKey(
  p: Pick<PlayerClientErrorPayload, 'itemId' | 'event' | 'reason' | 'attemptId'>,
): string {
  return p.attemptId
    ? `${p.attemptId}\u0000${p.event}\u0000${p.reason}`
    : `${p.itemId}\u0000${p.event}\u0000${p.reason}`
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

// ———— 播放量测 attempt tracker（包 A） ————

/** success 所需的播放时钟真实前进量（秒）：首帧 + playing +
 *  前进 ≥0.5s 三者齐备才算成功，缺一不算。 */
export const PLAYER_ATTEMPT_SUCCESS_ADVANCE_SECONDS = 0.5
/** attempt 观察上限：等转存 180s + 起播看门狗 60s 之外再留余量；
 *  超过仍无终态判 failure(attempt_deadline)，不让 attempt 悬空
 *  变成 incomplete 污染样本完整性。 */
export const PLAYER_ATTEMPT_DEADLINE_MS = 360_000

/** 新 attempt id：优先 crypto.randomUUID，回退时间戳+随机串；
 *  形状恒满足后端 ATTEMPT_ID_RE。 */
export function newPlayerAttemptId(): string {
  try {
    const c = (globalThis as { crypto?: { randomUUID?: () => string } }).crypto
    if (c && typeof c.randomUUID === 'function') return c.randomUUID()
  } catch {
    /* 落回退串 */
  }
  return `att-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`
}

/** HTTP 状态是否属门禁拦截（无订阅/无资格/未登录）：这类
 *  attempt 记 gate_blocked 单列剔除，不算播放失败。 */
export function isGateBlockedStatus(status: unknown): boolean {
  return status === 401 || status === 403
}

/** tracker 的一次采样（视图层每 ~100ms 喂一次，终态后停喂）。
 *  纯数据进、事件出，node 可直测，不挂 DOM。 */
export interface PlayerAttemptSample {
  /** 视图 phase：preparing/playing/error/unsupported/… */
  phase: string
  /** 播放时钟秒（原生 currentTime / 软解 onTime 同口径） */
  clockSeconds: number
  paused: boolean
  /** 首帧是否已呈现（视图按管线判定：软解 onFirstVideo 后 phase
   *  playing；原生/remux readyState≥2 且有画面尺寸） */
  firstFrame: boolean
  frameSource?: PlayerFrameSource | null
  pipeline?: PlayerTelemetryPipeline | null
  mediaSourceId?: string | null
  audioOk?: boolean | null
  /** 播完（短片时钟前进不足 0.5s 也算成功的前提：首帧+playing 已见） */
  ended?: boolean
  /** phase 进 error/unsupported 时的人话原因（截断后上报） */
  reason?: string | null
}

export interface PlayerAttemptTrackerOptions {
  /** 事件出口：缺省走 reportPlayerClientError（beacon/fetch 同路） */
  send?: (input: PlayerClientErrorInput) => boolean
  now?: () => number
  newId?: () => string
}

interface ActiveAttempt {
  attemptId: string
  itemId: string
  mediaSourceId: string
  startedAt: number
  firstFrameAt: number | null
  frameSource: PlayerFrameSource | null
  playingSeen: boolean
  lastClock: number | null
  advancedSeconds: number
  pipeline: PlayerTelemetryPipeline
  audioOk: boolean | null
  /** 起播预热命中（begin 时按详情预热标记判定，恒 boolean 做对照） */
  prewarmHit: boolean
  terminal: boolean
}

/**
 * 一次网页播放 attempt 的量测状态机。
 *
 * 生命周期：begin（发 attempt_started）→ observe 采样推进 →
 * 唯一终态 success/failure/abandoned/gate_blocked 之一。
 * 路由回落（remux→软解等）不换 attempt：回落是同一 attempt 的
 * 内部过程，最终播起来就是 success。换版本/切集/重试是新
 * attempt（begin forceNew 或 item 变化时旧 attempt 先记
 * abandoned，除非已终态）。
 */
export class PlayerAttemptTracker {
  private readonly send: (input: PlayerClientErrorInput) => boolean
  private readonly now: () => number
  private readonly newId: () => string
  private active: ActiveAttempt | null = null

  constructor(opts: PlayerAttemptTrackerOptions = {}) {
    this.send = opts.send ?? ((input) => reportPlayerClientError(input))
    this.now = opts.now ?? (() => Date.now())
    this.newId = opts.newId ?? newPlayerAttemptId
  }

  /** 当前 attempt id（无/已终态为 ''）：legacy 诊断挂行用。 */
  get attemptId(): string {
    return this.active && !this.active.terminal ? this.active.attemptId : ''
  }

  get isActive(): boolean {
    return !!this.active && !this.active.terminal
  }

  /**
   * 开始一次 attempt。同 item 且未终态时复用（等转存后 start()
   * 重进、一起看 requestStart 重入不许重复计数，首帧耗时从
   * 首次 begin 起算）；forceNew 或换 item 时旧 attempt 未终态
   * 先记 abandoned 再开新 attempt。
   */
  begin(input: { itemId: string; mediaSourceId?: string | null; forceNew?: boolean }): string {
    const cur = this.active
    if (cur && !cur.terminal && !input.forceNew && cur.itemId === input.itemId) {
      if (input.mediaSourceId) cur.mediaSourceId = input.mediaSourceId
      return cur.attemptId
    }
    if (cur && !cur.terminal) this.finish('abandoned', 'superseded')
    const attempt: ActiveAttempt = {
      attemptId: this.newId(),
      itemId: input.itemId,
      mediaSourceId: input.mediaSourceId || '',
      startedAt: this.now(),
      firstFrameAt: null,
      frameSource: null,
      playingSeen: false,
      lastClock: null,
      advancedSeconds: 0,
      pipeline: 'unknown',
      audioOk: null,
      prewarmHit: checkPlaybackPrewarmHit(input.itemId),
      terminal: false,
    }
    this.active = attempt
    this.emit(attempt, 'attempt_started', '')
    return attempt.attemptId
  }

  /** 喂一次采样：推进首帧/时钟，命中终态条件即发终态。 */
  observe(sample: PlayerAttemptSample): void {
    const a = this.active
    if (!a || a.terminal) return
    if (sample.pipeline && sample.pipeline !== 'unknown') a.pipeline = sample.pipeline
    if (sample.mediaSourceId) a.mediaSourceId = sample.mediaSourceId
    if (typeof sample.audioOk === 'boolean') a.audioOk = sample.audioOk

    if (sample.phase === 'error') {
      this.finish('failure', sample.reason || 'phase_error')
      return
    }
    if (sample.phase === 'unsupported') {
      // 解码不支持/4K 护栏/HLS 不支持是能力门禁，不是播放失败：
      // gate_blocked 单列剔除，reason 前缀与权益门禁区分。
      this.finish('gate_blocked', `decode_unsupported:${sample.reason || ''}`)
      return
    }
    if (this.now() - a.startedAt > PLAYER_ATTEMPT_DEADLINE_MS) {
      this.finish('failure', 'attempt_deadline')
      return
    }

    if (sample.firstFrame && a.firstFrameAt === null) {
      a.firstFrameAt = this.now()
      a.frameSource = sample.frameSource || 'unknown'
    }
    const playing = sample.phase === 'playing' && !sample.paused
    if (playing) a.playingSeen = true

    // 时钟前进量：只累积小步正增量（采样间隔 ~100ms、倍速上限
    // 内单步远小于 1s）；seek/续播定位的大跳变只重置基线不计数，
    // 倒退（一起看对齐）同样只重置基线。
    const clock = sample.clockSeconds
    if (playing && Number.isFinite(clock)) {
      if (a.lastClock !== null) {
        const delta = clock - a.lastClock
        if (delta > 0 && delta <= 1) a.advancedSeconds += delta
      }
      a.lastClock = clock
    } else if (!playing) {
      // 暂停/准备期时钟不动或被定位：基线作废，恢复 playing 后
      // 从新位置重新累积，不把暂停期间的定位算成前进。
      a.lastClock = null
    }

    if (
      a.firstFrameAt !== null &&
      a.playingSeen &&
      (a.advancedSeconds >= PLAYER_ATTEMPT_SUCCESS_ADVANCE_SECONDS || sample.ended)
    ) {
      this.finish('success', '')
    }
  }

  /** 外部终态：abandoned（卸载/切集/pagehide）/ gate_blocked
   *  （权益门禁 HTTP 401/403）/ failure（显式判死）。已终态
   *  或无 attempt 时是空操作。 */
  terminate(event: 'abandoned' | 'gate_blocked' | 'failure', reason: string): void {
    if (!this.active || this.active.terminal) return
    this.finish(event, reason)
  }

  private finish(event: PlayerAttemptEvent, reason: string): void {
    const a = this.active
    if (!a || a.terminal) return
    a.terminal = true
    this.emit(a, event, reason)
  }

  private emit(a: ActiveAttempt, event: PlayerAttemptEvent, reason: string): void {
    try {
      this.send({
        itemId: a.itemId,
        mediaSourceId: a.mediaSourceId,
        pipeline: a.pipeline,
        event,
        reason,
        elapsedMs: this.now() - a.startedAt,
        attemptId: a.attemptId,
        firstFrameMs: a.firstFrameAt !== null ? a.firstFrameAt - a.startedAt : null,
        audioOk: a.audioOk,
        frameSource: a.frameSource,
        prewarmHit: a.prewarmHit,
      })
    } catch {
      /* 量测永远不挡播放 */
    }
  }
}
