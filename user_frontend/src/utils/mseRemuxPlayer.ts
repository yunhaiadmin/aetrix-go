/**
 * L1 无损 remux 播放引擎适配器（Phase 1）：mediabunny 按 HTTP Range 读远程 MKV/TS，
 * 原样拷贝编码（不重编码）封装成 fragmented MP4，实时写入自有 <video> 的
 * MediaSource / ManagedMediaSource SourceBuffer。
 *
 * 约束（评估报告 §5/§6 Phase 1）：
 *   - 严格动态 import('mediabunny')：本文件顶层不许静态 import 运行时，只有
 *     `import type` 与 loadMediabunny() 里的动态 import，灰度关时零字节加载；
 *   - 同一时刻只有一条在途 Range（UrlSource parallelism:1），URL 自动追加 ?mse=1
 *     命中 Phase 0 后端预读收窄；
 *   - 视频轨只拷贝不转码（Conversion copy.mode='forced'），无法无损复制的轨道直接报错回落；
 *   - 音频轨（Phase 2）：平台 MSE 原生可解（AAC/MP3、Safari 的 AC-3/E-AC-3）原样拷贝；
 *     解不了且属 AC-3/E-AC-3、DTS、TrueHD 时，才按需动态 import 对应官方 WASM 解码
 *     扩展（@mediabunny/ac3|dts|truehd），解码为 PCM 后下混/重采样并转码成 AAC（次选
 *     MP4 内 Opus）封装进 fMP4；扩展加载/解码/编码任何失败都报错回落 libmedia；
 *   - SourceBuffer 单实例、按播放头做背压（超前 ~20 秒就暂停读取）；
 *   - seek：目标已在当前缓冲区间内就直接设置 video.currentTime 走 MSE 廉价原生跳转
 *     （不重建）；目标在缓冲外才 abort 旧 Conversion/Input、清理并重建 MediaSource/SourceBuffer，
 *     按 trim.start 从目标附近关键帧重新封装，SourceBuffer.timestampOffset 对齐原时间轴；
 *     重建前若原为暂停态，重建后保持暂停（不无条件 play()）；
 *   - 任何网络/解封装/SourceBuffer 失败都抛明确原因：起播阶段 reject 由调用方路由
 *     回落 libmedia，播起来后经 hooks.onError 由调用方无缝回落。
 */
import {
  buildRemuxMime,
  remuxAudioWasmExtension,
  withRemuxMarker,
} from './remuxSupport'
import {
  decideRemuxAudio,
  loadAudioWasmDecoder,
  type RemuxAudioDecision,
} from './audioWasmDecoders'

// Phase 1 起就是 mseRemuxPlayer 的公开导出（测试直接引用），实现迁到 remuxSupport 共用。
export { buildRemuxMime }

export const REMUX_START_TIMEOUT_MS = 30000
/**
 * P1-4：慢起播场景的放宽值。4K 高码率源 + 音频需要 WASM 解码转码
 * （DTS / TrueHD / AC-3 / E-AC-3，先探测编码器、再动态下载 0.7–1.65 MB 的
 * WASM 分片、初始化 Conversion、再等首块 fMP4 写进 SourceBuffer）时，
 * 30s 过紧会把本来能播的片源误判超时回落 libmedia；命中慢场景放宽到 60s，
 * 普通直通（1080p 及以下、音频原生拷贝）仍保持 30s。
 */
export const REMUX_START_TIMEOUT_SLOW_MS = 60000
/** 4K 判定（显示尺寸）：长边 ≥ 3840 或高 ≥ 2160（宽银幕 3840×1600 也算 4K） */
export const REMUX_4K_LONG_EDGE_PX = 3840
export const REMUX_4K_HEIGHT_PX = 2160
/** 高码率判定（bps）：≥ 20 Mbps（4K WEB-DL/REMUX 常见 25–80 Mbps）按慢源处理 */
export const REMUX_SLOW_BITRATE_BPS = 20000000
export const REMUX_SEEK_TIMEOUT_MS = 15000
export const REMUX_SOURCE_OPEN_TIMEOUT_MS = 10000
/** 缓冲超前上限（秒）：超过即背压暂停读取，既防内存膨胀，也收敛上游 Range 请求 */
export const REMUX_BUFFER_AHEAD_HIGH_S = 20
const REMUX_BUFFER_POLL_MS = 200
const REMUX_MAX_CACHE_BYTES = 32 * 1024 * 1024
const REMUX_MIN_FRAGMENT_DURATION_S = 1
const REMUX_QUOTA_MAX_RETRIES = 3
/** 配额不足腾挪时的安全窗口（秒）：当前播放点前 2 秒、后 10 秒内的缓冲绝不动 */
export const REMUX_EVICT_KEEP_BEHIND_S = 2
export const REMUX_EVICT_KEEP_AHEAD_S = 10

export interface RemuxStartScenario {
  /** 音频轨需 WASM 解码后转码（DTS/TrueHD/AC-3/E-AC-3 且平台 MSE 解不了） */
  audioTranscode?: boolean
  width?: number | null
  height?: number | null
  bitrate?: number | null
}

