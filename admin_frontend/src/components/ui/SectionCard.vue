<script setup lang="ts">
/**
 * 区块卡片（Bento 全盘口径 · 2026-12-16）：实心 Bento 卡面（--bx-card）+ 发丝线 +
 * 22px 圆角 + 顶缘一道内高光，头部下沿一条从中间渐隐的分割线（呼吸感）。
 * 材质与总览页的 .bx-cardpad 同一套令牌，页面不再出现「玻璃卡 + 实色卡」两种底。
 *
 * - 标题行：图标徽章（柔色方块）+ 标题 + 灰色 meta（「近 7 天」之类）+ 右侧 actions 插槽
 * - tone="accent"：暖黄油描边，给「需要注意」的块用
 * - flush：内容区不留内边距（里面直接放 el-table / 列表时用，表格自己有单元格内距）
 * 用法见 ./README.md；props / slots 与旧版逐字兼容（title / meta / icon / description /
 * tone / flush / as / id + title / actions / footer 插槽），46 个页面的调用一行未改。
 */
withDefaults(
  defineProps<{
    title?: string
    /** 标题后的灰色小字：时间范围、计数、口径 */
    meta?: string
    /** 标题前的图标（传 lucide-vue-next 组件本身） */
    icon?: unknown
    /** 标题下的一行说明 */
    description?: string
    tone?: 'default' | 'accent'
    /** 内容区去掉内边距（放表格 / 贴边列表） */
    flush?: boolean
    /** 根元素标签：独立区块用 section，列表里的卡片可用 div / article */
    as?: string
    /** 根元素 id：页内锚点导航用 */
    id?: string
  }>(),
  { title: '', meta: '', icon: undefined, description: '', tone: 'default', flush: false, as: 'section', id: undefined },
)
</script>

<template>
  <component :is="as" :id="id || undefined" class="au-section" :class="[`is-${tone}`, { 'is-flush': flush }]">
    <header v-if="title || $slots.title || $slots.actions" class="au-section__head">
      <div class="au-section__heading">
        <h3 class="au-section__title">
          <span v-if="icon" class="au-section__badge">
            <component :is="icon" :size="14" />
          </span>
          <slot name="title">{{ title }}</slot>
          <span v-if="meta" class="au-section__meta">{{ meta }}</span>
        </h3>
        <p v-if="description" class="au-section__desc">{{ description }}</p>
      </div>
      <div v-if="$slots.actions" class="au-section__actions">
        <slot name="actions" />
      </div>
    </header>
    <div class="au-section__body">
      <slot />
    </div>
    <footer v-if="$slots.footer" class="au-section__foot">
      <slot name="footer" />
    </footer>
  </component>
</template>

<style scoped>
.au-section {
  position: relative;
  min-width: 0;
  background: var(--bx-card);
  border: 1px solid var(--bx-line);
  border-radius: 22px;
  box-shadow: var(--bx-card-rest);
  transition: border-color 180ms ease, box-shadow 180ms ease;
}

/* 顶缘内高光：一道 1px 的亮边压在卡面上沿，实体感来自这里而不是重阴影 */
.au-section::before {
  content: '';
  position: absolute;
  inset: 0 0 auto;
  height: 1px;
  border-radius: inherit;
  pointer-events: none;
  background: linear-gradient(90deg, transparent, rgba(255, 255, 255, 0.14) 22%, rgba(255, 255, 255, 0.03) 62%, transparent);
}

html[data-theme='light'] .au-section::before {
  background: linear-gradient(90deg, transparent, rgba(255, 255, 255, 0.9) 22%, rgba(255, 255, 255, 0.35) 62%, transparent);
}

@media (hover: hover) and (pointer: fine) {
  .au-section:hover {
    border-color: var(--au-glass-border-hover);
    box-shadow: var(--bx-card-rest), var(--bx-card-hover);
  }
}

.au-section.is-accent {
  border-color: rgba(251, 191, 36, 0.34);
}

html[data-theme='light'] .au-section.is-accent { border-color: rgba(180, 122, 5, 0.3); }

.au-section__head {
  position: relative;
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  padding: 15px 20px 13px;
}

/* 头部下沿分割线：中间实、两端渐隐，卡片因此有「呼吸」而不是一刀切 */
.au-section__head::after {
  content: '';
  position: absolute;
  left: 20px;
  right: 20px;
  bottom: 0;
  height: 1px;
  pointer-events: none;
  background: linear-gradient(90deg, var(--bx-line) 0%, var(--bx-line-soft) 55%, transparent 100%);
}

.au-section__heading { min-width: 0; }

.au-section__title {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 0;
  font-size: var(--ax-fs-caption);
  font-weight: 750;
  letter-spacing: -0.01em;
  color: var(--bx-text-1);
}

/* 标题图标：柔色方块徽章（Bento 里小图标都坐在一块底色上，不与文字平铺） */
.au-section__badge {
  display: inline-grid;
  place-items: center;
  width: 24px;
  height: 24px;
  flex: none;
  border-radius: 8px;
  background: var(--bx-fill-2);
  color: var(--bx-text-2);
}

.au-section.is-accent .au-section__badge {
  background: var(--bx-amber-soft);
  color: var(--bx-amber);
}

html[data-theme='light'] .au-section.is-accent .au-section__badge { color: var(--bx-amber-ink); }

.au-section__meta {
  font-size: var(--ax-fs-micro);
  font-weight: 500;
  color: var(--bx-text-3);
  font-variant-numeric: tabular-nums;
}

.au-section__desc {
  margin: 5px 0 0;
  font-size: var(--ax-fs-aux-sm);
  line-height: 1.6;
  color: var(--bx-text-3);
}

.au-section__actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.au-section__body { padding: 16px 20px 18px; }
/* flush：表格 / 贴边列表自己带内距，卡片不再补一层 */
.au-section.is-flush .au-section__body { padding: 0; }

.au-section__foot {
  padding: 12px 20px;
  border-top: 1px solid var(--bx-line-soft);
  font-size: var(--ax-fs-aux-sm);
  color: var(--bx-text-3);
}

@media (max-width: 640px) {
  .au-section { border-radius: 18px; }
  .au-section__head { padding: 13px 15px 11px; }
  .au-section__head::after { left: 15px; right: 15px; }
  .au-section__body { padding: 14px 15px 15px; }
  .au-section.is-flush .au-section__body { padding: 0; }
  .au-section__foot { padding: 10px 15px; }
}
</style>
