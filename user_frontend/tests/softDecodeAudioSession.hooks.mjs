// node 模块定制钩子：softDecodeAudioSession.test.mjs 专用。
//   - './decodeSupport' → 真实文件（与 softDecode.hooks.mjs 同口径）；
//   - '/libmedia/1.3.1/avplayer.js'（preloadSoftPlayerClass /
//     createSoftPlayer 动态 import 的站内托管地址）→ 永远抛错的
//     假模块 fakeAvPlayerThrow.mjs，模拟类预加载失败。
export async function resolve(specifier, context, nextResolve) {
  if (
    specifier === './decodeSupport'
    && (context.parentURL || '').endsWith('/src/utils/softDecode.ts')
  ) {
    return { url: new URL('../src/utils/decodeSupport.ts', import.meta.url).href, shortCircuit: true }
  }
  if (
    specifier === '/libmedia/1.3.1/avplayer.js'
    && (context.parentURL || '').endsWith('/src/utils/softDecode.ts')
  ) {
    return { url: new URL('./fakeAvPlayerThrow.mjs', import.meta.url).href, shortCircuit: true }
  }
  return nextResolve(specifier, context)
}
