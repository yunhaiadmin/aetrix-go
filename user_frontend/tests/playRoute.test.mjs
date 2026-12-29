// 播放路由与原生零帧停滞回落回归测试（2026-12-11 H264 MKV 真机事故）：
// 运行：cd user_frontend && node tests/playRoute.test.mjs
import assert from 'node:assert'
import { readFileSync } from 'node:fs'

const { decidePlayRoute, shouldRetrySoftOnNativeStall } = await import('../src/utils/playRoute.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const verdict = (over = {}) => ({
  status: 'supported',
  badVideo: false,
  badAudio: false,
  videoName: '',
  audioName: '',
  hardBlock: false,
  neverDecode: false,
  ...over,
})
const unsupported = (over = {}) =>
  verdict({ status: 'unsupported', badVideo: true, badAudio: true, ...over })
const route = (over = {}) =>
  decidePlayRoute({
    container: 'mp4',
    videoCodec: 'h264',
    verdict: verdict(),
    atSeconds: 0,
    softFailed: false,
    softEnabled: true,
    mseSeekSupported: false,
    is4k: false,
    hasTranscodeAlt: false,
    ...over,
  })

// 1. 真机事故形态：H264 MKV、断点 168 秒，软解强制优先，绝不走原生。
{
  const steps = route({
    container: 'mkv',
    videoCodec: 'h264',
    verdict: unsupported(),
    atSeconds: 168,
  })
  check('H264 MKV 有断点：首步 soft-force', steps[0], 'soft-force')
  check('H264 MKV 有断点：完整路由不含 native', steps, ['soft-force', 'card'])
  check('H264 MKV 有断点：native 缺席', steps.includes('native'), false)
}

// 2. HEVC MKV 有断点且 MSE 取簇可用：MSE 先行，软解强制兜底，仍不走原生。
check(
  'HEVC MKV 有断点：MSE 取簇后软解强制兜底',
  route({
    container: 'mkv',
    videoCodec: 'hevc',
    verdict: unsupported(),
    atSeconds: 168,
    mseSeekSupported: true,
  }),
  ['mse-seek', 'soft-force', 'card'],
)

// 3. 原生零帧停滞：只有完整停滞形态才触发强制软解。
const stall = (over = {}) =>
  shouldRetrySoftOnNativeStall({
    container: 'mkv',
    verdict: unsupported(),
    readyState: 0,
    bufferedLength: 0,
    hasVideoError: false,
    currentTimeSeconds: 0,
    softFailed: false,
    softEnabled: true,
    subsetOk: true,
    ...over,
  })
check('原生零帧停滞：MKV 触发软解回落', stall(), true)
check('原生零帧停滞：readyState>=1 不回落', stall({ readyState: 1 }), false)
check('原生零帧停滞：已有缓冲不回落', stall({ bufferedLength: 1 }), false)
check('原生零帧停滞：已有 video.error 不回落', stall({ hasVideoError: true }), false)
check('原生零帧停滞：已推进超过 0.5 秒不回落', stall({ currentTimeSeconds: 0.51 }), false)
check('原生零帧停滞：软解已失败不回落', stall({ softFailed: true }), false)
check('原生零帧停滞：软解开关关不回落', stall({ softEnabled: false }), false)
check('原生零帧停滞：wasm 子集不覆盖不回落', stall({ subsetOk: false }), false)
check(
  '原生零帧停滞：非风险容器且 verdict 支持不回落',
  stall({ container: 'mp4', verdict: verdict() }),
  false,
)
check(
  '原生零帧停滞：非风险容器但 verdict 不支持可回落',
  stall({ container: 'mp4', verdict: unsupported() }),
  true,
)

// 4. 路由矩阵。
check(
  'H264 MKV 无断点：soft-force 后 card',
  route({ container: 'mkv', verdict: unsupported(), atSeconds: 0 }),
  ['soft-force', 'card'],
)
check(
  'MKV verdict 缺失：仍 soft-force 后 card',
  route({ container: 'mkv', verdict: undefined, atSeconds: 168 }),
  ['soft-force', 'card'],
)
check(
  'MKV 软解已失败：直接 card',
  route({ container: 'mkv', verdict: unsupported(), softFailed: true }),
  ['card'],
)
check(
  'MKV 软解开关关：直接 card',
  route({ container: 'mkv', verdict: unsupported(), softEnabled: false }),
  ['card'],
)
check(
  'HEVC MKV 4K：首步不是 mse-seek',
  route({
    container: 'mkv',
    videoCodec: 'hevc',
    verdict: unsupported(),
    atSeconds: 168,
    mseSeekSupported: true,
    is4k: true,
  })[0] !== 'mse-seek',
  true,
)
check('MP4 verdict 支持：保持 MSE 后原生', route(), ['mse-seek', 'native'])
check(
  'MP4 verdict 不支持且非 hardBlock：软解、MSE、原生',
  route({ verdict: unsupported() }),
  ['soft', 'mse-seek', 'native'],
)
check(
  'MP4 hardBlock：软解后 card',
  route({ verdict: unsupported({ hardBlock: true }) }),
  ['soft', 'card'],
)
check(
  '坏音转码 alt：优先于风险容器路由',
  route({
    container: 'mkv',
    verdict: unsupported({ badVideo: false, badAudio: true }),
    hasTranscodeAlt: true,
  }),
  ['transcode-alt'],
)

