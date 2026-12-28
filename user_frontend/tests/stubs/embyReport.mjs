// '@/api/emby' 桩（仅 usePlaybackReport 单测用）：口径与 src/api/emby.ts 的
// ticksToSeconds 一致（四舍五入到秒）。
export function ticksToSeconds(ticks) {
  return Math.round((ticks || 0) / 10000000)
}
