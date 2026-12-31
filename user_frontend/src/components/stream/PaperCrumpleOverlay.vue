<script setup lang="ts">
/**
 * PaperCrumpleOverlay —— 揉纸动效（Paper Crumple）视觉覆盖层（2026-12-31）
 *
 * 复用两处（同一套组件）：
 *   1) 海报卡长按彩蛋（StreamPosterCard）：progress 0→1 揉拢，松手从当前进度反向展开回 0；
 *   2) 收藏页「取消收藏」揉成纸团收走（FavoritesView）：0→1 揉拢 + 末尾 opacity 1→0。
 *
 * 设计：
 *   - 零新依赖、零 WebGL / canvas / SVG 滤镜：7 块大折面（composable 里的
 *     PAPER_CRUMPLE_FACETS），每块是一个铺满海报盒、用 clip-path: polygon(...) 裁出来的
 *     图层，背景直接复用已经加载好的海报图 URL（同一张图、不额外发请求也不二次解码）。
 *   - 容器加 perspective；每块折面的多边形顶点随进度 p 从原图位置插值到纸团上的拼片
 *     （沿主折痕向中心收拢，按与原图相同的拓扑拼成 9 边纸团轮廓，折痕全程相连不裂口），
 *     同时绕纸团中心 rotate3d 翻折 +
 *     translate3d 小幅收拢 + 不规则 z 错位，真正呈现「揉成纸团」的立体剪影与折面感，
 *     而不是简单缩小。
 *   - 朝向明暗：迎光折面叠白色高光渐变、背光折面压暗（p=0 全透明，不改变原图观感）；
 *     折面叠压处用极轻的投影区分折痕层次。
 *   - 底部只留一层克制柔和的椭圆淡影，随揉拢稍稍收紧。
 *   - 按需挂载：只有长按 250ms 激活 / 点下取消收藏时才渲染，列表 180+ 张海报平时零 DOM。
 *   - frame 是响应式对象：每帧只本组件自己重渲染（读 frame.progress），宿主列表不跟着重绘。
 */
import { computed } from 'vue'
import {
  PAPER_CRUMPLE_FACETS,
  facetClipPath,
  facetShadeStyle,
  facetTransform,
  overlayOpacityFor,
  shadowOpacityFor,
  shadowTransformFor,
  veilOpacityFor,
  type PaperCrumpleFacet,
  type PaperCrumpleFrame,
} from '@/composables/usePaperCrumple'

const props = defineProps<{
  /** 响应式帧：只含 progress / opacity，宿主只读 progress 的地方不在宿主渲染里 */
  frame: PaperCrumpleFrame
  /** 海报图 URL（已加载完成的真实地址） */
  src: string
}>()

const p = computed(() => {
  const v = Number(props.frame?.progress)
  if (!(v > 0)) return 0
  return v > 1 ? 1 : v
})
const rootOpacity = computed(() => overlayOpacityFor(props.frame ?? {}))
const veilOpacity = computed(() => veilOpacityFor(p.value))
const shadowOpacity = computed(() => shadowOpacityFor(p.value))
const shadowTransform = computed(() => shadowTransformFor(p.value))

function bgUrl(src: string): string {
  // 图片 URL 可能带括号/引号：用 CSS url("…") 并转义反斜杠与双引号
  return `url("${src.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}")`
}

const backgroundImage = computed(() => (props.src ? bgUrl(props.src) : 'none'))

interface FacetLayer {
  f: PaperCrumpleFacet
  wrapStyle: Record<string, string>
  clipStyle: Record<string, string>
}

const facets = computed<FacetLayer[]>(() =>
  PAPER_CRUMPLE_FACETS.map((f) => {
    const clip = facetClipPath(f, p.value)
    return {
      f,
      wrapStyle: { transform: facetTransform(f, p.value) },
      clipStyle: {
        clipPath: clip,
        '-webkit-clip-path': clip,
        backgroundImage: backgroundImage.value,
      },
    }
  }),
)

const shades = computed(() =>
  PAPER_CRUMPLE_FACETS.map((f) => {
    const s = facetShadeStyle(f, p.value)
    return { opacity: String(s.opacity), background: s.background }
  }),
)
</script>

<template>
  <span class="pc-root" :style="{ opacity: rootOpacity }" aria-hidden="true">
    <span class="pc-veil" :style="{ opacity: veilOpacity }" />
    <span class="pc-shadow" :style="{ opacity: shadowOpacity, transform: shadowTransform }" />
    <span class="pc-stage">
      <span v-for="(layer, i) in facets" :key="layer.f.id" class="pc-facet-wrap" :style="layer.wrapStyle">
        <span class="pc-facet" :style="layer.clipStyle">
          <span class="pc-shade" :style="shades[i]" />
        </span>
      </span>
    </span>
  </span>
</template>

<style scoped>
.pc-root {
  position: absolute;
  inset: 0;
  z-index: 3;
  display: block;
  overflow: hidden;
  border-radius: inherit;
  pointer-events: none;
  /* 长时间按压不弹系统菜单 / 不选字（只在本覆盖层上，不动原海报卡的选字口径） */
  -webkit-touch-callout: none;
  -webkit-user-select: none;
  user-select: none;
  contain: paint;
}
.pc-veil {
  position: absolute;
  inset: 0;
  display: block;
  background: var(--ax-s-card-soft);
}
.pc-shadow {
  position: absolute;
  left: 50%;
  bottom: 16%;
  width: 52%;
  height: 6.5%;
  display: block;
  border-radius: 50%;
  background: radial-gradient(closest-side, rgba(0, 0, 0, 0.3), rgba(0, 0, 0, 0.12) 55%, rgba(0, 0, 0, 0) 100%);
  filter: blur(1.5px);
  transform-origin: 50% 50%;
  will-change: transform, opacity;
}
.pc-stage {
  position: absolute;
  inset: 0;
  display: block;
  perspective: 900px;
  perspective-origin: 50% 56%;
  transform-style: preserve-3d;
}
.pc-facet-wrap {
  position: absolute;
  inset: 0;
  display: block;
  transform-origin: 50% 56%;
  /* 投影放在包裹层（裁切之外）：折面互相叠压处能看出一层层折痕与层次（纸团质感）；
     p=0 时各折面无缝拼回原图，只留极淡的边影也不影响观感 */
  filter: drop-shadow(0 1px 1.2px rgba(0, 0, 0, 0.28));
  will-change: transform;
}
.pc-facet {
  position: absolute;
  inset: 0;
  display: block;
  background-size: cover;
  background-position: center;
  background-repeat: no-repeat;
  backface-visibility: visible;
}
.pc-shade {
  position: absolute;
  inset: 0;
  display: block;
  pointer-events: none;
}
</style>
