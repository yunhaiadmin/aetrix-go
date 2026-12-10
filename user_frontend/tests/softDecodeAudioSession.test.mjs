// iPhone Safari 无声修复（2026-12-11 录屏诊断）回归测试：
// 运行：cd user_frontend && node tests/softDecodeAudioSession.test.mjs
// 背景：用户真机 wasm 软解全程无声，两层原因——
//   (1) 手机侧边静音开关开着：Web Audio 默认走环境声道，会被静音
//       开关静音，而 AudioContext.state 仍 running、无报错；#263
//       修的是“上下文被拦”，修不了这一层。修法：手势里同步置
//       navigator.audioSession.type='playback'（建上下文之前）；
//   (2) 管线层面首帧音频从未渲染（诊断层“首声：—”），但诊断层
//       没有任何音频仪表，无法区分“系统静音”与“管线已死”。
// 被测的是 softDecode.ts 的纯逻辑（假类/桩 navigator），不触 DOM、
// 不加载真实播放器。类预加载失败用例走永远抛错的假模块
// （softDecodeAudioSession.hooks.mjs 重定向 avplayer 地址）。
import { register } from 'node:module'
import assert from 'node:assert'

register('./softDecodeAudioSession.hooks.mjs', import.meta.url)

const {
  ensurePlaybackAudioSession,
  unlockAudioContextOf,
  preloadSoftPlayerClass,
  softPlayerClassLoadState,
  softPlayerClassLoadError,
  softAudioWorkletRegistered,
  audioFramesMissing,
  NO_AUDIO_FRAMES_THRESHOLD_MS,
  shouldSoftDecodeForce,
  AUDIO_RESUME_TIMEOUT_MS,
} = await import('../src/utils/softDecode.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

// ---- audioSession：手势内把 Web Audio 路由到媒体声道 ----
{
  const nav = { audioSession: { type: 'ambient' } }
  check('audioSession 在：置 playback 并回 true', ensurePlaybackAudioSession(nav), true)
  check('audioSession 在：type 已改成 playback', nav.audioSession.type, 'playback')
}
check('audioSession 不在：回 false、不抛错', ensurePlaybackAudioSession({}), false)
check('navigator 无 audioSession（node 环境）：回 false', ensurePlaybackAudioSession(), false)
{
  const nav = {
    audioSession: {
      get type() { return 'ambient' },
      set type(_) { throw new Error('not allowed') },
    },
  }
  check('audioSession 赋值抛错：吞掉、回 false', ensurePlaybackAudioSession(nav), false)
}

// ---- resume 超时：无界挂起不许拖住解锁（照 libmedia 0.1 秒竞速） ----
check('resume 超时值钉死 100ms', AUDIO_RESUME_TIMEOUT_MS, 100)
function hangingClass() {
  return {
    audioContext: {
      state: 'suspended',
      resume() {
        return new Promise(() => {
          /* 永不 resolve：模拟挂起的 resume */
        })
      },
    },
    async startAudioContext() {},
  }
}
{
  const t0 = Date.now()
  const r = await unlockAudioContextOf(hangingClass())
  const dt = Date.now() - t0
  check('挂起的 resume：回原状态 suspended', r, 'suspended')
  check('挂起的 resume：1 秒内返回（不被拖住）', dt < 1000, true)
}
{
  // 慢但在超时内（50ms < 100ms）：照常解开，不许误判超时。
  const cls = {
    audioContext: {
      state: 'suspended',
      async resume() {
        await new Promise((resolve) => setTimeout(resolve, 50))
        cls.audioContext.state = 'running'
      },
    },
    async startAudioContext() {},
  }
  check('50ms resume：解开后 running', await unlockAudioContextOf(cls), 'running')
}
{
  // 比超时慢（250ms > 100ms）：超时按未解开处理，调用方手势里重试。
  const cls = {
    audioContext: {
      state: 'suspended',
      async resume() {
        await new Promise((resolve) => setTimeout(resolve, 250))
        cls.audioContext.state = 'running'
      },
    },
    async startAudioContext() {},
  }
  const t0 = Date.now()
  const r = await unlockAudioContextOf(cls)
  const dt = Date.now() - t0
  check('250ms resume：超时回 suspended', r, 'suspended')
  check('250ms resume：约 100ms 即返回', dt < 200, true)
}

// ---- worklet 注册状态：startAudioContext 成功 / 已注册都算已注册 ----
check('worklet：初始未注册', softAudioWorkletRegistered(), false)
{
  // 其他错误：不算已注册、不改标志。
  const cls = {
    audioContext: undefined,
    async startAudioContext() {
      throw new Error('boom')
    },
  }
  check('worklet：start 抛一般错回 null', await unlockAudioContextOf(cls), null)
  check('worklet：一般错后仍未注册', softAudioWorkletRegistered(), false)
}
{
  // NotSupportedError = 处理器名已被注册（第二次 start 的产物行为）：
  // 注册本身已完成，算已注册。
  const cls = {
    audioContext: undefined,
    async startAudioContext() {
      throw new DOMException(
        "Failed to execute 'register' on 'AudioWorklet': The name 'audio-source-processor' was already registered.",
        'NotSupportedError',
      )
    },
  }
  check('worklet：start 抛 NotSupportedError 回 null', await unlockAudioContextOf(cls), null)
  check('worklet：NotSupportedError 后算已注册', softAudioWorkletRegistered(), true)
}

// ---- 类预加载失败：必须记下失败、诊断层可读（不再静默吞掉） ----
check('预加载：初始 idle', softPlayerClassLoadState(), 'idle')
check('预加载：初始无错误', softPlayerClassLoadError(), null)
await preloadSoftPlayerClass()
check('预加载：失败后 state 为 failed', softPlayerClassLoadState(), 'failed')
check(
  '预加载：失败原因可读',
  (softPlayerClassLoadError() || '').includes('mock avplayer load failure'),
  true,
)
await preloadSoftPlayerClass()
check('预加载：重试仍失败（不缓存失败）', softPlayerClassLoadState(), 'failed')

// ---- 无音频帧判据：起播后渲染计数为 0 超过阈值即亮钮 ----
check('无帧阈值钉死 5000ms', NO_AUDIO_FRAMES_THRESHOLD_MS, 5000)
check('0 帧满 5 秒：亮钮', audioFramesMissing(0, 5000), true)
check('0 帧未满 5 秒：不亮', audioFramesMissing(0, 4999), false)
check('0 帧刚起播：不亮', audioFramesMissing(0, 0), false)
check('已有帧：不亮', audioFramesMissing(1, 99999), false)
check('无统计（null）：不亮、不编数', audioFramesMissing(null, 99999), false)
check('自定义阈值：0 帧满 3000 即亮', audioFramesMissing(0, 3000, 3000), true)

// ---- code=4 回落：探测说能播也允许强制软解（原生真错误已证伪探测） ----
const src = (video, audio, container = 'mp4') => ({
  Id: 's1',
  Container: container,
  MediaStreams: [
    { Type: 'Video', Codec: video, Width: 1920, Height: 1080 },
    ...(audio ? [{ Type: 'Audio', Codec: audio }] : []),
  ],
})
check('强制软解：hevc+aac + 开关开 → 允许', shouldSoftDecodeForce(src('hevc', 'aac'), true), true)
check('强制软解：开关关 → 不允许', shouldSoftDecodeForce(src('hevc', 'aac'), false), false)
check(
  '强制软解：视频编码在子集外 → 不允许',
  shouldSoftDecodeForce(src('mpeg2', 'aac'), false),
  false,
)
check(
  '强制软解：视频编码在子集外、开关开 → 不允许',
  shouldSoftDecodeForce(src('mpeg2', 'aac'), true),
  false,
)
check('强制软解：av1 在子集内 → 允许', shouldSoftDecodeForce(src('av1', 'opus'), true), true)
check(
  '强制软解：音频编码在子集外 → 不允许',
  shouldSoftDecodeForce(src('hevc', 'truehd'), true),
  false,
)

console.log(`\n${passed} passed`)
