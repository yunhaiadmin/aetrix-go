<script setup lang="ts">
/**
 * AxButton —— 胶囊按钮（说明书 2.2）
 * 主按钮：彩虹渐变边框（白名单位置）+ 白底（浅色面）/ 深色毛玻璃底（深色面）；
 * 次按钮：白底 + 1px 灰边框（深色面为透明底 + 深色边框 + 白字）；
 * 危险：红色文字按钮，不做填充；播放：白胶囊 + 实心三角 SVG 图标。
 * 只依赖 --ax-* 令牌。
 */
withDefaults(
  defineProps<{
    variant?: 'primary' | 'secondary' | 'danger' | 'play'
    /** 深色面语境（营销面/片库面） */
    dark?: boolean
    size?: 'md' | 'mid' | 'sm'
    block?: boolean
    disabled?: boolean
    type?: 'button' | 'submit'
  }>(),
  { variant: 'primary', dark: false, size: 'md', block: false, disabled: false, type: 'button' },
)
</script>

<template>
  <button
    :type="type"
    class="ax-btn"
    :class="[`ax-btn--${variant}`, `ax-btn--${size}`, { 'ax-btn--dark': dark, 'ax-btn--block': block }]"
    :disabled="disabled"
  >
    <!-- 实心三角 SVG（currentColor）：▶ 字符在移动端会被渲染成蓝色 emoji 方块，已换掉 -->
    <svg v-if="variant === 'play'" class="ax-btn__play-icon" width="11" height="12" viewBox="0 0 12 12" aria-hidden="true">
      <path d="M2 1.3v9.4c0 .8.9 1.3 1.6.9l7.2-4.7c.6-.4.6-1.4 0-1.8L3.6.4C2.9-.1 2 .5 2 1.3Z" fill="currentColor" />
    </svg>
    <slot />
  </button>
</template>

<style scoped>
.ax-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  border-radius: var(--ax-radius-pill);
  font-family: var(--ax-font-sans);
  font-weight: var(--ax-fw-semibold);
  white-space: nowrap;
  cursor: pointer;
  transition:
    opacity var(--ax-dur-ui) var(--ax-ease-standard),
    transform var(--ax-press-dur) var(--ax-ease-spring),
    background-color var(--ax-dur-base) var(--ax-ease-standard),
    box-shadow var(--ax-dur-base) var(--ax-ease-standard);
}
/* 悬浮微浮（光学材质批，2026-12-14）：主钮悬浮时抬 1px，走 --ax-ease-spring
   的微过冲；必须写在 :active 之前，按压缩放才不会被悬浮态盖回去 */
@media (hover: hover) {
  .ax-btn--primary:not(:disabled):hover {
    transform: translateY(-1px);
  }
}
/* 按压回弹（批 B 微交互，报告 §2.4）：缩放＋亮度＋时长走 --ax-press 三值；
   禁用态不触发，松手靠 spring 曲线回弹 */
.ax-btn:not(:disabled):active {
  transform: scale(var(--ax-press-scale));
  filter: brightness(var(--ax-press-brightness));
}
.ax-btn--md {
  height: 48px;
  padding: 0 26px;
  font-size: var(--ax-fs-body);
}
/* 中档 42 级（质感第二波，2026-11-18）：友站片库立即播放 146×42、
   一起看开启 265×44 均在 42–54 区间，供片库/弹层主钮用 */
.ax-btn--mid {
  height: 42px;
  padding: 0 22px;
  font-size: var(--ax-fs-body);
}
.ax-btn--sm {
  height: 38px;
  padding: 0 18px;
  font-size: var(--ax-fs-caption);
}
.ax-btn--block {
  width: 100%;
}
.ax-btn:focus-visible {
  outline: 2px solid var(--ax-l-link);
  outline-offset: 2px;
}

/* 主按钮（浅色面）：彩虹边框 + 白底 + 玻璃栈（内高光 + 柔影 + backdrop，2026-11-13 补齐）；
   批 A Check 2026-12-08：参考站主按钮为白底彩虹边框，淡彩底（--ax-rainbow-soft）改白底。
   彩虹边改双层 background（padding-box 不透明白底＋border-box 彩虹）——与
   MediaDetailView .md-btn--play 浅色版同机制，真机 iOS 已验证彩虹可见；
   旧 ::before mask-composite 环切在 iOS Safari 真机不渲染（2026-12-14 用户
   iPhone 深色详情页实拍坐实），浅色与深色面一并退役。
   写法坑（2026-12-09 最小复现）：background 简写首层不能是颜色值
   var(--ax-l-surface)（颜色只许在最后一层，整条会被丢弃），故首层写成同色渐变。 */
