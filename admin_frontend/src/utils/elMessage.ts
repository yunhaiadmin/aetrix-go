/**
 * ElMessage 异步加载器（管理端首屏轻量化，2026-12-26 #474 的失败兜底补齐）。
 *
 * request.ts 只在真正要弹全局错误提示时才动态 import ElMessage 的 chunk。
 * 发版后旧标签页里那个 chunk 文件名已不存在，动态 import 会 404——
 * 此时提示弹不出来可以接受，但绝不能把原业务错误掩盖掉（调用方靠
 * onError 抛出的 Error.message / response.status 分支），更不能把
 * rejected promise 缓存住让之后每次提示都重复失败。
 *
 * 口径：
 * - 加载成功后模块缓存常驻，并发调用单飞共享同一次加载；
 * - 加载失败不缓存，下一次提示重新尝试（新部署的 chunk 名靠整页
 *   刷新恢复，刷新前至少不雪上加霜）；
 * - showElMessageError 永不抛错：提示是旁路，原错误由调用方照常抛出。
 */

export interface ElMessageLike {
  error: (message: string) => unknown
}

export type ElMessageModule = { ElMessage: ElMessageLike }
export type ElMessageImporter = () => Promise<ElMessageModule>
export type ElMessageLoader = () => Promise<ElMessageLike>

export function createElMessageLoader(importer: ElMessageImporter): ElMessageLoader {
  let cached: Promise<ElMessageLike> | null = null
  return () => {
    if (!cached) {
      cached = importer()
        .then((m) => m.ElMessage)
        .catch((err) => {
          // 失败不缓存：清掉 rejected promise，下次提示重新加载
          cached = null
          throw err
        })
    }
    return cached
  }
}

/** 弹一条全局错误提示；chunk 加载失败时静默放弃，绝不掩盖原错误。 */
export async function showElMessageError(load: ElMessageLoader, message: string): Promise<void> {
  try {
    ;(await load()).error(message)
  } catch {
    /* ElMessage chunk 不可用（多为发版后旧标签页）：原错误照常由调用方抛出 */
  }
}
