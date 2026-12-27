<script setup lang="ts">
/**
 * AxFavBurst —— 收藏成功时的爱心弹跳 + 轻量粒子爆发（2026-12-28 微动效线 A）
 *
 * 用法：放在收藏按钮里替代原来的 <Heart> 图标。
 *   <AxFavBurst :active="item.UserData?.IsFavorite" :burst="favBurstTick" :size="17" />
 * 仅当「未收藏 → 已收藏」且服务端确认成功时由父组件把 burst 加一：
 *   · 爱心本体：按下微缩 → 放大过冲 → 回弹落定（spring/back 曲线，纯 CSS 关键帧）；
 *   · 粒子层：8 颗小爱心/四角星（5 颗爱心 + 3 颗星光）径向飞散淡出，
 *     640ms 内各带 0–90ms 错峰延迟，落到即卸载；取消收藏不触发爆发。
 * 纯 CSS @keyframes + 一个 720ms 清理定时器（卸载时清掉），无 canvas、
 * 无 requestAnimationFrame 循环、无内存泄漏；粒子只动 transform / opacity。
 * 连点重收藏时 burst 递增会重建粒子层，动画从零重播。
 * 系统开启「减少动态效果」时：不播放粒子、爱心不弹跳，只换填充态。
 */
import { onBeforeUnmount, ref, watch } from 'vue'
import { Heart } from 'lucide-vue-next'

const props = withDefaults(
  defineProps<{
    /** 当前是否已收藏（控制爱心填充） */
    active?: boolean
    /** 递增计数：父组件在「未收藏 → 已收藏」成功时 +1，触发一次爆发 */
    burst?: number
    /** 爱心边长（px），与相邻 lucide 图标同口径 */
    size?: number
  }>(),
  { active: false, burst: 0, size: 17 },
)

interface Particle {
  kind: 'heart' | 'spark'
  dx: number
  dy: number
  rot: number
  size: number
  delay: number
  color: string
}

/** 8 颗粒子：5 颗小爱心（粉/玫红）+ 3 颗四角星（金/紫），八个方向错落，距离 21–27px */
const PARTICLES: Particle[] = [
  { kind: 'heart', dx: -22, dy: -17, rot: -30, size: 10, delay: 0, color: '#ff3b6b' },
  { kind: 'spark', dx: 21, dy: -16, rot: 24, size: 11, delay: 30, color: '#ffc531' },
  { kind: 'heart', dx: -27, dy: 3, rot: -58, size: 8, delay: 55, color: '#ff7a9c' },
  { kind: 'spark', dx: 24, dy: 2, rot: 48, size: 9, delay: 15, color: '#ffc531' },
  { kind: 'heart', dx: -14, dy: 21, rot: -14, size: 8, delay: 80, color: '#ff3b6b' },
  { kind: 'spark', dx: 15, dy: 22, rot: 36, size: 10, delay: 45, color: '#8b5cf6' },
  { kind: 'heart', dx: 2, dy: -27, rot: 10, size: 7, delay: 65, color: '#ff7a9c' },
  { kind: 'heart', dx: -3, dy: 27, rot: -6, size: 8, delay: 90, color: '#ff3b6b' },
]

const particleStyle = (p: Particle): Record<string, string> => ({
  '--fav-dx': `${p.dx}px`,
  '--fav-dy': `${p.dy}px`,
  '--fav-rot': `${p.rot}deg`,
  '--fav-size': `${p.size}px`,
  '--fav-delay': `${p.delay}ms`,
  color: p.color,
})

const popping = ref(false)
const burstId = ref(0)
let clearTimer = 0

watch(
  () => props.burst,
  (n, prev) => {
    if (!n || n === prev) return
    // 每次爆发换 key 重建粒子层：粒子重新挂载、关键帧从头播放
    burstId.value = n
    popping.value = true
    window.clearTimeout(clearTimer)
    clearTimer = window.setTimeout(() => {
      popping.value = false
    }, 720)
  },
)

