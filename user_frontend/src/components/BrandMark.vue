<script setup lang="ts">
import { useId } from 'vue'

/**
 * Aetrix 品牌标（2026-12-10 定稿）：彩虹三角＋熊猫吉祥物。
 * 三角路径与六停点彩虹渐变取自旧 BrandMark.vue 实测值，一字未改；熊猫取 bot
 * 卡吉祥物原样（脸白→#E9EEF2 竖渐变、耳 #2B2B33、眼罩、鼻、嘴、腮红），从
 * 三角左边缘后探头；三角上 115° 白光带两道（卡面 prism 同源）。
 * 旧的扁平粗体 A 已砍掉：名字交给使用处并排的站名字标（可配置站名），mark
 * 只留三角＋熊猫——小尺寸下 A＋三角＋熊猫三样挤在一起全糊掉。
 *
 * variant="play"：简化版 icon（设计稿 logo-icon）——砍嘴、腮红、白眼点，脸
 * 描边 2.5；供会员卡右上 24×23 用，16–32px 下熊猫仍可辨认（白脸＋两黑点）。
 * 设计稿称 play 变体不跟也行，但会员卡是用户点名的「卡片 logo」落点，故跟
 * 新版走简化 icon；后端状态卡右上角仍是纯三角（paidcard.go，不动渲染管线）。
 *
 * 深浅描边走 CSS（不用 useTheme：本组件遍布全站，调 useTheme 会在每次挂载
 * 重复 init/dispose 主题监听）：缺省深色描白边（防黑耳融进深底），
 * html[data-theme="light"] 时耳无描边、脸描边深灰 .30（设计稿深浅两套原值）。
 * 矢量母版同源文件：public/icons/logo-mark-light.svg、logo-mark-dark.svg、
 * public/favicon.svg（dark icon＋圆角深底）。
 * 渐变/clip/脸渐变 id 必须每实例唯一：同页多个本组件时 url(#id) 只认文档中
 * 第一个，若第一个恰在 display:none 子树里（如响应式隐藏的导航），其余实例
 * 的填充会失效。
 *
 * spin：彩虹渐变 6s 匀速旋转（友站 prism-icon 的 conic 旋转口径，2026-11-18
 * 官网首屏对齐）——本标是 SVG 线性渐变、无 CSS conic 对应件，以 SMIL
 * animateTransform 旋转渐变向量实现等效观感；默认关，仅官网首屏的导航标
 * 显式开启，减动效时由使用处不传 spin 降级（SMIL 不吃 CSS animation:none）。
 */
withDefaults(defineProps<{ variant?: 'full' | 'play'; spin?: boolean }>(), { variant: 'full', spin: false })
const uid = useId().replace(/[^a-zA-Z0-9-]/g, '')
const gradId = `brandmark-rainbow-${uid}`
const faceId = `brandmark-face-${uid}`
const clipId = `brandmark-tri-${uid}`
</script>

<template>
  <svg
    :class="['aetrix-brand-mark', { 'is-play': variant === 'play' }]"
    viewBox="-2 6 192 160"
    fill="none"
    aria-hidden="true"
    focusable="false"
  >
    <defs>
      <linearGradient :id="gradId" x1="0" y1="0" x2="1" y2="0">
        <animateTransform
          v-if="spin"
          attributeName="gradientTransform"
          type="rotate"
          from="0 0.5 0.5"
          to="360 0.5 0.5"
          dur="6s"
          repeatCount="indefinite"
        />
        <stop offset="0" stop-color="#ff2442" />
        <stop offset="0.25" stop-color="#ff8a1e" />
        <stop offset="0.45" stop-color="#ffcf00" />
        <stop offset="0.62" stop-color="#2ecc40" />
        <stop offset="0.8" stop-color="#2478ff" />
        <stop offset="1" stop-color="#8a2be2" />
      </linearGradient>
      <linearGradient :id="faceId" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0" stop-color="#FFFFFF" />
        <stop offset="1" stop-color="#E9EEF2" />
      </linearGradient>
      <clipPath :id="clipId">
        <path d="M71 12 L18 160 L182 68 Z" />
      </clipPath>
    </defs>
    <g transform="translate(-8,32) scale(0.8)">
      <circle class="panda-ear" cx="24" cy="26" r="11" fill="#2B2B33" />
      <circle class="panda-ear" cx="76" cy="26" r="11" fill="#2B2B33" />
      <circle class="panda-face" cx="50" cy="58" r="34" :fill="`url(#${faceId})`" />
      <ellipse cx="36" cy="56" rx="8" ry="11" transform="rotate(-18 36 56)" fill="#2B2B33" />
      <ellipse cx="64" cy="56" rx="8" ry="11" transform="rotate(18 64 56)" fill="#2B2B33" />
      <template v-if="variant === 'full'">
        <circle cx="38" cy="53" r="2.6" fill="#fff" />
        <circle cx="62" cy="53" r="2.6" fill="#fff" />
      </template>
      <ellipse cx="50" cy="70" rx="5" ry="3.6" fill="#2B2B33" />
      <template v-if="variant === 'full'">
        <path d="M50,74 q0,4 -4,4 M50,74 q0,4 4,4" stroke="#2B2B33" stroke-width="2" fill="none" stroke-linecap="round" />
        <ellipse cx="28" cy="68" rx="5" ry="3" fill="#FF9EB0" opacity=".45" />
        <ellipse cx="72" cy="68" rx="5" ry="3" fill="#FF9EB0" opacity=".45" />
      </template>
    </g>
    <path d="M71 12 L18 160 L182 68 Z" :fill="`url(#${gradId})`" />
    <g :clip-path="`url(#${clipId})`">
      <rect x="86" y="-60" width="30" height="320" fill="#ffffff" opacity="0.22" transform="rotate(25 100 100)" />
      <rect x="126" y="-60" width="12" height="320" fill="#ffffff" opacity="0.12" transform="rotate(25 100 100)" />
    </g>
  </svg>
</template>

<style scoped>
.aetrix-brand-mark {
  display: block;
  width: 100%;
  height: 100%;
}
/* 深色（缺省，无 data-theme 时）：白描边，防黑耳融进深底 */
.aetrix-brand-mark .panda-face {
  stroke: rgba(255, 255, 255, 0.28);
  stroke-width: 2;
}
.aetrix-brand-mark.is-play .panda-face {
  stroke-width: 2.5;
}
.aetrix-brand-mark .panda-ear {
  stroke: rgba(255, 255, 255, 0.3);
  stroke-width: 2;
}
</style>

<style>
/* 浅色（html[data-theme="light"]）：耳无描边、脸描边深灰 .30 */
html[data-theme="light"] .aetrix-brand-mark .panda-face {
  stroke: rgba(43, 43, 51, 0.3);
}
html[data-theme="light"] .aetrix-brand-mark .panda-ear {
  stroke: none;
}
</style>
