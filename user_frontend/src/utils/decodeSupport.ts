/**
 * 解码能力探测：判断一个版本（MediaSource）的视频/音频编码，
 * 当前浏览器能不能用 <video> 原生解出来。
 *
 * 形态对齐 参考站 播放页：起播前先做能力探测（它用
 * VideoDecoder.isConfigSupported 决定要不要下载 wasm 解码器），
 * 探到解不了就当场给用户明确提示和出路，不等播放失败了再猜。
 * 我方不自备 wasm 解码器（友站那套是 FFmpeg GPL 构建，不分发），
 * 提示的出路落在现行真实路径：换同片能播的版本，或回详情页用
 * 第三方播放器 App 打开（App 自带解码）。
 *
 * 信号口径：
 * - 主信号 canPlayType —— <video> 元素自己的口径，最贴近真实结果；
 * - 复核信号 WebCodecs isConfigSupported —— 只有它明确说「能解」时
 *   才推翻主信号的「解不了」，避免误拦本来能播的版本。
 * 信号不全（编码参数不在表里、容器认不出）一律判 unknown 放行先播，
 * 失败后再用同步探测结果生成对症文案。
 */

export interface DecodeStreamLike {
  Index?: number
  Type: string
  Codec?: string
  Width?: number | null
  Height?: number | null
  /** 后端 _stream_dto 已下发的真实探测字段（有值才发）：MSE 预检按
      真实参数拼 mime 串用（softDecode.ts 的 mseMimeCandidates） */
  Profile?: string | null
  Level?: number | null
  BitDepth?: number | null
}

export interface DecodeSourceLike {
  Id: string
  Container?: string
  MediaStreams?: DecodeStreamLike[]
  /** 默认音频轨 Index（后端已下发）：探测以实际播放的轨为准，
      缺失时回落第一条音频轨。 */
  DefaultAudioStreamIndex?: number | null
}

export type DecodeStatus = 'supported' | 'unsupported' | 'unknown'

export interface DecodeVerdict {
  status: DecodeStatus
  badVideo: boolean
  badAudio: boolean
  /** 解不了的视频编码展示名（如 HEVC），没有为空串 */
  videoName: string
  /** 解不了的音频编码展示名（如 AC3），没有为空串 */
  audioName: string
  /**
   * 起播前可直接拦：容器是浏览器原生可播面（mp4/mov/webm），
   * 且信号确凿（canPlayType 明确不支持、WebCodecs 不反对）。
   * 其余容器（mkv 等）保持「先试着播」，失败时用 verdict 写文案。
   */
  hardBlock: boolean
  /**
   * 坏在平台级无解的编码上（NEVER_DECODE_* 命中）：原生、MSE、
   * 软解三条路都没有这个解码器，与容器无关、起播前可直接拦，
   * 不必先试原生再失败。
   */
  neverDecode: boolean
}

const CONTAINER_MIME: Record<string, string> = {
  mp4: 'video/mp4',
  mov: 'video/mp4',
  m4v: 'video/mp4',
  webm: 'video/webm',
  mkv: 'video/x-matroska',
  ts: 'video/mp2t',
  m2ts: 'video/mp2t',
  avi: 'video/x-msvideo',
  mpg: 'video/mpeg',
  mpeg: 'video/mpeg',
}

const NATIVE_CONTAINERS = new Set(['mp4', 'mov', 'm4v', 'webm'])

/**
 * 平台级无解的编码（归一化后）：主流浏览器在 <video>、MSE、
 * WebCodecs 三条原生路径上都没有 MPEG-1/2 视频与 MP2 音频的
 * 解码器，canPlayType 也没有可问的参数串；站内软解子集同样不
 * 含（softDecode.ts 的 SOFT_*_CODECS 与 CODEC_WASM_FILE）。这
 * 类编码探不探都是同一个结论，直接定案「解不了」，不再判
 * unknown 放行去撞原生 code=4——2026-12-04《上错花轿嫁对郎》
 * S1E1（mpg 容器＋mpeg2video＋mp2）事故：探测全程 unknown，
 * 先试原生、浏览器拒源后又落到「源暂时不可用」的误导文案，
 * 而源本身经服务端实测 206 正常出字节、毫无问题。
 */
const NEVER_DECODE_VIDEO_CODECS = new Set(['mpeg2video', 'mpeg1video'])
const NEVER_DECODE_AUDIO_CODECS = new Set(['mp2'])

