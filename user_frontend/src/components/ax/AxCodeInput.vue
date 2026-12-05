<script setup lang="ts">
/**
 * AxCodeInput —— 验证码分格输入（账户面唯一形态）
 *
 * 逐格自动前进、退格回退、整段粘贴/短信自动填充自动分发、输满回调。
 * 位数走 length 配置（各流程按后端实际位数传，不写死在组件里）。
 * 格面照账户面既有输入口径：高 48、圆角 8（--paper-r-sm）、纸面底＋线框，
 * 聚焦边框转 --ink。modelValue 是拼好的整串，父级校验/提交口径不变。
 */
import { computed, ref, watch } from 'vue'

const props = withDefaults(
  defineProps<{
    modelValue: string
    /** 位数（后端实际位数，缺省 6） */
    length?: number
    disabled?: boolean
    /** 只收数字（验证码缺省 true） */
    numeric?: boolean
    ariaLabel?: string
  }>(),
  { length: 6, disabled: false, numeric: true, ariaLabel: '验证码' },
)

const emit = defineEmits<{
  'update:modelValue': [value: string]
  complete: [value: string]
}>()

const cells = ref<string[]>(Array.from({ length: props.length }, (_, i) => props.modelValue[i] ?? ''))
const inputs = ref<(HTMLInputElement | null)[]>([])

const joined = computed(() => cells.value.join(''))

watch(
  () => props.modelValue,
  (v) => {
    if (v === joined.value) return
    cells.value = Array.from({ length: props.length }, (_, i) => v[i] ?? '')
  },
)

function sanitize(raw: string): string {
  const cleaned = props.numeric ? raw.replace(/\D/g, '') : raw.replace(/\s/g, '')
  return cleaned.slice(0, props.length)
}

function publish() {
  const v = joined.value
  emit('update:modelValue', v)
  if (v.length === props.length) emit('complete', v)
}

function focusCell(index: number) {
  const el = inputs.value[Math.max(0, Math.min(props.length - 1, index))]
  el?.focus()
  el?.select()
}

/** 从 index 格起写入一串字符（单字输入、多字粘贴、自动填充共用） */
function distribute(index: number, raw: string) {
  const chars = sanitize(raw)
  if (!chars) {
    cells.value[index] = ''
    publish()
    return
  }
  const next = [...cells.value]
  let cursor = index
  for (const ch of chars) {
    if (cursor >= props.length) break
    next[cursor] = ch
    cursor += 1
  }
  // 单字输入时不清空后续格；整段写入则以写入段为准，后段残留清掉防拼错
  if (chars.length > 1) {
    for (let i = cursor; i < props.length; i++) next[i] = ''
  }
  cells.value = next
  publish()
  focusCell(Math.min(cursor, props.length - 1))
}

function onInput(index: number, event: Event) {
  const el = event.target as HTMLInputElement
  distribute(index, el.value)
  // distribute 改的是数据，输入框显示由 :value 绑定回写；多字时强制同步
  el.value = cells.value[index] ?? ''
}

function onKeydown(index: number, event: KeyboardEvent) {
  if (event.key === 'Backspace') {
    event.preventDefault()
    if (cells.value[index]) {
      cells.value[index] = ''
      publish()
    } else if (index > 0) {
      cells.value[index - 1] = ''
      publish()
      focusCell(index - 1)
    }
  } else if (event.key === 'Delete') {
    cells.value[index] = ''
    publish()
  } else if (event.key === 'ArrowLeft') {
    event.preventDefault()
    focusCell(index - 1)
  } else if (event.key === 'ArrowRight') {
    event.preventDefault()
    focusCell(index + 1)
  } else if (event.key === 'Home') {
    event.preventDefault()
    focusCell(0)
  } else if (event.key === 'End') {
    event.preventDefault()
    focusCell(props.length - 1)
  }
}

function onPaste(index: number, event: ClipboardEvent) {
  const text = event.clipboardData?.getData('text') ?? ''
  if (!text) return
  event.preventDefault()
  distribute(index, text)
}

function onFocus(index: number) {
  inputs.value[index]?.select()
}
</script>

<template>
  <div class="ax-code" role="group" :aria-label="ariaLabel">
    <input
      v-for="i in length"
      :key="i"
      :ref="(el) => { inputs[i - 1] = el as HTMLInputElement | null }"
      class="ax-code__cell"
      type="text"
      :value="cells[i - 1]"
      :disabled="disabled"
      :inputmode="numeric ? 'numeric' : 'text'"
      :autocomplete="i === 1 ? 'one-time-code' : 'off'"
      :aria-label="`${ariaLabel}第 ${i} 位`"
      @input="onInput(i - 1, $event)"
      @keydown="onKeydown(i - 1, $event)"
      @paste="onPaste(i - 1, $event)"
      @focus="onFocus(i - 1)"
    />
  </div>
</template>

<style scoped>
.ax-code {
  display: flex;
  gap: 8px;
}
.ax-code__cell {
  flex: 1 1 0;
  min-width: 0;
  height: 48px;
  padding: 0;
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: var(--paper-r-sm, 8px);
  color: var(--ink);
  font-size: 18px;
  font-weight: 600;
  text-align: center;
  outline: none;
  box-sizing: border-box;
  caret-color: var(--ink);
}
.ax-code__cell:focus {
  border-color: var(--ink);
}
.ax-code__cell:focus-visible {
  outline: 2px solid var(--ink);
  outline-offset: 1px;
}
.ax-code__cell:disabled {
  opacity: 0.55;
}
</style>
