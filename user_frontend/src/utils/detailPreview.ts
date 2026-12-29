/**
 * 详情页「秒进」预览缓存（线 C，2026-12-29）
 *
 * 海报卡被点开的那一刻，把卡片已经握在手里的字段（标题 / 元信息 /
 * 评分 / 海报地址 / BlurHash）记进内存 Map（最多留最近 24 条），
 * MediaDetailView 在真实 item 尚未返回、仍在 loading 且预览 id 与当前
 * 路由 id 一致时，先用它铺出 hero 区，真实数据一到就整体切换。
 *
 * - 纯内存：不写 storage、不动路由 state、不改卡片 to 类型；
 * - 只存卡片已有字段：绝不在这里造「已看完 / 续看 / 集数」等状态；
 * - 超出上限按最旧写入淘汰（Map 迭代顺序＝写入顺序，写入前先删再插，
 *   命中过的条目会回到最新位置）。
 */

export interface DetailPreview {
  title: string
  meta: string
  rating: number | null
  image: string
  blurHash: string | null
}

/** 最多保留的最近预览条数 */
export const DETAIL_PREVIEW_MAX = 24

const previews = new Map<string, DetailPreview>()

/** 从海报卡 to（形如 `/media/<id>`）里取条目 id；不是条目详情地址返回 null */
export function detailPreviewIdOf(to: string): string | null {
  const m = /^\/media\/([^/?#]+)/.exec(to || '')
  if (!m) return null
  try {
    return decodeURIComponent(m[1])
  } catch {
    return m[1]
  }
}

/** 写入一条预览（点海报卡时调用）；只留最近 DETAIL_PREVIEW_MAX 条 */
export function rememberDetailPreview(id: string, preview: DetailPreview): void {
  const key = (id || '').trim()
  if (!key || !preview) return
  const rating =
    typeof preview.rating === 'number' && Number.isFinite(preview.rating) ? preview.rating : null
  // 先删再插：刷新到最新位置，淘汰时从最旧（Map 第一个键）开始
  previews.delete(key)
  previews.set(key, {
    title: preview.title || '',
    meta: preview.meta || '',
    rating,
    image: preview.image || '',
    blurHash: preview.blurHash || null,
  })
  while (previews.size > DETAIL_PREVIEW_MAX) {
    const oldest = previews.keys().next().value
    if (oldest === undefined) break
    previews.delete(oldest)
  }
}

/** 取某条目的预览；没有返回 null */
export function getDetailPreview(id: string): DetailPreview | null {
  return previews.get((id || '').trim()) || null
}

/** 清掉某条目的预览（真实数据到达 / 加载失败 / 切条目 / 卸载时调用） */
export function forgetDetailPreview(id: string): void {
  previews.delete((id || '').trim())
}

/** 清空全部预览（测试与账号切换复位用） */
export function clearDetailPreviews(): void {
  previews.clear()
}
