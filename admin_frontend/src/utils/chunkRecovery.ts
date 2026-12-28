import { defineAsyncComponent, type AsyncComponentLoader, type Component } from 'vue'

/**
 * 管理端 chunk 加载失败恢复（单一实现）：部署换包后旧标签页懒加载旧
 * chunk 会 404。路由懒加载走 router.onError、样式/预加载走
 * vite:preloadError、视图内异步组件走 defineAsyncComponent 的 onError——
 * 三处共用同一判定与同一 sessionStorage 节流键（10 秒内只刷新一次，
 * 防文件真缺失时无限刷新）。用户端口径见
 * user_frontend/src/utils/chunkRecovery.ts，两端是两个独立 bundle，
 * 各自一套、不跨包引用。
 */
const CHUNK_RELOAD_KEY = 'admin_chunk_reload_at'
const CHUNK_RELOAD_WINDOW = 10000

// `Unable to preload CSS for ...`：cssCodeSplit 开启后懒路由样式 404 由
// Vite preload-helper 抛出，与 JS chunk 失效同等恢复。
const CHUNK_ERROR_RE =
  /dynamically imported module|Importing a module script failed|Loading chunk .* failed|Unable to preload CSS/i

export function isChunkLoadError(error: unknown): boolean {
  const msg = error instanceof Error ? error.message : String(error)
  return CHUNK_ERROR_RE.test(msg)
}

/** 节流闸：距上次刷新不足窗口返回 false（不刷新）；否则盖章并放行。 */
export function claimChunkReload(): boolean {
  const last = Number(sessionStorage.getItem(CHUNK_RELOAD_KEY) || 0)
  if (Date.now() - last < CHUNK_RELOAD_WINDOW) return false
  sessionStorage.setItem(CHUNK_RELOAD_KEY, String(Date.now()))
  return true
}

/** 异步组件加载失败的统一恢复：确属 chunk 失效且节流放行才整页刷新。 */
export function handleChunkLoadError(error: unknown): void {
  if (!isChunkLoadError(error)) return
  if (!claimChunkReload()) return
  window.location.reload()
}

/**
 * 视图内异步组件的统一声明口径：加载失败先自重试一次，仍失败交给
 * handleChunkLoadError。裸 defineAsyncComponent(loader) 失败时静默渲染
 * 空、且不触发 router.onError / vite:preloadError，部署换包后子页一片
 * 空白且无任何恢复——新异步组件一律走本 helper，不许再写裸 loader
 * （scripts/check_chunk_recovery.py 全仓扫描钉住）。
 */
export function defineAsyncComponentWithChunkRecovery<T extends Component>(
  loader: AsyncComponentLoader<T>,
) {
  return defineAsyncComponent({
    loader,
    onError(error, retry, fail, attempts) {
      if (attempts <= 1) {
        retry()
        return
      }
      handleChunkLoadError(error)
      fail()
    },
  })
}
