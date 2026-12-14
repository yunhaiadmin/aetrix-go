<template>
  <PlayerSheet :open="open" title="字幕" variant="subtitle" @update:open="emit('update:open', $event)">
    <div class="wp-seg" role="tablist" aria-label="字幕槽位">
      <button type="button" :class="{ on: slot === 'primary' }" @click="slot = 'primary'">主字幕</button>
      <button type="button" :class="{ on: slot === 'secondary' }" @click="slot = 'secondary'">副字幕</button>
    </div>
    <!-- 副字幕不可用的明示（2026-12-14）：版本只有一条文本轨时不说清楚
         就只是「选了没反应」，这里直接讲需要第二条轨 -->
    <p v-if="slot === 'secondary' && tracks.length < 2" class="wp-hint">
      这个版本只有 {{ tracks.length }} 条文本字幕轨，副字幕需要另一条轨，现在用不了。
    </p>
    <p v-else-if="slot === 'secondary'" class="wp-hint">
      副字幕叠在画面更高处；原生解码与软解都支持双轨同显。
    </p>

    <div class="wp-list">
      <button type="button" class="wp-row" :class="{ 'wp-row--current': current === null }" @click="pick(null)">
        <!-- ✓ 在左（研究 L126；与下方轨道行同式，旧版 ✓ 在右） -->
        <span class="wp-row-main">
          <Check v-if="current === null" :size="17" class="wp-check" />
          <span v-else class="wp-check-ph" />
          关闭字幕
        </span>
      </button>
      <button
        v-for="t in tracks"
        :key="t.index"
        type="button"
        class="wp-row"
        :class="{ 'wp-row--current': current === t.index }"
        @click="pick(t.index)"
      >
        <span class="wp-row-main">
          <Check v-if="current === t.index" :size="17" class="wp-check" />
          <span v-else class="wp-check-ph" />
          {{ t.label }}
        </span>
        <span v-if="t.language" class="wp-code">{{ t.language.toUpperCase() }}</span>
      </button>
      <p v-if="tracks.length === 0" class="wp-empty">这个版本没有可用的字幕轨。</p>
    </div>

    <div class="wp-group">
      <p class="wp-label">字幕延迟</p>
      <div class="wp-stepper">
        <button type="button" aria-label="减少延迟 0.1 秒" title="提前 0.1 秒" @click="bumpDelay(-100)">−</button>
        <button
          type="button"
          class="wp-step-val"
          :title="delayMs === 0 ? '已是 0 秒，点一下归零' : '点一下归零'"
          aria-label="字幕延迟归零"
          @click="resetDelay"
        >{{ delayLabel }}</button>
        <button type="button" aria-label="增加延迟 0.1 秒" title="延后 0.1 秒" @click="bumpDelay(100)">+</button>
      </div>
      <p class="wp-hint">每次 0.1 秒；播放中按 Ctrl − / Ctrl + 同效，点中间数值归零</p>
    </div>

    <div class="wp-group">
      <p class="wp-label">字号</p>
      <div class="wp-seg">
        <button
          v-for="s in SIZES"
          :key="s.value"
          type="button"
          :class="{ on: fontSize === s.value }"
          @click="emit('update:fontSize', s.value)"
        >
          {{ s.label }}
        </button>
      </div>
    </div>
  </PlayerSheet>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { Check } from 'lucide-vue-next'
import PlayerSheet from './PlayerSheet.vue'

export interface SubtitleTrackOption {
  index: number
  label: string
  language?: string
}
export type SubtitleFontSize = 'default' | 'small' | 'medium' | 'large'

const props = defineProps<{
  open: boolean
  tracks: SubtitleTrackOption[]
  primary: number | null
  secondary: number | null
  delayMs: number
  fontSize: SubtitleFontSize
}>()
const emit = defineEmits<{
  'update:open': [boolean]
  'update:primary': [number | null]
  'update:secondary': [number | null]
  'update:delayMs': [number]
  'update:fontSize': [SubtitleFontSize]
}>()

