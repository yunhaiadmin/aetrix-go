// 音频转码兜底回归（2026-12-08）：转码源识别、HLS 原生能力、
// 兜底选用矩阵。纯函数，不摸 DOM、不碰后端。
// 运行：cd user_frontend && node tests/audioTranscode.test.mjs
import assert from 'node:assert'

const {
  isAudioTranscodeSource,
  isHlsUrl,
  canPlayHlsNatively,
  findAudioTranscodeAlt,
} = await import('../src/utils/audioTranscode.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const main = {
  Id: 'guid123',
  DirectStreamUrl: '/emby/Videos/guid123/stream.mkv?static=true',
  MediaStreams: [
    { Index: 0, Type: 'Video', Codec: 'h264' },
    { Index: 1, Type: 'Audio', Codec: 'eac3' },
  ],
}
const alt = {
  Id: 'guid123:audio_transcode',
  DirectStreamUrl:
    '/emby/Videos/guid123/audio-transcode.m3u8?static=true&audio_index=0',
  MediaStreams: [
    { Index: 0, Type: 'Video', Codec: 'h264' },
    { Index: 1, Type: 'Audio', Codec: 'aac' },
  ],
}
const verdicts = (mainStatus, altStatus) =>
  new Map([
    ['guid123', { status: mainStatus, badVideo: false, badAudio: true }],
    ['guid123:audio_transcode', { status: altStatus, badVideo: false, badAudio: false }],
  ])

// ---- 识别 ----
check('转码源 Id 识别', isAudioTranscodeSource(alt), true)
check('主源不是转码源', isAudioTranscodeSource(main), false)
check('变体源不是转码源', isAudioTranscodeSource({ Id: 'guid123:drive_relay' }), false)
check('空源', isAudioTranscodeSource(null), false)
check('无 Id', isAudioTranscodeSource({}), false)

// ---- HLS 地址 ----
check('m3u8 带查询串', isHlsUrl(alt.DirectStreamUrl), true)
check('m3u8 裸地址', isHlsUrl('/x/seg.m3u8'), true)
check('mp4 不是 HLS', isHlsUrl('/x/stream.mp4'), false)
check('空地址', isHlsUrl(undefined), false)

// ---- HLS 原生能力 ----
const safari = { canPlayType: (m) => (m.includes('mpegurl') ? 'maybe' : '') }
const chrome = { canPlayType: () => '' }
check('Safari 能原生播 HLS', canPlayHlsNatively(safari), true)
check('Chrome 不能原生播 HLS', canPlayHlsNatively(chrome), false)
check('无 video 元素', canPlayHlsNatively(null), false)
check('canPlayType 抛错', canPlayHlsNatively({ canPlayType: () => { throw new Error('x') } }), false)

// ---- 选用矩阵：参考项（iPhone Safari，H264+EAC3 MKV） ----
check(
  '参考项：只坏音频 + 转码源 supported + Safari → 选转码源',
  findAudioTranscodeAlt([main, alt], verdicts('unsupported', 'supported'), true),
  alt,
)
check(
  'Chrome：播不了 HLS → 不选（走软解原路）',
  findAudioTranscodeAlt([main, alt], verdicts('unsupported', 'supported'), false),
  null,
)
check(
  '转码源探测未过 → 不选',
  findAudioTranscodeAlt([main, alt], verdicts('unsupported', 'unsupported'), true),
  null,
)
check(
  '转码源无探测结论 → 不选',
  findAudioTranscodeAlt([main, alt], new Map([['guid123', { status: 'unsupported' }]]), true),
  null,
)
check(
  '清单里没有转码源 → 不选',
  findAudioTranscodeAlt([main], verdicts('unsupported', 'supported'), true),
  null,
)
check('空清单', findAudioTranscodeAlt([], verdicts('unsupported', 'supported'), true), null)
check('无清单', findAudioTranscodeAlt(null, verdicts('unsupported', 'supported'), true), null)

console.log(`\n${passed} 项全过`)
