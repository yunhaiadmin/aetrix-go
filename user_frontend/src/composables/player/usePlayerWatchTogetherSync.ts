/**
 * 网页播放器 · 一起看（同步引擎接线）（线 5，2026-12-30 自 WebPlayerView.vue 拆出）。
 *
 * 连接/房间状态机在 composables/useWatchTogether.ts；这里只做播放器侧的同步策略：
 *  - 房主每 10 秒把当前进度/播放态/倍速对齐给全房（anchor），成员据此纠偏；
 *  - 成员纠偏判定（G-194~G-198）：差 ≤ 开始纠偏不动 → 倍速微调 → 超直接对齐硬跳；
 *  - 「应用设置」即时生效（G-199）、成员周期自查定时器（G-198）；
 *  - 本地控制动作广播（play / pause / seek，刚应用完远端事件的抑制窗内不回声）；
 *  - 入住对齐（onJoined → 晚入者按锚点外推对齐，盖过本地续播点，给视图 pendingStartSeconds()）；
 *  - 房主独控口径：在房且非房主时播放/暂停/拖动不可操作（wtGuestLocked）。
 *
 * 行为与拆分前逐字等价：状态、阈值、计时器、提示文案全部从 WebPlayerView.vue 原样搬来，
 * 视图只注入播放器上下文（videoEl / phase / rate / showToast / requestStart 等），
 * 不反向引用视图，无循环依赖。
 */
import { computed, ref, type ComputedRef, type Ref } from 'vue'
import { useWatchTogether, type WtSnapshot, type WtState } from '@/composables/useWatchTogether'
import {
  decideWtDrift,
  loadWtSyncParams,
  saveWtSyncParams,
  wtTargetPosition,
  type WtSyncParams,
} from '@/utils/wtSyncParams'

export interface PlayerWatchTogetherDeps {
  /** 当前条目 id（邀请链接拼址用） */
  itemId: ComputedRef<string>
  /** 房间码（route.query.wt 去空白大写） */
  joinCode: ComputedRef<string>
  /** 当前登录用户 id（房主变更提示判定） */
  selfUserId: ComputedRef<number>
  videoEl: Ref<HTMLVideoElement | null>
  /** 播放阶段（'loading' | 'idle' | 'preparing' | 'playing' | 'unsupported' | 'error'） */
  phase: Ref<string>
  isPaused: Ref<boolean>
  currentTime: Ref<number>
  /** 用户倍速（离房时归还给用户自己的播放偏好） */
  rate: Ref<number>
  /** 一起看弹层显隐（入房/离房/解散时收起） */
  togetherOpen: Ref<boolean>
  showToast: (text: string) => void
  formatClock: (sec: number) => string
  /** 入房时若还没起播：回调让视图 start(false) */
  requestStart: () => void
}

