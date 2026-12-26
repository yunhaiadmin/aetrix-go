<script setup lang="ts">
/**
 * 跨年活动轻量入口胶囊（/user/events）。
 *
 * 用在概览（PersonalCenterView）与片库首页（StreamHomeView）的内容流里，不塞顶栏，
 * 390px 窄屏也只是一颗自适应宽度的胶囊，不抢任何主 CTA 的位置。
 * 数据与窗口口径同活动中心：只读共享的 promo 态（useEventsPromo），
 * resolvePromo 为 fail-closed——活动未开启 / 窗口外 / 配置异常一律不渲染。
 * 流光描边沿用主按钮的 border-area 口径（配 mask 兜底，老内核少了环也不糊字）。
 */
import { computed, onActivated, onBeforeUnmount, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { ChevronRight, Sparkles } from 'lucide-vue-next'
import { useEventsPromo } from '@/composables/useEventsPromo'
import { resolvePromo, countdownParts } from '@/utils/eventsPromo'

const { promo, load } = useEventsPromo()
const nowMs = ref(Date.now())
let timer: ReturnType<typeof setInterval> | undefined

const state = computed(() => resolvePromo(promo.value, nowMs.value))
const visible = computed(
  () =>
    state.value.active &&
    (state.value.annualDays > 0 || state.value.returnDays > 0 || state.value.inviteDays > 0),
)

/** 「剩 N 天」：不足一天按 1 天计；无上界（end 为空）不显示剩余天数 */
const daysLeft = computed(() => {
  if (!state.value.active || state.value.endMs == null) return null
  const c = countdownParts(state.value.endMs, nowMs.value)
  if (!c) return null
  return Math.max(1, Math.ceil(c.totalSec / 86400))
})

const gainText = computed(() => {
  if (state.value.annualDays > 0) return `年卡 +${state.value.annualDays} 天`
  if (state.value.returnDays > 0) return `续费 +${state.value.returnDays} 天`
  if (state.value.inviteDays > 0) return `邀好友 +${state.value.inviteDays} 天`
  return '限时进行中'
})

const ariaLabel = computed(() => {
  const parts = ['跨年年卡季活动中心']
  if (state.value.annualDays > 0) parts.push(`年卡加赠 ${state.value.annualDays} 天`)
  if (state.value.returnDays > 0) parts.push(`回归续费加赠 ${state.value.returnDays} 天`)
  if (state.value.inviteDays > 0) parts.push(`邀请好友双方各得 ${state.value.inviteDays} 天`)
  if (daysLeft.value != null) parts.push(`剩 ${daysLeft.value} 天`)
  return parts.join('，')
})

onMounted(() => {
  void load()
  timer = setInterval(() => {
    nowMs.value = Date.now()
  }, 30_000)
})
onActivated(() => {
  nowMs.value = Date.now()
  void load()
})
onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
})
</script>

<template>
  <RouterLink v-if="visible" class="ev-entry" to="/user/events" :aria-label="ariaLabel">
    <span class="ev-entry__spark" aria-hidden="true"><Sparkles :size="14" /></span>
    <span class="ev-entry__name">跨年年卡季</span>
    <span class="ev-entry__dot" aria-hidden="true"></span>
    <span class="ev-entry__gain">{{ gainText }}</span>
    <span v-if="daysLeft != null" class="ev-entry__left">剩 {{ daysLeft }} 天</span>
    <ChevronRight :size="15" class="ev-entry__chev" aria-hidden="true" />
  </RouterLink>
</template>

