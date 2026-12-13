/**
 * 播放器错误文案：后端结构化 detail 与状态语义优先；axios 无
 * response 的原始网络错误（Network Error / timeout 等）不许上屏，
 * 它会盖掉调用方给出的正确诊断，一律回落 fallback。
 */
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
  // 不许落到下面 403 的播放门禁文案上（那是另一件事）。
  const detail = data?.detail
  if (detail && typeof detail === 'object') {
    if (detail.error_code === 'TRAFFIC_EXHAUSTED' && detail.message) return detail.message
    if (typeof detail.message === 'string' && detail.message) return detail.message
  }
  const text = (typeof detail === 'string' ? detail : undefined) || data?.message || data?.msg
  if (typeof text === 'string' && text) return text
  // 播放门禁现行口径（2026-11-22 改版）：有有效订阅（或团队
  // 播放资格）即可播，绑盘已下线、公共池已删。文案与后端
  // gateMessageDefault 对齐，不许再提绑盘/公共池。
  if (err?.response?.status === 403) return '还没过播放门禁：需要有效的会员订阅才能播放，请先开通会员。'
  if (err?.response?.status === 409) return '这部片正在准备中（转存/搬运），过一会儿再点播放。'
  if (
    !err?.response &&
    /network error|timeout|timed out|ECONNABORTED|ERR_NETWORK/i.test(err?.message || '')
  ) {
    return fallback
  }
  return err?.message || fallback
}
