// libmedia AVPlayer 的最小假实现，供 softSeekResume.test.mjs 驱动
// createSoftPlayer 的 seek 看门狗接线与 softDecodeSubtitlesStart.test.mjs
// 驱动字幕起播接线。只实现接线用到的那几个方法与事件；不触 DOM、
// 不拉流、不读 wasm。
// 行为由测试用例直接操控：
//   - seek(ts)：定位器立刻落到目标（与真机 demux 定位一致），但不发
//     'seeked'、不发 'time'——模拟「到了目标但解码再也不恢复」的卡死；
//   - tick(seconds)：手动推进播放头并补发 'time' 事件——模拟正常播放；
//   - emit(event, arg)：测试可随时补发任意事件（如 'seeked'、'paused'）。
// 字幕面（1.3.1 产物实证的最小建模）：
//   - load(source, options)：options.externalSubtitles 逐条 await
//     loadExternalSubtitle 后才落定（注册与媒体加载重叠）；状态守卫
//     只许 stopped(0)/loaded(4)/paused(6)/played(7)/ended(8) 进
//     load，余者抛错；失败时状态停在 loading(3)，须 stop() 复位
//     回 0 才能重载；
//   - loadExternalSubtitle(ext)：同 source 去重（不追加新流）；
//     nextLoadExternalSubtitleError（一次）抛错；
//     nextLoadExternalSubtitleDelayMs（一次）模拟慢注册；
//   - play({ subtitle: true })：有字幕流时经 createSubtitleRender
//     选出首条字幕流（findBestStream 最小建模）；
//     nextPlaySelectsNoSubtitle（一次）模拟「没选出任何字幕流」
//     （selected  stays -1、渲染层未建）；
//   - selectSubtitle(id)：无已选流时无操作（只记调用）；
//   - setSubtitleEnable/setSubtitleDelay：只记调用（渲染层未建时
//     真产物也是无操作）。
export const instances = []

const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