/**
 * 起播超时按场景取值（纯函数，单测直接引用）：
 *   - 普通直通（无 WASM 音频转码、非 4K、非高码率）→ 30s；
 *   - 音频需 WASM 转码 / 4K / 高码率（≥ 20 Mbps）→ 60s。
 * 其它情况只要命中任一条慢场景就放宽，不叠加（不会超过 60s）。
 */
export function resolveRemuxStartTimeoutMs(scenario: RemuxStartScenario = {}): number {
  if (scenario.audioTranscode) return REMUX_START_TIMEOUT_SLOW_MS
  const w = Math.max(0, Number(scenario.width) || 0)
  const h = Math.max(0, Number(scenario.height) || 0)
  const bitrate = Math.max(0, Number(scenario.bitrate) || 0)
  if (
    Math.max(w, h) >= REMUX_4K_LONG_EDGE_PX ||
    h >= REMUX_4K_HEIGHT_PX ||
    bitrate >= REMUX_SLOW_BITRATE_BPS
  ) {
    return REMUX_START_TIMEOUT_SLOW_MS
  }
  return REMUX_START_TIMEOUT_MS
}

export interface MseRemuxHooks {
  /** 播起来之后的中途失败（起播失败走 createMseRemuxPlayer reject）：回调后实例已销毁 */
  onError?: (message: string) => void
  /** seek 在飞状态（UI 显示「正在定位」） */
  onSeekingChange?: (seeking: boolean) => void
  onStarted?: () => void
}

export interface MseRemuxHandle {
  play(): Promise<void>
  pause(): Promise<void>
  seek(seconds: number): Promise<void>
  setPlaybackRate(rate: number): void
  setVolume(volume: number): void
  setMuted(muted: boolean): void
  currentTimeSeconds(): number
  durationSeconds(): number
  destroy(): Promise<void>
}

export interface CreateMseRemuxOptions {
  video: HTMLVideoElement
  /** 远程流地址（内部自动追加 ?mse=1） */
  url: string
  startSeconds?: number
  /** 兜底时长（PlaybackInfo 下发的精确秒数）；mediabunny 元数据有更准的值时优先它 */
  durationHint?: number
  hooks?: MseRemuxHooks
  /** 外部取消（切源/切集/卸载）：销毁并让起播 promise 尽快 reject */
  signal?: AbortSignal
  /** 显式指定起播超时（毫秒）：给了就固定用它，不再按场景自动放宽 */
  startTimeoutMs?: number
  /**
   * 调用方已从 PlaybackInfo / 媒体源知道的视频规格（宽高/总码率）：
   * 开跑前就能判定 4K 高码率并直接按 60s 起表；音轨是否需 WASM 转码
   * 要等管线里拿到真实轨信息后再动态放宽（见 widenStartTimeout）。
   */
  mediaHint?: { width?: number | null; height?: number | null; bitrate?: number | null }
  seekTimeoutMs?: number
}

type MediabunnyModule = typeof import('mediabunny')
type MbInput = import('mediabunny').Input
type MbConversion = import('mediabunny').Conversion
type MbOutput = import('mediabunny').Output

interface MseMediaSourceLike extends EventTarget {
  readyState: string
  duration: number
  addSourceBuffer(type: string): SourceBuffer
  endOfStream(error?: string): void
}

interface MseCtorLike {
  new (): MseMediaSourceLike
  isTypeSupported?(type: string): boolean
}

interface MseWindowLike {
  ManagedMediaSource?: MseCtorLike
  MediaSource?: MseCtorLike
}

let mediabunnyPromise: Promise<MediabunnyModule> | null = null

/** 懒加载 mediabunny（Vite 独立分包）；失败后清缓存允许下次重试。 */
export async function loadMediabunny(): Promise<MediabunnyModule> {
  if (!mediabunnyPromise) {
    mediabunnyPromise = import('mediabunny').catch((e) => {
      mediabunnyPromise = null
      throw e
    })
  }
  return mediabunnyPromise
}

/** 当前播放位置到所在缓冲段末尾的超前秒数（无缓冲/已越过缓冲为 0）。 */
export function bufferedAheadSeconds(
  buffered: TimeRanges,
  currentTime: number,
): number {
  for (let i = 0; i < buffered.length; i++) {
    const start = buffered.start(i)
    const end = buffered.end(i)
    if (currentTime >= start - 0.25 && currentTime <= end + 0.25) {
      return Math.max(0, end - currentTime)
    }
  }
  return 0
}

/** 目标时间是否已在缓冲区间内（留 0.35 秒尾差，避免落在缓冲最末点又等不到数据）。 */
export function isTimeBuffered(buffered: TimeRanges, time: number): boolean {
  for (let i = 0; i < buffered.length; i++) {
    if (time >= buffered.start(i) - 0.35 && time <= buffered.end(i) - 0.35) {
      return true
    }
  }
  return false
}

export interface EvictRange {
  start: number
  end: number
}

