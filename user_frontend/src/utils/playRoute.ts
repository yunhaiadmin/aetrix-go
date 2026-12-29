import type { DecodeVerdict } from './decodeSupport'

/** 浏览器基本播不动的容器：风险容器绝不以原生 <video> 收尾。 */
export const RISKY_CONTAINERS = new Set([
  'mkv',
  'avi',
  'wmv',
  'flv',
  'rmvb',
  'asf',
  'ts',
  'm2ts',
  'vob',
  'mpg',
  'mpeg',
])

export type PlayRouteStep =
  | 'transcode-alt'
  | 'remux'
  | 'soft'
  | 'soft-force'
  | 'mse-seek'
  | 'native'
  | 'card'

export interface PlayRouteInput {
  container: string
  /** 归一化后的视频编解码。 */
  videoCodec: string
  verdict: DecodeVerdict | undefined
  atSeconds: number
  /** softFailedFor.value === source.Id。 */
  softFailed: boolean
  /** fetchSoftDecodeEnabled() 的结果。 */
  softEnabled: boolean
  /** probeMseSeekSupport(source).supported。 */
  mseSeekSupported: boolean
  /** softDecodeResolutionGate(source, true).blocked。 */
  is4k: boolean
  /** 坏音且存在音频转码 alt。 */
  hasTranscodeAlt: boolean
  /** fetchRemuxEnabled() 的结果（/api/site/web-remux，默认 false）。 */
  remuxEnabled?: boolean
  /** canRemuxLossless(source, caps).capable（且本版本未失败过）。 */
  remuxCapable?: boolean
}

/**
 * 起播路由决策。风险容器即使编解码本身能解，也不能交给 Safari
 * 原生 <video>：容器 demux 不了会静默零帧。HEVC 风险容器有断点
 * 时先走 MSE 精确取簇，失败再强制软解；其余风险容器直接强制
 * 软解。软解不可用时出解码提示卡，绝不回落原生。
 */
export function decidePlayRoute(input: PlayRouteInput): PlayRouteStep[] {
  const risky = RISKY_CONTAINERS.has(input.container.toLowerCase())
  // L1 无损 remux 层：开关开且能力判定通过才进；默认（未传/关）与改造前完全等价。
  const remux = input.remuxEnabled === true && input.remuxCapable === true
  // 把 'remux' 插在既有路由最前面：失败后仍按原路（soft-force/soft/card/native）兜底。
  const withRemux = (steps: PlayRouteStep[]): PlayRouteStep[] =>
    remux ? ['remux', ...steps] : steps

  // ① 坏音转码 alt：保持现有行为，先试 alt（HLS 不是风险容器）。
  //    remux 开且可无损时先试低延迟的 L1，失败再回 HLS 音频转码。
  if (
    input.verdict?.status === 'unsupported' &&
    input.verdict.badAudio &&
    input.hasTranscodeAlt
  ) {
    return withRemux(['transcode-alt'])
  }

  // ② 风险容器：绝不以原生收尾。
  if (risky) {
    if (
      input.videoCodec === 'hevc' &&
      input.atSeconds > 0 &&
      input.mseSeekSupported &&
      !input.is4k
    ) {
      return withRemux(['mse-seek', 'soft-force', 'card'])
    }
    if (input.softEnabled && !input.softFailed) return withRemux(['soft-force', 'card'])
    return withRemux(['card'])
  }

  // ③ 非风险容器：L0 原生优先；探测判不支持时给 L1 remux 兜底，失败再走软解/原生。
  if (
    input.verdict?.status === 'unsupported' &&
    (input.verdict.badVideo || input.verdict.badAudio)
  ) {
    if (input.verdict.hardBlock) {
      const base: PlayRouteStep[] =
        input.softEnabled && !input.softFailed ? ['soft', 'card'] : ['card']
      return withRemux(base)
    }
    const steps: PlayRouteStep[] = []
    if (remux) steps.push('remux')
    if (input.softEnabled && !input.softFailed) steps.push('soft')
    steps.push('mse-seek', 'native')
    return steps
  }
  return ['mse-seek', 'native']
}

export interface NativeStallInput {
  container: string
  verdict: DecodeVerdict | undefined
  readyState: number
  bufferedLength: number
  hasVideoError: boolean
  currentTimeSeconds: number
  softFailed: boolean
  softEnabled: boolean
  subsetOk: boolean
}

/**
 * 原生看门狗零帧停滞时是否值得试一次强制软解。只认完整停滞形态：
 * 无数据、无缓冲、无 video.error、位置没推进，且软解开关开、未
 * 失败过、wasm 子集覆盖；同时容器是风险容器或探测已判不支持。
 */
export function shouldRetrySoftOnNativeStall(i: NativeStallInput): boolean {
  if (i.readyState !== 0) return false
  if (i.bufferedLength !== 0) return false
  if (i.hasVideoError) return false
  if (i.currentTimeSeconds > 0.5) return false
  if (!i.softEnabled || i.softFailed) return false
  if (!i.subsetOk) return false
  if (
    !(
      RISKY_CONTAINERS.has(i.container.toLowerCase()) ||
      i.verdict?.status === 'unsupported'
    )
  ) {
    return false
  }
  return true
}
