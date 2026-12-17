<script setup lang="ts">
/**
 * Bento 右侧滑出面板（v3 · 2026-12-15）
 *
 * 工单 / 求片这类高频子页的「点行看详情，就地把事办完」不再各弹一个居中大框：
 * 统一从右侧滑出一块 Bento 面板，版式与总览右列、用户 360° 画像同一套语言
 * （暖黄油高亮、卡片边、胶囊标签），宽度按内容定，手机上铺满整屏。
 *
 * 约定：
 *   - 遮罩 + 面板都 Teleport 到 body（壳是 overflow:hidden，留在壳里会被裁）；
 *   - Esc 关闭、点遮罩关闭、`J / K` 由页面自己处理（面板只负责 Esc，且在
 *     input / textarea 里打字时不抢键）；
 *   - 焦点循环用 useFocusTrap（手写浮层没有 el-drawer 自带的 trap）；
 *   - 打开时锁 body 滚动，关掉恢复原样。
 */
import { computed, onBeforeUnmount, watch, ref } from 'vue'
import { ArrowLeft, X } from 'lucide-vue-next'
import { useFocusTrap } from '@/composables/useFocusTrap'
import { lockAdminScroll } from '@/utils/overlayScrollLock'

const props = withDefaults(
  defineProps<{
    modelValue: boolean
    /** 面板主标题（也可用 #title 插槽） */
    title?: string
    /** 标题上方的小眉题：中心名 · 动作 */
    eyebrow?: string
    /** 面板宽度（桌面）：默认 520px，手机上始终整宽 */
    width?: string
    /** 无障碍名称；缺省用 title */
    label?: string
  }>(),
  { title: '', eyebrow: '', width: '520px', label: '' },
)

const emit = defineEmits<{
  (e: 'update:modelValue', value: boolean): void
  /** 关闭（含 Esc / 点遮罩 / 点 X）：页面据此收掉选中行 */
  (e: 'close'): void
}>()

const panelRef = ref<HTMLElement | null>(null)
const open = computed(() => props.modelValue)
useFocusTrap(panelRef, open)

const ariaLabel = computed(() => props.label || props.title || '详情')

function close() {
  emit('update:modelValue', false)
  emit('close')
}

/** 打字时不抢键：输入框里的 Esc / 方向键交给输入控件自己 */
function isTypingTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el || !el.tagName) return false
  return el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable
}

function onWindowKey(e: KeyboardEvent) {
  if (!open.value) return
  if (e.key !== 'Escape') return
  if (isTypingTarget(e.target)) return
  // 确认框 / 提示框开着时把 Esc 让给弹层（它自己会关）
  if (document.querySelector('.el-overlay-message-box, .el-message-box')) return
  e.preventDefault()
  e.stopPropagation()
  close()
}

/** 打开时锁住壳的滚动容器并记住列表位置（只锁不加内边距：覆盖层不挤压布局） */
let releaseScroll: (() => void) | null = null

function releaseLock() {
  releaseScroll?.()
  releaseScroll = null
  window.removeEventListener('keydown', onWindowKey)
}

watch(open, (v) => {
  if (v) {
    window.addEventListener('keydown', onWindowKey)
    releaseScroll = lockAdminScroll()
  } else {
    releaseLock()
  }
})

onBeforeUnmount(releaseLock)
</script>

<template>
  <Teleport to="body">
    <div v-if="modelValue" class="bx-panel-mask" @click.self="close">
      <aside
        ref="panelRef"
        class="bx-panel"
        role="dialog"
        aria-modal="true"
        :aria-label="ariaLabel"
        :style="{ '--bx-panel-w': width }"
      >
        <header class="bx-panel-head">
          <button type="button" class="bx-panel-back" aria-label="返回列表" @click="close">
            <ArrowLeft :size="16" />
            <span>返回</span>
          </button>
          <div class="bx-panel-heading">
            <span v-if="eyebrow" class="bx-panel-eyebrow">{{ eyebrow }}</span>
            <h2 class="bx-panel-title">
              <slot name="title">{{ title }}</slot>
            </h2>
          </div>
          <slot name="head-extra" />
          <button type="button" class="bx-panel-x" aria-label="关闭面板" @click="close">
            <X :size="16" />
          </button>
        </header>

        <div class="bx-panel-body">
          <slot />
        </div>

        <footer v-if="$slots.footer" class="bx-panel-foot">
          <slot name="footer" />
        </footer>
      </aside>
    </div>
  </Teleport>
</template>

