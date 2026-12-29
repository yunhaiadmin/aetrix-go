<script setup lang="ts">
/**
 * StreamRow —— 海报横滑行（批 3，存档第 4 节）
 * 行标题 28–30px 粗 + 计数 14px 灰；右侧圆形「下一组」箭头直径 48、
 * 白色半透明毛玻璃（深色转深色毛玻璃 + 白箭头，随令牌走）。
 * 行内横滑：海报列间距 24–26。
 */
import { ref } from 'vue'
import { RouterLink } from 'vue-router'
import { ChevronRight } from 'lucide-vue-next'

defineProps<{
  title: string
  count?: number | null
  countLabel?: string
  /** 「查看全部」目标路由（手机端文字链；没有真实目标页就不传、不渲染） */
  moreTo?: string
}>()

const trackEl = ref<HTMLElement | null>(null)

function nextGroup() {
  const el = trackEl.value
  if (!el) return
  const reduce = window.matchMedia('(prefers-reduced-motion: reduce)').matches
  el.scrollBy({ left: Math.max(320, el.clientWidth * 0.85), behavior: reduce ? 'auto' : 'smooth' })
}
</script>

<template>
  <section class="sr-row">
    <div class="sr-head">
      <h2 class="sr-title">
        {{ title }}
        <span v-if="count !== null && count !== undefined" class="sr-count">{{ count }}{{ countLabel || '部' }}</span>
      </h2>
      <!-- 桌面：圆形「下一组」48（存档数值）；手机：录屏形态「查看全部 →」
           文字链（有真实目标页才渲染，moreTo 由父级按行数据给） -->
      <RouterLink v-if="moreTo" :to="moreTo" class="sr-more">查看全部 →</RouterLink>
      <button type="button" class="sr-next" aria-label="下一组" @click="nextGroup">
        <ChevronRight :size="18" />
      </button>
    </div>
    <div ref="trackEl" class="sr-track">
      <slot />
    </div>
  </section>
</template>

<style scoped>
.sr-row {
  margin-top: 44px;
  /* 长列表瘦身（2026-12-29 线 B）：屏外整行跳过渲染与绘制（跳过=不建内部布局树）；
     估高=行头（29px 标题）＋轨道上距 18＋260 宽海报卡（390 海报＋标题/元信息/底距）；
     仅作未渲染前占位，渲染过一次后由 auto 记住真实高度，滚动条不跳。
     本块非 sticky/fixed（毛玻璃圆形「下一组」钮在行内，不在此规则上）。 */
  content-visibility: auto;
  contain-intrinsic-size: auto 510px;
}
.sr-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 0 clamp(16px, 5vw, 96px);
}
.sr-title {
  margin: 0;
  font-size: 29px;
  font-weight: var(--ax-fw-extrabold);
  color: var(--ax-s-text);
  letter-spacing: -0.01em;
}
.sr-count {
  margin-left: 10px;
  font-size: 14px;
  font-weight: var(--ax-fw-normal);
  color: var(--ax-s-text-2);
}
/* 「查看全部 →」：仅手机端显示（录屏形态）；桌面用圆形下一组钮 */
.sr-more {
  display: none;
  flex: none;
  font-size: 14px;
  color: var(--ax-s-text-2);
  text-decoration: none;
}
.sr-next {
  flex: none;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 48px;
  height: 48px;
  border-radius: 50%;
  border: 1px solid var(--ax-s-pill-border);
  background: var(--ax-s-pill-bg);
  color: var(--ax-s-text);
  backdrop-filter: blur(12px);
  -webkit-backdrop-filter: blur(12px);
  cursor: pointer;
}
.sr-track {
  display: flex;
  gap: 25px;
  margin-top: 18px;
  padding: 0 clamp(16px, 5vw, 96px) 8px;
  overflow-x: auto;
  overscroll-behavior-x: contain;
  scroll-snap-type: x proximity;
  scrollbar-width: none;
  /* 两端渐隐（友站观感）：内容滑到行两端淡出到页面底色，不是硬切。
     用 mask 淡出到透明——底色随主题走，浅色淡到白、深色淡到近黑，不留白边 */
  -webkit-mask-image: linear-gradient(to right, transparent 0, #000 36px, #000 calc(100% - 36px), transparent 100%);
  mask-image: linear-gradient(to right, transparent 0, #000 36px, #000 calc(100% - 36px), transparent 100%);
}
.sr-track::-webkit-scrollbar {
  display: none;
}
@media (max-width: 767px) {
  .sr-row {
    margin-top: 32px;
    /* 手机估高：22px 标题＋18 上距＋160 宽行卡（240 海报＋5 标题＋3 元信息＋8 底距） */
    contain-intrinsic-size: auto 336px;
  }
  /* 行间距 63→87（B，台账口径：元信息墨底→下一行标题墨顶）：卡底
     padding-bottom 12 已随裸图去掉（见 StreamPosterCard），剩余缺口走
     行间 margin——首行 32 不动，后续行 68。
     实渲染复核（2026-12-08 打回返工，harness 在
     ~/workspace/tmp/row-spacing-20261208/，390px 视口、逐字复刻本组件
     与 StreamPosterCard 的移动端 CSS、Range 字形框实测）：68+8=76 只算
     了盒模型，真机另有 11px 字形余量——元信息墨底→卡底 4.33＋标题墨顶
     leading 6.7（C9DD2478 实测分解：63＝4.33＋12＋8＋32＋6.7），新几何
     真机投影 4.33＋0＋8＋68＋6.7＝87.03。harness 旧几何实渲染 59.0 vs
     真机 63.0（字体差 −4.0：Noto Sans vs iPhone 苹方），新几何 82.0＋4.0
     修正 ≈86≈87；衬线字体对照组同几何量出 76.0，证明残差由字体驱动。
     故 68 不动；改 73 会在真机上冲到约 91。 */
  .sr-row + .sr-row {
    margin-top: 68px;
  }
  .sr-head {
    /* 左缘 19.5→16（友站实测 16） */
    padding: 0 16px;
  }
  .sr-title {
    font-size: 22px;
  }
  .sr-track {
    /* 横向间距 14→12（友站实测 11.7–12）；左缘 19.5→16 */
    gap: 12px;
    padding: 0 16px 8px;
    -webkit-mask-image: linear-gradient(to right, transparent 0, #000 22px, #000 calc(100% - 22px), transparent 100%);
    mask-image: linear-gradient(to right, transparent 0, #000 22px, #000 calc(100% - 22px), transparent 100%);
  }
  .sr-next {
    display: none;
  }
  .sr-more {
    display: inline-block;
  }
}
</style>