/**
 * 配额不足时从 SourceBuffer 移除哪一段的安全策略（纯函数）：
 *   1. 优先删「已播过去」的落后区间 [缓冲起点, 当前播放点 - 2s]；
 *   2. 落后区间不足（播放点就在缓冲开头）时，只删远离当前播放点的尾部缓冲
 *      [当前播放点 + 10s, 缓冲末尾]；
 *   3. 两段都不够就返回 null —— 绝不碰当前播放点附近的区间。
 * 旧 else 分支 sb.remove(0, end - 1) 会把正在播的起点区间一起删掉。
 */
export function evictRangeFor(
  buffered: TimeRanges,
  currentTime: number,
  trimFallback = 0,
): EvictRange | null {
  if (!buffered || buffered.length === 0) return null
  const firstStart = buffered.start(0)
  const lastEnd = buffered.end(buffered.length - 1)
  const raw = Number.isFinite(currentTime) && currentTime > 0 ? currentTime : trimFallback
  const cur = Number.isFinite(raw) ? Math.max(0, raw) : 0
  // 播放点低于首段缓冲（如定位尚未生效）时以缓冲起点为锚，避免把未知位置前/后的数据删光
  const anchor = cur < firstStart ? firstStart : Math.min(cur, lastEnd)
  const keepBehind = anchor - REMUX_EVICT_KEEP_BEHIND_S
  if (keepBehind > firstStart + 0.5) {
    return { start: firstStart, end: keepBehind }
  }
  const tailFrom = anchor + REMUX_EVICT_KEEP_AHEAD_S
  if (lastEnd - tailFrom > 1) {
    return { start: tailFrom, end: lastEnd }
  }
  return null
}

/**
 * 断言输出里的视频轨确实是无损拷贝（读 mediabunny OutputTrack.source）：
 * copy.mode='preferred' 时，mediabunny 对不能拷贝的视频轨会悄悄改成「解码 +
 * WebCodecs VideoEncoder 重编码」（source 变成 VideoSampleSource），客户端 CPU
 * 与画质全崩；拷贝管线建的是 EncodedVideoPacketSource。
 *   返回 true  = 输出视频轨全是 EncodedVideoPacketSource（无损拷贝）；
 *   返回 false = 明确看到重编码源（VideoSampleSource / CanvasSource / 带 _encoder）；
 *   返回 null  = 结构不认识/无法判断（不拿它判死，避免 mediabunny 升级误伤）。
 */
export function outputVideoTracksCopied(output: unknown): boolean | null {
  try {
    const tracks = (output as { tracks?: unknown } | null)?.tracks
    if (!Array.isArray(tracks) || !tracks.length) return null
    const videos = tracks.filter(
      (t) => !!t && typeof t === 'object' && (t as { type?: unknown }).type === 'video',
    )
    if (!videos.length) return false
    let sawUnknown = false
    for (const t of videos) {
      const src = (t as { source?: { constructor?: { name?: string } } }).source
      if (!src || typeof src !== 'object') {
        sawUnknown = true
        continue
      }
      const name = src.constructor?.name || ''
      if (name === 'EncodedVideoPacketSource') continue
      if (name === 'VideoSampleSource' || name === 'CanvasSource' || '_encoder' in src) {
        return false
      }
      sawUnknown = true
    }
    return sawUnknown ? null : true
  } catch {
    return null
  }
}

