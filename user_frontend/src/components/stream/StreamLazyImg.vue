<script setup lang="ts">
/**
 * StreamLazyImg —— 真按需加载的 <img>（2026-12-29）。
 *
 * 只有进入视口附近（useInView 的 rootMargin 提前量）才挂 src，离屏不挂、不发
 * 请求；用于「继续观看 / 下一集」等非海报卡的横滑缩略图（海报卡由
 * StreamPosterCard 自带的 blurhash + useInView 处理）。
 * 原生 loading="lazy" 在 WebKit 上提前量约 3 屏，挡不住首屏整排拉图。
 * 不支持 IntersectionObserver 时 useInView 安全降级：立即挂 src。
 *
 * 热修（2026-12-29 晚，真机 iPhone 复现）：iOS Safari / WebKit 对「还没有 src 的
 * <img>」（empty-source）会按 HTML 规范派发原生 error 事件。这里在 inView 之前
 * 始终渲染着 src=undefined 的 <img>，此前 `@error` 直接透传到根 <img>，父级
 * （StreamHomeView 的 brokenResumeThumbs / brokenNextUpThumbs）挂载即把它记成
 * 坏图 → 换成 Clapperboard 占位、永不发请求（生产日志 0 条 maxWidth=640）。
 * 现在声明 emits 'error' 并只在「已进视口且已挂上非空 src」之后转发，原生
 * empty-source error 一律吞掉。
 */
import { ref } from 'vue'
import { useInView } from '@/composables/useInView'
import { isRealLazyImgError } from '@/utils/lazyImg'

const props = defineProps<{
  src: string
  alt?: string
}>()

const emit = defineEmits<{ error: [] }>()

const el = ref<HTMLImageElement | null>(null)
const inView = useInView(el)

/** 仅转发真实加载失败；inView 之前（还没挂 src）WebKit 派发的 error 不算 */
function onError() {
  if (!isRealLazyImgError({ inView: inView.value, src: props.src, attrSrc: el.value?.getAttribute('src') ?? null })) return
  emit('error')
}
</script>

<template>
  <!-- 根元素始终是 <img>：父级 scoped 样式与 @error（emit）都能直接命中（attrs 透传） -->
  <img ref="el" :src="inView ? src : undefined" :alt="alt || ''" loading="eager" decoding="async" @error="onError" />
</template>
