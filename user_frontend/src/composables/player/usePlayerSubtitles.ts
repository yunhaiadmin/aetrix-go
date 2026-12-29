/**
 * 网页播放器 · 字幕（双轨选择 / 延迟 / 原生路自绘叠层）（F2 自 WebPlayerView.vue 拆出）。
 *
 * 2026-12-14 双字幕细节：原生 <video> 的 <track> 一次只渲染一条（第二条
 * showing 会把第一条打回 hidden），且原生 ::cue 字号/位置不可控——16:9 满幅
 * 片子的字幕会沉到控制条底下。原生路改为自己解析 VTT 并按 currentTime 画
 * 两层文本叠层：主/副两轨同显、四档字号、±0.1 秒延迟都在这一层生效；软解
 * 路仍由 AVPlayer 的 ASS 渲染层负责（它自带双轨），叠层在软解时清空、不叠加。
 *
 * 本模块只持有字幕自身的状态与动作；整机偏好落盘（persistPlayerPrefs）、
 * 提示条（showToast）、播放器几何量（舞台/控制条实测）与软解句柄由调用方注入。
 */
import { computed, ref, type Ref } from 'vue'
import { activeCueText, parseVttCues, type SubtitleCue } from '@/utils/subtitleCues'
import { streamsOf, type SpecStreamLike } from '@/utils/playerSpec'
import type { EmbyMediaSource } from '@/api/emby'
import type { SoftPlayerHandle } from '@/utils/softDecode'
import type { SubtitleFontSize } from '@/components/player/PlayerSubtitleSheet.vue'

export interface PlayerSubtitlesDeps {
  /** 当前版本源（读文本字幕轨的 DeliveryUrl） */
  currentSource: Ref<EmbyMediaSource | null>
  /** 软解播放器句柄（软解路选轨/延迟递给 AVPlayer） */
  softHandle: Ref<SoftPlayerHandle | null>
  /** 软解播放器是否在场（在场时原生叠层清空） */
  softActive: Ref<boolean>
  phase: Ref<string>
  currentTime: Ref<number>
  controlsVisible: Ref<boolean>
  locked: Ref<boolean>
  /** 舞台高度（实测，px） */
  stageHeight: Ref<number>
  /** 舞台底边 / 控制条顶边距根节点顶的布局距离（px） */
  stageBottomRel: Ref<number>
  barTopRel: Ref<number>
  barHeight: Ref<number>
  /** 图形字幕（PGS 等）判定：软解也渲染不了，选中时给明确提示 */
  isGraphicSubtitleIndex: (index: number | null) => boolean
  /** 本地偏好里的初值 */
  initialDelayMs?: number
  initialFontSize?: SubtitleFontSize
  showToast: (text: string) => void
  /** 偏好变更落盘（本地整存 + 防抖回推服务端） */
  persistPlayerPrefs: () => void
}

