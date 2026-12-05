<script setup lang="ts">
/**
 * AxPullRefresh —— 下拉刷新（仅触摸，仅文档滚动页）
 *
 * 手感参数按微交互量测口径（源示例为小卡片，本组件按整页场景裁剪两处：
 * 内容缩放 .96 去掉——整页缩放冲击过大；回弹弹簧以 .45s 同族曲线近似
 * 其 .48s 阻尼弹簧）：
 * - 阻力：46px 内 1:1 跟手，超出部分橡皮筋（x.35 后按 22px 渐近收敛）；
 * - 指示器：拉动 56px 画满圆弧、30px 淡满，旋转随进度 x270 度；
 * - 触发：松手时位移 >45px，或 >28px 且下甩速度 >420px/s；
 * - 保持位 44px，指示器 .7s 匀速转圈；触发瞬间震 10ms；
 * - 刷新快于 450ms 时保持到 450ms 再收（防一闪而过，整页裁剪项）。
 * 刷新走 props.onRefresh（页面既有数据重拉路径），本组件不碰接口。
 * 接管条件：页面已滚到顶（scrollY<=0）且纵向位移占优；横滑轨道不受扰。
 */
import { onActivated, onBeforeUnmount, onDeactivated, onMounted, ref } from 'vue'

const props = defineProps<{
  onRefresh: () => Promise<void>
  disabled?: boolean
}>()

type PtrState = 'idle' | 'pulling' | 'refreshing'
const state = ref<PtrState>('idle')
const bodyRef = ref<HTMLElement | null>(null)
const spinRef = ref<HTMLElement | null>(null)

const HOLD_Y = 44
let startX = 0
let startY = 0
let engaged = false
let abandoned = false
let curY = 0
let samples: { t: number; y: number }[] = []
let savedOverscroll: string | null = null

function clamp(v: number, min: number, max: number) {
  return Math.min(max, Math.max(min, v))
}

/** 橡皮筋：46 内线性，超出 x.35 后按 22 渐近（量测原式） */
function rubberBand(distance: number): number {
  if (distance <= 0) return distance * 0.35
  const edge = Math.min(distance, 46)
  const excess = (distance - edge) * 0.35
  return edge + excess / (1 + Math.abs(excess) / 22)
}