export function usePlayerWatchTogetherSync(deps: PlayerWatchTogetherDeps) {
  const {
    itemId,
    joinCode,
    selfUserId,
    videoEl,
    phase,
    isPaused,
    currentTime,
    rate,
    togetherOpen,
    showToast,
    formatClock,
    requestStart,
  } = deps

  let wtSuppressUntil = 0
  let wtPendingAlign: { position: number; playing: boolean; at: number } | null = null
  let wtStateTimer: number | undefined
  // 同步参数（G-192~G-199）：本机播放行为，本地持久化、不广播
  const wtSyncParams = ref<WtSyncParams>(loadWtSyncParams())
  let wtLastAnchor: WtState | null = null
  let wtCorrecting = false
  let wtRateHeld = false
  let wtAlignTimer: number | undefined

  const wt = useWatchTogether({
    onCreated: () => {
      showToast('一起看已创建，把链接发给朋友')
    },
    onJoined: (snap: WtSnapshot) => {
      wtLastAnchor = snap.state
      wtPendingAlign = {
        position: snap.state.position,
        playing: snap.state.playing,
        at: Date.now(),
      }
      togetherOpen.value = false
      showToast('已加入一起看，正在对齐进度')
      if (phase.value === 'idle') requestStart()
      else if (phase.value === 'playing') wtConsumeAlign()
    },
    onEvent: (e) => {
      if (phase.value !== 'playing' && phase.value !== 'preparing') return
      const v = videoEl.value
      if (!v) return
      wtSuppressUntil = Date.now() + 900
      const who = e.from_username || '同伴'
      if (e.event === 'seek') {
        wtSafeSeek(e.position)
        showToast(`${who} 跳到了 ${formatClock(e.position)}`)
      } else if (e.event === 'play') {
        // 硬对齐阈值走同步参数「直接对齐」（G-196，取代旧写死 2.5 秒）
        if (
          Math.abs((v.currentTime || 0) - e.position) >
          wtSyncParams.value.directMs / 1000
        ) {
          wtSafeSeek(e.position)
        }
        void v.play().catch(() => {})
        showToast(`${who} 继续播放`)
      } else if (e.event === 'pause') {
        v.pause()
        showToast(`${who} 暂停了`)
      }
    },
    onSync: (s) => {
      if (phase.value !== 'playing') return
      const v = videoEl.value
      if (!v) return
      // 锚点只存最新一份：纠偏判定在 wtEvaluateDrift 里按同步参数
      // 分段处理（G-194~G-197），自查定时器（G-198）共用同一判定
      wtLastAnchor = s
      if (s.playing && v.paused) {
        wtSuppressUntil = Date.now() + 900
        void v.play().catch(() => {})
      } else if (!s.playing && !v.paused) {
        wtSuppressUntil = Date.now() + 900
        v.pause()
      }
      wtEvaluateDrift()
    },
    onMemberJoined: (m) => {
      showToast(`${m.username || '朋友'} 加入了一起看`)
    },
    onMemberLeft: () => {
      showToast('有成员退出了一起看')
    },
    onHostChanged: (hostId) => {
      if (hostId === selfUserId.value) showToast('房主转给了你')
    },
    onEnded: (reason) => {
      wtPendingAlign = null
      wtResetSyncEngine()
      showToast(reason === 'disconnected' ? '一起看连接断了' : '一起看已结束')
    },
    onError: (message) => {
      showToast(message)
    },
  })
  const {
    inRoom: wtInRoom,
    isHost: wtIsHost,
    code: wtCode,
    members: wtMembers,
    busy: wtBusy,
    lastError: wtError,
  } = wt

  const wtInviteLink = computed(() =>
    wtCode.value
      ? `${window.location.origin}/play/${itemId.value}?wt=${wtCode.value}`
      : '',
  )

  /** 房主独控（G-189）：在房且非房主时，播放/暂停/拖动不可操作，
   *  本地播放由同步引擎跟随房主；音量/退出等个人操作不受影响 */
  const wtGuestLocked = computed(() => wtInRoom.value && !wtIsHost.value)

  function wtSafeSeek(pos: number): void {
    const v = videoEl.value
    if (!v || !Number.isFinite(pos)) return
    try {
      v.currentTime = Math.max(0, pos)
    } catch {
      /* 不支持定位的流忽略 */
    }
  }

  /** 同步引擎代管倍速：与用户手动倍速（onRate）分开记账，离房时归还 */
  function wtSetRate(r: number): void {
    const v = videoEl.value
    if (!v || !Number.isFinite(r) || r <= 0) return
    wtRateHeld = true
    if (Math.abs((v.playbackRate || 1) - r) > 0.001) {
      try {
        v.playbackRate = r
      } catch {
        /* 个别流不支持调速，忽略 */
      }
    }
  }

  /**
   * 成员侧一次纠偏判定（G-194~G-198）：锚点到达与周期自查共用。
   * 差 ≤开始纠偏不动；开始纠偏~直接对齐走倍速微调，收敛到结束纠偏
   * 以内恢复锚点倍速（迟滞对）；超直接对齐直接 seek 硬对齐。
   */
  function wtEvaluateDrift(): void {
    const anchor = wtLastAnchor
    const v = videoEl.value
    if (!anchor || !v || phase.value !== 'playing') return
    if (wtIsHost.value) return
    if (!anchor.playing) {
      // 房主暂停：本地跟停由 onSync 处理，这里只收掉纠偏倍速
      if (wtCorrecting) {
        wtCorrecting = false
        wtSetRate(anchor.rate || 1)
      }
      return
    }
    if (v.paused) return
    const target = wtTargetPosition(anchor, Date.now())
    const diffMs = (target - (v.currentTime || 0)) * 1000
    const d = decideWtDrift({
      diffMs,
      correcting: wtCorrecting,
      params: wtSyncParams.value,
      baseRate: anchor.rate || 1,
    })
    wtCorrecting = d.correcting
    if (d.action === 'seek') {
      wtSuppressUntil = Date.now() + 900
      wtSetRate(d.rate)
      wtSafeSeek(target)
    } else if (d.action === 'rate' || d.action === 'restore') {
      wtSetRate(d.rate)
    }
  }

  /** 离房/结束：停纠偏，倍速还给用户自己的播放偏好 */
  function wtResetSyncEngine(): void {
    if (wtRateHeld) wtSetRate(rate.value)
    wtRateHeld = false
    wtCorrecting = false
    wtLastAnchor = null
  }

  /** 成员周期自查定时器（G-198）：间隔随同步参数，应用设置后即时重建 */
  function wtRestartAlignTimer(): void {
    window.clearInterval(wtAlignTimer)
    wtAlignTimer = window.setInterval(() => {
      if (wtInRoom.value && !wtIsHost.value) wtEvaluateDrift()
    }, wtSyncParams.value.intervalMs)
  }

  /** 「应用设置」（G-199）：保存本地持久化并即时生效 */
  function onApplyWtSyncParams(p: WtSyncParams): void {
    wtSyncParams.value = saveWtSyncParams(p)
    wtRestartAlignTimer()
    wtEvaluateDrift()
  }

  function wtConsumeAlign(): void {
    const pending = wtPendingAlign
    if (!pending) return
    wtPendingAlign = null
    const v = videoEl.value
    if (!v) return
    const elapsed = pending.playing ? (Date.now() - pending.at) / 1000 : 0
    wtSuppressUntil = Date.now() + 900
    wtSafeSeek(pending.position + elapsed)
    if (!pending.playing) v.pause()
  }

  /** 本地控制动作往房间广播；刚应用完远端事件的抑制窗内不回声 */
  function wtBroadcast(kind: 'play' | 'pause' | 'seek'): void {
    if (!wtInRoom.value) return
    if (Date.now() < wtSuppressUntil) return
    const v = videoEl.value
    wt.sendEvent(
      kind,
      v?.currentTime || currentTime.value,
      kind === 'seek' ? !isPaused.value : undefined,
    )
  }

  function onWtLeave(): void {
    wt.leave()
    wtResetSyncEngine()
    togetherOpen.value = false
  }

  function onWtDissolve(): void {
    wt.dissolve()
    wtResetSyncEngine()
    togetherOpen.value = false
    showToast('一起看已结束')
  }

  /** 入房对齐起点（按快照时间戳外推）；不在对齐态回 null（视图回落本地续播点） */
  function pendingStartSeconds(): number | null {
    const p = wtPendingAlign
    if (!p) return null
    return p.position + (p.playing ? (Date.now() - p.at) / 1000 : 0)
  }

  /** 切集：在房就先退房（提示一次），后续由视图按新条目重建 */
  function leaveForItemSwitch(): void {
    if (wtInRoom.value) {
      wt.leave()
      showToast('已切换条目，退出了一起看')
    }
  }

  /** 房主锚点：每 10 秒把当前进度/播放态对齐给全房，成员据此纠偏 */
  function startHostAnchor(): void {
    wtStateTimer = window.setInterval(() => {
      const v = videoEl.value
      if (wtInRoom.value && wtIsHost.value && phase.value === 'playing' && v) {
        wt.sendState(v.currentTime || 0, !v.paused, v.playbackRate || 1)
      }
    }, 10000)
  }

  /** 挂载：起房主锚点定时器 + 成员自查定时器 */
  function startSyncTimers(): void {
    startHostAnchor()
    // 成员自查：按同步参数「自动对齐间隔」拿最新锚点外推自查（G-198）
    wtRestartAlignTimer()
  }

  /** 卸载：停两块定时器并断开连接 */
  function dispose(): void {
    window.clearInterval(wtStateTimer)
    window.clearInterval(wtAlignTimer)
    wt.dispose()
  }

  return {
    wt,
    wtInRoom,
    wtIsHost,
    wtCode,
    wtMembers,
    wtBusy,
    wtError,
    wtInviteLink,
    wtGuestLocked,
    wtJoinCode: joinCode,
    wtSyncParams,
    wtBroadcast,
    wtConsumeAlign,
    onApplyWtSyncParams,
    onWtLeave,
    onWtDissolve,
    pendingStartSeconds,
    leaveForItemSwitch,
    startSyncTimers,
    dispose,
  }
}
