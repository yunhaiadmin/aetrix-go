<script setup lang="ts">
/**
 * StreamHero —— 片库首页 Hero（批 3，存档第 2 节）
 * 全幅剧照、高约 880（窄屏按视口收）、底部约 65% 起向页面底渐隐；
 * 眉题「首页推荐 · 0X/05」13px 大字距；元信息 15px、评分粗体；
 * 「▶ 立即播放」白胶囊 145×44–45/圆角 22 + 约 2px 彩虹边框（白名单位置），
 * 深色版自动转黑底毛玻璃 + 白字（令牌 --ax-s-hero-play-* 不另设，
 * 由 [data-stream-theme] 下的覆盖规则处理）；右下双圆箭头 48 + 段式
 * 指示（2026-12-04 晚实测对齐：激活约 45×4 长横、未选约 25×4）。
 * Aetrix 无片名 Logo 字标图数据，标题用文字 H1（数据驱动，不搬对方素材）。
 * 「立即播放」沿发现页现行口径：打开 PlayerSchemeSheet 选播放器，
 * 不做网页播放。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ChevronLeft, ChevronRight } from 'lucide-vue-next'

export interface StreamHeroItem {
  id: string
  title: string
  meta: string
  rating?: number | null
  backdrop: string
  /** 海报地址：背景图请求失败时的二段兜底（展示层容错，不改数据口径） */
  poster?: string
  overview?: string
}

const props = defineProps<{ items: StreamHeroItem[] }>()
const emit = defineEmits<{ play: [item: StreamHeroItem] }>()

const index = ref(0)
const current = computed(() => props.items[index.value] || null)
let timer = 0

function go(i: number) {
  const n = props.items.length
  if (!n) return
  index.value = ((i % n) + n) % n
  restart()
}
function restart() {
  window.clearInterval(timer)
  if (props.items.length > 1) {
    timer = window.setInterval(() => {
      index.value = (index.value + 1) % props.items.length
    }, 6000)
  }
}
watch(() => props.items.length, restart)
onMounted(restart)
onBeforeUnmount(() => window.clearInterval(timer))

/* ---------- 触摸左右滑切换（友站口径） ----------
 * 只认横滑：横向位移 ≥48px 且 ≥纵向位移 1.6 倍（角度判定），
 * 竖滑翻页不误切；监听 passive、不拦截纵向滚动。
 * 切换走 go()：序号/标题/信息行/分段进度随 index 同步，自动轮播计时重置。
 * （友站滑动后是否续播未实测到，按重置计时处理，已在 PR 回报标注。） */
let touchX = 0
let touchY = 0
let touching = false
function onTouchStart(e: TouchEvent) {
  const t = e.changedTouches[0]
  if (!t) return
  touchX = t.clientX
  touchY = t.clientY
  touching = true
}
function onTouchEnd(e: TouchEvent) {
  if (!touching) return
  touching = false
  const t = e.changedTouches[0]
  if (!t) return
  const dx = t.clientX - touchX
  const dy = t.clientY - touchY
  if (Math.abs(dx) >= 48 && Math.abs(dx) >= Math.abs(dy) * 1.6) {
    go(dx < 0 ? index.value + 1 : index.value - 1)
  }
}

/* ---------- 背景图二段兜底 ----------
 * 背景图请求失败（个别条目图源 404 等）先换海报，海报再失败才落空态，
 * 不留「大片空白」无声失败；切张自动复位。 */
const imgStage = ref(0)
watch(index, () => {
  imgStage.value = 0
})
const bgSrc = computed(() => {
  const c = current.value
  if (!c) return ''
  if (imgStage.value === 0) return c.backdrop
  if (imgStage.value === 1) return c.poster && c.poster !== c.backdrop ? c.poster : ''
  return ''
})
function onBgError() {
  imgStage.value += 1
}
</script>

