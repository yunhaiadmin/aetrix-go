// node 模块定制钩子：把 src/api/economy.ts 的 `./index`（api 客户端）指到
// tests/stubs/fakeEconomyApi.mjs，让 series-follows 404 静默逻辑可在纯 node 下单测。
import { fileURLToPath, pathToFileURL } from 'node:url'
import path from 'node:path'

const TESTS = path.resolve(path.dirname(fileURLToPath(import.meta.url)))

export async function resolve(specifier, context, nextResolve) {
  const parent = context.parentURL || ''
  if (parent.endsWith('/src/api/economy.ts') && (specifier === './index' || specifier === './index.ts')) {
    return {
      url: pathToFileURL(path.join(TESTS, 'stubs', 'fakeEconomyApi.mjs')).href,
      shortCircuit: true,
    }
  }
  return nextResolve(specifier, context)
}
