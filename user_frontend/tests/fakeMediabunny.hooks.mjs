// node 模块定制钩子（tests/mseRemuxPlayback.test.mjs 专用）：
//   - 把 mseRemuxPlayer.ts 的 import('mediabunny') 指到 tests/stubs/fakeMediabunny.mjs
//     （让 createMseRemuxPlayer 的真实流程能在 node 里真跑）；
//   - 补全 './remuxSupport' / './audioWasmDecoders' / './decodeSupport' 的无后缀相对导入
//     （与 tests/remuxSupport.hooks.mjs 同法）。
import { fileURLToPath, pathToFileURL } from 'node:url'
import path from 'node:path'

const HERE = path.dirname(fileURLToPath(import.meta.url))
const UTILS = path.resolve(HERE, '../src/utils')
const FAKE_MEDIABUNNY = pathToFileURL(path.join(HERE, 'stubs/fakeMediabunny.mjs')).href

export async function resolve(specifier, context, nextResolve) {
  const parent = context.parentURL || ''
  if (specifier === 'mediabunny' && parent.endsWith('/src/utils/mseRemuxPlayer.ts')) {
    return { url: FAKE_MEDIABUNNY, shortCircuit: true }
  }
  if (
    specifier === './decodeSupport' &&
    parent.endsWith('/src/utils/remuxSupport.ts')
  ) {
    return {
      url: pathToFileURL(path.join(UTILS, 'decodeSupport.ts')).href,
      shortCircuit: true,
    }
  }
  if (
    specifier === './remuxSupport' &&
    (parent.endsWith('/src/utils/mseRemuxPlayer.ts') ||
      parent.endsWith('/src/utils/audioWasmDecoders.ts'))
  ) {
    return {
      url: pathToFileURL(path.join(UTILS, 'remuxSupport.ts')).href,
      shortCircuit: true,
    }
  }
  if (
    specifier === './audioWasmDecoders' &&
    parent.endsWith('/src/utils/mseRemuxPlayer.ts')
  ) {
    return {
      url: pathToFileURL(path.join(UTILS, 'audioWasmDecoders.ts')).href,
      shortCircuit: true,
    }
  }
  return nextResolve(specifier, context)
}