<template>
  <section
    v-if="current"
    class="sh-hero"
    aria-label="首页推荐"
    @touchstart.passive="onTouchStart"
    @touchend.passive="onTouchEnd"
  >
    <!-- 交叉淡入淡出（2026-12-04 晚实测对齐）：不加 mode，两张同挂
         叠化；.sh-bg 绝对定位铺满，叠化期无版式跳动 -->
    <Transition name="sh-fade">
      <img
        v-if="bgSrc"
        :key="current.id"
        :src="bgSrc"
        alt=""
        class="sh-bg"
        @error="onBgError"
      />
      <div v-else :key="`${current.id}-empty`" class="sh-bg sh-bg--empty"></div>
    </Transition>
    <div class="sh-fade-bottom" aria-hidden="true"></div>
    <div class="sh-content">
      <p class="sh-eyebrow">首页推荐 · {{ String(index + 1).padStart(2, '0') }} / {{ String(items.length).padStart(2, '0') }}</p>
      <h1 class="sh-title">{{ current.title }}</h1>
      <p class="sh-meta">
        {{ current.meta }}<b v-if="current.rating" class="sh-rating"> · {{ current.rating.toFixed(1) }}</b>
      </p>
      <p v-if="current.overview" class="sh-overview">{{ current.overview }}</p>
      <button type="button" class="sh-play" @click="emit('play', current)">
        <!-- 纯色实心三角 SVG（currentColor 随按钮字色：浅色黑/深色白）。
             原先用 ▶ 字符，移动端被系统当 emoji 渲染成蓝色圆角方块，已换掉 -->
        <svg class="sh-play__tri" width="11" height="12" viewBox="0 0 12 12" aria-hidden="true">
          <path d="M2 1.3v9.4c0 .8.9 1.3 1.6.9l7.2-4.7c.6-.4.6-1.4 0-1.8L3.6.4C2.9-.1 2 .5 2 1.3Z" fill="currentColor" />
        </svg>
        立即播放
      </button>
    </div>
    <div v-if="items.length > 1" class="sh-controls">
      <div class="sh-arrows">
        <button type="button" class="sh-arrow" aria-label="上一张" @click="go(index - 1)">
          <ChevronLeft :size="16" />
        </button>
        <button type="button" class="sh-arrow" aria-label="下一张" @click="go(index + 1)">
          <ChevronRight :size="16" />
        </button>
      </div>
      <div class="sh-dots" aria-hidden="true">
        <span
          v-for="(item, i) in items"
          :key="item.id"
          class="sh-dot"
          :class="{ 'sh-dot--on': i === index }"
        >
          <!-- 激活段带进度填充（用户真机截图实证），6s 与轮播间隔同步（批 A：间隔 4s→6s，友站推定 6–8s 取 6），切张重播 -->
          <span v-if="i === index" :key="index" class="sh-dot__fill"></span>
        </span>
      </div>
    </div>
  </section>
</template>

