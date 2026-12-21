// @/api/security 桩：stores/user.ts 只用到 loginSecurityApi 的 passkey 两步
// （passkeyLogin 路径），退出登录测试不触发；保留最小导出让模块能加载。
export const loginSecurityApi = {
  async passkeyOptions() {
    throw new Error('stub: passkeyOptions not used by this test')
  },
  async passkeyVerify() {
    throw new Error('stub: passkeyVerify not used by this test')
  },
}
