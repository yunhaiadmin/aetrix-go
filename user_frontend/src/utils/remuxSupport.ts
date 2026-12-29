/**
 * L1 remux（MSE）能力判定与灰度开关（Phase 1 无损拷贝 + Phase 2 按需音频 WASM 转码）。
 *
 * 设计口径（评估报告 §5「三层自动路由」）：
 *   - 决策是纯函数，只依赖源元数据 + MSE isTypeSupported 探测结果，node 可直接单测；
 *   - 视频：容器 MKV/TS + 视频 H.264 / 浏览器 MSE 可解 HEVC，只做无损拷贝；
 *   - 音频分两种方案（Phase 1 + Phase 2）：
 *       * copy：平台 MSE 原生可解（AAC / MP3 / Safari 的 AC-3、E-AC-3）→ 原样拷贝进 fMP4；
 *       * transcode：平台解不了、但属于官方 WASM 解码扩展覆盖的编码
 *         （AC-3/E-AC-3 → @mediabunny/ac3，DTS → @mediabunny/dts，TrueHD → @mediabunny/truehd，
 *         均 MPL-2.0）→ 仅在 L1 选中该片且碰到该音轨时按需动态加载扩展，解码为 PCM 后
 *         下混/重采样并转码成 AAC（次选 MP4 内 Opus）进 fMP4；
 *   - 其余音频（FLAC/Opus/MP2/PCM 等）仍放行回落现有 libmedia 软解，避免无声；尤其不盲信
 *     Safari 上 AudioDecoder.isConfigSupported('flac') 的误报 true —— 本文件根本不问
 *     AudioDecoder，只用 MSE isTypeSupported + 真解安全白名单；
 *   - 转码需要 WebCodecs AudioEncoder（旧 Safari 没有）：没有 AudioEncoder 时直接判不可行，
 *     交给现有回落路径，不在运行时白试一次。
 *   - 灰度开关 GET /api/site/web-remux（{"enabled": boolean}）：照 web-softdecode 的方式
 *     页面级缓存 + 5 秒超时，任何异常静默按 false；false 时调用方绝不加载 mediabunny。
 */
import {
  normalizeAudioCodec,
  normalizeVideoCodec,
  type DecodeSourceLike,
  type DecodeStreamLike,
} from './decodeSupport'

export type MseApiName = 'ManagedMediaSource' | 'MediaSource' | ''

export interface RemuxCaps {
  /** 实际可用的 MSE 接口：iOS Safari 17.1+ 优先 ManagedMediaSource */
  mseApi: MseApiName
  /** 平台 isTypeSupported（异常一律 false） */
  isTypeSupported: (mime: string) => boolean
  /** 是否有 WebCodecs AudioEncoder（Phase 2 音频转码需要；旧 Safari 无，undefined 视为未知/可用） */
  hasAudioEncoder?: boolean
}

interface MseCtorLike {
  isTypeSupported(mime: string): boolean
}

export interface MseEnvLike {
  ManagedMediaSource?: MseCtorLike
  MediaSource?: MseCtorLike
  AudioEncoder?: unknown
}

/** 探测当前环境可用的 MSE 接口与 isTypeSupported；env 仅供单测注入。 */
export function detectRemuxCaps(env?: MseEnvLike): RemuxCaps {
  const w =
    env ??
    (typeof window !== 'undefined' ? (window as unknown as MseEnvLike) : ({} as MseEnvLike))
  const mseApi: MseApiName = w.ManagedMediaSource
    ? 'ManagedMediaSource'
    : w.MediaSource
      ? 'MediaSource'
      : ''
  const hasChecker = (c?: MseCtorLike) => !!c && typeof c.isTypeSupported === 'function'
  // 个别平台 ManagedMediaSource 不一定带静态 isTypeSupported：退回 MediaSource 的问询
  const checker = hasChecker(w.ManagedMediaSource)
    ? w.ManagedMediaSource
    : hasChecker(w.MediaSource)
      ? w.MediaSource
      : null
  const enc = (env as MseEnvLike | undefined)?.AudioEncoder ??
    (w as MseEnvLike).AudioEncoder
  const hasAudioEncoder = typeof enc === 'function'
  if (!checker) {
    return { mseApi, isTypeSupported: () => false, hasAudioEncoder }
  }
  const isTypeSupported = (mime: string): boolean => {
    try {
      return !!checker.isTypeSupported(mime)
    } catch {
      return false
    }
  }
  return { mseApi, isTypeSupported, hasAudioEncoder }
}