// 5. failWithDiagnosis 的 MKV 格式文案分支保持不变（源码回归钉）。
{
  const wpv = readFileSync(new URL('../src/views/WebPlayerView.vue', import.meta.url), 'utf8')
  check(
    'MKV failWithDiagnosis：不支持结论走解码提示卡',
    /function failWithDiagnosis[\s\S]*?verdict\.status === 'unsupported'[\s\S]*?showDecodeUnsupported\(source, verdict\)/.test(wpv),
    true,
  )
  check(
    'MKV failWithDiagnosis：风险容器保留格式文案',
    wpv.includes('容器，浏览器内核解不了') &&
      wpv.includes('用第三方播放器（Infuse / SenPlayer 等）打开同一集就能播'),
    true,
  )
}

// 6. Phase 1 L1 无损 remux 三层决策矩阵：默认开关关时与改造前 100% 等价。
{
  // 开关关 / 不可 remux：所有既有路由一字不变
  check(
    'remux 关：MKV 仍 soft-force → card',
    route({ container: 'mkv', verdict: unsupported(), remuxEnabled: false, remuxCapable: true }),
    ['soft-force', 'card'],
  )
  check(
    'remux 能力不够：仍 soft-force → card',
    route({ container: 'mkv', verdict: unsupported(), remuxEnabled: true, remuxCapable: false }),
    ['soft-force', 'card'],
  )
  check(
    'remux 开关字段缺省：与旧行为等价',
    route({ container: 'mkv', verdict: unsupported() }),
    ['soft-force', 'card'],
  )

  // 风险容器：remux 优先，失败仍按旧路兜底
  check(
    'MKV H264 AAC 开关开且可 remux：remux → soft-force → card',
    route({ container: 'mkv', verdict: unsupported(), remuxEnabled: true, remuxCapable: true }),
    ['remux', 'soft-force', 'card'],
  )
  check(
    'TS H264 AAC 断点：remux 优先',
    route({
      container: 'ts',
      verdict: unsupported(),
      atSeconds: 120,
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'soft-force', 'card'],
  )
  check(
    'HEVC MKV 有断点 + MSE 取簇：remux 插在 mse-seek 之前',
    route({
      container: 'mkv',
      videoCodec: 'hevc',
      verdict: unsupported(),
      atSeconds: 168,
      mseSeekSupported: true,
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'mse-seek', 'soft-force', 'card'],
  )
  check(
    '风险容器 remux 开但软解关：remux 失败仍有 card 兜底',
    route({
      container: 'mkv',
      verdict: unsupported(),
      softEnabled: false,
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'card'],
  )
  check(
    '4K HEVC MKV：remux 优先于旧路径',
    route({
      container: 'mkv',
      videoCodec: 'hevc',
      verdict: unsupported(),
      mseSeekSupported: true,
      is4k: true,
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'soft-force', 'card'],
  )

  // 坏音转码 alt：remux 先试，失败再回 HLS 音频转码
  check(
    '坏音转码 alt + remux：remux → transcode-alt',
    route({
      container: 'mkv',
      verdict: unsupported({ badVideo: false, badAudio: true }),
      hasTranscodeAlt: true,
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'transcode-alt'],
  )

  // 非风险容器：L0 原生优先；探测不支持时 remux 兜底；原生可播不插 remux
  check(
    'MP4 verdict 支持：保持 MSE 后原生（L0 优先，不进 remux）',
    route({ container: 'mp4', remuxEnabled: true, remuxCapable: true }),
    ['mse-seek', 'native'],
  )
  check(
    'MP4 verdict 不支持且非 hardBlock + remux：remux → soft → mse-seek → native',
    route({
      container: 'mp4',
      verdict: unsupported(),
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'soft', 'mse-seek', 'native'],
  )
  check(
    'MP4 hardBlock + remux：remux → soft → card',
    route({
      container: 'mp4',
      verdict: unsupported({ hardBlock: true }),
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'soft', 'card'],
  )
  check(
    'MP4 hardBlock + remux 且软解关：remux → card',
    route({
      container: 'mp4',
      verdict: unsupported({ hardBlock: true }),
      softEnabled: false,
      remuxEnabled: true,
      remuxCapable: true,
    }),
    ['remux', 'card'],
  )
  check(
    'MP4 hardBlock 无 remux：保持 soft → card',
    route({ container: 'mp4', verdict: unsupported({ hardBlock: true }) }),
    ['soft', 'card'],
  )
}

console.log(`\nplayRoute: ${passed} passed`)
