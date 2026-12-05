<script setup lang="ts">
/**
 * AxLongPressButton —— 长按确认钮（破坏性动作的确认环节专用）
 *
 * 按住蓄力满时长才触发 confirm，防手滑。参数按微交互量测口径：
 * - 蓄力时长默认 1100ms，填充扫过曲线 cubic-bezier(.45,0,.6,1)；
 * - 按压时整钮缩到 .965（.25s 弹簧）；蓄力过 55% 后标签轻颤（±.6px / 110ms）；
 * - 松手未满：填充以回弹曲线退回；按下不足 240ms 就松手只留无障碍提示；
 * - 完成：标签淡出＋对勾描出（dash .4s + .2s 延迟），触摸设备震 10ms；
 *   完成态 1800ms 后自动复位（父级通常已关弹窗，复位无感）。
 * 键盘可用：Space / Enter 按住蓄力、松开取消。高度/内边距由外部 class 控制，
 * 与同排普通钮对齐；填充色取 currentColor 混合，红底白字与红字浅底都成立。
 */
import { onBeforeUnmount, ref } from 'vue'

const props = withDefaults(
  defineProps<{
    /** 蓄力时长（ms） */
    duration?: number
    disabled?: boolean
  }>(),
  { duration: 1100, disabled: false },
)

const emit = defineEmits<{ confirm: [] }>()

type Phase = 'idle' | 'holding' | 'done'
const phase = ref<Phase>('idle')
const fillRef = ref<HTMLElement | null>(null)
const labelRef = ref<HTMLElement | null>(null)
const liveHint = ref('')

let fillAnim: Animation | null = null
let trembleAnim: Animation | null = null
let holdTimer: ReturnType<typeof setTimeout> | undefined
let resetTimer: ReturnType<typeof setTimeout> | undefined
let hintTimer: ReturnType<typeof setTimeout> | undefined
let startedAt = 0

