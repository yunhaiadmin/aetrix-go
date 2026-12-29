/**
 * 网页播放器 · 播放进度上报与本地断点续播（F2 自 WebPlayerView.vue 拆出）。
 *
 * 两件事都围绕「当前播到哪条、哪一版、第几秒」，同读 item / currentSource /
 * query.ms，拆在一起边界最清晰，也可以不挂 DOM 直接单测：
 *   1. 会话上报：起播（首次进 playing 或换源）reportPlaying 一次，之后每
 *      15 秒 reportProgress 心跳；暂停、切集、卸载时 reportStopped，失败
 *      走 sendBeacon 兜底。PlayMethod 如实标 Transcode（服务端音频转码源
 *      :audio_transcode）/ DirectPlay，服务端起播事件与统计按此口径记。
 *   2. 本地断点续播（见 utils/playResume）：播放中节流 5 秒写一次本地记录，
 *      pagehide/切后台强制补记；挂载/切集时读新鲜记录（同条目、同版本、
 *      24 小时内），续播点取服务端进度与本地记录的更新者。
 *
 * 调用方（WebPlayerView.vue）只在 setup 里调一次，返回的 ref/函数在模板与
 * 生命周期钩子里用；这里不碰 DOM、不注册任何监听。
 */
import { computed, ref, type Ref } from 'vue'
import {
  reportPlaying,
  reportProgress,
  reportStopped,
  reportStoppedBeacon,
  type PlaybackInfoResult,
} from '@/api/webPlayer'
import { ticksToSeconds, type EmbyItem, type EmbyMediaSource } from '@/api/emby'
import { isAudioTranscodeSource } from '@/utils/audioTranscode'
import {
  PLAY_RESUME_MIN_SECONDS,
  PLAY_RESUME_SAVE_INTERVAL_MS,
  isFreshPlayResume,
  readPlayResume,
  savePlayResume,
} from '@/utils/playResume'

export interface PlaybackReportDeps {
  /** 当前条目（未载入时为 null） */
  item: Ref<EmbyItem | null>
  /** 路由参数里的条目 id：条目元数据未到时兜底上报用 */
  itemId: Ref<string>
  /** 播放阶段：只有 playing 才上报进度 / 记断点 */
  phase: Ref<string>
  currentTime: Ref<number>
  videoEl: Ref<HTMLVideoElement | null>
  currentSource: Ref<EmbyMediaSource | null>
  playbackInfo: Ref<PlaybackInfoResult | null>
  /** 已校验的选定线路入口（空串＝账号默认入口）；延迟读取，避开声明顺序 */
  getLineBase: () => string
  /** 路由 query（ms＝版本、at＝续播点） */
  getQuery: () => Record<string, unknown>
  /**
   * 当前画面是否由 videoEl 承载（原生 / L1 remux 为 true；软解画布在场为
   * false）。切换播放后端后 videoEl.currentTime 会残留旧值，不能再拿它上报。
   * 不传按 true 处理，兼容既有调用。
   */
  videoActive?: () => boolean
}

/**
 * 上报/断点用的当前播放位置：只有 videoEl 确实是当前播放后端时才读它的
 * currentTime；软解路（画布）下必须读 composable 自己的 currentTime，避免
 * 从原生切到软解后一直上报切换前的旧时间。
 *
 * videoEl.currentTime === 0 是合法位置（重开/从头播/刚跳回开头），照实上报 0，
 * 不要因「t > 0 才信」而回退到可能残留旧值的 currentTime（否则服务端/断点
 * 会被写成跳转前的秒数）。只有读到非有限数（NaN）才回退。
 */
export function reportedPositionSeconds(
  videoEl: HTMLVideoElement | null | undefined,
  currentTime: number,
  videoActive = true,
): number {
  if (!videoActive || !videoEl) return currentTime
  const t = videoEl.currentTime
  return Number.isFinite(t) ? t : currentTime
}

