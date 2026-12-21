// 解码探测回归测试（2026-12-04）：平台级无解编码（MPEG-2 视频 /
// MP2 音频）的定案口径。
// 运行：cd user_frontend && node tests/decodeSupport.test.mjs
// 惯例与 tests/softDecode.test.mjs 一致：node 直接运行、不引入
// vitest/jest。probeDecodeSync 要摸 document.createElement('video')
// 的 canPlayType，这里给一个可编程的假元素顶住（与真实浏览器
// 一样只回 '' / 'maybe' / 'probably'）。
import { register } from 'node:module'
import assert from 'node:assert'

register('./softDecode.hooks.mjs', import.meta.url)

let fakeAnswer = () => ''
globalThis.document = {
  createElement: () => ({ canPlayType: (mime) => fakeAnswer(mime) }),
}

const { isVideoTranscodeable, probeDecode, probeDecodeSync } = await import(
  '../src/utils/decodeSupport.ts'
)
const { shouldSoftDecode } = await import('../src/utils/softDecode.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const src = (container, video, audio) => ({
  Id: 's1',
  Container: container,
  MediaStreams: [
    ...(video ? [{ Type: 'Video', Codec: video }] : []),
    ...(audio ? [{ Type: 'Audio', Codec: audio }] : []),
  ],
})

// ---- 事故原型：《上错花轿嫁对郎》S1E1（mpg + mpeg2video + mp2） ----
// 修复前：容器不在 CONTAINER_MIME、两个编码都没有 canPlayType
// 参数可问 → verdict=unknown 放行原生，浏览器 code=4 拒源后又落
// 到「源暂时不可用」的误导文案。修复后起播前就定案解不了。
fakeAnswer = () => ''
{
  const s = src('mpg', 'mpeg2video', 'mp2')
  const v = probeDecodeSync(s)
  check('事故源 sync status', v.status, 'unsupported')
  check('事故源 sync badVideo', v.badVideo, true)
  check('事故源 sync badAudio', v.badAudio, true)
  check('事故源 sync videoName', v.videoName, 'MPEG-2')
  check('事故源 sync audioName', v.audioName, 'MP2')
  check('事故源 sync neverDecode', v.neverDecode, true)
  const full = await probeDecode(s)
  check('事故源 async hardBlock', full.hardBlock, true)
  // 软解子集不含 mpeg2/mp2：决策层不得把事故源放进软解
  check('事故源不走软解', shouldSoftDecode(full, s, true), false)
}

// ---- 定案不看 canPlayType 脸色：就算它对一切都回 maybe，
// MPEG-2 视频仍必须判坏（平台根本没有这个解码器） ----
fakeAnswer = () => 'maybe'
{
  const v = probeDecodeSync(src('mkv', 'MPEG2VIDEO', 'AC3'))
  check('mkv+MPEG2 定案 badVideo', v.badVideo, true)
  check('mkv+MPEG2 定案 videoName', v.videoName, 'MPEG-2')
  check('mkv+MPEG2 同行 AC3 不连坐', v.badAudio, false)
  check('mkv+MPEG2 status', v.status, 'unsupported')
  check('mkv+MPEG2 neverDecode', v.neverDecode, true)
}

// ---- 只有声音坏（H264 + MP2）：画面放行、声音定案 ----
fakeAnswer = () => 'maybe'
{
  const s = src('ts', 'h264', 'mp2')
  const v = probeDecodeSync(s)
  check('H264+MP2 badVideo', v.badVideo, false)
  check('H264+MP2 badAudio', v.badAudio, true)
  check('H264+MP2 audioName', v.audioName, 'MP2')
  check('H264+MP2 status', v.status, 'unsupported')
  const full = await probeDecode(s)
  check('H264+MP2 async hardBlock', full.hardBlock, true)
}

// ---- 回归：普通可播源不受影响 ----
fakeAnswer = () => 'maybe'
{
  const v = probeDecodeSync(src('mp4', 'h264', 'aac'))
  check('mp4+h264+aac status', v.status, 'supported')
  check('mp4+h264+aac neverDecode', v.neverDecode, false)
  const full = await probeDecode(src('mp4', 'h264', 'aac'))
  check('mp4+h264+aac hardBlock', full.hardBlock, false)
}