function reduceMotion(): boolean {
  return typeof window !== 'undefined' && window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

function paint(y: number, animate: boolean) {
  curY = y
  const body = bodyRef.value
  if (body) {
    body.style.transition = animate && !reduceMotion() ? 'transform .45s cubic-bezier(.2,.9,.34,1.16)' : ''
    body.style.transform = y ? `translateY(${y}px)` : ''
  }
  const spin = spinRef.value
  if (spin) {
    const p = clamp(y / 56, 0, 1)
    spin.style.opacity = state.value === 'refreshing' ? '1' : String(clamp(y / 30, 0, 1))
    spin.style.transform = `translateX(-50%) rotate(${p * 270}deg)`
    const circle = spin.querySelector('circle')
    if (circle) circle.style.strokeDashoffset = String(50 - p * 38)
  }
}

function onTouchStart(event: TouchEvent) {
  if (props.disabled || state.value === 'refreshing') return
  if (event.touches.length !== 1) return
  if (window.scrollY > 0) return
  const t = event.touches[0]
  startX = t.clientX
  startY = t.clientY
  engaged = false
  abandoned = false
  samples = [{ t: event.timeStamp, y: t.clientY }]
}

function onTouchMove(event: TouchEvent) {
  if (props.disabled || state.value === 'refreshing' || abandoned) return
  if (event.touches.length !== 1) return
  const t = event.touches[0]
  const dx = t.clientX - startX
  const dy = t.clientY - startY
  if (!engaged) {
    if (window.scrollY > 0) {
      abandoned = true
      return
    }
    if (dy > 6 && dy > Math.abs(dx)) {
      engaged = true
      state.value = 'pulling'
    } else if (Math.abs(dx) > 6 && Math.abs(dx) >= dy) {
      abandoned = true
      return
    } else {
      return
    }
  }
  event.preventDefault()
  samples.push({ t: event.timeStamp, y: t.clientY })
  while (samples.length > 2 && event.timeStamp - samples[1].t >= 120) samples.shift()
  paint(rubberBand(dy), false)
}

function velocityY(event: TouchEvent): number {
  const last = { t: event.timeStamp, y: event.changedTouches[0]?.clientY ?? startY }
  const first = samples[0] ?? last
  const seconds = Math.max(0.008, (last.t - first.t) / 1000)
  return (last.y - first.y) / seconds
}

async function onTouchEnd(event: TouchEvent) {
  if (!engaged) return
  engaged = false
  const vy = velocityY(event)
  const y = curY
  if (y > 45 || (y > 28 && vy > 420)) {
    state.value = 'refreshing'
    paint(HOLD_Y, true)
    if (typeof navigator !== 'undefined' && 'vibrate' in navigator) {
      try {
        navigator.vibrate?.(10)
      } catch { /* 不给震动就算了 */ }
    }
    const began = performance.now()
    try {
      await props.onRefresh()
    } catch { /* 刷新失败由页面自己的错误态处理，这里只收手势 */ }
    const wait = Math.max(0, 450 - (performance.now() - began))
    if (wait) await new Promise((r) => setTimeout(r, wait))
    state.value = 'idle'
    paint(0, true)
  } else {
    state.value = 'idle'
    paint(0, true)
  }
}

function onTouchCancel() {
  if (!engaged) return
  engaged = false
  state.value = 'idle'
  paint(0, true)
}

function applyOverscroll() {
  const el = document.documentElement
  if (savedOverscroll === null) savedOverscroll = el.style.overscrollBehaviorY
  el.style.overscrollBehaviorY = 'none'
}
function restoreOverscroll() {
  if (savedOverscroll !== null) {
    document.documentElement.style.overscrollBehaviorY = savedOverscroll
    savedOverscroll = null
  }
}

onMounted(applyOverscroll)
onActivated(applyOverscroll)
onDeactivated(restoreOverscroll)
onBeforeUnmount(restoreOverscroll)
</script>

<template>
  <div
    class="ax-pull"
    @touchstart.passive="onTouchStart"
    @touchmove="onTouchMove"
    @touchend="onTouchEnd"
    @touchcancel="onTouchCancel"
  >
    <div ref="spinRef" class="ax-pull__spin" :class="{ 'ax-pull__spin--loading': state === 'refreshing' }" aria-hidden="true">
      <svg viewBox="0 0 24 24" width="22" height="22">
        <circle cx="12" cy="12" r="8" />
      </svg>
    </div>
    <div ref="bodyRef" class="ax-pull__body">
      <slot />
    </div>
  </div>
</template>

<style scoped>
.ax-pull {
  position: relative;
}
.ax-pull__spin {
  position: absolute;
  top: 10px;
  left: 50%;
  z-index: 5;
  width: 22px;
  height: 22px;
  opacity: 0;
  transform: translateX(-50%);
  pointer-events: none;
  color: var(--ax-s-text, #111);
}
.ax-pull__spin svg {
  display: block;
}
.ax-pull__spin circle {
  fill: none;
  stroke: currentColor;
  stroke-width: 2.4;
  stroke-linecap: round;
  stroke-dasharray: 50;
  stroke-dashoffset: 50;
}
.ax-pull__spin--loading svg {
  animation: ax-pull-rotate 0.7s linear infinite;
}
@keyframes ax-pull-rotate {
  to {
    transform: rotate(1turn);
  }
}
.ax-pull__body {
  will-change: transform;
}
@media (prefers-reduced-motion: reduce) {
  .ax-pull__spin--loading svg {
    animation-duration: 1.4s;
  }
}
</style>
