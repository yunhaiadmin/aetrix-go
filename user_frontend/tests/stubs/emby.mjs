// @/api/emby 桩：仅覆盖 stores/user.ts 用到的 resetEmbyBaseUrl / refreshEmbyBaseUrl。
export let resetCalls = 0
export function resetEmbyBaseUrl() {
  resetCalls += 1
}
export function refreshEmbyBaseUrl() {
  // 退出登录只看 resetEmbyBaseUrl；refresh 是设置页改地址路径，不在本测范围。
}