// ---- 回归：既有 canPlayType 探测路径不变（mp4 HEVC+AC3 探坏、
// 走原生容器 hardBlock 老规则，neverDecode 不掺和） ----
fakeAnswer = () => ''
{
  const s = src('mp4', 'hevc', 'ac3')
  const v = probeDecodeSync(s)
  check('mp4+hevc+ac3 status', v.status, 'unsupported')
  check('mp4+hevc+ac3 neverDecode', v.neverDecode, false)
  const full = await probeDecode(s)
  check('mp4+hevc+ac3 hardBlock（老规则）', full.hardBlock, true)
}

// ---- 回归：认不出的容器仍判 unknown 放行先播 ----
fakeAnswer = () => 'maybe'
{
  const v = probeDecodeSync(src('rmvb', 'h264', 'aac'))
  check('rmvb 仍 unknown', v.status, 'unknown')
  check('rmvb neverDecode', v.neverDecode, false)
}

console.log(`\n${passed} 项全过`)

// ---- 回归：探测以默认音频轨为准（2026-12-08 音频转码兜底顺带修） ----
// 多音轨片子：默认轨是 EAC3、首轨是 AAC 时，播的是默认轨，必须判坏；
// 以前探首轨会误判为能播，原生播出来却是无声的默认轨。
// 假浏览器：H264/AAC 能播、EAC3 不能（iPhone Safari 的真实情形）。
fakeAnswer = (mime) => (mime.includes('ec-3') ? '' : 'maybe')
{
  const multi = (defIdx) => ({
    Id: 's-multi',
    Container: 'mp4',
    DefaultAudioStreamIndex: defIdx,
    MediaStreams: [
      { Index: 0, Type: 'Video', Codec: 'h264' },
      { Index: 1, Type: 'Audio', Codec: 'aac' },
      { Index: 2, Type: 'Audio', Codec: 'eac3' },
    ],
  })
  const v = probeDecodeSync(multi(2))
  check('默认轨 EAC3 判坏音频', v.badAudio, true)
  check('默认轨 EAC3 status', v.status, 'unsupported')
  check('默认轨 EAC3 audioName', v.audioName, 'EAC3')
  const v2 = probeDecodeSync(multi(1))
  check('默认轨 AAC 判能播', v2.status, 'supported')
  check('默认轨 AAC 不坏音频', v2.badAudio, false)
  // 字段缺失时回落首轨（行为与原来一致）。
  const noDef = multi(1)
  delete noDef.DefaultAudioStreamIndex
  const v3 = probeDecodeSync(noDef)
  check('无默认轨时回落首轨', v3.status, 'supported')
}

// ---- 音频转码门禁：只看视频编码，不看容器（2026-12-08 真机事故） ----
// Safari 对 video/x-matroska 的 canPlayType 恒回 ""，MKV 的视频侧
// 与音频侧会被同时判坏；门禁若用 verdict.badVideo，MKV+H264+EAC3
// 永走不进转码分支。isVideoTranscodeable 只认编码本身。
{
  // 事故原型：MKV+H264+EAC3（《香肠派对》S01E01）必须可走转码。
  check('MKV+H264+EAC3 可转码', isVideoTranscodeable(src('mkv', 'h264', 'eac3')), true)
  // 平台级无解的视频编码不可转码（转码源不转视频）。
  check('MKV+MPEG-2 不可转码', isVideoTranscodeable(src('mkv', 'mpeg2video', 'eac3')), false)
  // 同编码换 mp4 容器同样可转码（门禁与容器无关）。
  check('MP4+H264+EAC3 可转码', isVideoTranscodeable(src('mp4', 'h264', 'eac3')), true)
  // 音频编码不影响视频侧判断：服务端转码资格内的音频都可。
  check('H264+TrueHD 可转码', isVideoTranscodeable(src('mkv', 'h264', 'truehd')), true)
  check('H264+DTS 可转码', isVideoTranscodeable(src('mkv', 'h264', 'dts')), true)
  check('H264+AC3 可转码', isVideoTranscodeable(src('mkv', 'h264', 'ac3')), true)
  // 无视频轨不可转码。
  check('无视频轨不可转码', isVideoTranscodeable(src('mkv', null, 'eac3')), false)
  // 其他视频编码：HEVC 仍可转码；AV1/VP9 已被移出转码资格
  // （Safari HLS 无解，改走软解/MSE，见 decodeSupport.ts 现行口径）。
  check('MKV+HEVC 可转码', isVideoTranscodeable(src('mkv', 'hevc', 'eac3')), true)
  check('MKV+AV1 不可转码', isVideoTranscodeable(src('mkv', 'av1', 'eac3')), false)
  check('MKV+VP9 不可转码', isVideoTranscodeable(src('mkv', 'vp9', 'eac3')), false)
}

console.log(`\n共 ${passed} 项全过`)