/** 允许进 L1 无损 remux 的容器（mediabunny 可读、封装成 fMP4 后浏览器可播）。 */
export const REMUX_CONTAINERS = new Set(['mkv', 'ts', 'm2ts'])

/** L1 只接浏览器硬件解码面覆盖的视频编码；AV1/VP9 等走原路。 */
export const REMUX_VIDEO_CODECS = new Set(['h264', 'hevc'])

/**
 * L1 可原生拷贝的音频编码（白名单，不看 AudioDecoder）：
 *   - aac/mp3：MP4 族常见，仍需平台 MSE 明确答复支持；
 *   - ac3/eac3：仅平台 MSE 支持时（Safari）原样拷贝；Chrome 等不支持时改走
 *     Phase 2 的 @mediabunny/ac3 转码方案（见 audioRemuxMode）；
 *   - FLAC/Opus/DTS/TrueHD 等不在拷贝白名单里。
 */
export const REMUX_AUDIO_COPY_CODECS = new Set(['aac', 'mp3', 'ac3', 'eac3'])

/**
 * Phase 2 按需音频 WASM 解码扩展映射（编码 → 需要动态 import 的官方扩展包）：
 *   - ac3/eac3 → @mediabunny/ac3；dts → @mediabunny/dts；truehd → @mediabunny/truehd。
 * 三个包均为 MPL-2.0，包内 FFmpeg WASM 为 LGPL-2.1+。
 */
export type RemuxAudioExtension = 'ac3' | 'dts' | 'truehd'
export const REMUX_AUDIO_WASM_EXTENSIONS: Record<string, RemuxAudioExtension> = {
  ac3: 'ac3',
  eac3: 'ac3',
  dts: 'dts',
  truehd: 'truehd',
}

/** 归一化音频编码（ac3/eac3/dca/dtshd…）→ 需要的官方扩展；其余返回 ''。 */
export function remuxAudioWasmExtension(codec: string): RemuxAudioExtension | '' {
  return REMUX_AUDIO_WASM_EXTENSIONS[normalizeAudioCodec(codec)] ?? ''
}

/**
 * 音频转码目标候选（按优先级，均为 MP4 容器可封装、MSE 可解码的音频）：
 *   - AAC-LC (`mp4a.40.2`)：Chrome/Edge/Safari 26+ 均支持编码与 MSE 播放，首选；
 *   - Opus in MP4 (`opus`)：Chrome 桌面 Linux 等没有 AAC 编码器的环境仍有 Opus 编码器。
 */
export const REMUX_TRANSCODE_AUDIO_TARGETS = [
  { codec: 'aac', codecParam: 'mp4a.40.2', bitrate: 192_000 },
  { codec: 'opus', codecParam: 'opus', bitrate: 128_000 },
] as const

export type RemuxAudioMode = 'copy' | 'transcode' | 'unsupported'

export type RemuxReason =
  | ''
  | 'no-mse-api'
  | 'container'
  | 'no-streams'
  | 'no-video'
  | 'video-codec'
  | 'video-unsupported'
  | 'audio-unsupported'

export interface RemuxCapability {
  capable: boolean
  reason: RemuxReason
  videoCodec: string
  audioCodec: string
  /** 音频方案：copy=原样拷贝；transcode=按需加载 WASM 解码扩展后转码进 fMP4（无音轨记 copy） */
  audioMode: 'copy' | 'transcode'
  /** audioMode==='transcode' 时对应按需加载的官方扩展 */
  audioExtension: RemuxAudioExtension | ''
}

/** 默认音频轨：DefaultAudioStreamIndex 命中优先，否则第一条音频轨（与 decodeSupport 探测口径一致）。 */
export function defaultAudioStreamOf(
  streams: Array<DecodeStreamLike & { IsDefault?: boolean }>,
  defaultAudioIndex?: number | null,
): DecodeStreamLike | undefined {
  const audios = streams.filter((s) => s.Type === 'Audio')
  if (!audios.length) return undefined
  if (typeof defaultAudioIndex === 'number') {
    const hit = audios.find((a) => a.Index === defaultAudioIndex)
    if (hit) return hit
  }
  return audios[0]
}

function isDolbyVisionStream(vs: DecodeStreamLike): boolean {
  const raw = `${vs.Profile || ''} ${vs.Codec || ''}`.toLowerCase()
  return (
    raw.includes('dovi') ||
    raw.includes('dolby') ||
    raw.includes('dvhe') ||
    raw.includes('dvh1')
  )
}