onBeforeUnmount(() => {
  window.clearTimeout(clearTimer)
})
</script>

<template>
  <span
    class="fav-fx"
    :class="{ 'fav-fx--on': active, 'fav-fx--pop': popping }"
    aria-hidden="true"
  >
    <span class="fav-fx__heart">
      <Heart :size="size" :fill="active ? 'currentColor' : 'none'" stroke-width="2" />
    </span>
    <span v-if="popping" :key="burstId" class="fav-fx__burst">
      <span
        v-for="(p, i) in PARTICLES"
        :key="i"
        class="fav-fx__p"
        :style="particleStyle(p)"
      >
        <svg v-if="p.kind === 'heart'" viewBox="0 0 24 24" aria-hidden="true">
          <path
            d="M19 14c1.49-1.46 3-3.21 3-5.5A5.5 5.5 0 0 0 16.5 3c-1.76 0-3 .5-4.5 2-1.5-1.5-2.74-2-4.5-2A5.5 5.5 0 0 0 2 8.5c0 2.3 1.5 4.05 3 5.5l7 7Z"
            fill="currentColor"
          />
        </svg>
        <svg v-else viewBox="0 0 24 24" aria-hidden="true">
          <path
            d="M12 1.5c1 5.4 3.6 8 9 9-5.4 1-8 3.6-9 9-1-5.4-3.6-8-9-9 5.4-1 8-3.6 9-9Z"
            fill="currentColor"
          />
        </svg>
      </span>
    </span>
  </span>
</template>

<style scoped>
.fav-fx {
  position: relative;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  line-height: 0;
}
.fav-fx__heart {
  display: inline-flex;
  /* 只给 transform 建层：弹跳全过程只动合成层 */
  will-change: transform;
}
.fav-fx--pop .fav-fx__heart {
  animation: fav-heart-pop 520ms cubic-bezier(0.34, 1.56, 0.64, 1) both;
}
@keyframes fav-heart-pop {
  0% {
    transform: scale(1) rotate(0deg);
  }
  22% {
    transform: scale(0.72) rotate(-10deg);
  }
  55% {
    transform: scale(1.34) rotate(6deg);
  }
  78% {
    transform: scale(0.94) rotate(-2deg);
  }
  100% {
    transform: scale(1) rotate(0deg);
  }
}

/* 粒子层：零尺寸锚在爱心正中，子粒子各自按自定义属性径向飞出 */
.fav-fx__burst {
  position: absolute;
  left: 50%;
  top: 50%;
  width: 0;
  height: 0;
  pointer-events: none;
  z-index: 2;
}
.fav-fx__p {
  position: absolute;
  left: 0;
  top: 0;
  width: var(--fav-size, 7px);
  height: var(--fav-size, 7px);
  margin-left: calc(var(--fav-size, 7px) / -2);
  margin-top: calc(var(--fav-size, 7px) / -2);
  opacity: 0;
  will-change: transform, opacity;
  animation: fav-p-fly 640ms cubic-bezier(0.16, 0.84, 0.32, 1) var(--fav-delay, 0ms) forwards;
}
.fav-fx__p svg {
  display: block;
  width: 100%;
  height: 100%;
}
@keyframes fav-p-fly {
  0% {
    opacity: 0;
    transform: translate(0, 0) scale(0.2) rotate(0deg);
  }
  14% {
    opacity: 1;
    transform: translate(calc(var(--fav-dx) * 0.3), calc(var(--fav-dy) * 0.3)) scale(1.06)
      rotate(calc(var(--fav-rot) * 0.3));
  }
  62% {
    opacity: 0.95;
  }
  100% {
    opacity: 0;
    transform: translate(var(--fav-dx), var(--fav-dy)) scale(0.45) rotate(var(--fav-rot));
  }
}

/* 减少动态效果：无弹跳、无粒子，只保留收藏态填充切换 */
@media (prefers-reduced-motion: reduce) {
  .fav-fx--pop .fav-fx__heart {
    animation: none;
  }
  .fav-fx__burst {
    display: none;
  }
}
</style>