<style scoped>
/* 默认深色（账户区手机默认深底 / 片库深底）；html[data-theme='light'] 时换浅。 */
.ev-entry {
  position: relative;
  z-index: 0;
  isolation: isolate;
  display: inline-flex;
  align-items: center;
  gap: 7px;
  max-width: 100%;
  min-height: 38px;
  padding: 0 13px 0 11px;
  border: 0;
  border-radius: 999px;
  background: transparent;
  color: #fff;
  font-family: var(--ax-font-sans);
  font-size: 13px;
  font-weight: var(--ax-fw-semibold);
  letter-spacing: 0.01em;
  line-height: 1;
  text-decoration: none;
  white-space: nowrap;
  box-sizing: border-box;
  box-shadow: var(--ax-shadow-soft), 0 6px 16px -10px rgba(0, 0, 0, 0.55), 0 0 18px -8px rgba(245, 193, 101, 0.35);
  backdrop-filter: blur(14px) saturate(140%);
  -webkit-backdrop-filter: blur(14px) saturate(140%);
  -webkit-tap-highlight-color: transparent;
  transition: transform var(--ax-press-dur) var(--ax-ease-spring), box-shadow var(--ax-dur-base) var(--ax-ease-standard);
}
.ev-entry:active {
  transform: scale(var(--ax-press-scale));
}
.ev-entry:focus-visible {
  outline: 2px solid #ffffff;
  outline-offset: 3px;
}
/* 环：border-area 主路径（见下方 @supports），老内核退回 mask 环切兜底 */
.ev-entry::before {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  border: 1px solid transparent;
  background-image: var(--ax-rainbow-border-flow), var(--ax-rainbow);
  background-size: 200% 100%, 100% 100%;
  background-origin: border-box;
  background-repeat: no-repeat;
  -webkit-mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  -webkit-mask-clip: content-box, border-box;
  -webkit-mask-composite: xor;
  mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  mask-clip: content-box, border-box;
  mask-composite: exclude;
  z-index: -1;
  pointer-events: none;
  animation: ev-entry-flow 7s linear infinite;
}
@supports (background-clip: border-area) {
  .ev-entry::before {
    background-clip: border-area, border-area;
    -webkit-mask-image: none;
    mask-image: none;
  }
}
/* 玻璃盘 + 微弱流光呼吸（不闪不跳，只在两档亮度间缓慢往返） */
.ev-entry::after {
  content: '';
  position: absolute;
  inset: 1px;
  border-radius: inherit;
  background:
    linear-gradient(180deg, rgba(255, 255, 255, 0.1) 0%, rgba(255, 255, 255, 0) 46%),
    radial-gradient(90% 140% at 12% 0%, rgba(245, 193, 101, 0.22) 0%, rgba(245, 193, 101, 0) 55%),
    linear-gradient(rgba(22, 20, 26, 0.72), rgba(14, 13, 18, 0.8));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.16);
  z-index: -2;
  pointer-events: none;
  animation: ev-entry-breathe 4.2s ease-in-out infinite alternate;
}
@keyframes ev-entry-flow {
  from { background-position: 0% 0, 0 0; }
  to { background-position: 100% 0, 0 0; }
}
@keyframes ev-entry-flow-light {
  from { background-position: 0 0, 0% 0, 0 0; }
  to { background-position: 0 0, 100% 0, 0 0; }
}
@keyframes ev-entry-breathe {
  from { opacity: 0.78; }
  to { opacity: 1; }
}
.ev-entry__spark {
  display: inline-flex;
  flex: none;
  color: #f2c06a;
  filter: drop-shadow(0 0 6px rgba(242, 192, 106, 0.45));
}
.ev-entry__name {
  color: #fff;
}
.ev-entry__dot {
  width: 3px;
  height: 3px;
  flex: none;
  border-radius: 50%;
  background: rgba(255, 255, 255, 0.36);
}
.ev-entry__gain {
  color: #f6d79b;
  font-weight: var(--ax-fw-bold);
}
.ev-entry__left {
  flex: none;
  padding: 4px 7px;
  border-radius: 999px;
  border: 1px solid rgba(246, 215, 155, 0.24);
  background: rgba(245, 193, 101, 0.12);
  color: #ffe7bd;
  font-size: 11px;
  font-weight: var(--ax-fw-medium);
  font-variant-numeric: tabular-nums;
}
.ev-entry__chev {
  flex: none;
  color: rgba(255, 255, 255, 0.5);
}

/* 浅色：白玻璃盘 + 深字，环走 border-box 双层底（同浅色主钮口径） */
html[data-theme='light'] .ev-entry {
  color: #1b1712;
  box-shadow: var(--ax-shadow-card-l), 0 0 16px -8px rgba(245, 193, 101, 0.4);
}
html[data-theme='light'] .ev-entry:focus-visible {
  outline-color: #17140f;
}
html[data-theme='light'] .ev-entry::before {
  display: none;
}
html[data-theme='light'] .ev-entry::after {
  inset: 0;
  background:
    linear-gradient(rgba(255, 253, 248, 0.88), rgba(255, 253, 248, 0.88)) padding-box,
    var(--ax-rainbow-border-flow) border-box,
    var(--ax-rainbow) border-box;
  background-size: 100% 100%, 200% 100%, 100% 100%;
  border: 1.5px solid transparent;
  animation: ev-entry-flow-light 7s linear infinite;
  opacity: 1;
}
html[data-theme='light'] .ev-entry__spark {
  color: #b45309;
}
html[data-theme='light'] .ev-entry__name {
  color: #1b1712;
}
html[data-theme='light'] .ev-entry__dot {
  background: rgba(27, 23, 18, 0.24);
}
html[data-theme='light'] .ev-entry__gain {
  color: #a8550c;
}
html[data-theme='light'] .ev-entry__left {
  border-color: rgba(180, 83, 9, 0.22);
  background: rgba(245, 193, 101, 0.2);
  color: #8a4d0c;
}
html[data-theme='light'] .ev-entry__chev {
  color: rgba(27, 23, 18, 0.45);
}

@media (prefers-reduced-motion: reduce) {
  .ev-entry::before,
  .ev-entry::after {
    animation: none;
  }
}
</style>
