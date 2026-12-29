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
 *   - seek：abort 旧 Conversion/Input、清理并重建 MediaSource/SourceBuffer，
 *     按 trim.start 从目标附近关键帧重新封装，SourceBuffer.timestampOffset 对齐原时间轴；
 *   - 任何网络/解封装/SourceBuffer 失败都抛明确原因：起播阶段 reject 由调用方路由
 *     回落 libmedia，播起来后经 hooks.onError 由调用方无缝回落。
 */
import { buildRemuxMime, withRemuxMarker } from './remuxSupport'
import {
  decideRemuxAudio,
  loadAudioWasmDecoder,
  type RemuxAudioDecision,
} from './audioWasmDecoders'

// Phase 1 起就是 mseRemuxPlayer 的公开导出（测试直接引用），实现迁到 remuxSupport 共用。
export { buildRemuxMime }

export const REMUX_START_TIMEOUT_MS = 30000
export const REMUX_SEEK_TIMEOUT_MS = 15000
export const REMUX_SOURCE_OPEN_TIMEOUT_MS = 10000
/** 缓冲超前上限（秒）：超过即背压暂停读取，既防内存膨胀，也收敛上游 Range 请求 */
export const REMUX_BUFFER_AHEAD_HIGH_S = 20
const REMUX_BUFFER_POLL_MS = 200
const REMUX_MAX_CACHE_BYTES = 32 * 1024 * 1024
const REMUX_MIN_FRAGMENT_DURATION_S = 1
const REMUX_QUOTA_MAX_RETRIES = 3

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
  startTimeoutMs?: number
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
  const startTimeoutMs = options.startTimeoutMs ?? REMUX_START_TIMEOUT_MS
  const seekTimeoutMs = options.seekTimeoutMs ?? REMUX_SEEK_TIMEOUT_MS
  let durationTotal = Math.max(0, Number(options.durationHint) || 0)
  const initialStart = Math.max(0, Number(options.startSeconds) || 0)
  let trimStart = initialStart

  return new Promise<MseRemuxHandle>((resolve, reject) => {
    let destroyed = false
    let generation = 0
    let started = false
    let startSettled = false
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
        const keepFrom = Math.max(0, (video.currentTime || trimStart) - 2)
        const start = sb.buffered.length ? sb.buffered.start(0) : 0
        if (keepFrom > start + 0.5) {
          const done = waitForUpdateEnd(sb)
          sb.remove(start, keepFrom)
          await done
        } else {
          const end = maxBufferedEnd(sb.buffered)
          if (end > 0.5) {
            const done = waitForUpdateEnd(sb)
            sb.remove(0, Math.max(0, end - 1))
            await done
          }
        }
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
      const vTrack = await inp.getPrimaryVideoTrack()
      if (stale(gen)) throw new Error('已取消')
      if (!vTrack) throw new Error('找不到视频轨')
      const aTrack = await inp.getPrimaryAudioTrack()
      if (stale(gen)) throw new Error('已取消')
      const vCodec = await vTrack.getCodecParameterString()
      const aCodec = aTrack ? await aTrack.getCodecParameterString() : null
      const aCodecName = aTrack ? (await aTrack.getCodec()) || '' : ''
      if (stale(gen)) throw new Error('已取消')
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
      if (stale(gen)) throw new Error('已取消')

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
      if (stale(gen)) throw new Error('已取消')
      const mime = audioDecision.mime

      if (!(durationTotal > 0)) {
        try {
          const d = await inp.getDurationFromMetadata()
          if (typeof d === 'number' && Number.isFinite(d) && d > 0) durationTotal = d
        } catch {
          /* 时长未知则靠 durationHint 或 endOfStream */
        }
      }
      if (stale(gen)) throw new Error('已取消')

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
      try {
        video.src = objectUrl
        video.play().catch(() => {})
      } catch {
        /* 自动播放被拦由用户手势再启 */
      }
      await opened
      if (stale(gen)) throw new Error('已取消')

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
      if (stale(gen)) throw new Error('已取消')
      conversion = conv
      if (!conv.isValid) throw new Error('没有可无损复制的轨道')
      if (!conv.utilizedTracks.some((t) => t.isVideoTrack())) {
        throw new Error('视频轨无法无损复制')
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
      if (
        started &&
        Math.abs(target - (video.currentTime || 0)) < 0.25 &&
        isTimeBuffered(video.buffered, target)
      ) {
        try {
          video.currentTime = target
        } catch {
          /* 忽略 */
        }
        return
      }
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
      play: () => video.play(),
      pause: async () => {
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

    startTimer = setTimeout(() => {
      if (!startSettled) void fail(generation, new Error('起播超时'))
    }, startTimeoutMs)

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