/**
 * 音频转码可用的视频编码（与服务端 s7_audiotranscode.go 的转码
 * 资格口径同源）：画面原样复制进 HLS 的 MPEG-TS 分片，只转音频。
 * 只认 H.264——H.264 在 TS 与 fMP4 里 Safari 都有硬解；HEVC 按
 * Apple HLS 制作规范规则 1.5 必须装 fMP4，装进 TS 后 Safari 原生
 * HLS 只出音频、不出画面（2026-12-08《古乐风华录》S01E01 黑屏
 * 事故）；AV1/VP9 在 Safari HLS 里同样无解。HEVC/AV1/VP9 不再
 * 进这条路，改走软解/MSE（4K 第一顺位本就是 MSE）。
 */
const TRANSCODEABLE_VIDEO_CODECS = new Set(['h264'])

/**
 * 视频轨编码是否可走音频转码（画面原样复制、只转音频）：
 * 只看编码本身，不看容器——Safari 对 video/x-matroska 的
 * canPlayType 恒回 ""，容器 mime 会把所有 MKV 的视频侧都判坏，
 * 用 verdict.badVideo 当门禁会让 MKV 永走不进转码分支（2026-12-08
 * 《香肠派对》S01E01 真机事故：MKV+H264+EAC3 被判 badVideo，
 * 转码分支恒假、一次 audio-transcode.m3u8 请求都没发出去）。
 * 无视频轨返回 false。
 */
export function isVideoTranscodeable(source: DecodeSourceLike): boolean {
  const vs = (source.MediaStreams || []).find((s) => s.Type === 'Video')
  if (!vs) return false
  const vCodec = normalizeVideoCodec(vs?.Codec)
  return TRANSCODEABLE_VIDEO_CODECS.has(vCodec) && !NEVER_DECODE_VIDEO_CODECS.has(vCodec)
}

/** 归一化编码 → canPlayType 的 codecs 参数（RFC 6381） */
const VIDEO_PARAM: Record<string, string> = {
  h264: 'avc1.640028',
  hevc: 'hvc1.1.6.L93.B0',
  av1: 'av01.0.08M.08',
  vp9: 'vp09.00.10.08',
  vp8: 'vp8',
  mpeg4: 'mp4v.20.8',
  vc1: 'vc-1',
}

const AUDIO_PARAM: Record<string, string> = {
  aac: 'mp4a.40.2',
  mp3: 'mp3',
  ac3: 'ac-3',
  eac3: 'ec-3',
  opus: 'opus',
  vorbis: 'vorbis',
  flac: 'flac',
  dts: 'dts',
  truehd: 'truehd',
}

/** 归一化编码 → WebCodecs codec 串（仅视频复核用） */
const WEBCODECS_PARAM: Record<string, string> = {
  h264: 'avc1.640028',
  hevc: 'hev1.1.6.L93.B0',
  av1: 'av01.0.08M.08',
  vp9: 'vp09.00.10.08',
}

const DISPLAY_NAME: Record<string, string> = {
  h264: 'H.264',
  hevc: 'HEVC',
  av1: 'AV1',
  vp9: 'VP9',
  vp8: 'VP8',
  mpeg4: 'MPEG-4',
  vc1: 'VC-1',
  mpeg2video: 'MPEG-2',
  mpeg1video: 'MPEG-1',
  mp2: 'MP2',
  aac: 'AAC',
  mp3: 'MP3',
  ac3: 'AC3',
  eac3: 'EAC3',
  opus: 'Opus',
  vorbis: 'Vorbis',
  flac: 'FLAC',
  dts: 'DTS',
  truehd: 'TrueHD',
}

export function normalizeVideoCodec(raw?: string): string {
  const c = (raw || '').toLowerCase().replace(/[^a-z0-9]/g, '')
  if (c === 'h265' || c === 'x265' || c === 'hvc1' || c === 'hev1') return 'hevc'
  if (c === 'avc' || c === 'avc1' || c === 'x264') return 'h264'
  if (c === 'vp09') return 'vp9'
  return c
}

export function normalizeAudioCodec(raw?: string): string {
  const c = (raw || '').toLowerCase().replace(/[^a-z0-9]/g, '')
  if (c === 'dca' || c === 'dtshd' || c === 'dtsma') return 'dts'
  if (c === 'ddp' || c === 'ac3plus') return 'eac3'
  if (c === 'mp4a') return 'aac'
  return c
}

interface ProbeSide {
  probed: boolean
  bad: boolean
  name: string
}

function probeSide(
  el: HTMLVideoElement,
  mime: string,
  param: string | undefined,
  codec: string,
): ProbeSide {
  if (!param) return { probed: false, bad: false, name: '' }
  const answer = el.canPlayType(`${mime}; codecs="${param}"`)
  const bad = answer === ''
  return { probed: true, bad, name: bad ? DISPLAY_NAME[codec] || codec.toUpperCase() : '' }
}