function hevcParamCandidates(vs: DecodeStreamLike): string[] {
  const profile = (vs.Profile || '').toLowerCase().replace(/\s+/g, '')
  const hasProfileInfo = !!profile || (typeof vs.BitDepth === 'number' && vs.BitDepth > 0)
  const isMain10 =
    profile.includes('main10') || (vs.BitDepth || 0) >= 10 || !hasProfileInfo
  const level =
    typeof vs.Level === 'number' && vs.Level > 0 ? Math.round(vs.Level) : 150
  const main = isMain10 ? `2.4.L${level}.B0` : `1.6.L${level}.B0`
  const alt = isMain10 ? `1.6.L${level}.B0` : `2.4.L${level}.B0`
  return [`hvc1.${main}`, `hev1.${main}`, `hvc1.${alt}`, `hev1.${alt}`]
}

/** 视频轨能否原样拷贝进 fMP4 并由当前浏览器 MSE 硬件解码（带参数候选被平台明确认可）。 */
export function videoRemuxable(
  vs: DecodeStreamLike | undefined | null,
  caps: RemuxCaps,
): boolean {
  if (!vs) return false
  const vc = normalizeVideoCodec(vs.Codec)
  if (!REMUX_VIDEO_CODECS.has(vc)) return false
  if (vc === 'h264') {
    return ['avc1.640028', 'avc1.4D4028'].some((p) =>
      caps.isTypeSupported(`video/mp4; codecs="${p}"`),
    )
  }
  if (isDolbyVisionStream(vs)) return false
  return hevcParamCandidates(vs).some((p) =>
    caps.isTypeSupported(`video/mp4; codecs="${p}"`),
  )
}

/** 音频轨能否原样拷贝进 fMP4 并由当前浏览器 MSE 解码；无音频轨（视频无音）视为可封装。 */
export function audioRemuxable(
  as: DecodeStreamLike | undefined | null,
  caps: RemuxCaps,
): boolean {
  if (!as) return true
  const ac = normalizeAudioCodec(as.Codec)
  if (!ac) return false
  if (!REMUX_AUDIO_COPY_CODECS.has(ac)) return false
  switch (ac) {
    case 'aac':
      return (
        caps.isTypeSupported('audio/mp4; codecs="mp4a.40.2"') ||
        caps.isTypeSupported('audio/mp4; codecs="mp4a.40.5"')
      )
    case 'mp3':
      return caps.isTypeSupported('audio/mp4; codecs="mp3"')
    case 'ac3':
      return caps.isTypeSupported('audio/mp4; codecs="ac-3"')
    case 'eac3':
      return caps.isTypeSupported('audio/mp4; codecs="ec-3"')
    default:
      return false
  }
}

/**
 * 平台是否有任何一条可行的音频转码出口（同步粗判，真正选 AAC 还是 Opus 在
 * mseRemuxPlayer 里按 canEncodeAudio 运行时决定）：
 *   - 需要 WebCodecs AudioEncoder（旧 Safari 18 及以下没有 → 直接不可行，交给 libmedia）；
 *   - MSE 至少要能播 AAC (`mp4a.40.2`) 或 MP4 内 Opus (`opus`) 之一。
 */
export function hasTranscodableAudioTarget(caps: RemuxCaps): boolean {
  if (caps.hasAudioEncoder === false) return false
  return REMUX_TRANSCODE_AUDIO_TARGETS.some((t) =>
    caps.isTypeSupported(`audio/mp4; codecs="${t.codecParam}"`),
  )
}

/** 默认音轨的 L1 方案：原生可拷贝 → copy；官方扩展覆盖且平台能转码 → transcode；其余 unsupported。 */
export function audioRemuxMode(
  as: DecodeStreamLike | undefined | null,
  caps: RemuxCaps,
): RemuxAudioMode {
  if (!as) return 'copy'
  const ac = normalizeAudioCodec(as.Codec)
  if (!ac) return 'unsupported'
  if (audioRemuxable(as, caps)) return 'copy'
  if (REMUX_AUDIO_WASM_EXTENSIONS[ac] && hasTranscodableAudioTarget(caps)) return 'transcode'
  return 'unsupported'
}

