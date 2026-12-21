// @/utils/webauthn 桩：stores/user.ts 只用 getPasskeyAssertion（passkey 登录
// 路径），退出登录测试不触发；保留最小导出让模块能加载。
export async function getPasskeyAssertion() {
  throw new Error('stub: getPasskeyAssertion not used by this test')
}
