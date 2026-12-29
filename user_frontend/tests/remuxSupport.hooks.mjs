// node 模块定制钩子：remuxSupport.ts 对 './decodeSupport'，mseRemuxPlayer.ts /
// audioWasmDecoders.ts 对 './remuxSupport' / './audioWasmDecoders' 的无后缀相对导入
// 补全 .ts（与 tests/softDecode.hooks.mjs 同法）。
import { fileURLToPath, pathToFileURL } from 'node:url'
import path from 'node:path'

const UTILS = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../src/utils')

export async function resolve(specifier, context, nextResolve) {
  const parent = context.parentURL || ''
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