export function usePlayerSubtitles(deps: PlayerSubtitlesDeps) {
  const {
    currentSource,
    softHandle,
    softActive,
    phase,
    currentTime,
    controlsVisible,
    locked,
    stageHeight,
    stageBottomRel,
    barTopRel,
    barHeight,
    isGraphicSubtitleIndex,
    showToast,
    persistPlayerPrefs,
  } = deps

  /** 主字幕轨 Index（null＝关） */
  const primarySub = ref<number | null>(null)
  /** 副字幕轨 Index（null＝关） */
  const secondarySub = ref<number | null>(null)
  const subtitleDelayMs = ref(deps.initialDelayMs ?? 0)
  const subtitleFontSize = ref<SubtitleFontSize>(deps.initialFontSize ?? 'default')

  /** 主字幕 cue（延迟已按当前设置烘进时间轴） */
  const primaryCues = ref<SubtitleCue[]>([])
  /** 副字幕 cue */
  const secondaryCues = ref<SubtitleCue[]>([])
  /** 字幕加载序号：选轨/换源/改延迟期间旧请求回来一律丢弃 */
  let subLoadToken = 0

  function textSubtitleTrack(index: number | null): SpecStreamLike | null {
    if (index === null) return null
    return (
      streamsOf(currentSource.value).find(
        (s) =>
          s.Type === 'Subtitle' &&
          s.IsTextSubtitleStream &&
          s.DeliveryUrl &&
          s.Index === index,
      ) ?? null
    )
  }

  /** 字幕原文缓存：URL 已含条目 GUID＋轨 Index（切集/切版不串），
   * 延迟微调只重算时间轴、不重复下载（Ctrl − 连按时不刷请求）。 */
  const subCueCache = new Map<string, SubtitleCue[]>()

  /** 取一条文本字幕轨并解析成 cue；延迟正值＝字幕延后（与软解同号）。 */
  async function fetchSubtitleCues(track: SpecStreamLike): Promise<SubtitleCue[]> {
    const url = track.DeliveryUrl || ''
    if (!url) return []
    let raw = subCueCache.get(url)
    if (!raw) {
      const res = await fetch(url)
      if (!res.ok) throw new Error('subtitle fetch failed')
      raw = parseVttCues(await res.text())
      if (!raw.length) throw new Error('subtitle empty')
      subCueCache.set(url, raw)
    }
    const cues = raw
    const shift = subtitleDelayMs.value / 1000
    if (!shift) return cues
    return cues
      .map((c) => ({ start: c.start + shift, end: c.end + shift, text: c.text }))
      .filter((c) => c.end > 0)
  }

  /** 原生路字幕装载：主轨、副轨并行取；软解路清空叠层（AVPlayer 负责）。 */
  async function loadSubtitleCues(): Promise<void> {
    const token = ++subLoadToken
    if (softActive.value) {
      primaryCues.value = []
      secondaryCues.value = []
      return
    }
    const pIdx = primarySub.value
    const sIdx = secondarySub.value
    const pTrack = textSubtitleTrack(pIdx)
    const sTrack = sIdx !== null && sIdx !== pIdx ? textSubtitleTrack(sIdx) : null
    // 内嵌轨首次抽取可达 ~20 秒：慢取时明说在加载，别让用户以为没选上
    // （2026-12-30 真机「已经选了字幕，没有显示」）。缓存命中不弹。
    const slowTimer =
      pTrack || sTrack
        ? setTimeout(() => {
            if (token === subLoadToken) showToast('字幕加载中，稍等一下')
          }, 1200)
        : null
    const [pc, sc] = await Promise.all([
      pTrack
        ? fetchSubtitleCues(pTrack).catch((): null => null)
        : Promise.resolve([] as SubtitleCue[]),
      sTrack
        ? fetchSubtitleCues(sTrack).catch((): null => null)
        : Promise.resolve([] as SubtitleCue[]),
    ])
    if (slowTimer) clearTimeout(slowTimer)
    if (token !== subLoadToken) return
    if (pc === null) {
      primaryCues.value = []
      showToast('主字幕文件取不到，先不显示字幕')
    } else {
      primaryCues.value = pc
    }
    secondaryCues.value = sc ?? []
    if (sc === null) showToast('副字幕文件取不到，只显示主字幕')
  }

  /** 主位字幕叠层文本（原生路，播放中才出）：主槽为空时副轨顶位
   * （与软解路「实际渲染轨 = 主 ?? 副」同口径） */
  const sub1Text = computed(() => {
    if (phase.value !== 'playing' || softActive.value) return ''
    const cues =
      primarySub.value !== null
        ? primaryCues.value
        : secondarySub.value !== null
          ? secondaryCues.value
          : []
    return activeCueText(cues, currentTime.value)
  })

  /** 控制条正显示（字幕要让到它上面） */
  const barOn = computed(
    () => phase.value === 'playing' && controlsVisible.value && !locked.value,
  )

  /** 字幕组的下边距：默认贴画面底部 6%（2026-12-30 真机缩小字号后更贴底）；
   * 控制条出现时抬到条顶上方 12px。横屏手机画面矮（约 390px），固定 17%
   * 会让字幕沉进控制条，必须按实测控制条高度算（2026-12-14 横屏验收发现）。 */
  const subsStyle = computed<Record<string, string>>(() => {
    const stageH = stageHeight.value
    let bottom = stageH * 0.06
    if (barOn.value && barHeight.value > 0) {
      const overlap = stageBottomRel.value - barTopRel.value
      if (overlap > 0) bottom = Math.max(bottom, overlap + 12)
    }
    return { bottom: `${Math.round(bottom)}px` }
  })

  /** 副字幕叠层文本：主副都在且不是同一条轨时渲染 */
  const sub2Text = computed(() => {
    if (phase.value !== 'playing' || softActive.value) return ''
    if (primarySub.value === null || secondarySub.value === null) return ''
    if (primarySub.value === secondarySub.value) return ''
    return activeCueText(secondaryCues.value, currentTime.value)
  })

  /** 软解字幕选轨同步：主/副选择递给 AVPlayer（实际渲染轨的取舍
      在 softDecode 的 applySubtitleSelection 里） */
  function syncSoftSubtitleSelection(): void {
    const h = softHandle.value
    if (!h) return
    void h.setSubtitleSelection(primarySub.value, secondarySub.value).catch(() => {})
  }

  function onPrimarySub(index: number | null): void {
    if (isGraphicSubtitleIndex(index)) {
      // 图形字幕（PGS 等）软解渲染不了：明说，不静默无字幕
      showToast('软解模式暂不支持图形字幕（PGS 等），请选择文本字幕')
      return
    }
    // 主副不能是同一轨：把主轨选到副轨上时自动关副轨（而不是让
    // 双轨静默变成单轨，弹层里却两行都打勾）
    if (index !== null && index === secondarySub.value) {
      secondarySub.value = null
      showToast('已关掉副字幕（主副不能选同一条轨）')
    }
    primarySub.value = index
    if (softActive.value) syncSoftSubtitleSelection()
    else void loadSubtitleCues()
  }

  function onSecondarySub(index: number | null): void {
    if (isGraphicSubtitleIndex(index)) {
      showToast('软解模式暂不支持图形字幕（PGS 等），请选择文本字幕')
      return
    }
    if (index !== null && index === primarySub.value) {
      showToast('副字幕不能和主字幕选同一条轨')
      return
    }
    secondarySub.value = index
    if (softActive.value) syncSoftSubtitleSelection()
    else void loadSubtitleCues()
  }

  /** 字幕延迟统一入口（面板 stepper、点击归零、Ctrl −/+ 快捷键共用）：
   * ±5000ms 夹紧，0.1 秒步进由调用方给 */
  function onSubtitleDelay(ms: number): void {
    const clamped0 = Math.max(-5000, Math.min(5000, Math.round(ms)))
    subtitleDelayMs.value = clamped0
    if (softActive.value) softHandle.value?.setSubtitleDelayMs(clamped0)
    else void loadSubtitleCues()
    persistPlayerPrefs()
  }

  /** 字幕延迟微调（Ctrl − / Ctrl +）：暂停中也生效，面板开着同样生效；
   * 没有字幕轨时也允许先调（用户常在开音轨前先校时） */
  function nudgeSubtitleDelay(deltaMs: number): void {
    onSubtitleDelay(subtitleDelayMs.value + deltaMs)
    const s = subtitleDelayMs.value / 1000
    showToast(`字幕延迟 ${s > 0 ? '+' : ''}${s.toFixed(1)} 秒`)
  }

  function onSubtitleFontSize(fs: SubtitleFontSize): void {
    subtitleFontSize.value = fs
    persistPlayerPrefs()
  }

  return {
    primarySub,
    secondarySub,
    subtitleDelayMs,
    subtitleFontSize,
    sub1Text,
    sub2Text,
    subsStyle,
    loadSubtitleCues,
    onPrimarySub,
    onSecondarySub,
    onSubtitleDelay,
    nudgeSubtitleDelay,
    onSubtitleFontSize,
  }
}