const slot = ref<'primary' | 'secondary'>('primary')
const delayLabel = computed(() => {
  const s = props.delayMs / 1000
  if (s === 0) return '0s'
  return `${s > 0 ? '+' : ''}${s.toFixed(1)}s`
})
const current = computed(() => (slot.value === 'primary' ? props.primary : props.secondary))
const SIZES: Array<{ value: SubtitleFontSize; label: string }> = [
  { value: 'default', label: '默认' },
  { value: 'small', label: '小' },
  { value: 'medium', label: '中' },
  { value: 'large', label: '大' },
]

function pick(index: number | null): void {
  if (slot.value === 'primary') emit('update:primary', index)
  else emit('update:secondary', index)
}
function bumpDelay(delta: number): void {
  emit('update:delayMs', Math.max(-5000, Math.min(5000, props.delayMs + delta)))
}
function resetDelay(): void {
  if (props.delayMs !== 0) emit('update:delayMs', 0)
}
</script>

<style scoped>
.wp-seg {
  display: flex;
  background: rgba(255, 255, 255, 0.08);
  border-radius: 999px;
  padding: 3px;
  gap: 3px;
  margin-top: 6px;
}
.wp-seg button {
  flex: 1;
  border: none;
  background: transparent;
  color: rgba(255, 255, 255, 0.65);
  font-size: 14px;
  padding: 8px 0;
  border-radius: 999px;
  cursor: pointer;
}
.wp-seg button.on {
  /* 友站选中态为浅色玻璃 pill＋细边框（f_30s/f_60s），不是实白底黑字 */
  background: rgba(255, 255, 255, 0.16);
  border: 1px solid rgba(255, 255, 255, 0.2);
  color: #fff;
  font-weight: 600;
}
.wp-list {
  margin-top: 14px;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.wp-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  width: 100%;
  border: none;
  background: transparent;
  color: #fff;
  font-size: 16px;
  text-align: left;
  padding: 11px 10px;
  border-radius: 12px;
  cursor: pointer;
}
.wp-row:hover {
  background: rgba(255, 255, 255, 0.06);
}
/* 选中行玻璃 pill（友站 f_60s：选中行带浅色玻璃底＋细边） */
.wp-row--current {
  background: rgba(255, 255, 255, 0.1);
  border: 1px solid rgba(255, 255, 255, 0.18);
}
.wp-row-main {
  display: flex;
  align-items: center;
  gap: 8px;
}
.wp-check {
  color: #fff;
  flex: none;
}
.wp-check-ph {
  width: 17px;
  flex: none;
}
.wp-code {
  /* 友站语言码为无边框素灰字（f_60s：MAY/CHI 为素字，13px、半透明） */
  font-size: 13px;
  color: rgba(255, 255, 255, 0.5);
  border: none;
  padding: 0;
}
.wp-empty {
  color: rgba(255, 255, 255, 0.45);
  font-size: 13.5px;
  padding: 8px 10px;
  margin: 0;
}
.wp-group {
  margin-top: 18px;
}
.wp-label {
  font-size: 13px;
  color: rgba(255, 255, 255, 0.55);
  margin: 0 0 8px;
}
/* 延迟 stepper：单条轨道（与弹幕偏移同款，友站 f_60s） */
.wp-stepper {
  display: flex;
  align-items: center;
  background: rgba(255, 255, 255, 0.08);
  border-radius: 999px;
  padding: 3px;
  gap: 3px;
}
.wp-stepper button {
  flex: 1;
  height: 40px;
  border-radius: 999px;
  border: none;
  background: transparent;
  color: #fff;
  font-size: 18px;
  cursor: pointer;
}
.wp-stepper span {
  flex: 1;
  text-align: center;
  font-size: 15px;
  font-weight: 600;
}
/* 延迟数值本身就是归零钮（点击目标与 stepper 同高） */
.wp-stepper .wp-step-val {
  flex: 1;
  height: 40px;
  border-radius: 999px;
  border: none;
  background: transparent;
  color: #fff;
  font-size: 15px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  cursor: pointer;
}
.wp-stepper .wp-step-val:hover {
  background: rgba(255, 255, 255, 0.1);
}
.wp-hint {
  margin: 8px 2px 0;
  font-size: 12px;
  line-height: 1.55;
  color: rgba(255, 255, 255, 0.45);
}
</style>
