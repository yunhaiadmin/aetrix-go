/**
 * Phase 2 按需音频 WASM 解码扩展（@mediabunny/ac3 / @mediabunny/dts / @mediabunny/truehd）：
 * 三个官方扩展（均 MPL-2.0，包内 FFmpeg WASM 为 LGPL-2.1+）各自通过独立动态 import()
 * 分包，只在 L1 remux 路径下碰到浏览器 MSE 解不了的对应音轨时才加载并注册解码器。
 *
 * 设计口径（架构评估报告 §5/§6 Phase 2）：
 *   - 普通 AAC/MP3 或平台原生可拷的 AC-3/E-AC-3（Safari）走 copy，绝不触碰任何扩展分包；
 *   - web_remux_enabled=false 时 WebPlayerView 根本不进 L1，更不会加载这些包；
 *   - 加载/初始化/转码任何一步失败都直接抛错，由 createMseRemuxPlayer 清理后 reject，
 *     WebPlayerView 路由继续走现有 libmedia 软解，绝不卡死或无声白屏；
 *   - 解码后的 PCM 由 mediabunny Conversion 下混/重采样成 2 声道 48kHz，再交给浏览器
 *     WebCodecs AudioEncoder 编码为 AAC（首选）/ MP4 内 Opus（Chrome 桌面 Linux 等没有
 *     AAC 编码器时的次选）封装进 fMP4；两者都不可用则抛错回落。
 *   - 视频轨仍只做无损拷贝（copy.mode='preferred' 只对音轨生效：音轨显式指定目标 codec
 *     强制转码；视频在 MP4 输出下满足拷贝条件，不会悄悄转视频）。
 */
import {
  REMUX_TRANSCODE_AUDIO_TARGETS,
  buildRemuxMime,
  remuxAudioWasmExtension,
  type RemuxAudioExtension,
} from './remuxSupport'

export interface AudioWasmModuleLoaders {
  ac3: () => Promise<void>
  dts: () => Promise<void>
  truehd: () => Promise<void>
}

/** 默认加载器：每个扩展一个独立动态 import()（Vite 各自切成独立懒加载分包） */
const defaultLoaders: AudioWasmModuleLoaders = {
  ac3: async () => {
    const mod = await import('@mediabunny/ac3')
    mod.registerAc3Decoder()
  },
  dts: async () => {
    const mod = await import('@mediabunny/dts')
    mod.registerDtsDecoder()
  },
  truehd: async () => {
    const mod = await import('@mediabunny/truehd')
    mod.registerTrueHdDecoder()
  },
}

let loaders: AudioWasmModuleLoaders = defaultLoaders
const loaded: Partial<Record<RemuxAudioExtension, Promise<void>>> = {}

function errorMessage(e: unknown): string {
  if (e instanceof Error) return e.message || e.name
  if (typeof e === 'string') return e
  try {
    return JSON.stringify(e)
  } catch {
    return String(e)
  }
}

/**
 * 按需加载并注册对应官方解码扩展（同一扩展只加载一次；失败清缓存允许下次重试）。
 * 成功或失败都会保留明确的错误信息，调用方据此回落。
 */
export function loadAudioWasmDecoder(ext: RemuxAudioExtension): Promise<void> {
  const existing = loaded[ext]
  if (existing) return existing
  const p = Promise.resolve()
    .then(() => loaders[ext]())
    .catch((e: unknown) => {
      delete loaded[ext]
      throw new Error(`音频解码扩展 @mediabunny/${ext} 加载失败：${errorMessage(e)}`)
    })
  loaded[ext] = p
  return p
}

/** 仅测试用：替换加载器 / 清空已加载缓存。传 null 恢复默认。 */
export function __setAudioWasmLoadersForTest(
  next: Partial<AudioWasmModuleLoaders> | null,
): void {
  loaders = next ? { ...defaultLoaders, ...next } : defaultLoaders
  for (const k of Object.keys(loaded)) delete loaded[k as RemuxAudioExtension]
}

export const REMUX_TRANSCODE_NUMBER_OF_CHANNELS = 2
export const REMUX_TRANSCODE_SAMPLE_RATE = 48000

export interface RemuxAudioDecisionInput {
  /** 源视频轨参数串（如 avc1.640028 / hvc1.2.4.L150.B0） */
  videoCodecParam: string
  /** 源音轨参数串（如 mp4a.40.2 / ec-3 / dts / truehd）；无音轨为 null */
  audioCodecParam: string | null
  /** mediabunny track.getCodec()（ac3/eac3/dts/truehd/aac…）；无音轨为 '' */
  audioCodecName: string
  /** 平台 MSE isTypeSupported；null/undefined 表示平台没有静态询问接口（按支持处理） */
  isTypeSupported?: ((mime: string) => boolean) | null
  canEncodeAudio: (
    codec: 'aac' | 'opus',
    config: { numberOfChannels: number; sampleRate: number; bitrate: number },
  ) => Promise<boolean>
  /** 默认 loadAudioWasmDecoder；单测注入桩 */
  loadDecoder?: (ext: RemuxAudioExtension) => Promise<void>
}

export interface RemuxAudioTranscodePlan {
  codec: 'aac' | 'opus'
  codecParam: string
  bitrate: number
  numberOfChannels: number
  sampleRate: number
}