export default class FakeAVPlayer {
  // 测试预置：下一实例的 useMSE。true = 平台走了 MSE 管线；
  // false = libmedia 内部否回解码管线（否决看门狗须判失败）；
  // undefined（缺省）= 旧行为（wasm 路，useMSE 不定）。
  static nextUseMSE = undefined
  // MSE 首帧补发回归用（一次）：play() 不发 'playing'，模拟开播
  // 信号未到、只靠时间推进补发首帧的情形。
  static nextPlaySilent = undefined
  // 实例级 resume() 挂起回归用（一次）：模拟 resume() 永不返回，
  // 测 handle.unlockAudio 是否被拖住（2026-12-11 无声修复）。
  static nextResumeHangs = undefined
  // MSE 静音恢复回归用（均为一次有效，用后清空）：
  //   nextPlayBlocksAudio：play() 模拟自动播放被拦——把 MSE <video>
  //     置 muted=true 并 fire('resume')（libmedia 1.3.1 产物实证）；
  //   nextResumeKeepsMuted：resume() 后 <video> 仍保持 muted（模拟
  //     解锁没成功）。
  static nextPlayBlocksAudio = undefined
  static nextResumeKeepsMuted = undefined
  // 字幕注册注入（均为一次有效，用后清空）：
  //   nextLoadExternalSubtitleDelayMs：loadExternalSubtitle 耗时（毫秒）；
  //   nextLoadExternalSubtitleError：loadExternalSubtitle 抛的错
  //     （Error 实例，或 true = 默认错）；
  //   nextPlaySelectsNoSubtitle：play({ subtitle: true }) 不选任何字幕流。
  static nextLoadExternalSubtitleDelayMs = undefined
  static nextLoadExternalSubtitleError = undefined
  static nextPlaySelectsNoSubtitle = undefined
  // 音频面（1.3.1 产物实证的最小建模，2026-12-08 真机全程无声根因）：
  //   - startAudioContext()：首次调用建一个 suspended 的共享上下文
  //     （非手势里建的 AudioContext 初始即 suspended）；上下文已存在
  //     时再调即抛 NotSupportedError——真产物每次都重注册同名
  //     AudioWorklet 处理器，重复注册按规范抛错，且抛错发生在
  //     resume() 之前；
  //   - resume()：实例级 resume 音频（真产物只在 suspended /
  //     interrupted 时竞速 resume，running 时无操作）。
  static audioContext = undefined
  static startAudioContextCalls = 0
  static async startAudioContext() {
    FakeAVPlayer.startAudioContextCalls += 1
    if (FakeAVPlayer.audioContext) {
      throw new DOMException(
        "Failed to execute 'register' on 'AudioWorklet': The name 'libmedia-audio-worklet' was already registered.",
        'NotSupportedError',
      )
    }
    const ctx = {
      state: 'suspended',
      async resume() {
        ctx.state = 'running'
      },
    }
    FakeAVPlayer.audioContext = ctx
  }
  // 每次用例前复位音频面（与 next* 预置同口径）。
  static resetAudio() {
    FakeAVPlayer.audioContext = undefined
    FakeAVPlayer.startAudioContextCalls = 0
    FakeAVPlayer.nextResumeHangs = undefined
    FakeAVPlayer.nextResumeKeepsMuted = undefined
  }
  constructor(options) {
    this.options = options
    // MSE 管线 <video> 建模：容器能查到含 boolean muted 的 <video> 就
    // 当作 libmedia 在 MSE 模式下建立的媒体元素（真产物把它挂进容器、
    // 音频随 fMP4 由它播）。没有容器（{}）时为 undefined。
    this.mediaVideo = undefined
    try {
      const v = options?.container?.querySelector?.('video')
      if (v && typeof v.muted === 'boolean') this.mediaVideo = v
    } catch {
      /* 容器不可查：没有建模的 <video> */
    }
    this.handlers = new Map()
    this.currentTime = 0n
    this.durationMs = 5757000n
    this.seekCalls = []
    this.destroyed = false
    this.useMSE = FakeAVPlayer.nextUseMSE
    // 状态机（产物实证的最小建模）：0 stopped / 3 loading / 4 loaded / 7 played
    this.status = 0
    // 流表：load() 先放媒体流（video id 1、audio id 2），外挂字幕
    // 后追加（id 自增）；load 前为空。
    this.streams = []
    this.nextStreamId = 1
    this.externalSubtitleSources = new Set()
    this.selectedSubtitleStreamId = -1
    this.selectedAudioStreamId = -1
    // 音频统计（libmedia GlobalData.stats 产物实证的最小建模）：
    // getStats() 返回的音频计数；测试直接改本实例的字段操控读数。
    this.audioStats = {
      audioFrameDecodeCount: 0,
      audioFrameRenderCount: 0,
      audioDecodeErrorPacketCount: 0,
    }
    this.subtitleRenderBuilt = false
    // 调用记录（测试断言用）
    this.loadCalls = []
    this.loadExternalSubtitleCalls = []
    this.playCalls = []
    this.selectSubtitleCalls = []
    this.setSubtitleEnableCalls = []
    this.setSubtitleDelayCalls = []
    this.resumeCalls = 0
    // 顺序事件：'ext-sub-done'（外挂字幕注册完成）、'play'
    this.events = []
    instances.push(this)
  }

  on(event, handler) {
    if (!this.handlers.has(event)) this.handlers.set(event, [])
    this.handlers.get(event).push(handler)
  }

  emit(event, arg) {
    for (const h of this.handlers.get(event) || []) h(arg)
  }

  async load(source, options = {}) {
    if (![0, 4, 6, 7, 8].includes(this.status)) {
      throw new Error(
        'cannot call load on player status without (stopped, ended, paused, played, loaded)',
      )
    }
    this.loadCalls.push({ source, options })
    this.status = 3
    // 新 formatContext：媒体流先到位，外挂字幕后追加。
    this.streams = [
      { id: 1, kind: 'video' },
      { id: 2, kind: 'audio' },
    ]
    this.nextStreamId = 3
    this.externalSubtitleSources = new Set()
    this.selectedSubtitleStreamId = -1
    this.selectedAudioStreamId = 2
    this.subtitleRenderBuilt = false
    for (const ext of options.externalSubtitles ?? []) {
      await this.loadExternalSubtitle(ext)
    }
    this.status = 4
  }

  async stop() {
    this.status = 0
    this.selectedSubtitleStreamId = -1
    this.selectedAudioStreamId = -1
    this.subtitleRenderBuilt = false
  }

