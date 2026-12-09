/**
 * 账号安全三件套 API（backend/api/account_security.py + emby_portal 登录侧端点）
 * - 动态验证码（TOTP）：setup → enable（输码确认）→ disable（验密码）
 * - Passkey（WebAuthn）：register options/verify、列表、删除；登录走 authApi 的 passkey 两步
 * - 平台 API Key：创建（后端硬前置＝已绑 TOTP 或 Passkey）、列表、撤销；明文只在创建响应出现一次
 */
import api from './index'
import type { AuthResponse } from './index'

export interface PasskeyItem {
  id: number
  device_name: string
  created_at: string | null
  last_used_at: string | null
}

export interface PlatformApiKeyItem {
  id: number
  name: string
  created_at: string | null
  expires_at: string | null
  last_used_at: string | null
}

export interface SecurityOverview {
  totp: { enabled: boolean }
  passkeys: { max: number; items: PasskeyItem[] }
  api_keys: {
    can_create: boolean
    validity_days: number
    items: PlatformApiKeyItem[]
  }
  /** 后端已下发：有无恢复邮箱（API Key / TG 绑定门禁分档用） */
  has_recovery_email?: boolean
  recovery_email_masked?: string
}

export interface LoginFactors {
  totp_required: boolean
  passkey_available: boolean
}

export type ActiveSessionKind = 'web' | 'device' | 'platform_api_key' | 'danmu'

export interface ActiveSessionItem {
  id: string
  kind: ActiveSessionKind
  display_name: string | null
  user_agent: string | null
  client: string | null
  app_version: string | null
  ip: string | null
  created_at: string | null
  last_seen_at: string | null
  expires_at: string | null
  locked: boolean
  can_lock: boolean
  is_blocked?: boolean
}

export interface ActiveSessionsResponse {
  limit: number
  total: number
  counts: { all: number; web: number; device?: number; platform_api_key: number; danmu: number }
  items: ActiveSessionItem[]
}

export const securityApi = {
  overview: () => api.get<never, SecurityOverview>('/api/user/security/overview'),

  totpSetup: () =>
    api.post<never, { secret: string; otpauth_uri: string }>('/api/user/security/totp/setup'),

  totpEnable: (code: string) =>
    api.post<never, { success: boolean }>('/api/user/security/totp/enable', { code }),

  totpDisable: (password: string) =>
    api.post<never, { success: boolean }>('/api/user/security/totp/disable', { password }),

  passkeyRegisterOptions: () =>
    api.post<never, { options: Record<string, any>; challenge_token: string }>(
      '/api/user/security/passkeys/register/options',
    ),

  passkeyRegisterVerify: (data: {
    credential: Record<string, any>
    challenge_token: string
    device_name?: string
  }) => api.post<never, PasskeyItem>('/api/user/security/passkeys/register/verify', data),

  passkeyDelete: (id: number) => api.delete<never, { success: boolean }>(`/api/user/security/passkeys/${id}`),

  /** Passkey 重验证（服务端验签）：options → 设备断言 → verify 取 5 分钟单次 token；
   * 不换发登录令牌、不新增会话（TG 绑定等敏感操作持 token 免密） */
  reauthPasskeyOptions: () =>
    api.post<never, { options: Record<string, any>; challenge_token: string }>(
      '/api/user/security/reauth/passkey/options',
    ),

  reauthPasskeyVerify: (data: {
    credential: Record<string, any>
    challenge_token: string
  }) => api.post<never, { reauth_token: string; expires_in: number }>(
    '/api/user/security/reauth/passkey/verify', data,
  ),

  apiKeyCreate: (name: string) =>
    api.post<never, PlatformApiKeyItem & { plaintext: string }>(
      '/api/user/security/api-keys', { name },
    ),

  apiKeyDelete: (id: number) =>
    api.delete<never, { success: boolean }>(`/api/user/security/api-keys/${id}`),

  /** 活跃会话合并列表（G-60/G-62~G-66）：三类合并＋锁定/改名/吊销 */
  sessionsList: () =>
    api.get<never, ActiveSessionsResponse>('/api/user/security/sessions'),

  sessionLock: (id: string, locked: boolean) =>
    api.post<never, { id: string; locked: boolean }>(
      `/api/user/security/sessions/${encodeURIComponent(id)}/lock`, { locked },
    ),

  sessionRename: (id: string, display_name: string) =>
    api.patch<never, { id: string; display_name: string }>(
      `/api/user/security/sessions/${encodeURIComponent(id)}`, { display_name },
    ),

  sessionRevoke: (id: string) =>
    api.delete<never, { revoked: boolean }>(
      `/api/user/security/sessions/${encodeURIComponent(id)}`,
    ),
}

/** 登录页因素探测与 Passkey 登录（公开端点，挂在 auth_router 下） */
export const loginSecurityApi = {
  factors: (username: string) =>
    api.get<never, LoginFactors>('/api/user/auth/login-factors', { params: { username } }),

  passkeyOptions: (username: string) =>
    api.post<never, { options: Record<string, any>; challenge_token: string }>(
      '/api/user/auth/passkey/login/options', { username },
    ),

  passkeyVerify: (data: {
    username: string
    credential: Record<string, any>
    challenge_token: string
  }) => api.post<never, AuthResponse>('/api/user/auth/passkey/login/verify', data),
}
