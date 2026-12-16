<script setup lang="ts">
/**
 * 空状态：柔色图标盘 + 一句话 + 灰色说明 + 可选操作。
 * Bento 全盘口径（2026-12-16）：图标盘从圆形改成 18px 圆角的方块（与卡片同族），
 * 底走 --bx-fill，边只留发丝；标题与卡片标题同阶，说明文字收窄到 46ch。
 * compact：嵌在卡片 / 表格里用（上下留白收小）。用法见 ./README.md。
 */
withDefaults(
  defineProps<{
    title: string
    description?: string
    /** lucide 组件本身；不传就不显示图标 */
    icon?: unknown
    compact?: boolean
  }>(),
  { description: '', icon: undefined, compact: false },
)
</script>

<template>
  <div class="au-empty-state" :class="{ 'is-compact': compact }" role="status">
    <span v-if="icon" class="au-empty-state__icon">
      <component :is="icon" :size="compact ? 18 : 22" />
    </span>
    <p class="au-empty-state__title">{{ title }}</p>
    <p v-if="description || $slots.description" class="au-empty-state__desc">
      <slot name="description">{{ description }}</slot>
    </p>
    <div v-if="$slots.actions" class="au-empty-state__actions">
      <slot name="actions" />
    </div>
  </div>
</template>

<style scoped>
.au-empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  padding: 46px 16px;
  text-align: center;
  color: var(--bx-text-3);
}

.au-empty-state.is-compact { padding: 22px 12px; }

.au-empty-state__icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 52px;
  height: 52px;
  margin-bottom: 8px;
  border-radius: 18px;
  border: 1px solid var(--bx-line);
  background: var(--bx-fill);
  color: var(--bx-text-2);
}

.is-compact .au-empty-state__icon { width: 40px; height: 40px; margin-bottom: 4px; border-radius: 14px; }

.au-empty-state__title {
  margin: 0;
  font-size: var(--ax-fs-lead);
  font-weight: 700;
  letter-spacing: -0.01em;
  color: var(--bx-text-1);
}

.is-compact .au-empty-state__title { font-size: var(--ax-fs-aux); }

.au-empty-state__desc {
  margin: 0;
  max-width: 46ch;
  font-size: var(--ax-fs-aux);
  line-height: 1.6;
  color: var(--bx-text-3);
}

.au-empty-state__actions {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
  justify-content: center;
  margin-top: 10px;
}

.au-empty-state__actions :deep(.el-button) { border-radius: 999px; }
</style>
