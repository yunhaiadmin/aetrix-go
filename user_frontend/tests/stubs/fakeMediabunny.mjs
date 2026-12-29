// 仅测试用：最小 mediabunny 假实现（由 tests/fakeMediabunny.hooks.mjs 把
// mseRemuxPlayer.ts 里的 import('mediabunny') 指到这里），让
// createMseRemuxPlayer / createPipeline 的真实流程能在 node 里真跑：
// 起播、廉价 seek、暂停态重建、配额腾挪、视频拷贝断言、stale dispose。
//
// 形状对齐 mediabunny 1.66.8 的公开类型（Input / Conversion / Output ...），
// 不模拟真实封装/解码，只驱动 mseRemuxPlayer 的分支。

export const MATROSKA = Object.freeze({ name: 'matroska' })
export const MPEG_TS = Object.freeze({ name: 'mpeg-ts' })

export const state = {
  /** MSE isTypeSupported 判定 */
  mseSupport: () => true,
  videoCodecParam: 'avc1.640028',
  audioCodecParam: 'mp4a.40.2',
  audioCodecName: 'aac',
  hasAudio: true,
  duration: 120,
  /** 每次 await getPrimary*Track 的延迟（模拟 Range 读取慢） */
  trackDelayMs: 0,
  /** 视频轨显示尺寸（getDisplayHeight/getDisplayWidth 返回；0 = 未知） */
  videoDisplayHeight: 0,
  videoDisplayWidth: 0,
  /** 平台编码器探测（canEncodeAudio） */
  canEncodeAudio: async () => true,
  /** Conversion.init 后 output 里视频轨的 source 形态 */
  videoSourceMode: 'copy', // 'copy' | 'transcode' | 'unknown' | 'no-tracks' | 'no-video'
  /** execute 每次写入的分片数与间隔 */
  chunksPerExecute: 1,
  chunkIntervalMs: 0,
  /** 注入的新分片生效前钩子（测试在写入前改 SourceBuffer 状态） */
  onChunkWrite: null,
  inputs: [],
  urlSources: [],
  outputs: [],
  conversions: [],
  initCalls: 0,
}

export function __resetState(over = {}) {
  state.mseSupport = () => true
  state.videoCodecParam = 'avc1.640028'
  state.audioCodecParam = 'mp4a.40.2'
  state.audioCodecName = 'aac'
  state.hasAudio = true
  state.duration = 120
  state.trackDelayMs = 0
  state.videoDisplayHeight = 0
  state.videoDisplayWidth = 0
  state.canEncodeAudio = async () => true
  state.videoSourceMode = 'copy'
  state.chunksPerExecute = 1
  state.chunkIntervalMs = 0
  state.onChunkWrite = null
  state.inputs = []
  state.urlSources = []
  state.outputs = []
  state.conversions = []
  state.initCalls = 0
  for (const [k, v] of Object.entries(over)) state[k] = v
}

const delay = (ms) => new Promise((r) => setTimeout(r, ms))

export class Quality {
  constructor(options) {
    this.options = options
  }
}

export class UrlSource {
  constructor(url, options) {
    this.url = url
    this.options = options
    state.urlSources.push(this)
  }
}

class FakeTrack {
  constructor(kind) {
    this.kind = kind
  }
  async getCodecParameterString() {
    return this.kind === 'video' ? state.videoCodecParam : state.audioCodecParam
  }
  async getCodec() {
    return this.kind === 'video' ? 'avc' : state.audioCodecName
  }
  async getDisplayHeight() {
    return this.kind === 'video' ? state.videoDisplayHeight : 0
  }
  async getDisplayWidth() {
    return this.kind === 'video' ? state.videoDisplayWidth : 0
  }
}

export class Input {
  constructor(options) {
    this.options = options
    this.disposed = false
    this.disposeCalls = 0
    state.inputs.push(this)
  }
  async getPrimaryVideoTrack() {
    if (state.trackDelayMs) await delay(state.trackDelayMs)
    return new FakeTrack('video')
  }
  async getPrimaryAudioTrack() {
    if (state.trackDelayMs) await delay(state.trackDelayMs)
    return state.hasAudio ? new FakeTrack('audio') : null
  }
  async getFirstTimestamp() {
    return 0
  }
  async getDurationFromMetadata() {
    return state.duration
  }
  dispose() {
    this.disposed = true
    this.disposeCalls += 1
  }
}

/** 拷贝管线（无损）建的是这个名字的 source；outputVideoTracksCopied 靠构造器名区分 */
export class EncodedVideoPacketSource {
  constructor(codec) {
    this.codec = codec
  }
}

/** 重编码管线（VideoSampleSource）带 _encoder 私有字段 */
export class VideoSampleSource {
  constructor() {
    this._encoder = {}
  }
}

export class Mp4OutputFormat {
  constructor(options) {
    this.options = options
  }
}

export class StreamTarget {
  constructor(stream) {
    this.stream = stream
  }
}

export class Output {
  constructor(options) {
    this.options = options
    this.format = options.format
    this.target = options.target
    this.state = 'pending'
    this.tracks = []
    this.cancelCalls = 0
    state.outputs.push(this)
  }
  async cancel() {
    this.cancelCalls += 1
    this.state = 'canceled'
  }
}

export async function canEncodeAudio(codec, opts) {
  return !!(await state.canEncodeAudio(codec, opts))
}

export class Conversion {
  constructor(options) {
    this.options = options
    this.input = options.input
    this.output = options.output
    this.isValid = true
    this.utilizedTracks = []
    this.discardedTracks = []
    this._state = 'idle'
    this._canceled = false
  }
  get state() {
    return this._state
  }
  static async init(options) {
    state.initCalls += 1
    const conv = new Conversion(options)
    const out = options.output
    const mode = state.videoSourceMode
    if (mode === 'copy') {
      out.tracks.push({ type: 'video', source: new EncodedVideoPacketSource('avc') })
    } else if (mode === 'transcode') {
      out.tracks.push({ type: 'video', source: new VideoSampleSource() })
    } else if (mode === 'unknown') {
      out.tracks.push({ type: 'video', source: { mystery: true } })
    } else if (mode === 'no-video') {
      out.tracks.push({ type: 'audio', source: {} })
    }
    if (state.hasAudio && mode !== 'no-tracks') {
      out.tracks.push({ type: 'audio', source: {} })
    }
    const utilized = []
    if (mode !== 'no-video' && mode !== 'no-tracks') {
      utilized.push({ isVideoTrack: () => true, isAudioTrack: () => false })
    }
    if (state.hasAudio && mode !== 'no-tracks') {
      utilized.push({ isVideoTrack: () => false, isAudioTrack: () => true })
    }
    conv.utilizedTracks = utilized
    conv.isValid = utilized.length > 0
    state.conversions.push(conv)
    return conv
  }
  async execute() {
    this._state = 'executing'
    const stream = this.output?.target?.stream
    if (!stream) {
      this._state = 'done'
      return
    }
    const writer = stream.getWriter()
    try {
      for (let i = 0; i < state.chunksPerExecute; i += 1) {
        if (this._canceled) break
        if (state.chunkIntervalMs) await delay(state.chunkIntervalMs)
        if (state.onChunkWrite) await state.onChunkWrite(i)
        await writer.write({ data: new Uint8Array(8) })
      }
      await writer.close().catch(() => {})
      this._state = 'done'
    } catch (e) {
      this._state = 'done'
      throw e
    }
  }
  async cancel() {
    this._canceled = true
    this._state = 'canceled'
    try {
      await this.output?.cancel()
    } catch {
      /* 忽略 */
    }
  }
}