function errorMessage(e: unknown): string {
  if (e instanceof Error) return e.message || e.name
  if (typeof e === 'string') return e
  try {
    return JSON.stringify(e)
  } catch {
    return String(e)
  }
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

function waitForEvent(
  target: EventTarget,
  type: string,
  timeoutMs: number,
  message: string,
): Promise<void> {
  return new Promise((resolve, reject) => {
    const cleanup = () => {
      clearTimeout(timer)
      target.removeEventListener(type, onOk)
    }
    const onOk = () => {
      cleanup()
      resolve()
    }
    const timer = setTimeout(() => {
      cleanup()
      reject(new Error(message))
    }, timeoutMs)
    target.addEventListener(type, onOk, { once: true })
  })
}

function waitForUpdateEnd(sb: SourceBuffer): Promise<void> {
  return new Promise((resolve, reject) => {
    const cleanup = () => {
      sb.removeEventListener('updateend', onEnd)
      sb.removeEventListener('error', onErr)
    }
    const onEnd = () => {
      cleanup()
      resolve()
    }
    const onErr = () => {
      cleanup()
      reject(new Error('SourceBuffer 更新失败'))
    }
    sb.addEventListener('updateend', onEnd, { once: true })
    sb.addEventListener('error', onErr, { once: true })
  })
}

async function appendAndWait(sb: SourceBuffer, data: Uint8Array): Promise<void> {
  if (sb.updating) await waitForUpdateEnd(sb)
  const done = waitForUpdateEnd(sb)
  sb.appendBuffer(data as unknown as BufferSource)
  await done
}

function maxBufferedEnd(buffered: TimeRanges): number {
  if (!buffered.length) return 0
  return buffered.end(buffered.length - 1)
}

/**
 * 创建 L1 remux 播放器：返回的 promise 在首帧数据可播（loadeddata/canplay/playing）
 * 时 resolve 句柄；此前任何失败（含超时/取消）都会先清理干净再 reject。
 */
export function createMseRemuxPlayer(
  options: CreateMseRemuxOptions,
): Promise<MseRemuxHandle> {
  const { video, hooks = {} } = options
  const url = withRemuxMarker(options.url)
  const explicitStartTimeoutMs =
    typeof options.startTimeoutMs === 'number' &&
    Number.isFinite(options.startTimeoutMs) &&
    options.startTimeoutMs > 0
      ? options.startTimeoutMs
      : null
  const hintScenario: RemuxStartScenario = {
    width: options.mediaHint?.width,
    height: options.mediaHint?.height,
    bitrate: options.mediaHint?.bitrate,
  }
  let startTimeoutMs =
    explicitStartTimeoutMs ?? resolveRemuxStartTimeoutMs(hintScenario)
  const seekTimeoutMs = options.seekTimeoutMs ?? REMUX_SEEK_TIMEOUT_MS
  /** 本次起播尝试的起点：动态放宽时按「已耗时 + 总预算」重排截止时间 */
  const attemptStartedAt = Date.now()
  let durationTotal = Math.max(0, Number(options.durationHint) || 0)
  const initialStart = Math.max(0, Number(options.startSeconds) || 0)
  let trimStart = initialStart

  return new Promise<MseRemuxHandle>((resolve, reject) => {
    let destroyed = false
    let generation = 0
    let started = false
    let startSettled = false
    let wasPausedBeforeRebuild = false
    let mb: MediabunnyModule | null = null
    let input: MbInput | null = null
    let conversion: MbConversion | null = null
    let output: MbOutput | null = null
    let mediaSource: MseMediaSourceLike | null = null
    let sourceBuffer: SourceBuffer | null = null
    let objectUrl = ''
    let startTimer: ReturnType<typeof setTimeout> | null = null
    let seekTimer: ReturnType<typeof setTimeout> | null = null
    let seekPending = false
    let firstChunkSeen = false
    let internalTeardown = false

    let startResolve: ((h: MseRemuxHandle) => void) | null = resolve
    let startReject: ((e: Error) => void) | null = reject

    function clearStartTimer(): void {
      if (startTimer !== null) {
        clearTimeout(startTimer)
        startTimer = null
      }
    }

    function armStartTimer(ms: number): void {
      clearStartTimer()
      startTimer = setTimeout(() => {
        if (!startSettled) {
          const sec = Math.max(1, Math.round(startTimeoutMs / 1000))
          void fail(generation, new Error(`起播超时（${sec}s）`))
        }
      }, Math.max(0, Math.ceil(ms)))
    }

    /**
     * P1-4：拿到真实轨信息后按场景放宽起播超时（只放宽不收窄）：
     * 普通直通保持 30s；命中 WASM 音频转码 / 4K / 高码率时把总预算提到 60s，
     * 截止时间仍从本次尝试起点算（已耗时计入，避免「已等 25s 再给 60s」翻倍）。
     * 调用方显式给了 startTimeoutMs 时不动。
     */
    function widenStartTimeout(scenario: RemuxStartScenario): void {
      if (startSettled || destroyed || explicitStartTimeoutMs !== null) return
      const next = resolveRemuxStartTimeoutMs(scenario)
      if (next <= startTimeoutMs) return
      startTimeoutMs = next
      const remaining = startTimeoutMs - (Date.now() - attemptStartedAt)
      if (remaining <= 0) {
        const sec = Math.max(1, Math.round(startTimeoutMs / 1000))
        void fail(generation, new Error(`起播超时（${sec}s）`))
        return
      }
      armStartTimer(remaining)
    }

    function clearSeekTimer(): void {
      if (seekTimer !== null) {
        clearTimeout(seekTimer)
        seekTimer = null
      }
    }

    function stale(gen: number): boolean {
      return destroyed || gen !== generation
    }

    function clearSeekPending(): void {
      if (!seekPending) return
      seekPending = false
      clearSeekTimer()
      hooks.onSeekingChange?.(false)
    }

    function maybeMarkStarted(): void {
      if (started || startSettled || destroyed) return
      started = true
      startSettled = true
      clearStartTimer()
      const res = startResolve
      startResolve = null
      startReject = null
      hooks.onStarted?.()
      res?.(handle)
    }

    function afterChunkAppended(gen: number): void {
      if (stale(gen)) return
      firstChunkSeen = true
      if (!started && video.readyState >= 2) maybeMarkStarted()
      if (seekPending && firstChunkSeen && video.readyState >= 2 && !video.seeking) {
        clearSeekPending()
      }
    }

    async function waitForBufferSpace(gen: number): Promise<void> {
      while (!stale(gen)) {
        const ahead = bufferedAheadSeconds(
          video.buffered,
          Number.isFinite(video.currentTime) ? video.currentTime : trimStart,
        )
        if (ahead < REMUX_BUFFER_AHEAD_HIGH_S) return
        await sleep(REMUX_BUFFER_POLL_MS)
      }
    }

    async function evictBehind(sb: SourceBuffer, gen: number): Promise<void> {
      if (stale(gen)) return
      try {
        if (sb.updating) await waitForUpdateEnd(sb)
        if (stale(gen)) return
        // 安全腾挪：优先删已播落后区间，其次只删远离当前播放点的尾部；
        // 没有可安全移除的区间就不动（交给下一次配额错误继续判）。
        const range = evictRangeFor(sb.buffered, video.currentTime, trimStart)
        if (!range) return
        const done = waitForUpdateEnd(sb)
        sb.remove(range.start, range.end)
        await done
      } catch {
        /* 腾挪失败交给下一次 append 的配额错误继续判死 */
      }
    }

    async function appendChunk(
      sb: SourceBuffer,
      data: Uint8Array,
      gen: number,
    ): Promise<void> {
      await waitForBufferSpace(gen)
      if (stale(gen)) return
      for (let attempt = 0; attempt <= REMUX_QUOTA_MAX_RETRIES; attempt++) {
        if (stale(gen)) return
        try {
          await appendAndWait(sb, data)
          afterChunkAppended(gen)
          return
        } catch (e) {
          const name = (e as { name?: string } | null)?.name
          if (name === 'QuotaExceededError' && attempt < REMUX_QUOTA_MAX_RETRIES) {
            await evictBehind(sb, gen)
            continue
          }
          throw new Error(`SourceBuffer 写入失败：${errorMessage(e)}`)
        }
      }
      throw new Error('SourceBuffer 缓冲配额不足')
    }

    async function teardownPipeline(): Promise<void> {
      const c = conversion
      const o = output
      const i = input
      const sb = sourceBuffer
      const ms = mediaSource
      const oldUrl = objectUrl
      conversion = null
      output = null
      input = null
      sourceBuffer = null
      mediaSource = null
      objectUrl = ''
      firstChunkSeen = false
      try {
        if (c) await c.cancel()
      } catch {
        /* 已结束/已取消 */
      }
      try {
        if (o && o.state !== 'finalized' && o.state !== 'canceled') await o.cancel()
      } catch {
        /* 已结束/已取消 */
      }
      try {
        i?.dispose()
      } catch {
        /* 忽略 */
      }
      internalTeardown = true
      try {
        sb?.abort?.()
      } catch {
        /* 忽略 */
      }
      try {
        if (ms && ms.readyState === 'open') ms.endOfStream()
      } catch {
        /* 忽略 */
      }
      if (oldUrl) {
        try {
          if (video.src === oldUrl) {
            video.removeAttribute('src')
            video.load()
          }
        } catch {
          /* 忽略 */
        }
        try {
          URL.revokeObjectURL(oldUrl)
        } catch {
          /* 忽略 */
        }
      }
      internalTeardown = false
    }

    async function createPipeline(
      trim: number,
      gen: number,
      forSeek: boolean,
    ): Promise<void> {
      trimStart = trim
      if (!mb) mb = await loadMediabunny()
      if (stale(gen)) throw new Error('已取消')
      const mod = mb

      const src = new mod.UrlSource(url, {
        parallelism: 1,
        maxCacheSize: REMUX_MAX_CACHE_BYTES,
      })
      const inp = new mod.Input({
        formats: [mod.MATROSKA, mod.MPEG_TS],
        source: src,
      })
      input = inp
      // 快速连拖/取消后 stale：立刻 dispose 本次已建的 Input，不把读取器留给
      // 已被下一代管线覆盖的闭包（防 Range 连接/解封装器泄漏）。
      const bailIfStale = (): void => {
        if (!stale(gen)) return
        try {
          inp.dispose()
        } catch {
          /* 已销毁 */
        }
        if (input === inp) input = null
        throw new Error('已取消')
      }
      const vTrack = await inp.getPrimaryVideoTrack()
      bailIfStale()
      if (!vTrack) throw new Error('找不到视频轨')
      const aTrack = await inp.getPrimaryAudioTrack()
      bailIfStale()
      const vCodec = await vTrack.getCodecParameterString()
      const aCodec = aTrack ? await aTrack.getCodecParameterString() : null
      const aCodecName = aTrack ? (await aTrack.getCodec()) || '' : ''
      bailIfStale()
      if (!vCodec) throw new Error('视频编码参数缺失')
      if (aTrack && !aCodec) throw new Error('音频编码参数缺失')
      // 源容器可能不从 0 起算时间戳（MPEG-TS 常见首 PTS 1.4s；MKV 音频 priming 可略负）：
      // 对外时间轴统一按「媒体首时间 = 0」归一，seek/trim 时把首时间偏移加回源时间轴。
      let baseTimestamp = 0
      try {
        const first = await inp.getFirstTimestamp(aTrack ? [vTrack, aTrack] : [vTrack])
        if (Number.isFinite(first)) baseTimestamp = first
      } catch {
        /* 取不到首时间按 0 处理 */
      }
      bailIfStale()

      const w =
        typeof window !== 'undefined' ? (window as unknown as MseWindowLike) : ({} as MseWindowLike)
      const Ctor = w.ManagedMediaSource || w.MediaSource
      if (!Ctor) throw new Error('浏览器不支持 MediaSource')
      const mseSupports =
        typeof Ctor.isTypeSupported === 'function'
          ? (candidate: string): boolean => {
              try {
                return !!Ctor.isTypeSupported?.(candidate)
              } catch {
                return false
              }
            }
          : null

      // P1-4：在真正进音频决策（可能动态下载 WASM 分片）与首块封装之前，
      // 先按已探测到的轨道信息放宽起播超时：
      //   - 音频编码属于 ac3/eac3/dts/truehd 且 MSE 原生解不了（要 WASM 转码）；
      //   - 视频显示尺寸 4K 或总码率高（mediaHint，或直接问视频轨）。
      if (!forSeek && !startSettled) {
        const rawAudioMime = aCodec !== null ? buildRemuxMime(vCodec, aCodec) : null
        const audioNeedsWasm =
          rawAudioMime !== null &&
          !(mseSupports ? mseSupports(rawAudioMime) : true) &&
          !!remuxAudioWasmExtension(aCodecName)
        let probedWidth: number | null = null
        let probedHeight: number | null = null
        try {
          if (typeof vTrack.getDisplayHeight === 'function') {
            const h = Number(await vTrack.getDisplayHeight())
            if (Number.isFinite(h) && h > 0) probedHeight = h
          }
          if (typeof vTrack.getDisplayWidth === 'function') {
            const wv = Number(await vTrack.getDisplayWidth())
            if (Number.isFinite(wv) && wv > 0) probedWidth = wv
          }
        } catch {
          /* 轨道尺寸探测失败不阻塞：退回调用方给的 mediaHint */
        }
        bailIfStale()
        widenStartTimeout({
          audioTranscode: audioNeedsWasm,
          width: probedWidth ?? hintScenario.width,
          height: probedHeight ?? hintScenario.height,
          bitrate: hintScenario.bitrate,
        })
      }

      // Phase 2 音频决策（纯逻辑在 audioWasmDecoders.decideRemuxAudio）：
      // 原生可解 → 拷贝（不加载任何扩展）；仅当 MSE 解不了 ac3/eac3/dts/truehd 时，
      // 才在这里按需动态 import 对应官方 WASM 解码扩展并选 AAC/Opus 转码目标。
      // 扩展加载失败 / 无可用编码器 / 编码不支持 → 抛错 → 起播 reject → 路由回落 libmedia。
      const audioDecision: RemuxAudioDecision = await decideRemuxAudio({
        videoCodecParam: vCodec,
        audioCodecParam: aCodec,
        audioCodecName: aCodecName,
        isTypeSupported: mseSupports,
        canEncodeAudio: (codec, cfg) =>
          mod.canEncodeAudio(codec, {
            numberOfChannels: cfg.numberOfChannels,
            sampleRate: cfg.sampleRate,
            quality: new mod.Quality({ bitrate: cfg.bitrate }),
          }),
        loadDecoder: loadAudioWasmDecoder,
      })
      bailIfStale()
      // 兜底：决策结果确实是转码（比如上面预判没命中）时再放宽一次（幂等，只放宽）
      if (!forSeek && audioDecision.transcode) {
        widenStartTimeout({
          ...hintScenario,
          audioTranscode: true,
        })
      }
      const mime = audioDecision.mime

      if (!(durationTotal > 0)) {
        try {
          const d = await inp.getDurationFromMetadata()
          if (typeof d === 'number' && Number.isFinite(d) && d > 0) durationTotal = d
        } catch {
          /* 时长未知则靠 durationHint 或 endOfStream */
        }
      }
      bailIfStale()

      const ms = new Ctor()
      mediaSource = ms
      objectUrl = URL.createObjectURL(ms as unknown as MediaSource)
      if (w.ManagedMediaSource && 'disableRemotePlayback' in video) {
        try {
          video.disableRemotePlayback = true
        } catch {
          /* 属性不支持则忽略 */
        }
      }
      const opened = waitForEvent(
        ms,
        'sourceopen',
        REMUX_SOURCE_OPEN_TIMEOUT_MS,
        'MediaSource 打开超时',
      )
      const keepPaused = forSeek && wasPausedBeforeRebuild
      try {
        video.src = objectUrl
        if (keepPaused) {
          // 重建前是暂停态（用户暂停 / 一起看同步暂停）：保持暂停，不要无条件 play()
          video.pause()
        } else {
          video.play().catch(() => {})
        }
      } catch {
        /* 自动播放被拦由用户手势再启 */
      }
      await opened
      bailIfStale()
      if (keepPaused) {
        try {
          // 个别浏览器设 src 后会把 paused 复位：打开后再压一次，确保重建完成仍是暂停态
          video.pause()
        } catch {
          /* 忽略 */
        }
      }

      let sb: SourceBuffer
      try {
        sb = ms.addSourceBuffer(mime)
      } catch (e) {
        throw new Error(`创建 SourceBuffer 失败：${errorMessage(e)}`)
      }
      sourceBuffer = sb
      if (durationTotal > 0) {
        try {
          ms.duration = durationTotal
        } catch {
          /* 时长设置失败不阻塞 */
        }
      }
      if (trim > 0) {
        try {
          sb.timestampOffset = trim
        } catch {
          /* 个别平台初始化后设置失败则保持 0，最坏只影响时间轴对齐 */
        }
      }
      try {
        video.currentTime = trim
      } catch {
        /* 个别环境不支持定位则保持 0 */
      }

      const out = new mod.Output({
        format: new mod.Mp4OutputFormat({
          fastStart: 'fragmented',
          minimumFragmentDuration: REMUX_MIN_FRAGMENT_DURATION_S,
        }),
        target: new mod.StreamTarget(
          new WritableStream({
            async write(chunk) {
              if (stale(gen)) return
              try {
                await appendChunk(sb, chunk.data, gen)
              } catch (e) {
                fail(gen, e)
                throw e
              }
            },
          }),
        ),
      })
      output = out

      let conv: MbConversion
      const convOptions: import('mediabunny').ConversionOptions = {
        input: inp,
        output: out,
        tracks: 'primary',
        trim: { start: trim + baseTimestamp },
        // 纯拷贝（Phase 1 行为）保持 forced：任何一条轨无法拷贝就直接失败回落；
        // 仅音频转码时改 preferred：视频在 MP4 输出下满足无损拷贝条件（supportsTimestampedMediaData
        // + negativeTimestampSupport='full'、无任何变换选项）不会被转码，音轨因显式指定目标
        // codec/声道/采样率而强制转码。
        copy: { mode: audioDecision.transcode ? 'preferred' : 'forced' },
        showWarnings: false,
      }
      if (audioDecision.transcode) {
        convOptions.audio = {
          codec: audioDecision.transcode.codec,
          numberOfChannels: audioDecision.transcode.numberOfChannels,
          sampleRate: audioDecision.transcode.sampleRate,
          quality: new mod.Quality({ bitrate: audioDecision.transcode.bitrate }),
        }
      }
      try {
        conv = await mod.Conversion.init(convOptions)
      } catch (e) {
        throw new Error(`初始化重封装失败：${errorMessage(e)}`)
      }
      bailIfStale()
      conversion = conv
      if (!conv.isValid) throw new Error('没有可无损复制的轨道')
      if (!conv.utilizedTracks.some((t) => t.isVideoTrack())) {
        throw new Error('视频轨无法无损复制')
      }
      // copy='preferred' 只在音频转码时用：断言视频轨真的是无损拷贝，若被 mediabunny
      // 悄悄改成重编码（VideoSampleSource）就主动报错回落软解，保住客户端性能和画质。
      if (audioDecision.transcode && outputVideoTracksCopied(conv.output) === false) {
        throw new Error('视频轨被转为重编码（预期无损拷贝）')
      }
      if (aTrack && !conv.utilizedTracks.some((t) => t.isAudioTrack())) {
        throw new Error(
          audioDecision.transcode ? '音频轨无法转码封装' : '音频轨无法无损复制',
        )
      }

      if (forSeek) {
        clearSeekTimer()
        seekTimer = setTimeout(() => {
          if (!stale(gen) && seekPending) {
            fail(gen, new Error('跳转后迟迟没有画面'))
          }
        }, seekTimeoutMs)
      }

      void conv
        .execute()
        .then(() => {
          if (stale(gen)) return
          const msNow = mediaSource
          const sbNow = sourceBuffer
          if (!msNow || msNow.readyState !== 'open') return
          if (sbNow) {
            const end = maxBufferedEnd(sbNow.buffered)
            if (end > msNow.duration) {
              try {
                msNow.duration = end
              } catch {
                /* 忽略 */
              }
            }
          }
          try {
            msNow.endOfStream()
          } catch {
            /* 忽略 */
          }
        })
        .catch((e: unknown) => {
          if (stale(gen)) return
          const name = (e as { name?: string } | null)?.name
          if (name === 'ConversionCanceledError') return
          fail(gen, new Error(`读取或重封装失败：${errorMessage(e)}`))
        })
    }

    async function fail(gen: number, raw: unknown): Promise<void> {
      if (stale(gen)) return
      const message = raw instanceof Error ? raw.message : errorMessage(raw)
      console.error('[mseRemux]', message, raw)
      const wasStarted = started
      if (!startSettled) {
        startSettled = true
        clearStartTimer()
        const rej = startReject
        startResolve = null
        startReject = null
        rej?.(new Error(message))
      }
      await destroyInternal(false)
      if (wasStarted) hooks.onError?.(message)
    }

    async function destroyInternal(byUser: boolean): Promise<void> {
      if (destroyed) return
      destroyed = true
      generation += 1
      clearStartTimer()
      clearSeekTimer()
      seekPending = false
      hooks.onSeekingChange?.(false)
      removeVideoListeners()
      options.signal?.removeEventListener('abort', onAbort)
      if (!startSettled) {
        startSettled = true
        const rej = startReject
        startResolve = null
        startReject = null
        if (!byUser) rej?.(new Error('remux 已取消'))
      }
      await teardownPipeline()
    }

    function onAbort(): void {
      if (destroyed) return
      if (!startSettled) {
        startSettled = true
        clearStartTimer()
        const rej = startReject
        startResolve = null
        startReject = null
        rej?.(new Error('remux 已取消'))
      }
      void destroyInternal(true)
    }

    function onLoadedData(): void {
      if (destroyed) return
      if (!started) maybeMarkStarted()
      if (seekPending && firstChunkSeen) clearSeekPending()
    }

    function onSeeked(): void {
      if (destroyed) return
      if (seekPending && firstChunkSeen) clearSeekPending()
    }

    function onVideoSeeking(): void {
      if (destroyed || !started || seekPending) return
      const t = Number.isFinite(video.currentTime) ? video.currentTime : 0
      if (isTimeBuffered(video.buffered, t)) return
      // 外部直接改 video.currentTime（一起看对齐 / 系统原生全屏控制条）：
      // 目标不在已缓冲区间时重建 MSE 局部封装，避免停在空缓冲转圈。
      void seek(t)
    }

    function onVideoError(): void {
      if (destroyed || internalTeardown) return
      // 重建窗口内（尚未挂上新 SourceBuffer）的旧媒体元素错误不算当前管线失败
      if (!sourceBuffer) return
      fail(generation, new Error('video 元素报错'))
    }

    function removeVideoListeners(): void {
      video.removeEventListener('loadeddata', onLoadedData)
      video.removeEventListener('canplay', onLoadedData)
      video.removeEventListener('playing', onLoadedData)
      video.removeEventListener('seeked', onSeeked)
      video.removeEventListener('seeking', onVideoSeeking)
      video.removeEventListener('error', onVideoError)
    }

    async function seek(rawSeconds: number): Promise<void> {
      if (destroyed) return
      const raw = Number(rawSeconds)
      if (!Number.isFinite(raw)) return
      const max = durationTotal > 0 ? durationTotal : Number.POSITIVE_INFINITY
      const target = Math.min(max, Math.max(0, raw))
      // 廉价原生跳：目标已在当前 SourceBuffer 缓冲内（且没有在飞的重建）就直接设置
      // video.currentTime，走 MSE 原生跳转，不再要求 |target - currentTime| < 0.25s，
      // 也不强拆重建（不丢缓冲、不重建 MediaSource、不重新发 Range）。
      if (started && !seekPending && isTimeBuffered(video.buffered, target)) {
        try {
          video.currentTime = target
        } catch {
          /* 忽略 */
        }
        return
      }
      // 重建前记住暂停态：原本暂停（用户暂停 / 一起看同步暂停）时重建后保持暂停，
      // 不无条件 play()（旧行为暂停拖动会自动起播）。
      // 只有上一笔重建已落定（!seekPending）才重新采样：快速连拖时上一笔已经
      // load() 把 paused 复位成 true，不能把「播放中被拖了一下」误记成暂停意图。
      if (!seekPending) wasPausedBeforeRebuild = !!video.paused
      const gen = ++generation
      clearSeekTimer()
      seekPending = true
      hooks.onSeekingChange?.(true)
      try {
        await teardownPipeline()
        if (stale(gen)) return
        await createPipeline(target, gen, true)
      } catch (e) {
        if (stale(gen)) return
        void fail(gen, e)
      }
    }

    const handle: MseRemuxHandle = {
      play: () => {
        // 主动起播：更新重建后的暂停意图，不沿用上一笔拖动记下的暂停态
        wasPausedBeforeRebuild = false
        return video.play()
      },
      pause: async () => {
        wasPausedBeforeRebuild = true
        video.pause()
      },
      seek,
      setPlaybackRate: (rate: number) => {
        video.playbackRate = rate
      },
      setVolume: (volume: number) => {
        video.volume = Math.min(1, Math.max(0, volume))
      },
      setMuted: (muted: boolean) => {
        video.muted = muted
      },
      currentTimeSeconds: () => (Number.isFinite(video.currentTime) ? video.currentTime : 0),
      durationSeconds: () =>
        durationTotal > 0
          ? durationTotal
          : Number.isFinite(video.duration) && video.duration > 0
            ? video.duration
            : 0,
      destroy: () => destroyInternal(true),
    }

    video.addEventListener('loadeddata', onLoadedData)
    video.addEventListener('canplay', onLoadedData)
    video.addEventListener('playing', onLoadedData)
    video.addEventListener('seeked', onSeeked)
    video.addEventListener('seeking', onVideoSeeking)
    video.addEventListener('error', onVideoError)
    options.signal?.addEventListener('abort', onAbort, { once: true })

    armStartTimer(startTimeoutMs)

    if (options.signal?.aborted) {
      onAbort()
      return
    }
    void createPipeline(initialStart, 0, false).catch((e: unknown) => {
      if (destroyed) return
      void fail(0, e)
    })
  })
}
