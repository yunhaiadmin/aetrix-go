<script setup lang="ts">
/**
 * AxRingLoader —— 环形星点加载动画（微动效线 C，2026-12-28）
 *
 * 替代死板的单圈转圈（border-top 变色 + 线性 spin）：一枚「渐隐弧线」
 * （comet，头亮尾隐的渐变描边）顺滑旋转 + 外圈呼吸光环 + 三颗沿轨道缓慢
 * 漂移闪烁的星点。用于网页播放器的准备/定位/缓冲加载态，以及片库通用
 * 加载处（服务器页、加载更多钮）。
 *
 * 约束：
 *  - 纯 SVG + CSS 关键帧（只动 transform / opacity，合成层）；无 JS 定时、
 *    无 RAF 循环；卸载即停。
 *  - 颜色全走 currentColor：深色播放器里是白、浅色片库页里随正文灰，
 *    深浅背景同一份实现都成立。
 *  - 尺寸由 size（px）给；label 为空时 aria-hidden（外层自带 role=status
 *    文案时由外层播报，避免读屏重复）。
 *  - prefers-reduced-motion：动画停住，保留静态渐隐弧线＋星点的静态外观。
 */
import { useId } from 'vue'

const props = withDefaults(
  defineProps<{
    /** 外框边长（px） */
    size?: number
    /** 读屏文案：给了才自带 role=status，否则 aria-hidden */
    label?: string
  }>(),
  { size: 24, label: '' },
)

/* 渐变 id 每实例唯一（同页可能同时挂多枚） */
const gradId = `ax-ring-grad-${useId()}`
</script>

<template>
  <span
    class="ax-ring"
    :style="{ width: `${props.size}px`, height: `${props.size}px` }"
    :role="props.label ? 'status' : undefined"
    :aria-label="props.label || undefined"
    :aria-hidden="props.label ? undefined : 'true'"
  >
    <svg class="ax-ring__svg" viewBox="0 0 44 44" fill="none" aria-hidden="true">
      <defs>
        <!-- 沿弧线方向（起笔 3 点钟 → 弧尾约 122°）头亮尾隐：
             渐变画在旋转组的局部坐标系里，跟着弧一起转 -->
        <linearGradient :id="gradId" x1="37" y1="22" x2="14" y2="34.7" gradientUnits="userSpaceOnUse">
          <stop class="ax-ring__stop ax-ring__stop--tail" offset="0" />
          <stop class="ax-ring__stop ax-ring__stop--head" offset="1" />
        </linearGradient>
      </defs>
      <!-- 呼吸光环：极淡外圈，缓慢胀缩 -->
      <circle class="ax-ring__halo" cx="22" cy="22" r="19.5" />
      <!-- 底轨：静态淡环，给旋转弧一个参照 -->
      <circle class="ax-ring__track" cx="22" cy="22" r="15" />
      <!-- 星点：沿轨道缓慢反向漂移 + 错峰闪烁 -->
      <g class="ax-ring__stars">
        <circle class="ax-ring__star" cx="10.51" cy="12.36" r="1.5" />
        <circle class="ax-ring__star" cx="33.49" cy="12.36" r="1.5" />
        <circle class="ax-ring__star" cx="24.6" cy="36.77" r="1.5" />
      </g>
      <!-- 顺滑旋转的渐隐弧（pathLength=100：dasharray 34 即约 122° 弧段） -->
      <g class="ax-ring__orbit">
        <circle
          class="ax-ring__arc"
          cx="22"
          cy="22"
          r="15"
          pathLength="100"
          :stroke="`url(#${gradId})`"
          stroke-width="3.2"
          stroke-linecap="round"
          stroke-dasharray="34 66"
        />
      </g>
    </svg>
  </span>
</template>

<style scoped>
.ax-ring {
  display: inline-flex;
  flex: none;
  color: inherit;
  line-height: 0;
  vertical-align: middle;
}
.ax-ring__svg {
  display: block;
  width: 100%;
  height: 100%;
  overflow: visible;
}
.ax-ring__stop--tail {
  stop-color: currentColor;
  stop-opacity: 0;
}
.ax-ring__stop--head {
  stop-color: currentColor;
  stop-opacity: 1;
}
.ax-ring__track {
  stroke: currentColor;
  stroke-width: 2.4;
  opacity: 0.16;
}
.ax-ring__halo {
  stroke: currentColor;
  stroke-width: 1.4;
  opacity: 0.16;
  transform-box: view-box;
  transform-origin: 50% 50%;
  animation: ax-ring-breathe 2.1s ease-in-out infinite;
}
.ax-ring__orbit {
  transform-box: view-box;
  transform-origin: 50% 50%;
  animation: ax-ring-spin 1.05s linear infinite;
}
.ax-ring__stars {
  transform-box: view-box;
  transform-origin: 50% 50%;
  animation: ax-ring-drift 5.4s linear infinite;
}
.ax-ring__star {
  fill: currentColor;
  opacity: 0.8;
  transform-box: fill-box;
  transform-origin: center;
  animation: ax-ring-twinkle 1.7s ease-in-out infinite;
}
.ax-ring__star:nth-child(2) {
  animation-delay: 0.55s;
}
.ax-ring__star:nth-child(3) {
  animation-delay: 1.1s;
}
@keyframes ax-ring-spin {
  to {
    transform: rotate(360deg);
  }
}
@keyframes ax-ring-drift {
  to {
    transform: rotate(-360deg);
  }
}
@keyframes ax-ring-breathe {
  0%,
  100% {
    opacity: 0.22;
    transform: scale(0.86);
  }
  50% {
    opacity: 0.06;
    transform: scale(1.06);
  }
}
@keyframes ax-ring-twinkle {
  0%,
  100% {
    opacity: 0.28;
    transform: scale(0.72);
  }
  50% {
    opacity: 1;
    transform: scale(1.1);
  }
}
@media (prefers-reduced-motion: reduce) {
  .ax-ring__halo,
  .ax-ring__star {
    animation: none;
  }
  .ax-ring__orbit {
    animation: none;
    transform: rotate(42deg);
  }
  .ax-ring__stars {
    animation: none;
  }
}
</style>