/**
 * 当前源能否走 L1 remux：容器 + 视频（硬件解码面）+ 默认音轨（原生拷贝或 Phase 2
 * WASM 解码转码）三项全部可行。FLAC/Opus/MP2/PCM 等未接扩展的音频、或平台没有
 * 可用转码出口（无 AudioEncoder / MSE 不认 AAC、Opus）返回 capable=false，由调用方
 * 按原路由回落 libmedia/提示卡。
 */
export function canRemuxLossless(
  source: DecodeSourceLike,
  caps: RemuxCaps,
): RemuxCapability {
  const container = (source.Container || '').toLowerCase()
  const streams = source.MediaStreams || []
  const vs = streams.find((s) => s.Type === 'Video')
  const as = defaultAudioStreamOf(streams, source.DefaultAudioStreamIndex)
  const videoCodec = normalizeVideoCodec(vs?.Codec)
  const audioCodec = as ? normalizeAudioCodec(as?.Codec) : ''
  const audioMode: RemuxAudioMode = as ? audioRemuxMode(as, caps) : 'copy'
  const audioExtension =
    audioMode === 'transcode' ? REMUX_AUDIO_WASM_EXTENSIONS[audioCodec] ?? '' : ''
  const result = (
    capable: boolean,
    reason: RemuxReason,
  ): RemuxCapability => ({
    capable,
    reason,
    videoCodec,
    audioCodec,
    audioMode: capable ? (audioMode === 'transcode' ? 'transcode' : 'copy') : 'copy',
    audioExtension: capable ? audioExtension : '',
  })

  if (!caps.mseApi) return result(false, 'no-mse-api')
  if (!REMUX_CONTAINERS.has(container)) return result(false, 'container')
  if (!streams.length) return result(false, 'no-streams')
  if (!vs) return result(false, 'no-video')
  if (!REMUX_VIDEO_CODECS.has(videoCodec)) return result(false, 'video-codec')
  if (!videoRemuxable(vs, caps)) return result(false, 'video-unsupported')
  if (as && audioMode === 'unsupported') return result(false, 'audio-unsupported')
  return result(true, '')
}

/** 拼 MSE SourceBuffer 的 mime：video/mp4; codecs="v, a"（无音轨时只列视频）。 */
export function buildRemuxMime(videoCodecString: string, audioCodecString?: string | null): string {
  const codecs = audioCodecString ? `${videoCodecString}, ${audioCodecString}` : videoCodecString
  return `video/mp4; codecs="${codecs}"`
}

/**
 * 给中继取流地址追加 ?mse=1（Phase 0 后端按此标记收窄预读窗）；
 * 保留原 query/hash，已有 mse 参数会覆盖为 1；相对地址保持相对形态。
 */
export function withRemuxMarker(rawUrl: string): string {
  if (!rawUrl) return rawUrl
  try {
    const base =
      typeof location !== 'undefined' ? location.href : 'http://aetrix.invalid/'
    const u = new URL(rawUrl, base)
    u.searchParams.set('mse', '1')
    if (/^(?:[a-z][a-z0-9+.-]*:|\/\/)/i.test(rawUrl)) return u.toString()
    return `${u.pathname}${u.search}${u.hash}`
  } catch {
    const hashIdx = rawUrl.indexOf('#')
    const body = hashIdx >= 0 ? rawUrl.slice(0, hashIdx) : rawUrl
    const hash = hashIdx >= 0 ? rawUrl.slice(hashIdx) : ''
    const sep = body.includes('?') ? '&' : '?'
    return `${body}${sep}mse=1${hash}`
  }
}

// ---------- 开关读取（公开端点，只读一个布尔值） ----------

let remuxEnabledPromise: Promise<boolean> | null = null

/** 读一次 /api/site/web-remux 并做页面级缓存：取不到/超时/non-2xx 一律按 false。 */
export function fetchRemuxEnabled(): Promise<boolean> {
  if (remuxEnabledPromise) return remuxEnabledPromise
  remuxEnabledPromise = (async () => {
    try {
      const controller = new AbortController()
      const timer = setTimeout(() => controller.abort(), 5000)
      try {
        const res = await fetch('/api/site/web-remux', { signal: controller.signal })
        if (!res.ok) return false
        const data = (await res.json()) as { enabled?: unknown }
        return data?.enabled === true
      } finally {
        clearTimeout(timer)
      }
    } catch {
      return false
    }
  })()
  return remuxEnabledPromise
}

/** 仅测试用：清掉开关缓存，让下一轮重新读。 */
export function __resetRemuxEnabledCache(): void {
  remuxEnabledPromise = null
}
