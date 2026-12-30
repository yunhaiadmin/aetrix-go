/**
 * 网页播放器 · 桌面键盘快捷键映射（线 5，2026-12-30 自 WebPlayerView.vue 拆出）。
 *
 * 只做「按键 → 播放器动作」的纯映射（不含任何播放逻辑）：
 *   - Ctrl/⌘ − / +：字幕延迟 ∓100ms（与字幕面板 stepper 同源）；
 *   - Esc：关最上面的弹层（弹幕/字幕/设置/一起看），有弹层才吞掉事件；
 *   - 播放中：空格/K 播放暂停、M 静音、F 全屏、C 字幕、D 弹幕、
 *     ←/→ ±10s（Shift 切上/下一集）、↑/↓ 音量 ±5%；
 *   - 输入框里的按键归输入框（弹幕/搜索框等），不抢。
 *
 * 视图仍负责 document.addEventListener('keydown', onKeydown) 的挂载/卸载；
 * 动作函数由视图注入（togglePlay / seekBy / toggleFullscreen …），不反向引用视图。
 */
import type { ComputedRef, Ref } from 'vue'

export interface PlayerKeyboardDeps<E = unknown> {
  /** 播放阶段（只有 'playing' 才响应播放快捷键） */
  phase: Ref<string>
  videoEl: Ref<HTMLVideoElement | null>
  /** 软解播放器句柄（软解时 <video> 闲置，但它仍是在播的播放目标） */
  softHandle: Ref<unknown>
  /** 站内弹幕开关（关时 D 键不响应） */
  danmakuSiteOn: Ref<boolean>
  danmakuOpen: Ref<boolean>
  subtitleOpen: Ref<boolean>
  settingsOpen: Ref<boolean>
  togetherOpen: Ref<boolean>
  nextEpisode: ComputedRef<E | undefined>
  prevEpisode: ComputedRef<E | undefined>
  nudgeSubtitleDelay: (deltaMs: number) => void
  togglePlay: () => void
  toggleMute: () => void
  toggleFullscreen: () => unknown
  openSubtitles: () => void
  openDanmaku: () => void
  seekBy: (deltaSeconds: number) => void
  goEpisode: (ep: E | undefined) => void
  nudgeVolume: (delta: number) => void
}

export function usePlayerKeyboard<E = unknown>(deps: PlayerKeyboardDeps<E>) {
  const {
    phase,
    videoEl,
    softHandle,
    danmakuSiteOn,
    danmakuOpen,
    subtitleOpen,
    settingsOpen,
    togetherOpen,
    nextEpisode,
    prevEpisode,
    nudgeSubtitleDelay,
    togglePlay,
    toggleMute,
    toggleFullscreen,
    openSubtitles,
    openDanmaku,
    seekBy,
    goEpisode,
    nudgeVolume,
  } = deps

  /** 关掉最上面的弹层（Esc）：有弹层就关，返回 true */
  function closeTopSheet(): boolean {
    if (danmakuOpen.value) {
      danmakuOpen.value = false
      return true
    }
    if (subtitleOpen.value) {
      subtitleOpen.value = false
      return true
    }
    if (settingsOpen.value) {
      settingsOpen.value = false
      return true
    }
    if (togetherOpen.value) {
      togetherOpen.value = false
      return true
    }
    return false
  }
  function isTypingTarget(target: EventTarget | null): boolean {
    const el = target as HTMLElement | null
    if (!el) return false
    const tag = el.tagName
    return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable === true
  }

  function onKeydown(e: KeyboardEvent): void {
    // 输入框里的按键归输入框（弹幕/搜索框等），不抢
    if (isTypingTarget(e.target)) return
    // 字幕延迟微调：Ctrl − / Ctrl +（含 ⌘；0.1 秒步进，与面板 stepper 同源）
    if ((e.ctrlKey || e.metaKey) && !e.altKey) {
      if (e.key === '-' || e.key === '_') {
        e.preventDefault()
        nudgeSubtitleDelay(-100)
        return
      }
      if (e.key === '+' || e.key === '=') {
        e.preventDefault()
        nudgeSubtitleDelay(100)
        return
      }
    }
    if (e.key === 'Escape' && !e.altKey && !e.ctrlKey && !e.metaKey) {
      if (closeTopSheet()) {
        e.preventDefault()
        return
      }
    }
    if (e.altKey || e.ctrlKey || e.metaKey) return
    if (phase.value !== 'playing') return
    const v = videoEl.value
    if (!v && !softHandle.value) return
    switch (e.key) {
      case ' ':
        e.preventDefault()
        togglePlay()
        break
      case 'k':
      case 'K':
        e.preventDefault()
        togglePlay()
        break
      case 'm':
      case 'M':
        e.preventDefault()
        toggleMute()
        break
      case 'f':
      case 'F':
        e.preventDefault()
        void toggleFullscreen()
        break
      case 'c':
      case 'C':
        e.preventDefault()
        if (subtitleOpen.value) subtitleOpen.value = false
        else openSubtitles()
        break
      case 'd':
      case 'D':
        if (!danmakuSiteOn.value) return
        e.preventDefault()
        if (danmakuOpen.value) danmakuOpen.value = false
        else openDanmaku()
        break
      case 'ArrowRight':
        e.preventDefault()
        if (e.shiftKey) {
          if (nextEpisode.value) goEpisode(nextEpisode.value)
        } else seekBy(10)
        break
      case 'ArrowLeft':
        e.preventDefault()
        if (e.shiftKey) {
          if (prevEpisode.value) goEpisode(prevEpisode.value)
        } else seekBy(-10)
        break
      case 'ArrowUp':
        e.preventDefault()
        nudgeVolume(0.05)
        break
      case 'ArrowDown':
        e.preventDefault()
        nudgeVolume(-0.05)
        break
      default:
        break
    }
  }

  return { onKeydown, closeTopSheet, isTypingTarget }
}
