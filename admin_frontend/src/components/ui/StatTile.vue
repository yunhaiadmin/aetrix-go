<script setup lang="ts">
/**
 * 数据瓦片（Bento 全盘口径 · 2026-12-16）：小标签 + 大数字 + 一行脚注，可整块点进明细页。
 * 卡面与 SectionCard 同一材质（--bx-card 实心 + 发丝线 + 18px 圆角），悬停抬 1px；
 * 数字一律 tabular-nums，图标坐在一块柔色徽章里。
 *
 * 配色口径：数字一律走正文色，**颜色只用来提示「有没有要看的」**——
 * tone=warn / danger 时数字与图标染警示色、描边加一档；ok / info 只染图标。
 * tone=accent 是「主 KPI」档：整块换成总览页那块暖黄油（--bx-butter / 墨字），
 * 一页最多一块（比如今日营收 / 累计营收），用来给顶部 KPI 网格定主次。
 * 传 to 就渲染成 RouterLink，否则是静态 div。用法见 ./README.md。
 */
import { computed } from 'vue'
import { RouterLink, type RouteLocationRaw } from 'vue-router'

const props = withDefaults(
  defineProps<{
    label: string
    value: string | number
    /** 跟在数字后面的小字（「台 · 可用 2」「/ 120」） */
    suffix?: string
    /** 数字下面的一行脚注，允许换行 */
    hint?: string
    /** 标签前的图标（lucide 组件本身） */
    icon?: unknown
    tone?: 'plain' | 'ok' | 'info' | 'warn' | 'danger' | 'accent'
    /** 点进去的明细页（带筛选的深链也行，如 /tickets?status=open） */
    to?: RouteLocationRaw
    /** 大号图标布局：图标放左侧方块里（仪表盘顶部 KPI 用） */
    layout?: 'stack' | 'icon-left'
    /** 悬停提示 */
    title?: string
  }>(),
  { suffix: '', hint: '', icon: undefined, tone: 'plain', to: undefined, layout: 'stack', title: undefined },
)

const tag = computed(() => (props.to ? RouterLink : 'div'))
</script>

<template>
  <component
    :is="tag"
    :to="to"
    class="au-stat"
    :class="[`tone-${tone}`, `layout-${layout}`, { 'is-link': !!to }]"
    :title="title"
  >
    <span v-if="icon && layout === 'icon-left'" class="au-stat__badge">
      <component :is="icon" :size="16" />
    </span>
    <span class="au-stat__body">
      <span class="au-stat__label">
        <span v-if="icon && layout === 'stack'" class="au-stat__chip">
          <component :is="icon" :size="12" />
        </span>
        {{ label }}
        <slot name="label-extra" />
      </span>
      <span class="au-stat__value">
        <slot name="value">{{ value }}</slot><span v-if="suffix" class="au-stat__suffix">{{ suffix }}</span>
      </span>
      <span v-if="hint || $slots.hint" class="au-stat__hint">
        <slot name="hint">{{ hint }}</slot>
      </span>
    </span>
  </component>
</template>

<style scoped>
.au-stat {
  position: relative;
  display: flex;
  align-items: flex-start;
  gap: 12px;
  min-width: 0;
  min-height: 104px;
  padding: 15px 16px 14px;
  overflow: hidden;
  background: var(--bx-card);
  border: 1px solid var(--bx-line);
  border-radius: 18px;
  box-shadow: var(--bx-card-rest);
  color: var(--bx-text-1);
  text-decoration: none;
  transition: border-color 180ms ease, box-shadow 180ms ease, transform 180ms ease;
}

/* 悬停：抬 1px + 一层柔影（瓦片是「可以拿起来看」的一小块，抬升只给它） */
@media (hover: hover) and (pointer: fine) {
  .au-stat.is-link:hover,
  .au-stat:hover {
    transform: translateY(-1px);
    border-color: var(--au-glass-border-hover);
    box-shadow: var(--bx-card-rest), var(--bx-card-hover);
  }
}

