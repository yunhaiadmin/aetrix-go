<script setup lang="ts">
/**
 * AxCopyButton —— 复制按钮（全站复制反馈唯一形态）
 *
 * 复制走 useClipboard 唯一切口（安全上下文直写 + execCommand 兜底 +
 * 统一 toast），本组件只负责按钮本体的成功反馈：
 * - 图标区：复制图标在成功瞬间缩没（scale .35s 弹簧 / opacity .2s），
 *   对勾随后描出（dash .35s + .1s 延迟）；参数按微交互量测口径；
 * - 文字区（给了 doneText 时）：上下滚动交换（.4s 弹簧 / opacity .25s）；
 * - 成功态停留 1600ms 后复原；失败不进成功态（toast 已由封装报错）。
 * 外部 class 透传到根 button，各页原有尺寸/配色 class 继续生效。
 */
import { onBeforeUnmount, ref } from 'vue'
import { Check, Copy } from 'lucide-vue-next'
import { useClipboard } from '@/composables/useClipboard'

const props = withDefaults(
  defineProps<{
    /** 要复制的文本，或返回文本的函数（点时才求值） */
    text: string | (() => string | null | undefined)
    /** 给 toast 看的名目（「XX 已复制」） */
    label?: string
    /** 成功态文字；不传则只变图标、不换文字 */
    doneText?: string
    /** 是否渲染图标区 */
    icon?: boolean
    /** 只要图标不要文字（图标钮形态） */
    iconOnly?: boolean
    /** 图标尺寸 */
    iconSize?: number
    disabled?: boolean
    /** 静默：走底层 writeToClipboard 不出 toast，反馈全靠按钮本体 + copied 事件 */
    silent?: boolean
    /** 复制前校验：返回 false 中止（页面在钩子里给提示，如“暂无可复制的链接”） */
    guard?: () => boolean
  }>(),
  { label: '内容', icon: true, iconOnly: false, iconSize: 15, disabled: false, silent: false },
)

const emit = defineEmits<{ copied: [ok: boolean] }>()

const { copy, writeToClipboard } = useClipboard()
const done = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined

async function onClick() {
  if (props.disabled || done.value) return
  if (props.guard && !props.guard()) return
  const text = typeof props.text === 'function' ? props.text() : props.text
  if (!text) return
  const ok = props.silent ? (await writeToClipboard(text)).ok : await copy(text, props.label)
  emit('copied', ok)
  if (!ok) return
  done.value = true
  clearTimeout(timer)
  timer = setTimeout(() => {
    done.value = false
  }, 1600)
}

onBeforeUnmount(() => clearTimeout(timer))
</script>

<template>
  <button type="button" class="ax-copy" :class="{ 'ax-copy--done': done }" :disabled="disabled" @click="onClick">
    <span v-if="icon" class="ax-copy__icons" aria-hidden="true">
      <Copy class="ax-copy__icon ax-copy__icon--copy" :size="iconSize" />
      <svg class="ax-copy__icon ax-copy__icon--check" :width="iconSize" :height="iconSize" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
        <path pathLength="1" d="M20 6 9 17l-5-5" />
      </svg>
    </span>
    <span v-if="!iconOnly" class="ax-copy__swap" :class="{ 'ax-copy__swap--static': !doneText }">
      <span class="ax-copy__label"><slot /></span>
      <span v-if="doneText" class="ax-copy__label ax-copy__label--done" aria-hidden="true">{{ doneText }}</span>
    </span>
  </button>
</template>

<style scoped>
/* 布局基线走 :where 低特异性：各页原有按钮 class 的 display/尺寸/配色优先 */
:where(.ax-copy) {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 7px;
  cursor: pointer;
}
.ax-copy:disabled {
  cursor: not-allowed;
}
/* 图标叠层：两枚图标同格叠放，变形参数照量测（scale .35s 弹簧、opacity .2s） */
.ax-copy__icons {
  display: grid;
  flex: none;
}
.ax-copy__icon {
  grid-area: 1 / 1;
}
.ax-copy__icon--copy {
  transition:
    transform 0.35s cubic-bezier(0.3, 1.45, 0.5, 1),
    opacity 0.2s;
}
.ax-copy__icon--check {
  color: var(--ax-success);
  opacity: 0;
}
.ax-copy__icon--check path {
  stroke-dasharray: 1;
  stroke-dashoffset: 1;
  transition: stroke-dashoffset 0.35s cubic-bezier(0.16, 1, 0.3, 1) 0.1s;
}
.ax-copy--done .ax-copy__icon--copy {
  transform: scale(0.4);
  opacity: 0;
}
.ax-copy--done .ax-copy__icon--check {
  opacity: 1;
}
.ax-copy--done .ax-copy__icon--check path {
  stroke-dashoffset: 0;
}
/* 文字滚动交换：.4s 弹簧 / opacity .25s，行程 ±110% */
.ax-copy__swap {
  display: grid;
  overflow: hidden;
}
.ax-copy__swap--static {
  overflow: visible;
}
.ax-copy__label {
  grid-area: 1 / 1;
  white-space: nowrap;
  transition:
    translate 0.4s cubic-bezier(0.3, 1.45, 0.5, 1),
    opacity 0.25s;
}
.ax-copy__label--done {
  translate: 0 110%;
  opacity: 0;
}
.ax-copy--done .ax-copy__label:not(.ax-copy__label--done) {
  translate: 0 -110%;
  opacity: 0;
}
.ax-copy--done .ax-copy__label--done {
  translate: 0 0;
  opacity: 1;
}
@media (prefers-reduced-motion: reduce) {
  .ax-copy__icon--copy,
  .ax-copy__icon--check path,
  .ax-copy__label {
    transition: none;
  }
}
</style>
