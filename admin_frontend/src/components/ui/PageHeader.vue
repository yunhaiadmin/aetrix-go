<script setup lang="ts">
/**
 * 页头：主色小眉题 + 28px 标题 + 一行说明 + 右侧操作区。
 *
 * 顶栏已经显示了路由标题（meta.title），所以页面里的 PageHeader 通常用来写
 * **这一页在干什么**（description）和放主操作（actions 插槽）；标题可以与顶栏
 * 不同（更口语、更具体）。用法见 ./README.md。
 *
 * 眉题只在「不在中心工作区里」时画：HubWorkspace 会 provide('auHubShell')，
 * 那时中心名已经由标签条的铭牌交代过（顶栏面包屑也有），页头再写一遍就是
 * 第四遍同名——2026-12-13 精修把这一层去掉，正文因此上提一行。
 *
 * Bento 全盘口径（2026-12-16）：标题收紧字距（-0.025em）、副标题与操作钮同一基线，
 * 操作区里的按钮统一成胶囊（Bento 的按钮都是丸子形），页面头因此不再像传统后台
 * 的「左标题 + 右方块按钮」模板。
 */
import { inject } from 'vue'

withDefaults(
  defineProps<{
    /** 无衬线大标题 */
    title: string
    /** 标题上方的主色小眉题（分组名 / 「概览」之类），可省 */
    eyebrow?: string
    /** 标题下一行说明：说这一页做什么、数据口径，别超过两行 */
    description?: string
    /** 标题标签：页面主标题用 h2（顶栏已有 h1），嵌在卡片里用 h3 */
    as?: 'h1' | 'h2' | 'h3'
  }>(),
  { eyebrow: '', description: '', as: 'h2' },
)

/** 在中心标签条下面时收起眉题（中心名已在上面两处出现过） */
const inHubShell = inject('auHubShell', false)
</script>

<template>
  <header class="au-page-header" :class="{ 'is-in-hub': inHubShell }">
    <div class="au-page-header__text">
      <p v-if="eyebrow && !inHubShell" class="au-page-header__eyebrow">{{ eyebrow }}</p>
      <component :is="as" class="au-page-header__title">
        <slot name="icon" />
        {{ title }}
      </component>
      <p v-if="description || $slots.description" class="au-page-header__desc">
        <slot name="description">{{ description }}</slot>
      </p>
    </div>
    <div v-if="$slots.actions" class="au-page-header__actions">
      <slot name="actions" />
    </div>
  </header>
</template>

<style scoped>
.au-page-header {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: 14px 18px;
  flex-wrap: wrap;
  margin-bottom: 4px;
}

/* 在中心工作区里：上面已经有标签条，页头只留「标题 + 说明 + 操作」 */
.au-page-header.is-in-hub { margin-bottom: 2px; }

.au-page-header__text { min-width: 0; flex: 1 1 320px; }

/* 眉题：琥珀小字 + 字距 .1em（读完标题先知道「这是哪一块」） */
.au-page-header__eyebrow {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  margin: 0 0 8px;
  font-size: var(--ax-fs-micro);
  font-weight: 800;
  letter-spacing: 0.1em;
  color: var(--bx-amber);
}

html[data-theme='light'] .au-page-header__eyebrow { color: var(--bx-amber-ink); }

.au-page-header__eyebrow::before {
  content: '';
  width: 14px;
  height: 2px;
  border-radius: 99px;
  background: currentColor;
  opacity: 0.72;
}

.au-page-header__title {
  display: flex;
  align-items: center;
  gap: 10px;
  margin: 0;
  font-size: 27px;
  font-weight: 850;
  line-height: 1.15;
  letter-spacing: -0.025em;
  color: var(--bx-text-1);
}

.au-page-header__title :deep(svg) { color: var(--bx-text-3); flex-shrink: 0; }

.au-page-header__desc {
  margin: 7px 0 0;
  max-width: 72ch;
  font-size: var(--ax-fs-aux);
  line-height: 1.6;
  color: var(--bx-text-3);
}

.au-page-header__actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

/* 操作钮：Bento 的按钮是胶囊，页头这一排优先收成丸子形 */
.au-page-header__actions :deep(.el-button) {
  border-radius: 999px;
  margin-left: 0;
}

@media (max-width: 640px) {
  .au-page-header { gap: 12px; }
  .au-page-header.is-in-hub { margin-bottom: 2px; }
  .au-page-header__title { font-size: 23px; }
  .au-page-header__desc { font-size: var(--ax-fs-aux-sm); }
}
</style>