/** 同步探测（只要 canPlayType）：起播前拦截与失败后写文案共用 */
export function probeDecodeSync(source: DecodeSourceLike): DecodeVerdict {
  const empty: DecodeVerdict = {
    status: 'unknown',
    badVideo: false,
    badAudio: false,
    videoName: '',
    audioName: '',
    hardBlock: false,
    neverDecode: false,
  }
  const streams = source.MediaStreams || []
  const vs = streams.find((s) => s.Type === 'Video')
  // 音频以默认轨为准（DefaultAudioStreamIndex）：播的哪轨就探哪轨；
  // 字段缺失时回落第一条音频轨（行为与原来一致）。此前探第一条音
  // 轨，默认轨是 EAC3 而首轨是 AAC 的片子会被误判为“能播”，原生
  // 播出来却是无声的默认轨。
  const defAudioIdx = source.DefaultAudioStreamIndex
  const as =
    (defAudioIdx !== undefined && defAudioIdx !== null
      ? streams.find((s) => s.Type === 'Audio' && s.Index === defAudioIdx)
      : undefined) ?? streams.find((s) => s.Type === 'Audio')
  const vCodec = normalizeVideoCodec(vs?.Codec)
  const aCodec = normalizeAudioCodec(as?.Codec)
  // 平台级无解的编码先定案（与容器无关：mkv/ts 里装 MPEG-2 同样
  // 无解）。容器认不出时其余信号无从问起，仍按 unknown 放行，
  // 但定案结果要在这种情况下也留得住，故先于 mime 早退算好。
  const vNever = !!vs && NEVER_DECODE_VIDEO_CODECS.has(vCodec)
  const aNever = !!as && NEVER_DECODE_AUDIO_CODECS.has(aCodec)
  const neverSide = (codec: string): ProbeSide => ({
    probed: true,
    bad: true,
    name: DISPLAY_NAME[codec] || codec.toUpperCase(),
  })
  const mime = CONTAINER_MIME[(source.Container || '').toLowerCase()]
  if (!mime || !streams.length) {
    if (!vNever && !aNever) return empty
    return {
      status: 'unsupported',
      badVideo: vNever,
      badAudio: aNever,
      videoName: vNever ? neverSide(vCodec).name : '',
      audioName: aNever ? neverSide(aCodec).name : '',
      hardBlock: false,
      neverDecode: true,
    }
  }
  const el = document.createElement('video')
  const v: ProbeSide = vNever
    ? neverSide(vCodec)
    : vs
      ? probeSide(el, mime, VIDEO_PARAM[vCodec], vCodec)
      : { probed: false, bad: false, name: '' }
  const a: ProbeSide = aNever
    ? neverSide(aCodec)
    : as
      ? probeSide(el, mime, AUDIO_PARAM[aCodec], aCodec)
      : { probed: false, bad: false, name: '' }
  return {
    status: v.bad || a.bad ? 'unsupported' : v.probed || a.probed ? 'supported' : 'unknown',
    badVideo: v.bad,
    badAudio: a.bad,
    videoName: v.name,
    audioName: a.name,
    hardBlock: false,
    neverDecode: vNever || aNever,
  }
}

/** 完整探测：同步结果之上再用 WebCodecs 复核，并算出能否起播前直拦 */
export async function probeDecode(source: DecodeSourceLike): Promise<DecodeVerdict> {
  const verdict = probeDecodeSync(source)
  if (verdict.status !== 'unsupported') return verdict
  // WebCodecs 复核：视频硬解其实可用时不要起播前拦死，降为先试着播，
  // 真失败了还有失败路径的对症文案兜底。
  const webcodecsOk = verdict.badVideo ? await webcodecsVideoSupported(source) : false
  const container = (source.Container || '').toLowerCase()
  // 平台级无解的编码与容器无关地可直拦（WebCodecs 对这类编码
  // 没有参数串可问，webcodecsOk 恒为 false，不会误推翻定案）。
  return {
    ...verdict,
    hardBlock: (NATIVE_CONTAINERS.has(container) || verdict.neverDecode) && !webcodecsOk,
  }
}

interface WebCodecsWindow {
  VideoDecoder?: {
    isConfigSupported(cfg: {
      codec: string
      codedWidth: number
      codedHeight: number
    }): Promise<{ supported?: boolean }>
  }
}

async function webcodecsVideoSupported(source: DecodeSourceLike): Promise<boolean> {
  try {
    const vd = (window as unknown as WebCodecsWindow).VideoDecoder
    if (!vd) return false
    const vs = (source.MediaStreams || []).find((s) => s.Type === 'Video')
    const param = WEBCODECS_PARAM[normalizeVideoCodec(vs?.Codec)]
    if (!param) return false
    const res = await vd.isConfigSupported({
      codec: param,
      codedWidth: vs?.Width || 1280,
      codedHeight: vs?.Height || 720,
    })
    return !!res?.supported
  } catch {
    return false
  }
}