.ax-btn--primary {
  position: relative;
  color: var(--ax-l-text);
  border: var(--ax-rainbow-border-w) solid transparent;
  background:
    linear-gradient(var(--ax-l-surface), var(--ax-l-surface)) padding-box,
    var(--ax-rainbow) border-box;
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.65),
    var(--ax-shadow-card-l);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
}
/* 主按钮（深色面）：纯透光玻璃底 + 白字 + 玻璃栈（内高光 + 柔影）。
   1.5px 彩虹环走「border-area 只画边框区 ＋ inset 玻璃盘」两层伪元素（见下）：
   旧 ::before mask 环切在 iOS Safari 真机整条不渲染，钮边只剩灰紫暗框
   （2026-12-14 用户 iPhone 实拍；落地页首屏「免费注册」就是这颗钮）。
   模糊（backdrop-filter）仍留在钮上——真机已验证可用的用法；钮面透明，
   糊过的背景直接透出来，玻璃盘只加半透黑 tint 与顶部内高光。
   钮面也不用彩虹 border-box 铺底：半透玻璃会让彩虹在钮内晕染成色块
   （2026-11-18 返工亲验打回）。 */
.ax-btn--primary.ax-btn--dark {
  position: relative;
  /* 自成层叠上下文：负 z 伪元素只落在钮自己的底上，不会跑到页面背后；
     文字与图标（内联内容）永远压在环与盘之上 */
  z-index: 0;
  color: var(--ax-d-text);
  /* 边框归零：定位子元素的包含块是内边距盒，留 1.5px 透明边框会让环缩进、
     外面多出一圈缝；归零后环压在胶囊最外缘（浅色版仍靠边框宽画环）。 */
  border-width: 0;
  background: transparent;
  /* 外柔影走令牌（内高光已移到玻璃盘上，令牌里的 inset 那条被环与盘盖住、无害） */
  box-shadow: var(--ax-shadow-sheet);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
}
/* 环：只画在 1.5px 边框区（background-clip: border-area，iOS 18.2+/Chrome 150+），
   停点走 --ax-rainbow 不对称分布（左鲜明、向右淡出）；彩虹铺不到钮面，
   半透玻璃盘不会被晕染。老内核退回 mask 环切兜底（长手写，避开简写重置
   mask-composite 的坑）：画不出就只是少一圈环，不会糊住钮面文字。 */
.ax-btn--primary.ax-btn--dark::before {
  content: "";
  position: absolute;
  inset: 0;
  border-radius: inherit;
  border: var(--ax-rainbow-border-w) solid transparent;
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
  .ax-btn--primary.ax-btn--dark::before {
    background-clip: border-area;
    -webkit-mask-image: none;
    mask-image: none;
  }
}
/* 玻璃盘：inset 取边框宽（环宽），圆角 inherit（pill 999 对 inset 后的小胶囊
   同样按 min(w,h)/2 收敛成同心胶囊，环宽恒 1.5px）；顶部内高光随盘走 */
.ax-btn--primary.ax-btn--dark::after {
  content: "";
  position: absolute;
  inset: var(--ax-rainbow-border-w);
  border-radius: inherit;
  background: linear-gradient(var(--ax-glass-btn-d), var(--ax-glass-btn-d));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.22);
  z-index: -2;
  pointer-events: none;
}
/* 禁用态彩虹退场：环随之一并隐藏 */
.ax-btn--primary.ax-btn--dark:disabled::before {
  display: none;
}
/* 次按钮（浅色面） */
.ax-btn--secondary {
  color: var(--ax-l-text);
  border: var(--ax-border-w) solid var(--ax-l-border);
  background: var(--ax-l-surface);
}
/* 次按钮（深色面） */
.ax-btn--secondary.ax-btn--dark {
  color: var(--ax-d-text);
  border-color: var(--ax-d-border-2);
  background: transparent;
}
/* 危险：红色文字，不填充 */
.ax-btn--danger {
  color: var(--ax-danger);
  border: var(--ax-border-w) solid transparent;
  background: transparent;
  font-weight: var(--ax-fw-medium);
}
/* 播放按钮：白胶囊（片库面） */
.ax-btn--play {
  color: #000000;
  border: var(--ax-border-w) solid transparent;
  background: var(--ax-d-text);
}
.ax-btn__play-icon {
  display: block;
  flex: none;
}
/* 禁用：灰字 + 低透明度、无悬停反馈（彩虹退场） */
.ax-btn:disabled {
  color: var(--ax-l-text-3);
  border-color: var(--ax-l-border);
  background: var(--ax-l-input-bg);
  box-shadow: none;
  opacity: 0.55;
  cursor: not-allowed;
  backdrop-filter: none;
  -webkit-backdrop-filter: none;
}
.ax-btn--danger:disabled {
  background: transparent;
  border-color: transparent;
}
</style>
