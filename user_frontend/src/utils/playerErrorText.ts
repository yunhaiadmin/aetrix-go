/**
 * 播放器错误文案：后端结构化 detail 与状态语义优先；英文原文
 * （axios 的 Network Error / Request failed with status code …、
 * 后端或网关的英文 detail）不许上屏，它会盖掉调用方给出的正确
 * 诊断——只透传带中文的人话，其余一律回落 fallback 或状态人话。
 */
const HAS_CHINESE = /[\u4e00-\u9fff]/

function chineseText(text: unknown): string | undefined {
  return typeof text === 'string' && HAS_CHINESE.test(text) ? text : undefined
}

export function playerErrorText(e: unknown, fallback: string): string {
  const err = e as {
    response?: {
      status?: number
      data?: {
        detail?: string | { error_code?: string; message?: string }
        message?: string
        msg?: string
      }
    }
    message?: string
  }
  const data = err?.response?.data
  // 流量拦截（后端 403 + 结构化 detail）：透出它的人话 message，
  // 不许落到下面 403 的播放门禁文案上（那是另一件事）。英文
  // message 同样不透传，落到状态文案/fallback。
  const detail = data?.detail
  if (detail && typeof detail === 'object') {
    const message = chineseText(detail.message)
    if (message) return message
  }
  const text =
    chineseText(typeof detail === 'string' ? detail : undefined) ||
    chineseText(data?.message) ||
    chineseText(data?.msg)
  if (text) return text
  // 播放门禁现行口径（2026-11-22 改版）：有有效订阅（或团队
  // 播放资格）即可播，绑盘已下线、公共池已删。文案与后端
  // gateMessageDefault 对齐，不许再提绑盘/公共池。
  if (err?.response?.status === 401) return '登录状态已过期，请重新登录后再试。'
  if (err?.response?.status === 403) return '还没过播放门禁：需要有效的会员订阅才能播放，请先开通会员。'
  if (err?.response?.status === 404) return '没找到这一集，可能已被移除或不在你的可见范围内。'
  if (err?.response?.status === 409) return '这部片正在准备中（转存/搬运），过一会儿再点播放。'
  if (err?.response?.status === 429) return '请求太频繁了，过一会儿再试。'
  // 无 response 的网络错误与一切英文 message 都不透传；
  // 中文 message（如本地抛出的中文诊断）才原样上屏。
  return chineseText(err?.message) || fallback
}
