<script setup lang="ts">
/**
 * AxThemeIcon —— 外观切换钮的太阳 / 月亮平滑形变图标（2026-12-28 微动效线 A）
 *
 * 全站深浅切换钮共用的同一枚 SVG 图标：浅色＝太阳（实心圆盘＋八道圆头光线），
 * 深色＝弯月（圆盘经 <mask> 里的遮罩圆滑出月牙，右上点缀一颗小星）。
 * 切换时全部由 CSS transition 驱动：
 *   · 光线：旋转 −55° 并向圆心收缩（scale .42）淡出；
 *   · 圆盘：半径 4.4 → 6.1 弹性放大（cubic-bezier 过冲回弹）；
 *   · 遮罩圆：从画外 (+10, −10) 滑入 (+3.6, −2.9)，把圆盘弧形切出弯月；
 *   · 小星：延迟 160ms 弹出，落在弯月右上。
 * 只动 transform / opacity / r，无 JS 动画循环、无定时器、无内存泄漏；
 * 系统开启「减少动态效果」时全部 transition 关闭（瞬时换形）。
 * 图标语义统一为「当前生效主题」：浅色=太阳、深色=月亮。
 * system=true（跟随系统档）在右下加一枚小圆点作自动档标记。
 */
import { computed } from 'vue'

const props = withDefaults(
  defineProps<{
    /** 当前生效主题是否为深色（true=月亮，false=太阳） */
    dark?: boolean
    /** 渲染边长（px），与相邻 lucide 图标同口径 */
    size?: number
    /** 外观档位为「跟随系统」时点亮自动标记点 */
    system?: boolean
  }>(),
  { dark: false, size: 18, system: false },
)

/** 每实例独立 mask id：同页可能同时挂着多枚切钮（胶囊顶栏 + 详情胶囊） */
let seq = 0
const maskId = `ax-theme-cut-${++seq}-${Math.random().toString(36).slice(2, 7)}`

/** 八道光线角度：与 lucide Sun 同分布（45° 一档，从正上起） */
const RAY_ANGLES = [0, 45, 90, 135, 180, 225, 270, 315]

const rootClass = computed(() => ({
  'is-dark': props.dark,
  'is-system': props.system,
}))
</script>

<template>
  <svg
    class="ax-theme-icon"
    :class="rootClass"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    stroke-width="1.9"
    stroke-linecap="round"
    stroke-linejoin="round"
    aria-hidden="true"
    focusable="false"
  >
    <defs>
      <mask :id="maskId" maskUnits="userSpaceOnUse" x="0" y="0" width="24" height="24">
        <rect x="0" y="0" width="24" height="24" fill="#fff" />
        <!-- 遮罩圆：浅色时躲在画外（圆盘完整），深色时滑入圆盘右上切出弯月 -->
        <circle class="ati__cut" cx="12" cy="12" r="5.6" fill="#000" />
      </mask>
    </defs>

    <!-- 光线：绕圆心旋转并收缩淡出 -->
    <g class="ati__rays">
      <line
        v-for="deg in RAY_ANGLES"
        :key="deg"
        x1="12"
        y1="2"
        x2="12"
        y2="4.8"
        :transform="`rotate(${deg} 12 12)`"
      />
    </g>

    <!-- 圆盘：太阳圆盘 ↔ 被遮罩圆切出的弯月 -->
    <circle
      class="ati__disc"
      cx="12"
      cy="12"
      r="4.4"
      fill="currentColor"
      stroke="none"
      :mask="`url(#${maskId})`"
    />

    <!-- 弯月右上角的小星（深色态延迟弹出） -->
    <path
      class="ati__spark"
      d="M18.9 2.9c.25 1.4.8 1.95 2.2 2.2-1.4.25-1.95.8-2.2 2.2-.25-1.4-.8-1.95-2.2-2.2 1.4-.25 1.95-.8 2.2-2.2Z"
      fill="currentColor"
      stroke="none"
    />

    <!-- 跟随系统档的自动标记点 -->
    <circle
      v-if="system"
      class="ati__sys"
      cx="19.6"
      cy="19.4"
      r="1.7"
      fill="currentColor"
      stroke="none"
    />
  </svg>
</template>

<style scoped>
.ax-theme-icon {
  display: block;
  flex: none;
  overflow: visible;
  /* 图标本身不做 transition：只让内部各部件按节奏拨动 */
}

/* SVG 部件的变换原点统一落在 viewBox 几何中心 / 小星中心 */
.ati__rays,
.ati__cut,
.ati__disc {
  transform-box: view-box;
  transform-origin: 12px 12px;
}
.ati__spark {
  transform-box: view-box;
  transform-origin: 18.9px 5.1px;
}

/* —— 浅色（太阳）落定态 —— */
.ati__rays {
  opacity: 1;
  transform: rotate(0deg) scale(1);
  /* 由月亮变回太阳：光线先把半径撑出来再转回（带一点回弹） */
  transition:
    transform 440ms cubic-bezier(0.34, 1.56, 0.64, 1) 60ms,
    opacity 220ms ease 120ms;
}
.ati__disc {
  r: 4.4px;
  transition: r 340ms cubic-bezier(0.34, 1.56, 0.64, 1) 20ms;
}
.ati__cut {
  transform: translate(10px, -10px);
  transition: transform 420ms cubic-bezier(0.34, 1.56, 0.64, 1);
}
.ati__spark {
  opacity: 0;
  transform: scale(0) rotate(-100deg);
  transition:
    opacity 120ms ease,
    transform 240ms cubic-bezier(0.4, 0, 0.2, 1);
}

/* —— 深色（弯月）落定态 —— */
.is-dark .ati__rays {
  opacity: 0;
  transform: rotate(-55deg) scale(0.42);
  /* 太阳变月亮：光线先旋转收缩淡出，圆盘再被遮罩弧切成弯月 */
  transition:
    transform 360ms cubic-bezier(0.55, 0, 0.25, 1),
    opacity 180ms ease 70ms;
}
.is-dark .ati__disc {
  r: 6.1px;
}
.is-dark .ati__cut {
  transform: translate(3.6px, -2.9px);
}
.is-dark .ati__spark {
  opacity: 0.92;
  transform: scale(1) rotate(0deg);
  transition:
    opacity 200ms ease 180ms,
    transform 380ms cubic-bezier(0.34, 1.56, 0.64, 1) 160ms;
}

/* 减少动态效果：不做形变过渡，直接落到目标形态 */
@media (prefers-reduced-motion: reduce) {
  .ati__rays,
  .ati__cut,
  .ati__disc,
  .ati__spark,
  .is-dark .ati__rays,
  .is-dark .ati__spark {
    transition: none;
  }
}
</style>