/**
 * 音频编码器探测缓存（低优先级稳健修复 · 编码器先探后载）：
 * 同一目标编码/参数只问一次 WebCodecs AudioEncoder（canEncodeAudio），支持与
 * 不支持都缓存。平台没有任何可用编码器时在加载 WASM 解码扩展（0.7–1.65 MB
 * 独立分包）之前就判死回落，不白下分片。
 */
const encoderProbeCache = new Map<string, Promise<boolean>>()

function probeAudioEncoder(
  input: RemuxAudioDecisionInput,
  codec: 'aac' | 'opus',
  config: { numberOfChannels: number; sampleRate: number; bitrate: number },
): Promise<boolean> {
  const key = `${codec}:${config.numberOfChannels}:${config.sampleRate}:${config.bitrate}`
  const hit = encoderProbeCache.get(key)
  if (hit) return hit
  const p = Promise.resolve()
    .then(() => input.canEncodeAudio(codec, config))
    .then((ok) => !!ok)
    .catch(() => false)
  encoderProbeCache.set(key, p)
  return p
}

/** 仅测试用：清空音频编码器探测缓存（模拟新页面会话 / 换环境）。 */
export function __resetRemuxAudioEncoderProbeCacheForTest(): void {
  encoderProbeCache.clear()
}

export interface RemuxAudioDecision {
  /** 最终写进 SourceBuffer 的 video/mp4 mime */
  mime: string
  /** null = 原样无损拷贝源音轨（或本来就没音轨） */
  transcode: RemuxAudioTranscodePlan | null
}

function mseSupports(
  isTypeSupported: ((mime: string) => boolean) | null | undefined,
  mime: string,
): boolean {
  if (!isTypeSupported) return true
  try {
    return !!isTypeSupported(mime)
  } catch {
    return false
  }
}

/**
 * 决定音轨怎么进 fMP4：
 *   1. 无音轨 → 视频单轨封装；
 *   2. 平台 MSE 原生能解源音轨（含 Safari 的 ac-3/ec-3）→ 原样拷贝，不加载任何扩展；
 *   3. 否则仅当编码属于官方扩展（ac3/eac3/dts/truehd）时按需加载对应 WASM 解码器，
 *      再从 AAC → Opus 里挑一个「MSE 能播且平台能编码」的目标音轨转码；
 *   4. 其他情况（flac/opus/未知编码、无可用编码器、扩展加载失败）直接抛错 → 回落。
 *
 * 顺序（稳健修复 · 编码器先探后载）：先按优先级探测/缓存 WebCodecs 编码器
 * （MSE 能播 + AudioEncoder 可编码），选出可用目标后才按需加载 WASM 解码扩展；
 * 没有任何可用编码器时直接抛错，绝不白下 0.7–1.65 MB 的扩展分片。
 */
export async function decideRemuxAudio(
  input: RemuxAudioDecisionInput,
): Promise<RemuxAudioDecision> {
  const { videoCodecParam, audioCodecParam, audioCodecName } = input
  const check = (mime: string) => mseSupports(input.isTypeSupported, mime)

  if (audioCodecParam === null) {
    const mime = buildRemuxMime(videoCodecParam, null)
    if (!check(mime)) throw new Error(`浏览器 MSE 不支持 ${mime}`)
    return { mime, transcode: null }
  }

  const rawMime = buildRemuxMime(videoCodecParam, audioCodecParam)
  if (check(rawMime)) return { mime: rawMime, transcode: null }

  const ext = remuxAudioWasmExtension(audioCodecName)
  if (!ext) throw new Error(`浏览器 MSE 不支持 ${rawMime}`)

  // 先探编码器（不先下扩展）：MSE 能播的目标 mime + 平台 AudioEncoder 真的可编码，
  // 选中第一个可用目标才去加载 WASM 解码扩展。
  const tried: string[] = []
  let chosen:
    | {
        target: (typeof REMUX_TRANSCODE_AUDIO_TARGETS)[number]
        mime: string
      }
    | null = null
  for (const target of REMUX_TRANSCODE_AUDIO_TARGETS) {
    const mime = buildRemuxMime(videoCodecParam, target.codecParam)
    if (!check(mime)) {
      tried.push(`${target.codec}:mse`)
      continue
    }
    const encodable = await probeAudioEncoder(input, target.codec, {
      numberOfChannels: REMUX_TRANSCODE_NUMBER_OF_CHANNELS,
      sampleRate: REMUX_TRANSCODE_SAMPLE_RATE,
      bitrate: target.bitrate,
    })
    if (!encodable) {
      tried.push(`${target.codec}:encoder`)
      continue
    }
    chosen = { target, mime }
    break
  }
  if (!chosen) {
    throw new Error(
      `没有可用的音频转码编码器（AAC / Opus）${tried.length ? `：${tried.join(', ')}` : ''}`,
    )
  }

  // 编码器可用才按需加载对应官方扩展（动态 import 独立分包）；失败错误向上抛，调用方回落
  const loadDecoder = input.loadDecoder ?? loadAudioWasmDecoder
  await loadDecoder(ext)

  return {
    mime: chosen.mime,
    transcode: {
      codec: chosen.target.codec,
      codecParam: chosen.target.codecParam,
      bitrate: chosen.target.bitrate,
      numberOfChannels: REMUX_TRANSCODE_NUMBER_OF_CHANNELS,
      sampleRate: REMUX_TRANSCODE_SAMPLE_RATE,
    },
  }
}
