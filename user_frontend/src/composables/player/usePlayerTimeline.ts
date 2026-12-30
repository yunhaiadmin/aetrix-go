/**
 * 网页播放器 · 进度条时间轴（线 5，2026-12-30 自 WebPlayerView.vue 拆出）。
 *
 * 只做「时间轴派生 + 悬停/拖动几何」这一块纯计算：
 *  - 进度千分比（原生 range 的 value 用）/ 比例 / 百分比（自绘轨道 fill 与圆点）；
 *  - 章节分段（chaptersSource → chapters → chapterTicks 刻度偏移），章节来源口径
 *    与拆前逐字一致：正在播的版本 → PlaybackInfo 选定源 → 条目首源；
 *  - 悬停/按住气泡：有章节时是章节名+时刻（chapterTip），无章节时是时刻码（timeTip）；
 *  - 进度条读屏值（chapterAriaText：带当前章节名）与悬停/离开的百分比记录。
 *
 * 不碰播放状态机：悬停只写本地 hover 状态，按下滑轨的 seek 看门狗清理由视图
 * 的 onSeekGrab 管（remuxDiag 源码契约钉在视图）。模板绑定名与拆前一一对应。
 */
import { computed, ref, type Ref } from 'vue'
import { chapterAt, chapterSegments, chapterTickOffsets } from '@/utils/chapters'
import { ticksToSeconds, type EmbyItem, type EmbyMediaSource } from '@/api/emby'
import type { PlaybackInfoResult } from '@/api/webPlayer'

export interface PlayerTimelineDeps {
  currentSource: Ref<EmbyMediaSource | null>
  playbackInfo: Ref<PlaybackInfoResult | null>
  item: Ref<EmbyItem | null>
  /** route.query（只读 ms 版本选择） */
  getQuery: () => { ms?: unknown }
  duration: Ref<number>
  currentTime: Ref<number>
  /** 拖动进度条在飞（seeking）与拖动预览秒 */
  seeking: Ref<boolean>
  seekPreview: Ref<number>
  /** 与视图当前版本选择同口径的 pickSource（正在播/PlaybackInfo 选定源解析） */
  pickSource: (info: PlaybackInfoResult, wantedId?: string) => EmbyMediaSource | null
  formatClock: (sec: number) => string
}

export function usePlayerTimeline(deps: PlayerTimelineDeps) {
  const {
    currentSource,
    playbackInfo,
    item,
    getQuery,
    duration,
    currentTime,
    seeking,
    seekPreview,
    pickSource,
    formatClock,
  } = deps

  const progressPermille = computed(() => {
    const t = seeking.value ? seekPreview.value : currentTime.value
    if (!duration.value) return 0
    return Math.min(1000, Math.round((t / duration.value) * 1000))
  })
  /* 进度条自绘层（线 C）：fill 用 scaleX(0–1) 走合成层，圆点定位用百分比。
     旧版由 JS 拼 background 渐变画轨（progressBackground），悬停/拖动无法
     平滑加粗；现改成 .wp-track / .wp-thumb 两个独立层，原生 range 只留命中。 */
  const progressRatio = computed(() => progressPermille.value / 1000)
  const progressPct = computed(() => progressPermille.value / 10)

  /* ---------- 章节分段（四项细节 #2） ---------- */

  /** 章节数据源：正在播的版本 → PlaybackInfo 选定源 → 条目首源。
   * 章节是 MediaSource 级字段（后端 readapi.chaptersForItem 下发，
   * 还包含片头/片尾标记），未起播时也能从条目详情拿到分段。 */
  const chaptersSource = computed<EmbyMediaSource | null>(() => {
    if (currentSource.value) return currentSource.value
    const info = playbackInfo.value
    const picked = info
      ? pickSource(info, String(getQuery().ms || '') || undefined)
      : null
    return picked ?? item.value?.MediaSources?.[0] ?? null
  })
  /** 章节分段（只含 MarkerType=Chapter；无章节数据时为空数组） */
  const chapters = computed(() =>
    chapterSegments(
      chaptersSource.value?.Chapters,
      duration.value || ticksToSeconds(item.value?.RunTimeTicks),
    ),
  )
  const chapterTicks = computed(() =>
    chapterTickOffsets(chapters.value, duration.value),
  )
  /** 进度条悬停位置（百分比 0–100 与对应时刻）：章节气泡与时刻气泡共用；
   *  无章节时 hoverPct 也照样更新（时刻码气泡要跟随） */
  const hoverPct = ref<number | null>(null)
  const hoverChapter = ref<{ pct: number; time: number } | null>(null)
  /** 按下进度条（尚未产生 input 的瞬间也算拖动）：用于加厚轨道/放大圆点 */
  const seekDragging = ref(false)

  const chapterTip = computed<{ left: string; title: string; at: string } | null>(() => {
    if (!chapters.value.length || !duration.value) return null
    // 拖动中优先显示拖动点所在章节（手机没有鼠标悬停）
    const base = seeking.value
      ? { pct: (seekPreview.value / duration.value) * 100, time: seekPreview.value }
      : hoverChapter.value
    if (!base) return null
    const seg = chapterAt(chapters.value, base.time)
    if (!seg) return null
    return {
      left: `${Math.min(94, Math.max(6, base.pct)).toFixed(3)}%`,
      title: `第 ${seg.index} 章 · ${seg.title}`,
      at: formatClock(base.time),
    }
  })
  /* 无章节时的时刻码气泡（线 C）：悬停看预览时刻、按住/拖动看 seek 目标时刻。
   * 有章节时气泡由 chapterTip 承担（已含章节名＋时刻），不叠两枚。*/
  const timeTip = computed<{ left: string; at: string } | null>(() => {
    if (!duration.value || chapters.value.length) return null
    const dragging = seeking.value || seekDragging.value
    if (dragging) {
      const t = seeking.value ? seekPreview.value : currentTime.value
      const pct = Math.min(100, Math.max(0, (t / duration.value) * 100))
      return { left: `${Math.min(97, Math.max(3, pct)).toFixed(2)}%`, at: formatClock(t) }
    }
    if (hoverPct.value !== null) {
      return {
        left: `${Math.min(97, Math.max(3, hoverPct.value)).toFixed(2)}%`,
        at: formatClock((hoverPct.value / 100) * duration.value),
      }
    }
    return null
  })
  /** 进度条的读屏值：带当前章节名（无章节时退回普通时刻） */
  const chapterAriaText = computed(() => {
    const now = formatClock(currentTime.value)
    const seg = chapterAt(chapters.value, currentTime.value)
    return seg ? `${now}，${seg.title}` : now
  })
  function onProgressHover(e: MouseEvent): void {
    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect()
    if (!rect.width) return
    const pct = ((e.clientX - rect.left) / rect.width) * 100
    const clamped = Math.min(100, Math.max(0, pct))
    hoverPct.value = clamped
    if (!chapters.value.length || !duration.value) return
    hoverChapter.value = { pct: clamped, time: (clamped / 100) * duration.value }
  }
  function onProgressLeave(): void {
    hoverChapter.value = null
    hoverPct.value = null
  }

  return {
    progressPermille,
    progressRatio,
    progressPct,
    chaptersSource,
    chapters,
    chapterTicks,
    hoverPct,
    hoverChapter,
    seekDragging,
    chapterTip,
    timeTip,
    chapterAriaText,
    onProgressHover,
    onProgressLeave,
  }
}
