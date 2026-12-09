/**
 * Telegram 绑定 API（backend/api/tg_bind.py）
 */
import api from './index'

export interface TgBindStatus {
  bound: boolean
  telegram_id: number | null
  guide_enabled: boolean
  bot_username: string
}

export interface TgBindCodeResp {
  success: boolean
  code: string
  expires_in: number
  bot_username: string
}

export const tgApi = {
  status: () => api.get<never, TgBindStatus>('/api/user/telegram/status'),
  bindCode: () => api.post<never, TgBindCodeResp>('/api/user/telegram/bind-code'),
  verify: () => api.post<never, { success: boolean; telegram_id?: number; message?: string; code_expired?: boolean }>('/api/user/telegram/verify'),
  unbind: () => api.delete<never, { success: boolean }>('/api/user/telegram/unbind'),
  /**
   * 添加 Telegram·网页验证（账号安全批 1 收尾，量测 §8.3）：
   * 先验当前身份（密码/TOTP，或持服务端验签发的 reauth token）＋恢复邮箱验证码，通过后去 Bot 完成绑定。
   * 约定端点：
   * - POST /api/user/telegram/bind/send-code：往当前恢复邮箱发 6 位验证码
   * - POST /api/user/telegram/bind/verify-web：{password, totp_code?, email_code,
   *   reauth_token?} → {verified, bot_username?, bind_code?}
   *   （bind_code 供成功态展示、用户在 Telegram 里发给 Bot；本站 Bot 不解析
   *   t.me ?start=bind… 深链，故「打开 Telegram」只开 Bot 对话，不带参数）
   * - POST /api/user/security/reauth/passkey/{options,verify}：Passkey 重验证
   *   （服务端验签，发 5 分钟单次 reauth token；passkey_verified 布尔字段已废弃，传了后端直接 400）
   */
  sendBindEmailCode: () =>
    api.post<never, { success: boolean }>('/api/user/telegram/bind/send-code'),
  verifyBindWeb: (data: {
    password: string
    totp_code?: string
    email_code: string
    reauth_token?: string
  }) =>
    api.post<never, { verified: boolean; bot_username?: string; bind_code?: string }>(
      '/api/user/telegram/bind/verify-web', data,
    ),
}
