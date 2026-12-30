import { shallowRef } from 'vue'
import { canonicalImageUrl } from '../utils/imageUrl.ts'

/**
 * 网页端图片凭据持有者（PA-036 引入；2026-12-30 治本后图片 URL 不再拼 api_key）。
 *
 * 现在这把网页专用 Emby token 的用途：
 *   - X-Emby-Token 请求头（emby.ts 的 /emby/* 接口）；
 *   - 视频流 / 字幕 / 弹幕等播放链路原有的 api_key 凭据（不能删）；
 *   - 账号卡 X-Web-Image-Key 头（多端读卡复用同一把）。
 * 图片请求本身改由后端账号卡同步下发的同源 HttpOnly Cookie 鉴权（Path=/emby），
 * URL 不再带 api_key，公开库图靠 CF 边缘缓存全站共享。
 */
const EMBY_API_KEY_STORAGE = 'emby_api_key'

function readStoredKey(): string {
  try {
    return localStorage.getItem(EMBY_API_KEY_STORAGE) || ''
  } catch {
    return ''
  }
}

export const embyApiKeyRef = shallowRef<string>(readStoredKey())

// PA-054：跨标签页同步——别的标签页写 localStorage 时本页收到 storage
// 事件，把内存 ref 同步成新值（本页自己写不触发事件，不会自循环）。
// key 被清掉（别页登出）时 newValue 为 null，按空串处理，图片随即失凭据。
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('storage', (event) => {
    if (event.key !== EMBY_API_KEY_STORAGE) return
    const next = event.newValue || ''
    if (next !== embyApiKeyRef.value) embyApiKeyRef.value = next
  })
}

export function setEmbyApiKey(key: string): void {
  embyApiKeyRef.value = key || ''
  try {
    if (embyApiKeyRef.value) {
      localStorage.setItem(EMBY_API_KEY_STORAGE, embyApiKeyRef.value)
    } else {
      localStorage.removeItem(EMBY_API_KEY_STORAGE)
    }
  } catch {
    /* 隐私模式下写不进去无所谓，内存里还有 */
  }
}

export function getEmbyApiKey(): string {
  return embyApiKeyRef.value
}

/**
 * 规范化一条图片地址（同源网页端不拼 api_key，靠 HttpOnly Cookie 鉴权）。
 * 2026-12-30 治本：条目图参数顺序固定为 maxWidth → format=webp（无 api_key），
 * 与 imageUrl()/imageAuthUrl() 完全同串。
 */
export function withImageKey(url: string): string {
  return canonicalImageUrl(url)
}

/**
 * 给一条图片地址补尺寸档位 maxWidth（服务端按标准 Emby 参数出缩略图）。
 *
 * 只认条目图路由（路径含 `/Items/{id}/Images/`）：门户接口下发的 poster_url
 * 是裸地址、不带尺寸，列表/海报墙按原图直出，一张几百 KB；卡片实际只显示
 * 几十到一百多 px，按展示尺寸取档后体积差一个量级。其它地址（外链、
 * 合集拼贴图等自有路由）语义未知，一律原样返回；地址已带 maxWidth 时
 * 尊重既有档位不覆盖。参数顺序与 format=webp 口径同 canonicalImageUrl。
 */
export function withImageWidth(url: string, maxWidth: number): string {
  if (!url || !(maxWidth > 0)) return url
  if (!url.includes('/Items/') || !url.includes('/Images/')) return url
  return canonicalImageUrl(url, { maxWidth })
}
