// node 模块定制钩子：composables/player 三个拆分 composable 单测共用（F2）。
//   - '@/api/webPlayer' → stubs/playerReportApi.mjs（上报调用记录桩）
//   - '@/api/emby' → stubs/embyReport.mjs（只提供 ticksToSeconds）
//   - 其余 '@/...' → src 下对应 .ts（Vite 别名在 node 里不认，这里补全）
import { existsSync } from 'node:fs'
import { fileURLToPath, pathToFileURL } from 'node:url'
import path from 'node:path'

const SRC = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../src')

export async function resolve(specifier, context, nextResolve) {
  if (specifier === '@/api/webPlayer') {
    return {
      url: new URL('./stubs/playerReportApi.mjs', import.meta.url).href,
      shortCircuit: true,
    }
  }
  if (specifier === '@/api/emby') {
    return {
      url: new URL('./stubs/embyReport.mjs', import.meta.url).href,
      shortCircuit: true,
    }
  }
  if (specifier.startsWith('@/')) {
    const base = path.join(SRC, specifier.slice(2))
    const hit = [base, `${base}.ts`, path.join(base, 'index.ts')].find((f) => existsSync(f))
    if (hit) {
      return { url: pathToFileURL(hit).href, shortCircuit: true }
    }
  }
  return nextResolve(specifier, context)
}
