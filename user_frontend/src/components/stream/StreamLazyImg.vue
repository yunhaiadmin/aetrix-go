<script setup lang="ts">
/**
 * StreamLazyImg —— 真按需加载的 <img>（2026-12-29）。
 *
 * 只有进入视口附近（useInView 的 rootMargin 提前量）才挂 src，离屏不挂、不发
 * 请求；用于「继续观看 / 下一集」等非海报卡的横滑缩略图（海报卡由
 * StreamPosterCard 自带的 blurhash + useInView 处理）。
 * 原生 loading="lazy" 在 WebKit 上提前量约 3 屏，挡不住首屏整排拉图。
 * 不支持 IntersectionObserver 时 useInView 安全降级：立即挂 src。
 */
import { ref } from 'vue'
import { useInView } from '@/composables/useInView'

defineProps<{
  src: string
  alt?: string
}>()

const el = ref<HTMLImageElement | null>(null)
const inView = useInView(el)
</script>

<template>
  <!-- 根元素始终是 <img>：父级 scoped 样式与 @error 监听都能直接命中（attrs 透传） -->
  <img ref="el" :src="inView ? src : undefined" :alt="alt || ''" loading="eager" decoding="async" />
</template>