function reduceMotion(): boolean {
  return typeof window !== 'undefined' && window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

function sayHint(text: string) {
  liveHint.value = text
  clearTimeout(hintTimer)
  if (text) {
    hintTimer = setTimeout(() => {
      liveHint.value = ''
    }, 1400)
  }
}

function stopAnims() {
  fillAnim?.cancel()
  trembleAnim?.cancel()
  fillAnim = null
  trembleAnim = null
}

function start() {
  if (props.disabled || phase.value !== 'idle') return
  phase.value = 'holding'
  startedAt = performance.now()
  const fill = fillRef.value
  if (fill) {
    stopAnims()
    if (reduceMotion()) {
      fill.style.transform = 'scaleX(1)'
    } else {
      fillAnim = fill.animate([{ transform: 'scaleX(0)' }, { transform: 'scaleX(1)' }], {
        duration: props.duration,
        easing: 'cubic-bezier(.45,0,.6,1)',
        fill: 'forwards',
      })
      const label = labelRef.value
      if (label) {
        trembleAnim = label.animate(
          [{ transform: 'translateX(0)' }, { transform: 'translateX(-.6px)' }, { transform: 'translateX(.6px)' }, { transform: 'translateX(0)' }],
          { duration: 110, iterations: Infinity, delay: props.duration * 0.55 },
        )
      }
    }
  }
  clearTimeout(holdTimer)
  holdTimer = setTimeout(finish, props.duration)
}

function release() {
  if (phase.value !== 'holding') return
  phase.value = 'idle'
  clearTimeout(holdTimer)
  const fill = fillRef.value
  const elapsed = performance.now() - startedAt
  const progress = Math.min(1, elapsed / props.duration)
  stopAnims()
  if (fill) {
    fill.style.transform = `scaleX(${progress})`
    // 回退：强制重排后挂过渡退回 0（回弹曲线 .45s，与素材弹簧 .48s 时长对齐）
    void fill.offsetWidth
    fill.style.transition = 'transform .45s cubic-bezier(.2,.9,.34,1.16)'
    fill.style.transform = 'scaleX(0)'
    setTimeout(() => {
      if (fillRef.value) fillRef.value.style.transition = ''
    }, 480)
  }
  if (elapsed < 240) sayHint('长按不松手才能确认')
}

function finish() {
  if (phase.value !== 'holding') return
  phase.value = 'done'
  stopAnims()
  if (fillRef.value) fillRef.value.style.transform = 'scaleX(1)'
  if (typeof navigator !== 'undefined' && 'vibrate' in navigator) {
    try {
      navigator.vibrate?.(10)
    } catch { /* 个别 WebView 不给震动就算了 */ }
  }
  emit('confirm')
  clearTimeout(resetTimer)
  resetTimer = setTimeout(() => {
    if (phase.value === 'done') {
      phase.value = 'idle'
      if (fillRef.value) fillRef.value.style.transform = 'scaleX(0)'
    }
  }, 1800)
}

function onPointerDown(event: PointerEvent) {
  if (event.button !== 0 || !event.isPrimary) return
  start()
}
function onPointerUp() {
  release()
}
function onKeyDown(event: KeyboardEvent) {
  if (event.key !== ' ' && event.key !== 'Enter') return
  event.preventDefault()
  if (!event.repeat) start()
}
function onKeyUp(event: KeyboardEvent) {
  if (event.key === ' ' || event.key === 'Enter') release()
}

onBeforeUnmount(() => {
  stopAnims()
  clearTimeout(holdTimer)
  clearTimeout(resetTimer)
  clearTimeout(hintTimer)
})
</script>

<template>
  <button
    type="button"
    class="ax-hold"
    :class="`ax-hold--${phase}`"
    :disabled="disabled"
    aria-describedby=""
    @pointerdown="onPointerDown"
    @pointerup="onPointerUp"
    @pointercancel="release"
    @pointerleave="release"
    @keydown="onKeyDown"
    @keyup="onKeyUp"
    @blur="release"
    @contextmenu.prevent
  >
    <span ref="fillRef" class="ax-hold__fill" aria-hidden="true"></span>
    <span ref="labelRef" class="ax-hold__label"><slot /></span>
    <svg class="ax-hold__check" viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <path pathLength="1" d="M5 12.5l4.5 4.5L19 7.5" />
    </svg>
    <span class="ax-hold__sr" aria-live="polite">{{ liveHint }}</span>
  </button>
</template>

<style scoped>
/* 布局度量走 :where 低特异性：外部 class（各弹窗既有钮样式）可直接覆盖
   高度/内边距/字号，与同排普通钮对齐；状态形态不降级 */
:where(.ax-hold) {
  position: relative;
  display: inline-grid;
  place-items: center;
  min-height: 44px;
  padding: 0 22px;
  border: none;
  border-radius: var(--ax-radius-pill);
  font-family: var(--ax-font-sans);
  font-size: var(--ax-fs-body);
  font-weight: var(--ax-fw-semibold);
  white-space: nowrap;
  overflow: hidden;
  cursor: pointer;
  user-select: none;
  -webkit-user-select: none;
  -webkit-touch-callout: none;
  touch-action: manipulation;
}
.ax-hold {
  transition: scale 0.25s cubic-bezier(0.3, 1.45, 0.5, 1);
}
.ax-hold:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.ax-hold--holding {
  scale: 0.965;
}
.ax-hold__fill {
  position: absolute;
  inset: 0;
  background: color-mix(in srgb, currentColor 18%, transparent);
  transform: scaleX(0);
  transform-origin: left center;
  pointer-events: none;
}
.ax-hold__label {
  position: relative;
  display: inline-flex;
  align-items: center;
  gap: 7px;
  transition:
    opacity 0.2s,
    filter 0.2s;
}
.ax-hold--done .ax-hold__label {
  opacity: 0;
  filter: blur(3px);
}
.ax-hold--done .ax-hold__fill {
  opacity: 0;
}
.ax-hold__check {
  position: absolute;
  opacity: 0;
  pointer-events: none;
}
.ax-hold__check path {
  stroke-dasharray: 1;
  stroke-dashoffset: 1;
  transition: stroke-dashoffset 0.4s cubic-bezier(0.16, 1, 0.3, 1) 0.2s;
}
.ax-hold--done .ax-hold__check {
  opacity: 1;
}
.ax-hold--done .ax-hold__check path {
  stroke-dashoffset: 0;
}
.ax-hold__sr {
  position: absolute;
  width: 1px;
  height: 1px;
  overflow: hidden;
  clip: rect(0 0 0 0);
  white-space: nowrap;
}
@media (prefers-reduced-motion: reduce) {
  .ax-hold {
    transition: none;
  }
  .ax-hold--done .ax-hold__label {
    filter: none;
  }
}
</style>