  async loadExternalSubtitle(ext) {
    // 同 URL 去重：已注册过的直接回 0，不追加新流。
    if (this.externalSubtitleSources.has(ext.source)) return 0
    const error = FakeAVPlayer.nextLoadExternalSubtitleError
    FakeAVPlayer.nextLoadExternalSubtitleError = undefined
    if (error) {
      throw error instanceof Error ? error : new Error('mock subtitle registration failed')
    }
    const delay = FakeAVPlayer.nextLoadExternalSubtitleDelayMs
    FakeAVPlayer.nextLoadExternalSubtitleDelayMs = undefined
    if (typeof delay === 'number' && delay > 0) await sleep(delay)
    this.loadExternalSubtitleCalls.push(ext)
    const id = this.nextStreamId
    this.nextStreamId += 1
    this.streams.push({ id, kind: 'subtitle', source: ext.source })
    this.externalSubtitleSources.add(ext.source)
    this.events.push('ext-sub-done')
    return 0
  }

  createSubtitleRender(stream) {
    this.subtitleRenderBuilt = true
    this.selectedSubtitleStreamId = stream.id
    return stream.id
  }

  getStreams() {
    return this.streams.map((s) => ({ ...s }))
  }

  getSelectedSubtitleStreamId() {
    return this.selectedSubtitleStreamId
  }

  getSelectedAudioStreamId() {
    return this.selectedAudioStreamId
  }

  getStats() {
    return { bufferReceiveBytes: 0n, ...this.audioStats }
  }

  async selectSubtitle(id) {
    this.selectSubtitleCalls.push(id)
    // 无已选流时 libmedia 内部只记错、不抛、不切：无操作。
    if (this.selectedSubtitleStreamId === -1) return
    this.selectedSubtitleStreamId = id
  }

  setSubtitleEnable(enable) {
    this.setSubtitleEnableCalls.push(enable)
  }

  setSubtitleDelay(delay) {
    this.setSubtitleDelayCalls.push(delay)
  }

  async play(options = {}) {
    this.playCalls.push(options)
    this.events.push('play')
    this.status = 7
    if (options.subtitle) {
      const noSelect = FakeAVPlayer.nextPlaySelectsNoSubtitle
      FakeAVPlayer.nextPlaySelectsNoSubtitle = undefined
      if (!noSelect) {
        const first = this.streams.find((s) => s.kind === 'subtitle')
        if (first) this.createSubtitleRender(first)
      }
    }
    const silent = FakeAVPlayer.nextPlaySilent
    FakeAVPlayer.nextPlaySilent = undefined
    if (!silent) this.emit('playing')
    // MSE 自动播放被拦模拟（libmedia 1.3.1 实证）：<video> 静音起播并
    // fire('resume')，随后画面照走、声音全无。
    const blocksAudio = FakeAVPlayer.nextPlayBlocksAudio
    FakeAVPlayer.nextPlayBlocksAudio = undefined
    if (blocksAudio) {
      if (this.mediaVideo) this.mediaVideo.muted = true
      this.emit('resume')
    }
  }

  async pause() {
    this.emit('paused')
  }

  async resume() {
    this.resumeCalls += 1
    if (FakeAVPlayer.nextResumeHangs) {
      FakeAVPlayer.nextResumeHangs = undefined
      await new Promise(() => {
        /* 永不返回：模拟挂起的实例级 resume */
      })
    }
    // MSE 管线：真产物 resume() 把 this.video.muted 复位 false（暂停中
    // 顺手 play()）。这里建模 muted 复位；nextResumeKeepsMuted 模拟没解开。
    if (this.mediaVideo && !FakeAVPlayer.nextResumeKeepsMuted) {
      this.mediaVideo.muted = false
    }
    const ctx = FakeAVPlayer.audioContext
    if (ctx && (ctx.state === 'suspended' || ctx.state === 'interrupted')) {
      await ctx.resume()
    }
  }

  async seek(timestamp) {
    this.seekCalls.push(timestamp)
    this.currentTime = BigInt(timestamp)
  }

  setPlaybackRate() {}

  getDuration() {
    return this.durationMs
  }

  getVolume() {
    return 1
  }

  hasAudio() {
    return true
  }

  hasVideo() {
    return true
  }

  async destroy() {
    this.destroyed = true
  }

  tick(seconds) {
    this.currentTime += BigInt(Math.round(seconds * 1000))
    this.emit('time', this.currentTime)
  }
}
