// 仅测试用：最小 MediaSource / SourceBuffer / <video> 假环境，供
// tests/mseRemuxPlayback.test.mjs 在 node 里驱动 createMseRemuxPlayer 的真实流程。
// 只覆盖 mseRemuxPlayer.ts 实际用到的接口（addSourceBuffer / appendBuffer /
// remove / buffered / updateend / sourceopen / 视频属性与事件）。

export function makeRanges(pairs) {
  const list = pairs.map((p) => [p[0], p[1]])
  return {
    length: list.length,
    start: (i) => list[i][0],
    end: (i) => list[i][1],
  }
}

class FakeSourceBuffer extends EventTarget {
  constructor(env, mime) {
    super()
    this.env = env
    this.mime = mime
    this.updating = false
    this.timestampOffset = 0
    this._ranges = []
    this.removes = []
    this.appends = 0
    this.aborts = 0
    /** 接下来多少次 appendBuffer 同步抛 QuotaExceededError */
    this.quotaFailuresLeft = 0
    this._end = 0
  }
  get buffered() {
    return makeRanges(this._ranges)
  }
  /** 测试用：直接摆出缓冲区间（视频元素与外层 buffered 同步） */
  seedRanges(pairs) {
    this._ranges = pairs.map((p) => [p[0], p[1]])
    this._end = this._ranges.length ? this._ranges[this._ranges.length - 1][1] : 0
    this.env.video.buffered = this.buffered
    this.env.video.readyState = Math.max(this.env.video.readyState, 4)
  }
  appendBuffer() {
    if (this.quotaFailuresLeft > 0) {
      this.quotaFailuresLeft -= 1
      const err = new Error('SourceBuffer quota exceeded (fake)')
      err.name = 'QuotaExceededError'
      throw err
    }
    this.updating = true
    this.appends += 1
    setImmediate(() => {
      const start = Math.max(this.timestampOffset, this._end)
      const end = start + 1
      this._ranges.push([start, end])
      this._end = end
      this.env.video.buffered = this.buffered
      this.env.video.readyState = 4
      this.updating = false
      this.dispatchEvent(new Event('updateend'))
    })
  }
  remove(start, end) {
    this.removes.push([start, end])
    this.updating = true
    setImmediate(() => {
      const next = []
      for (const [s, e] of this._ranges) {
        if (e <= start || s >= end) {
          next.push([s, e])
          continue
        }
        if (s < start) next.push([s, start])
        if (e > end) next.push([end, e])
      }
      this._ranges = next
      this.env.video.buffered = this.buffered
      this.updating = false
      this.dispatchEvent(new Event('updateend'))
    })
  }
  abort() {
    this.aborts += 1
    this.updating = false
  }
}

class FakeMediaSource extends EventTarget {
  constructor(env) {
    super()
    this.env = env
    this.readyState = 'closed'
    this.duration = NaN
    this.sourceBuffers = []
  }
  addSourceBuffer(mime) {
    const sb = new FakeSourceBuffer(this.env, mime)
    this.sourceBuffers.push(sb)
    this.env.sourceBuffers.push(sb)
    return sb
  }
  endOfStream() {
    this.readyState = 'ended'
  }
}

class FakeVideo extends EventTarget {
  constructor() {
    super()
    this._src = ''
    this._env = null
    this.currentTime = 0
    this.paused = true
    this.ended = false
    this.readyState = 0
    this.networkState = 2
    this.duration = NaN
    this.seeking = false
    this.error = null
    this.buffered = makeRanges([])
    this.seekable = makeRanges([])
    this.playbackRate = 1
    this.volume = 1
    this.muted = false
    this.disableRemotePlayback = false
    this.playCalls = 0
    this.pauseCalls = 0
    this.loadCalls = 0
    this.removeAttributeCalls = 0
  }
  get src() {
    return this._src
  }
  set src(v) {
    this._src = v
    this._env?.onSrcSet?.(this, v)
  }
  removeAttribute(name) {
    if (name === 'src') {
      this._src = ''
      this.removeAttributeCalls += 1
    }
  }
  load() {
    this.loadCalls += 1
    this.readyState = 0
    this.paused = true
  }
  play() {
    this.playCalls += 1
    this.paused = false
    return Promise.resolve()
  }
  pause() {
    this.pauseCalls += 1
    this.paused = true
  }
  addEventListener(type, fn, opts) {
    super.addEventListener(type, fn, opts)
  }
}

/**
 * 安装假 MSE 环境（globalThis.window + URL.createObjectURL/revokeObjectURL）。
 * 返回 { video, env, restore }。state 取自 fakeMediabunny.state（MSE isTypeSupported）。
 */
export function installFakeMseEnv(state) {
  const env = {
    video: null,
    sourceBuffers: [],
    mediaSources: [],
    blobs: new Map(),
    blobSeq: 0,
    onSrcSet: null,
  }
  const video = new FakeVideo()
  video._env = env
  env.video = video

  class MS extends FakeMediaSource {
    constructor() {
      super(env)
      env.mediaSources.push(this)
    }
  }
  MS.isTypeSupported = (mime) => {
    try {
      return !!state.mseSupport(mime)
    } catch {
      return false
    }
  }

  env.onSrcSet = (v, url) => {
    const ms = env.blobs.get(url)
    if (!ms) return
    // 新挂 MediaSource：清掉旧的缓冲/就绪态（真实浏览器挂新 src 同样重置）
    v.readyState = 0
    v.buffered = makeRanges([])
    setImmediate(() => {
      if (ms.readyState === 'closed') {
        ms.readyState = 'open'
        ms.dispatchEvent(new Event('sourceopen'))
      }
    })
  }

  const prevWindow = globalThis.window
  const prevCreate = URL.createObjectURL
  const prevRevoke = URL.revokeObjectURL
  globalThis.window = { MediaSource: MS }
  URL.createObjectURL = (obj) => {
    env.blobSeq += 1
    const url = `blob:fake-${env.blobSeq}`
    env.blobs.set(url, obj)
    return url
  }
  URL.revokeObjectURL = (url) => {
    env.blobs.delete(url)
  }

  function restore() {
    globalThis.window = prevWindow
    URL.createObjectURL = prevCreate
    URL.revokeObjectURL = prevRevoke
  }

  return { video, env, MS, restore }
}
