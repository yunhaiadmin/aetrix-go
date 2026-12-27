import { ref } from 'vue'

/**
 * 片库壳（StreamShell）手机底栏的收起开关（2026-12-27）。
 *
 * 为什么不是 provide/inject：各片库页的模板根就是 <StreamShell>，页面本身是
 * StreamShell 的父组件（slot 内容在页面作用域里编译），StreamShell 里
 * provide 的值页面 inject 不到。底栏错误态收起（详情加载失败的「登录已过期 /
 * 未开通」空白页不能再浮着五页签底栏把用户困在片库面）需要跨这层，
 * 故用模块级单例 ref：详情页写、StreamShell 读；详情页卸载/恢复时复位。
 */
export const streamNavHidden = ref(false)

export function setStreamNavHidden(hidden: boolean): void {
  streamNavHidden.value = hidden
}

export function useStreamNavHidden(): typeof streamNavHidden {
  return streamNavHidden
}
