<script setup lang="ts">
/**
 * CryptoBrandIcon —— 数字货币品牌图标（网络/币种标识图形，SVG
 * 路径绘制，不热链外部图片）。
 * tron＝TRON 红色碎片三角、ton＝TON 纸飞机：图形取自 Web3 Icons
 * （0xa3k5，MIT）；usdt＝泰达币绿圆白 ₮：取自 Cryptocurrency
 * Icons（Christopher Downer，CC0）；gram＝GRAM 钻石标：TON 蓝
 * 几何钻石（通用标识画法）。
 * 未收录的标识不渲染（返回 null），由调用方回落到原有首字徽标。
 */
withDefaults(defineProps<{ icon: string; size?: number }>(), { size: 24 })
</script>

<template>
  <svg
    v-if="icon === 'tron'"
    class="crypto-brand-icon"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    aria-hidden="true"
  >
    <path
      fill="#c4342b"
      fill-rule="evenodd"
      clip-rule="evenodd"
      d="M4.42 3.186a.57.57 0 0 1 .552-.17L16.876 5.93a.5.5 0 0 1 .197.092l2.422 1.767a.565.565 0 0 1 .133.773l-8.332 12.191a.563.563 0 0 1-.998-.13L4.306 3.753a.57.57 0 0 1 .114-.566M6.383 6.23l4.16 11.712l.684-6.069zm5.958 5.838l-.695 6.175l5.884-8.61zm5.72-3.93l-3.793 1.78l2.542-2.691zm-2.396-1.343L6.41 4.531l5.426 6.318z"
    />
  </svg>
  <svg
    v-else-if="icon === 'ton'"
    class="crypto-brand-icon"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    aria-hidden="true"
  >
    <path
      fill="#0088cc"
      d="m20.661 7.22l-7.846 12.494a1.058 1.058 0 0 1-1.794-.006L3.328 7.214A2.2 2.2 0 0 1 3 6.05a2.29 2.29 0 0 1 2.324-2.255h13.362C19.963 3.794 21 4.8 21 6.044c0 .413-.116.82-.339 1.175M5.218 6.8l5.723 8.826V5.912H5.816c-.592 0-.857.392-.598.89m7.84 8.826L18.783 6.8c.265-.497-.006-.89-.599-.89H13.06z"
    />
  </svg>
  <svg
    v-else-if="icon === 'usdt'"
    class="crypto-brand-icon"
    :width="size"
    :height="size"
    viewBox="0 0 32 32"
    aria-hidden="true"
  >
    <g fill="none" fill-rule="evenodd">
      <circle cx="16" cy="16" r="16" fill="#26A17B" />
      <path
        fill="#FFF"
        d="M17.922 17.383v-.002c-.11.008-.677.042-1.942.042-1.01 0-1.721-.03-1.971-.042v.003c-3.888-.171-6.79-.848-6.79-1.658s2.902-1.486 6.79-1.66v2.644c.254.018.982.061 1.988.061 1.207 0 1.812-.05 1.925-.06v-2.643c3.88.173 6.775.85 6.775 1.658 0 .81-2.895 1.485-6.775 1.657m0-3.59v-2.366h5.414V7.819H8.595v3.608h5.414v2.365c-4.4.202-7.709 1.074-7.709 2.118s3.309 1.915 7.709 2.118v7.582h3.913v-7.584c4.393-.202 7.694-1.073 7.694-2.116s-3.301-1.914-7.694-2.117"
      />
    </g>
  </svg>
  <svg
    v-else-if="icon === 'gram'"
    class="crypto-brand-icon"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    aria-hidden="true"
  >
    <path fill="#0098ea" d="M7.5 4.5h9L21 9.5 12 19.5 3 9.5Z" />
    <path fill="#ffffff" opacity="0.22" d="M7.5 4.5h9l1.8 5H5.7Z" />
    <path fill="#ffffff" opacity="0.1" d="M5.7 9.5h12.6L12 19.5Z" />
  </svg>
</template>

<style scoped>
.crypto-brand-icon {
  flex: none;
  display: block;
}
</style>