export function usePlaybackReport(deps: PlaybackReportDeps) {
  const {
    item,
    itemId,
    phase,
    currentTime,
    videoEl,
    currentSource,
    playbackInfo,
    getLineBase,
    getQuery,
    videoActive,
  } = deps

  let reportedPlayingFor = ''
  let progressTimer: number | undefined

  function reportPayload() {
    return {
      itemId: item.value?.Id || itemId.value,
      positionSeconds: reportedPositionSeconds(
        videoEl.value,
        currentTime.value,
        videoActive ? videoActive() : true,
      ),
      // 转码源走服务端音频转码（画面原码 + AAC，HLS）：上报给服务端的
      // PlayMethod 必须如实标 Transcode，服务端起播事件与统计按此口径
      // 记；其余源维持 DirectPlay。
      playMethod: isAudioTranscodeSource(currentSource.value) ? 'Transcode' : 'DirectPlay',
      mediaSourceId: currentSource.value?.Id,
      playSessionId: playbackInfo.value?.PlaySessionId,
    }
  }

  function reportStartIfNeeded(): void {
    const key = `${item.value?.Id}:${currentSource.value?.Id}`
    if (reportedPlayingFor === key) return
    reportedPlayingFor = key
    reportPlaying(reportPayload(), getLineBase() || undefined).catch(() => {})
    window.clearInterval(progressTimer)
    progressTimer = window.setInterval(() => sendProgress(false), 15000)
  }

  function sendProgress(paused: boolean): void {
    if (!item.value || phase.value !== 'playing') return
    reportProgress(reportPayload(), paused, getLineBase() || undefined).catch(() => {})
  }

  function sendStopped(): void {
    if (!item.value) return
    const payload = reportPayload()
    reportStopped(payload, getLineBase() || undefined).catch(() =>
      reportStoppedBeacon(payload, getLineBase() || undefined),
    )
  }

  /** 换源/切集后清掉「已报起播」标记，允许对新版本再报一次起播 */
  function clearReportedPlaying(): void {
    reportedPlayingFor = ''
  }

  /** 停止 15 秒心跳定时器（切集 / 卸载时调） */
  function stopProgressTimer(): void {
    window.clearInterval(progressTimer)
  }

  /** 本地断点续播点（秒）：挂载/切集时从 localStorage 读新鲜记录 */
  const localResumeSeconds = ref(0)

  /** 续播点（秒）：query.at 优先 → 服务端进度与本地记录的更新者 */
  const resumeSeconds = computed(() => {
    const at = Number(getQuery().at)
    if (Number.isFinite(at) && at > 0) return at
    const server = ticksToSeconds(item.value?.UserData?.PlaybackPositionTicks)
    // 本地断点（jetsam/刷新后）：服务端进度 15 秒才报一次，本地记录
    // （5 秒节流＋pagehide 补记）更新，取更新者。
    return Math.max(server || 0, localResumeSeconds.value || 0)
  })

  /** 读本地断点记录：同条目、同版本（query.ms）、24 小时内才认 */
  function applyLocalResume(): void {
    localResumeSeconds.value = 0
    const rec = readPlayResume()
    if (rec && isFreshPlayResume(rec, itemId.value, String(getQuery().ms || ''))) {
      localResumeSeconds.value = rec.positionSeconds
    }
  }

  let lastResumeSaveAt = 0
  /** 断点续播存进度：播放中节流 5 秒写一次；pagehide/切后台强制补记
   *  （jetsam 杀进程时 pagehide 未必跑，节流写是底线）。播完/点“重启”
   *  时由调用方清记录（clearPlayResume + localResumeSeconds = 0）。 */
  function saveResumeProgress(force = false): void {
    if (phase.value !== 'playing') return
    const id = item.value?.Id
    if (!id) return
    const pos = currentTime.value
    if (!(pos >= PLAY_RESUME_MIN_SECONDS)) return
    const now = Date.now()
    if (!force && now - lastResumeSaveAt < PLAY_RESUME_SAVE_INTERVAL_MS) return
    lastResumeSaveAt = now
    savePlayResume({
      itemId: id,
      ms: String(getQuery().ms || ''),
      positionSeconds: pos,
      at: now,
    })
  }

  return {
    resumeSeconds,
    localResumeSeconds,
    applyLocalResume,
    saveResumeProgress,
    reportStartIfNeeded,
    sendProgress,
    sendStopped,
    clearReportedPlaying,
    stopProgressTimer,
  }
}