<style scoped>
.sh-hero {
  position: relative;
  height: min(880px, 92vh);
  min-height: 540px;
  margin-top: -60px; /* 顶栏悬浮在 Hero 之上（顶栏高 46 + 上距 14） */
  overflow: hidden;
}
.sh-bg {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: cover;
  /* 背景缓慢 Ken Burns 缩放（2026-12-04 晚实测对齐补）：每张挂载
     重播；幅度/时长为行为推定（实测只确认「缓慢缩放」形态） */
  animation: sh-kenburns 5s ease-out forwards;
}
@keyframes sh-kenburns {
  from { transform: scale(1); }
  to { transform: scale(1.06); }
}
.sh-bg--empty {
  background: var(--ax-s-card-soft);
}
/* 底部渐隐：约 65% 高度起向页面底色渐隐（深色终点随令牌转近黑） */
.sh-fade-bottom {
  position: absolute;
  inset: 0;
  background: linear-gradient(to bottom, transparent 55%, var(--ax-s-hero-fade) 96%);
}
.sh-content {
  position: absolute;
  left: clamp(16px, 5vw, 96px);
  bottom: 120px;
  max-width: 640px;
  z-index: 2;
}
.sh-eyebrow {
  margin: 0 0 14px;
  font-size: 13px;
  letter-spacing: 4px;
  color: var(--ax-s-text-2);
  font-weight: var(--ax-fw-semibold);
}
.sh-title {
  margin: 0;
  font-size: clamp(40px, 4.6vw, 72px);
  font-weight: var(--ax-fw-black);
  line-height: 1.08;
  letter-spacing: -0.01em;
  color: var(--ax-s-text);
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.sh-meta {
  margin: 16px 0 0;
  font-size: 15px;
  color: var(--ax-s-text-2);
}
.sh-rating {
  color: var(--ax-s-text);
}
.sh-overview {
  margin: 10px 0 0;
  font-size: 15px;
  line-height: 1.65;
  color: var(--ax-s-text-2);
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
/* 「▶ 立即播放」：145×44–45、圆角 22、白底 + 约 2px 彩虹边框、黑 15px 粗字 */
.sh-play {
  margin-top: 26px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  width: 145px;
  height: 45px;
  border-radius: 22px;
  border: 2px solid transparent;
  /* 浅色版（2026-11-13 补齐七彩＋玻璃）：白底 + 玻璃栈（内高光 + 柔影 + backdrop，压在 Hero 图上验透感）；
     批 A2 Check 2026-12-08：参考站主按钮为白底彩虹边框，淡彩底（--ax-rainbow-soft）改白底，彩虹边框不动。
     2026-12-14 修：原先首层写 var(--ax-l-surface)（颜色值），按规范颜色只许在 background
     简写最后一层 → 整条声明在计算值阶段被丢弃，浅色版既没白底也没彩虹边（Chrome 截图实测
     边零饱和像素）；首层改成同色渐变即生效（同 AxButton 2026-12-09 那次最小复现）。 */
  background:
    linear-gradient(var(--ax-l-surface), var(--ax-l-surface)) padding-box,
    var(--ax-rainbow) border-box;
  color: var(--ax-s-pill-active-text);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.65),
    var(--ax-s-shadow-pill);
  /* 透镜级微模糊（光学材质批，2026-12-14）：blur 2px saturate 160%——
     只虚 2px，剧照的色块/明暗还能透出来，比 16px 毛玻璃更像“带在剧照上的透镜” */
  backdrop-filter: var(--ax-lens-filter);
  -webkit-backdrop-filter: var(--ax-lens-filter);
  font-size: 15px;
  font-weight: var(--ax-fw-bold);
  font-family: inherit;
  cursor: pointer;
  /* 弹簧收放：悬浮微浮（1px）＋按压回弹，走 --ax-ease-spring（带微过冲） */
  transition:
    transform var(--ax-dur-base) var(--ax-ease-spring),
    box-shadow var(--ax-dur-base) var(--ax-ease-spring);
}
.sh-play__tri {
  display: block;
  flex: none;
}
@media (hover: hover) {
  .sh-play:hover {
    transform: translateY(-1px);
  }
}
.sh-play:active {
  transform: scale(var(--ax-press-scale));
}
/* 深色版：黑底毛玻璃 + 同一彩虹边框 + 白字 + 玻璃栈（内高光 + 柔影，尺寸不变）
   钮面/环交给两个伪元素（见下），钮只留透镜模糊与外柔影。 */
.stream-scope[data-stream-theme="dark"] .sh-play {
  position: relative;
  z-index: 0;
  /* 边框归零：定位子元素的包含块是内边距盒，留 2px 透明边框会让环缩进 2px、
     外面多出一圈缝；归零后环压在胶囊最外缘（浅色版仍靠 2px 边框画环）。 */
  border-width: 0;
  background: transparent;
  box-shadow: var(--ax-s-shadow-pill);
  backdrop-filter: var(--ax-lens-filter);
  -webkit-backdrop-filter: var(--ax-lens-filter);
}
/* 深色版 2px 七彩环：环只画在边框区、面是 inset 2px 的玻璃盘，两者不重叠。
   2026-12-14 用户 iPhone（Safari，深色）实拍详情页播放钮：::before mask-composite
   环切在真机上整条不渲染（只剩灰紫暗框）。本钮同病同修，配方与 MediaDetailView
   .md-btn--play 深色版、AxButton 深色主钮一致：
     · 环 = ::before，边框宽 2px + background-clip: border-area（iOS 18.2+/Chrome 150+），
       彩虹铺不到钮面，半透玻璃盘不会被晕染；
     · 老内核退回 mask 环切兜底（长手写），画不出就只是少一圈环；
     · 玻璃盘 = ::after，inset 2px、圆角 22−2=20 与外壳同心；
     · 负 z 两层：本钮 backdrop-filter 自成层叠上下文，三角图标＋文字永远在最上。 */
.stream-scope[data-stream-theme="dark"] .sh-play::before {
  content: "";
  position: absolute;
  inset: 0;
  border-radius: inherit;
  border: 2px solid transparent;
  background-image: var(--ax-rainbow);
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
}
@supports (background-clip: border-area) {
  .stream-scope[data-stream-theme="dark"] .sh-play::before {
    background-clip: border-area;
    -webkit-mask-image: none;
    mask-image: none;
  }
}
.stream-scope[data-stream-theme="dark"] .sh-play::after {
  content: "";
  position: absolute;
  inset: 2px;
  border-radius: 20px;
  background: linear-gradient(var(--ax-glass-btn-d), var(--ax-glass-btn-d));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.22);
  z-index: -2;
  pointer-events: none;
}
.sh-controls {
  position: absolute;
  right: clamp(16px, 5vw, 96px);
  bottom: 120px;
  z-index: 2;
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 16px;
}
.sh-arrows {
  display: flex;
  gap: 8px;
}
.sh-arrow {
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
.sh-dots {
  display: flex;
  gap: 8px;
}
.sh-dot {
  position: relative;
  overflow: hidden;
  /* 未选短横实测约 25px */
  width: 25px;
  height: 4px;
  border-radius: 2px;
  background: var(--ax-s-text-2);
  opacity: 0.35;
  transition: width 0.35s var(--ax-ease-standard);
}
/* 激活段：实测约 45px 黑长横；底色作轨道，填充自左向右 6s
   （与自动轮播间隔一致） */
.sh-dot--on {
  width: 45px;
  opacity: 1;
}
.sh-dot__fill {
  position: absolute;
  inset: 0;
  border-radius: 2px;
  background: var(--ax-s-text);
  transform-origin: left center;
  animation: sh-fill 6s linear forwards;
}
@keyframes sh-fill {
  from { transform: scaleX(0); }
  to { transform: scaleX(1); }
}
@media (prefers-reduced-motion: reduce) {
  .sh-dot__fill {
    animation: none;
  }
  .sh-bg {
    animation: none;
  }
  .sh-dot {
    transition: none;
  }
}
.sh-fade-enter-active,
.sh-fade-leave-active {
  transition: opacity 0.5s var(--ax-ease-standard);
}
.sh-fade-enter-from,
.sh-fade-leave-to {
  opacity: 0;
}
@media (prefers-reduced-motion: reduce) {
  .sh-fade-enter-active,
  .sh-fade-leave-active {
    transition: none;
  }
}
@media (max-width: 767px) {
  /* D2-04：原站手机 Hero 约占上半屏、无简介（录屏 8c） */
  .sh-hero {
    height: 54vh;
    min-height: 400px;
    margin-top: 0;
  }
  .sh-content {
    bottom: 84px;
    left: 16px;
    right: 16px;
  }
  /* 主标题：桌面 clamp 大字是字标位口径；手机端友站实测片名文字仅约
     16px（其视觉主角是片名图），我方无片名图数据、文字标题兼字标位，
     40px 大一号过头（2026-11-14 用户亲斥），收至 20px 保标题位存在感。
     须带 !important：mobile.css 收紧层有同名保底规则 30px !important
     （字号阶梯契约钉值），本组件移动口径靠 scoped 特异性压过它终局 */
  .sh-title {
    font-size: 20px !important;
    line-height: 1.2;
  }
  .sh-overview {
    display: none;
  }
  /* D2-03 修订（2026-11-15 录屏帧 f046 逐帧量测）：播放钮实测约
     124×39 CSS px（帧宽 720≈390 CSS px 换算），此前 110×38 偏小一号；
     分段指示保留并与播放钮同行靠右（录屏帧实证）、双圆箭头隐藏 */
  .sh-play {
    width: 124px;
    height: 40px;
    border-radius: 20px;
    font-size: 15px;
    margin-top: 16px;
  }
  .sh-arrow {
    display: none;
  }
  .sh-controls {
    /* 与播放钮（内容底 84 + 高 40、点线高 4）垂直居中对齐 */
    bottom: 102px;
    right: 16px;
  }
  .sh-dots {
    flex-direction: row;
  }
}
</style>
