<template>
  <PlayerSheet :open="open" title="弹幕" variant="danmaku" hide-close small-title @update:open="emit('update:open', $event)">
    <!-- 友站弹幕设置（f_50s）：开关 seg 直接在「弹幕」头下，不挂
         「显示开关」标签 -->
    <div class="wp-group">
      <div class="wp-seg">
        <button type="button" :class="{ on: settings.enabled }" @click="set('enabled', true)">开启</button>
        <button type="button" :class="{ on: !settings.enabled }" @click="set('enabled', false)">关闭</button>
      </div>
    </div>

    <div class="wp-group">
      <p class="wp-label">显示区域</p>
      <div class="wp-seg">
        <button
          v-for="a in AREAS"
          :key="a.value"
          type="button"
          :class="{ on: settings.area === a.value }"
          @click="set('area', a.value)"
        >
          {{ a.label }}
        </button>
      </div>
    </div>

    <div class="wp-group">
      <p class="wp-label wp-label-row">
        <span>透明度</span>
        <span class="wp-val">{{ settings.opacity }} %</span>
      </p>
      <input
        class="wp-range"
        type="range"
        min="0"
        max="100"
        step="5"
        :value="settings.opacity"
        @input="set('opacity', Number(($event.target as HTMLInputElement).value))"
      />
    </div>

    <div v-for="g in SEG_GROUPS" :key="g.key" class="wp-group">
      <p class="wp-label">{{ g.label }}</p>
      <div class="wp-seg">
        <button
          v-for="o in g.options"
          :key="o.value"
          type="button"
          :class="{ on: settings[g.key] === o.value }"
          @click="setSeg(g.key, o.value)"
        >
          {{ o.label }}
        </button>
      </div>
    </div>

    <div class="wp-group">
      <p class="wp-label">时间偏移</p>
      <div class="wp-stepper">
        <button type="button" aria-label="减少偏移" @click="bumpOffset(-0.5)">−</button>
        <span>{{ settings.offsetSeconds > 0 ? '+' : '' }}{{ settings.offsetSeconds.toFixed(1).replace(/\.0$/, '') }} s</span>
        <button type="button" aria-label="增加偏移" @click="bumpOffset(0.5)">+</button>
      </div>
    </div>

    <!-- 站内弹幕（2026-11-15）：数据来自观众在播放页发的弹幕，
         按时间点飘过；这里的设置即时生效。 -->
    <p class="wp-note">弹幕按时间点飘过画面上部，默认半屏、避开底部字幕带；全屏档也只铺到字幕带上沿。关掉显示开关就只看片、不看弹幕。</p>
  </PlayerSheet>
</template>

<script setup lang="ts">
import PlayerSheet from './PlayerSheet.vue'

export interface DanmakuSettings {
  enabled: boolean
  area: 'third' | 'half' | 'full'
  opacity: number
  fontSize: 'small' | 'medium' | 'large'
  density: 'low' | 'standard' | 'high'
  speed: 'slow' | 'standard' | 'fast'
  offsetSeconds: number
}

const props = defineProps<{ open: boolean; settings: DanmakuSettings }>()
const emit = defineEmits<{
  'update:open': [boolean]
  'update:settings': [DanmakuSettings]
}>()

const AREAS = [
  { value: 'third' as const, label: '顶部 1/3' },
  { value: 'half' as const, label: '半屏' },
  { value: 'full' as const, label: '全屏' },
]
type SegKey = 'fontSize' | 'density' | 'speed'
const SEG_GROUPS: Array<{
  key: SegKey
  label: string
  options: Array<{ value: string; label: string }>
}> = [
  {
    key: 'fontSize',
    label: '字号',
    options: [
      { value: 'small', label: '小' },
      { value: 'medium', label: '中' },
      { value: 'large', label: '大' },
    ],
  },
  {
    key: 'density',
    label: '密度',
    options: [
      { value: 'low', label: '少' },
      { value: 'standard', label: '标准' },
      { value: 'high', label: '多' },
    ],
  },
  {
    key: 'speed',
    label: '滚动速度',
    options: [
      { value: 'slow', label: '慢' },
      { value: 'standard', label: '标准' },
      { value: 'fast', label: '快' },
    ],
  },
]

function set<K extends keyof DanmakuSettings>(key: K, value: DanmakuSettings[K]): void {
  emit('update:settings', { ...props.settings, [key]: value })
}
function setSeg(key: SegKey, value: string): void {
  emit('update:settings', {
    ...props.settings,
    [key]: value as DanmakuSettings[SegKey],
  })
}
function bumpOffset(delta: number): void {
  const next = Math.round((props.settings.offsetSeconds + delta) * 10) / 10
  set('offsetSeconds', Math.max(-10, Math.min(10, next)))
}
</script>

<style scoped>
.wp-group {
  margin-top: 16px;
}
.wp-label {
  font-size: 13px;
  color: rgba(255, 255, 255, 0.55);
  margin: 0 0 8px;
}
.wp-label-row {
  display: flex;
  justify-content: space-between;
}
.wp-val {
  color: #fff;
  font-weight: 600;
  /* 透明度数值 pill（友站 f_50s：右侧深色 pill「70 %」） */
  background: rgba(255, 255, 255, 0.06);
  border: 1px solid rgba(255, 255, 255, 0.12);
  border-radius: 999px;
  padding: 2px 10px;
}
.wp-seg {
  display: flex;
  background: rgba(255, 255, 255, 0.08);
  border-radius: 999px;
  padding: 3px;
  gap: 3px;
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
  /* 友站选中态为浅色玻璃 pill＋细边框（f_50s/f_30s），不是实白底黑字 */
  background: rgba(255, 255, 255, 0.16);
  border: 1px solid rgba(255, 255, 255, 0.2);
  color: #fff;
  font-weight: 600;
}
.wp-range {
  width: 100%;
  accent-color: #fff;
}
/* 时间偏移 stepper：单条轨道（友站 f_50s，− / 0 s / ＋ 同一枚 pill） */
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
.wp-note {
  margin: 20px 0 0;
  font-size: 12.5px;
  line-height: 1.6;
  color: rgba(255, 255, 255, 0.55);
  background: rgba(255, 255, 255, 0.06);
  border: 1px solid rgba(255, 255, 255, 0.1);
  border-radius: 12px;
  padding: 10px 12px;
}
</style>
