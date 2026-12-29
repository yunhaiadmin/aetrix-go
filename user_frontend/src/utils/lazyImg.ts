/**
 * StreamLazyImg 的 error 转发门（2026-12-29 热修）。
 *
 * WebKit / iOS Safari 按 HTML 规范，对「还没有 src 的 <img>」（selected source 为
 * null）也会把当前请求置为 broken 并派发 error 事件。StreamLazyImg 在进入视口
 * 之前始终渲染着 src=undefined 的 <img>，如果把这个原生 error 直接透传给父级
 * 的 @error，父级就会在挂载瞬间把卡片判成坏图（brokenResumeThumbs /
 * brokenNextUpThumbs），撤成 Clapperboard 占位——于是永不发请求、也再不挂 src。
 *
 * 所以 error 只在「确实进入视口、确实挂上了非空 src 之后」才向上转发。
 */
export function isRealLazyImgError(args: {
  /** useInView 的当前值：只有进入视口附近才会真正挂 src */
  inView: boolean
  /** 组件 props.src */
  src: string | null | undefined
  /** 此刻 <img> 元素上真实的 src 属性（未挂载时为 null） */
  attrSrc: string | null | undefined
}): boolean {
  if (!args.inView) return false
  if (!args.src || !args.src.trim()) return false
  if (!args.attrSrc || !args.attrSrc.trim()) return false
  return true
}
