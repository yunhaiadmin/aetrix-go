<script setup lang="ts">
/**
 * StreamPosterCard —— 片库海报卡（批 3）
 * 实测口径（存档第 4 节）：海报 2:3、圆角 12–14；标题 17–18px 粗；
 * 元信息 14px 灰、评分黑色粗体。首页海报无任何角标、悬停无浮层——
 * 本组件不渲染角标、不做悬停浮层（收藏星钮是收藏页的业务控件，
 * 由收藏页自己叠加，不在本组件内）。
 * 2026-12-08 移动端全量 pass 补遗12 例外：行卡移动端可打「今日上线」
 * 角标（isNew，当天新入库才打；桌面端与网格卡不显示）。
 * 批 B 微交互（2026-11-14）：悬停只给「反馈」不给「浮层」——海报图
 * 轻缩放＋海报框影深（数值走 ax 动效手册）；图片加载完成淡入，
 * 不再整块硬切出现。
 */
import { computed, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'
import { Clapperboard } from 'lucide-vue-next'
import { blurHashDataUrl } from '@/utils/blurhash'
import { sameImageUrl } from '@/utils/imageUrl'
import { detailPreviewIdOf, rememberDetailPreview } from '@/utils/detailPreview'
import { useInView } from '@/composables/useInView'
import PaperCrumpleSheet from '@/components/stream/PaperCrumpleOverlay.vue'
import {
  CRUMPLE_CLICK_SUPPRESS_MS,
  createPaperCrumpleController,
  prefersReducedMotion,
} from '@/composables/usePaperCrumple'

const props = withDefaults(
  defineProps<{
    title: string
    /** 元信息左段（年份 · 类型…），评分单独走 rating 以便粗体 */
    meta?: string
    rating?: number | null
    /** 电影卡元信息尾段时长（补遗13）：紧凑格式「1小时32分」，剧集为空串 */
    duration?: string
    /** 今日上线角标（补遗12）：当天新入库才打；仅移动端行卡显示 */
    isNew?: boolean
    image?: string
    /** 响应式档位：手机窄卡别拉桌面大图（2026-12-12 海报久不出图根因） */
    imageSrcset?: string
    imageSizes?: string
    /** BlurHash 占位：真图加载完成前渲染模糊图，不留空白块 */
    blurHash?: string | null
    to: string
    /** 横滑行大卡 260 宽 / 网格卡 228 宽，两档共用同一模具 */
    size?: 'row' | 'grid'
  }>(),
  { meta: '', rating: null, duration: '', isNew: false, image: '', imageSrcset: '', imageSizes: '', blurHash: null, size: 'row' },
)

/**
 * 真按需加载（2026-12-29）：海报框进入视口附近（useInView 提前量）才挂载
 * 图片 src，离屏只显示 blurhash / 底色占位、不发请求。
 * 原先只靠原生 loading="lazy"，WebKit 提前量约 3 屏，首页一屏能拉上百张。
 */
const posterEl = ref<HTMLElement | null>(null)
const inView = useInView(posterEl)

/** 占位图 data URL（解码结果在 utils 层按哈希缓存）。
 * 线 C（2026-12-29）：仅当 inView 为真才解码 BlurHash——离屏卡片只留
 * --ax-s-card-soft 底色，不建 <canvas>、不跑 toDataURL('image/png')。 */
const placeholder = computed(() => (inView.value ? blurHashDataUrl(props.blurHash) : null))

/** 图片加载失败（个别条目图 404 等）：撤下 img 换占位，不留浏览器裂图图标 */
const broken = ref(false)
/** 图片加载完成标记：未完成时 opacity 0，完成后淡入（批 B） */
const loaded = ref(false)
/** 进行中的 load→decode 令牌：换图/卸载/出错时 +1，作废旧图的 decode 回调 */
let loadToken = 0
const imgEl = ref<HTMLImageElement | null>(null)

/** 真图 @load：先等浏览器 decode() 完成再淡入（线 C，2026-12-29）——
 * 解码与淡入错开，避免在大图解码那一帧硬切出来。decode 不可用/失败
 * 照常淡入；换图竞态（旧图 decode 回来不许点亮新图）用 token + sameImageUrl 守卫。 */
async function onImgLoad() {
  const token = ++loadToken
  const url = props.image
  const el = imgEl.value
  if (el && typeof el.decode === 'function') {
    try {
      await el.decode()
    } catch {
      /* decode 不可用或解码失败：照常淡入 */
    }
  }
  if (token !== loadToken) return
  if (!sameImageUrl(props.image, url)) return
  loaded.value = true
}

function onImgError() {
  loadToken += 1
  loaded.value = false
  broken.value = true
}

/** 点海报进详情：顺手把卡片已有字段记入内存预览（「秒进」线 C）——
 * 不改 to 类型、不动路由 state，只供 MediaDetailView 在真实数据到达前铺 hero。 */
function onCardClick() {
  const id = detailPreviewIdOf(props.to)
  if (!id) return
  rememberDetailPreview(id, {
    title: props.title,
    meta: props.meta,
    rating: props.rating,
    image: props.image,
    blurHash: props.blurHash,
  })
}

/* ---------- 长按揉纸彩蛋（2026-12-31，Paper Crumple） ----------
 * 按住 250ms 才激活（图片未加载成功 / 无有效 src / prefers-reduced-motion 均不触发）；
 * 覆盖层按需挂载：平时列表 180+ 张海报零额外 DOM 折面节点，只在激活后才渲染
 * PaperCrumpleSheet（复用已加载好的真实图片地址 currentSrc，不额外拉图）。
 * 全部手势判定在纯逻辑状态机 usePaperCrumple 里：Pointer Events 只监听/记录，
 * 不写 touchmove preventDefault —— 横滑 / 纵滚保持原生丝滑。
 * 只有真的激活过揉纸、松手时那一次 click 才被 window 捕获阶段拦下，短按跳转原样。 */
const crumpleFrame = reactive<{ progress: number; opacity: number }>({ progress: 0, opacity: 1 })
const crumpleVisible = ref(false)
/** 激活瞬间锁定真实渲染图地址（已加载的 currentSrc），覆盖层直接复用 */
const crumpleSrc = ref('')

function onCrumpleChange(s: { phase: string; progress: number; visible: boolean }) {
  crumpleFrame.progress = s.progress
  crumpleFrame.opacity = 1
  if (s.visible) {
    if (!crumpleVisible.value) {
      crumpleSrc.value = imgEl.value?.currentSrc || props.image || ''
      crumpleVisible.value = true
    }
  } else if (crumpleVisible.value) {
    crumpleVisible.value = false
  }
  if (s.phase === 'idle') scheduleGestureDetach()
  else attachGestureWindow()
}

const crumple = createPaperCrumpleController({
  canTrigger: () => loaded.value && !broken.value && !!props.image,
  reducedMotion: prefersReducedMotion,
  onChange: onCrumpleChange,
})

let gestureWindowBound = false
let gestureDetachTimer = 0

function onWinPointerMove(e: PointerEvent) {
  crumple.pointerMove({ pointerId: e.pointerId, clientX: e.clientX, clientY: e.clientY })
}
function onWinPointerUp(e: PointerEvent) {
  crumple.pointerUp({ pointerId: e.pointerId })
}
function onWinPointerCancel(e: PointerEvent) {
  crumple.pointerCancel({ pointerId: e.pointerId })
}
function onWinBlur() {
  crumple.cancel()
}
/** 捕获阶段拦下「揉纸激活后松手」的那一次 click：先于 RouterLink 的处理器 preventDefault，防误跳详情 */
function onWinClickCapture(e: MouseEvent) {
  if (crumple.consumeClickSuppression()) {
    e.preventDefault()
    e.stopPropagation()
    e.stopImmediatePropagation()
  }
}

function attachGestureWindow() {
  if (gestureWindowBound || typeof window === 'undefined') return
  gestureWindowBound = true
  if (gestureDetachTimer) {
    window.clearTimeout(gestureDetachTimer)
    gestureDetachTimer = 0
  }
  window.addEventListener('pointermove', onWinPointerMove, { passive: true })
  window.addEventListener('pointerup', onWinPointerUp, { passive: true })
  window.addEventListener('pointercancel', onWinPointerCancel, { passive: true })
  window.addEventListener('blur', onWinBlur)
  window.addEventListener('click', onWinClickCapture, true)
}

function detachGestureWindow() {
  if (!gestureWindowBound || typeof window === 'undefined') return
  gestureWindowBound = false
  if (gestureDetachTimer) {
    window.clearTimeout(gestureDetachTimer)
    gestureDetachTimer = 0
  }
  window.removeEventListener('pointermove', onWinPointerMove)
  window.removeEventListener('pointerup', onWinPointerUp)
  window.removeEventListener('pointercancel', onWinPointerCancel)
  window.removeEventListener('blur', onWinBlur)
  window.removeEventListener('click', onWinClickCapture, true)
}

/** 展开结束回到 idle 后再多挂一小会儿：保证紧随 pointerup 的那次 click 还能被拦到 */
function scheduleGestureDetach() {
  if (!gestureWindowBound || typeof window === 'undefined') return
  if (gestureDetachTimer) window.clearTimeout(gestureDetachTimer)
  gestureDetachTimer = window.setTimeout(() => {
    gestureDetachTimer = 0
    if (!crumple.isBusy()) detachGestureWindow()
  }, CRUMPLE_CLICK_SUPPRESS_MS + 80)
}

function onCardPointerDown(e: PointerEvent) {
  crumple.pointerDown({
    pointerId: e.pointerId,
    clientX: e.clientX,
    clientY: e.clientY,
    button: e.button,
    isPrimary: e.isPrimary,
  })
  if (crumple.isBusy()) attachGestureWindow()
}

/** 揉纸等待/激活期间拦住长按菜单（桌面右键不受影响：只认主键左键） */
function onCardContextMenu(e: MouseEvent) {
  if (crumple.isBusy()) e.preventDefault()
}

onBeforeUnmount(() => {
  crumple.dispose()
  detachGestureWindow()
})

watch(
  () => props.image,
  (next, prev) => {
    // 2026-12-29：只是参数顺序 / 空白差异（规范化后同一张图）就不复位，
    // 否则响应式重算出等价 URL 会把已加载的图打回 blurhash 闪一下。
    if (sameImageUrl(next, prev)) return
    loadToken += 1
    broken.value = false
    loaded.value = false
  },
)
</script>

<template>
  <RouterLink
    class="sp-card"
    :class="`sp-card--${size}`"
    :to="to"
    @click="onCardClick"
    @pointerdown="onCardPointerDown"
    @contextmenu="onCardContextMenu"
  >
    <span ref="posterEl" class="sp-poster">
      <img v-if="placeholder && image && !broken && !loaded" :src="placeholder" alt="" aria-hidden="true" class="sp-blur" decoding="async" />
      <!-- 真按需加载：inView 才挂 src；可见的前几张直接 eager 赋 src 优先抢带宽；
           load → decode() 完成后再淡入（线 C） -->
      <img v-if="image && inView && !broken" ref="imgEl" :src="image" :srcset="imageSrcset || undefined" :sizes="imageSizes || undefined" alt="" loading="eager" decoding="async" draggable="false" class="sp-img" :class="{ 'sp-img--loaded': loaded }" @load="onImgLoad" @error="onImgError" />
      <Clapperboard v-else-if="!image || broken" :size="30" :stroke-width="1.5" class="sp-fallback" aria-hidden="true" />
      <!-- 今日上线角标（补遗12）：白字裸贴海报、无底色 pill，水平居中，
           字底距海报底边 8.7；仅移动端行卡显示（.sp-badge 桌面端 display:none） -->
      <span v-if="isNew" class="sp-badge">今日上线</span>
      <!-- 长按揉纸彩蛋（按需挂载）：只在 250ms 激活 / 展开期间渲染折面覆盖层，平时零 DOM -->
      <PaperCrumpleSheet v-if="crumpleVisible" :src="crumpleSrc" :frame="crumpleFrame" />
    </span>
    <span class="sp-title" :title="title">{{ title }}</span>
    <span class="sp-meta">
      <span v-if="meta" class="sp-meta__text">{{ meta }}</span>
      <b v-if="rating" class="sp-rating">{{ meta ? (size === 'grid' ? '·' : ' · ') : '' }}{{ rating.toFixed(1) }}</b>
      <!-- 时长尾段（补遗13）：行尾唯一可截断段；类型词不许从中间截断
           （补遗11：友站类型词始终完整、截断只发生在行尾时长处） -->
      <span v-if="duration" class="sp-meta__dur">{{ meta || rating ? ' · ' : '' }}{{ duration }}</span>
    </span>
  </RouterLink>
</template>

<style scoped>
.sp-card {
  display: block;
  text-decoration: none;
  color: var(--ax-s-text);
  min-width: 0;
  /* 裸图（网格卡 2026-12-13、行卡 2026-12-14 用户亲令）：去底板/描边/
     圆角裁切，海报满卡宽，片名元信息在海报下方裸排、贴海报左缘。
     此前行卡桌面端留盒、海报下垫黑底标题板，用户截图判「窄卡」 */
  background: transparent;
  border: 0;
  border-radius: 0;
  overflow: visible;
  /* 按压（2026-12-04 晚实测对齐）：卡片按压无缩放反馈（实测尺寸/
     位置/亮度全不变），第二批的 0.97 :active scale 已撤，不许再加。
     2026-12-29 质感线 2：只补 -webkit-touch-callout: none 防长按弹 iOS
     保存图片菜单（仍不禁选字、不加任何缩放/透明度按压反馈）。 */
  -webkit-touch-callout: none;
}
.sp-card--row {
  flex: 0 0 260px;
  width: 260px;
  /* 横滑吸附闭环（线 C）：StreamRow 的 .sr-track 已有 scroll-snap-type: x proximity，
     这里补卡片侧冒位。scroll-margin-inline-start 与 .sr-track 的左右内边距同式，
     让卡片吸附在内容左缘（内边距）而不是贴到滚动口最左边把首张卡切进渐隐遮罩。 */
  scroll-snap-align: start;
  scroll-margin-inline-start: clamp(16px, 5vw, 96px);
}
.sp-card--grid {
  width: 100%;
}
.sp-poster {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  aspect-ratio: 2 / 3;
  border-radius: 16px; /* 质感第二波（2026-11-18）：友站实测约 16，原 13 偏小 */
  overflow: hidden;
  background: var(--ax-s-card-soft);
  transition: box-shadow var(--ax-dur-base) var(--ax-ease-standard);
  /* 长按揉纸彩蛋：长按海报不弹系统保存菜单（touch-callout 已在 .sp-card 上，这里再兜一层；
     不写 user-select: none —— 2026-12-29 口径：海报卡保留选字，只有覆盖层自己禁选） */
  -webkit-touch-callout: none;
}
/* BlurHash 占位：铺满海报框，真图淡入后由 loaded 切换撤下 */
.sp-blur {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: cover;
}
.sp-img {
  width: 100%;
  height: 100%;
  object-fit: cover;
  /* 加载淡入（批 B）：完成前透明，完成后按 layout 档淡入；
     transform 同档供悬停轻缩放共用一条过渡 */
  opacity: 0;
  transition:
    opacity var(--ax-dur-layout) var(--ax-ease-standard),
    transform var(--ax-dur-layout) var(--ax-ease-standard);
}
.sp-img--loaded {
  opacity: 1;
}
/* 悬停反馈（批 B）：只在真有悬停能力的设备上——裸图无盒可挂影，
   悬停只保留海报轻缩放，不加浮层（守本组件实测口径） */
@media (hover: hover) {
  .sp-card:hover .sp-img {
    transform: scale(1.04);
  }
}
.sp-fallback {
  color: var(--ax-s-text-2);
}
.sp-title {
  display: block;
  margin-top: 14px;
  padding: 0;
  font-size: 17px;
  font-weight: var(--ax-fw-bold);
  line-height: 1.3;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sp-meta {
  display: flex;
  align-items: baseline;
  margin-top: 4px;
  padding: 0;
  font-size: 14px;
  color: var(--ax-s-text-2);
  white-space: nowrap;
  overflow: hidden;
}
/* 左段（年份·类型）与评分永不截断；唯一可截断段是行尾时长。
   左段曾可 ellipsis，时长拼进来时窄卡截成「1975·剧情·…·8.4」
   （2026-12-13 真机截图）——时长已改走 duration 尾段 */
.sp-meta__text {
  flex: none;
}
.sp-rating {
  flex: none;
}
.sp-rating {
  color: var(--ax-s-text);
  font-weight: var(--ax-fw-bold);
}
/* 时长尾段：桌面端显示（宽卡装得下）、行尾截断；今日上线角标桌面不显示 */
.sp-meta__dur {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sp-badge {
  display: none;
}
@media (max-width: 767px) {
  .sp-card--row {
    /* 友站行卡 160 宽（本站 152）；横向间距 12 走 StreamRow 的 track gap */
    flex-basis: 160px;
    width: 160px;
    /* 手机 .sr-track 左右内边距 16，吸附位同步（见上） */
    scroll-margin-inline-start: 16px;
    /* 白盒子 → 裸图（B）：行卡去白底、去边框、去圆角裁切 */
    background: transparent;
    border: 0;
    border-radius: 0;
  }
  .sp-title {
    font-size: 14px;
    /* 行距收紧（批 A Check：手机行间距 72→约 47，见 LibraryBrowseView） */
    margin-top: 6px;
    padding: 0 8px;
  }
  .sp-meta {
    /* 网格卡约 114px 宽：11px＋8px 内边距才装得下「年份 · 四字类型 · 评分」，
       否则类型词被省略号截成「2026 · … · 9.0」（2026-12-12 用户真机截图） */
    font-size: 11px;
    margin-top: 2px;
    padding: 0 8px 10px;
  }

  /* ---------- 移动端全量 pass 2026-12-08 P4：行卡裸图（网格卡不动） ---------- */
  /* 海报自身圆角 16→13（友站实测约 13） */
  .sp-card--row .sp-poster {
    border-radius: 13px;
  }
  .sp-card--row .sp-title {
    /* 友站卡标题约 15；海报底→标题顶 5；左右不留白（裸图直排） */
    font-size: 15px;
    margin-top: 5px;
    padding: 0;
  }
  .sp-card--row .sp-meta {
    /* 标题底→元信息顶约 9；卡底不留白（行间距改走行间 margin，见 StreamRow） */
    margin-top: 3px;
    padding: 0;
  }
  /* 网格卡裸图手机口径（2026-12-13）：与行卡裸图同数值——海报圆角 13、
     标题 15px 海报下 6px、元信息贴左缘无内缩（文字宽＝海报宽约 114，
     不再被白框内边距挤窄）；元信息字号维持 11 不截断口径 */
  .sp-card--grid .sp-poster {
    border-radius: 13px;
  }
  .sp-card--grid .sp-title {
    font-size: 15px;
    margin-top: 6px;
    padding: 0;
  }
  .sp-card--grid .sp-meta {
    margin-top: 2px;
    padding: 0;
  }
  /* 元信息截断方式（补遗11）：类型词（左段）与评分永不截断，只截行尾时长 */
  .sp-card--row .sp-meta__dur {
    display: inline;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  /* 手机网格卡约 114px：时长尾段不显示，只留「年份·类型·评分」完整一行；
     内边距 8→6 给四字类型（如动作冒险）留位，否则评分右缘溢出卡片被裁 */
  .sp-card--grid .sp-meta__dur {
    display: none;
  }
  .sp-card--grid .sp-title,
  .sp-card--grid .sp-meta {
    padding-left: 6px;
    padding-right: 6px;
  }
  /* 今日上线角标（补遗12）：白字裸贴海报、无底色 pill，水平居中，
     字底距海报底边 8.7（约 11px 字） */
  .sp-card--row .sp-badge {
    position: absolute;
    left: 50%;
    bottom: 8.7px;
    transform: translateX(-50%);
    z-index: 1;
    display: block;
    font-size: 11px;
    line-height: 1;
    color: #fff;
    white-space: nowrap;
    pointer-events: none;
  }
}
</style>