.au-stat.is-link { cursor: pointer; }
.au-stat.is-link:focus-visible { outline: 2px solid var(--bx-butter); outline-offset: 2px; }

.au-stat__badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 34px;
  height: 34px;
  flex: 0 0 34px;
  border-radius: 11px;
  background: var(--bx-fill-2);
  color: var(--bx-text-2);
}

.au-stat__body { display: flex; flex-direction: column; min-width: 0; flex: 1; }

.au-stat__label {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: var(--ax-fs-micro);
  font-weight: 700;
  letter-spacing: 0.03em;
  color: var(--bx-text-3);
}

/* 标签内的小图标：一颗 16px 的柔色圆点，不让图标与文字平铺争视线 */
.au-stat__chip {
  display: inline-grid;
  place-items: center;
  width: 17px;
  height: 17px;
  flex: none;
  border-radius: 6px;
  background: var(--bx-fill-2);
  color: var(--bx-text-2);
}

.au-stat__value {
  margin-top: 7px;
  font-size: 30px;
  font-weight: 900;
  line-height: 1.05;
  letter-spacing: -0.035em;
  font-variant-numeric: tabular-nums;
  color: var(--bx-text-1);
  overflow-wrap: anywhere;
}

.au-stat__suffix {
  margin-left: 5px;
  font-size: var(--ax-fs-aux);
  font-weight: 650;
  letter-spacing: 0;
  color: var(--bx-text-2);
}

.au-stat__hint {
  margin-top: 6px;
  font-size: var(--ax-fs-micro);
  line-height: 1.45;
  color: var(--bx-text-3);
  overflow-wrap: anywhere;
}

/* 状态包：颜色只用来提示「有没有要看的」，不当装饰 */
.tone-ok .au-stat__badge,
.tone-ok .au-stat__chip { color: var(--bx-mint); background: var(--bx-mint-soft); }
.tone-info .au-stat__badge,
.tone-info .au-stat__chip { color: var(--bx-sky); background: var(--bx-sky-soft); }
.au-stat.tone-warn { border-color: rgba(251, 191, 36, 0.32); }
.tone-warn .au-stat__value { color: var(--bx-amber); }
.tone-warn .au-stat__badge,
.tone-warn .au-stat__chip { color: var(--bx-amber); background: var(--bx-amber-soft); }
.au-stat.tone-danger { border-color: rgba(251, 113, 133, 0.32); }
.tone-danger .au-stat__value { color: var(--bx-coral); }
.tone-danger .au-stat__badge,
.tone-danger .au-stat__chip { color: var(--bx-coral); background: var(--bx-coral-soft); }

/* ---------- 主 KPI：整块暖黄油（总览「今日营收」同一块料） ---------- */
.au-stat.tone-accent {
  background: var(--bx-butter);
  border-color: transparent;
  color: var(--bx-butter-ink);
  box-shadow: 0 16px 34px -24px rgba(247, 217, 91, 0.9);
}
.au-stat.tone-accent:hover {
  box-shadow: 0 20px 40px -22px rgba(247, 217, 91, 1);
}
.tone-accent .au-stat__label { color: rgba(21, 18, 5, 0.72); }
.tone-accent .au-stat__value { color: var(--bx-butter-ink); }
.tone-accent .au-stat__suffix,
.tone-accent .au-stat__hint { color: rgba(21, 18, 5, 0.7); }
.tone-accent .au-stat__badge,
.tone-accent .au-stat__chip { background: rgba(21, 18, 5, 0.12); color: var(--bx-butter-ink); }

@media (max-width: 640px) {
  .au-stat { padding: 12px 13px; min-height: 92px; gap: 9px; border-radius: 16px; }
  .au-stat__value { font-size: 25px; margin-top: 5px; }
  .au-stat__badge { width: 30px; height: 30px; flex-basis: 30px; }
  .au-stat__hint { margin-top: 4px; }
}
</style>