<style scoped>
.bx-panel-mask {
  position: fixed;
  inset: 0;
  z-index: var(--z-modal);
  display: flex;
  align-items: stretch;
  justify-content: flex-end;
  background: var(--au-scrim);
}

.bx-panel {
  position: relative;
  display: flex;
  flex-direction: column;
  width: min(var(--bx-panel-w, 520px), 100%);
  height: 100%;
  max-height: 100dvh;
  border-left: 1px solid var(--bx-line);
  background: var(--bx-card);
  color: var(--bx-text-1);
  box-shadow: -28px 0 70px -40px rgba(0, 0, 0, 0.85);
  animation: bx-panel-in 200ms cubic-bezier(0.22, 0.9, 0.3, 1) both;
}

@keyframes bx-panel-in {
  from { transform: translateX(18px); }
  to { transform: none; }
}

.bx-panel-head {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 16px 16px 12px;
  border-bottom: 1px solid var(--bx-line);
}

.bx-panel-heading { flex: 1; min-width: 0; }

/* 手机底部抽屉的「返回」按钮：桌面右侧滑出面板沿用右上角 ✕ */
.bx-panel-back {
  display: none;
  flex: none;
  align-items: center;
  gap: 4px;
  height: 34px;
  padding: 0 12px 0 9px;
  border: 1px solid var(--bx-line);
  border-radius: 999px;
  background: var(--bx-fill);
  color: var(--bx-text-1);
  font-family: inherit;
  font-size: var(--ax-fs-aux-sm);
  font-weight: 700;
  cursor: pointer;
}
.bx-panel-back:active { transform: scale(0.97); }
.bx-panel-back:focus-visible { outline: 2px solid var(--bx-butter); outline-offset: 2px; }

.bx-panel-eyebrow {
  display: block;
  margin-bottom: 3px;
  color: var(--bx-amber);
  font-size: var(--ax-fs-micro);
  font-weight: 800;
  letter-spacing: 0.04em;
}
html[data-theme='light'] .bx-panel-eyebrow { color: var(--bx-amber-deep); }

.bx-panel-title {
  margin: 0;
  font-size: var(--ax-fs-caption);
  font-weight: 800;
  line-height: 1.4;
  overflow-wrap: anywhere;
}

.bx-panel-x {
  flex: none;
  display: grid;
  place-items: center;
  width: 28px;
  height: 28px;
  border: 1px solid var(--bx-line);
  border-radius: 9px;
  background: transparent;
  color: var(--bx-text-3);
  cursor: pointer;
  transition: color 140ms ease, border-color 140ms ease;
}
.bx-panel-x:hover { color: var(--bx-text-1); border-color: rgba(255, 255, 255, 0.2); }
.bx-panel-x:focus-visible { outline: 2px solid var(--bx-butter); outline-offset: 2px; }
html[data-theme='light'] .bx-panel-x:hover { border-color: rgba(15, 23, 42, 0.22); }

.bx-panel-body {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  padding: 14px 16px 18px;
}

.bx-panel-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 12px 16px;
  border-top: 1px solid var(--bx-line);
  background: var(--bx-fill);
}

/* 手机 / 窄屏（≤900px）：与 BxDeck 同一套底部抽屉——顶部留一条遮罩可点，
   标题栏带「返回」，底栏预留 iOS 安全区。 */
@media (max-width: 900px) {
  .bx-panel-mask {
    align-items: flex-end;
    justify-content: center;
  }
  .bx-panel {
    width: 100%;
    height: auto;
    max-height: calc(100vh - 44px);
    max-height: calc(100dvh - 44px);
    border-left: 0;
    border-top: 1px solid var(--bx-line);
    border-radius: 22px 22px 0 0;
    box-shadow: 0 -24px 60px -30px rgba(0, 0, 0, 0.85);
    animation: bx-panel-sheet-in 280ms cubic-bezier(0.22, 1, 0.36, 1) both;
  }
  .bx-panel-back { display: inline-flex; }
  .bx-panel-head {
    align-items: center;
    padding-top: calc(14px + env(safe-area-inset-top));
  }
  .bx-panel-body { padding-bottom: calc(18px + env(safe-area-inset-bottom)); }
  .bx-panel-foot { padding-bottom: calc(12px + env(safe-area-inset-bottom)); }
}

@keyframes bx-panel-sheet-in {
  from { transform: translateY(100%); }
  to { transform: translateY(0); }
}

@media (prefers-reduced-motion: reduce) {
  .bx-panel { animation: none; }
}
</style>
