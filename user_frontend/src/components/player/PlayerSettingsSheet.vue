<template>
  <PlayerSheet :open="open" title="播放设置" variant="settings" @update:open="onOpenChange">
    <!-- 片源段：主态显示「版本」「选集」两行；子页在本段内展开
         （友站 f_30s：版本子页展开时下方仍见倍速/截图/播放信息，
         子页头为「‹ 返回播放设置」），其余段保留 -->
    <p class="wp-sec">片源</p>
    <div class="wp-list">
      <template v-if="view === 'main' || view === 'speed'">
        <button type="button" class="wp-row" @click="view = 'versions'">
          <span class="wp-row-main"><Layers :size="17" class="wp-dim" /><span>版本</span></span>
          <span class="wp-row-val">{{ currentSourceLabel }} <ChevronRight :size="15" class="wp-dim-i" /></span>
        </button>
        <button v-if="episodes.length > 1" type="button" class="wp-row" @click="view = 'episodes'">
          <span class="wp-row-main"><ListVideo :size="17" class="wp-dim" /><span>选集</span></span>
          <span class="wp-row-val">{{ currentEpisodeLabel }} <ChevronRight :size="15" class="wp-dim-i" /></span>
        </button>
      </template>
      <template v-else-if="view === 'versions'">
        <button type="button" class="wp-row wp-back-row" @click="view = 'main'">
          <span class="wp-row-main"><ChevronLeft :size="17" class="wp-dim" /><span>返回播放设置</span></span>
        </button>
        <p class="wp-sec">影片版本</p>
        <button
          v-for="s in sources"
          :key="s.id"
          type="button"
          class="wp-row"
          :class="{ 'wp-row--current': s.id === currentSourceId }"
          @click="emit('select-source', s.id)"
        >
          <span class="wp-row-main">
            <Check v-if="s.id === currentSourceId" :size="17" class="wp-check" />
            <span v-else class="wp-check-ph" />
            {{ s.label }}
          </span>
          <span v-if="s.meta" class="wp-row-val">{{ s.meta }}</span>
        </button>
        <p v-if="sources.length === 0" class="wp-empty">没有其他版本。</p>
      </template>
      <template v-else-if="view === 'episodes'">
        <button type="button" class="wp-row wp-back-row" @click="view = 'main'">
          <span class="wp-row-main"><ChevronLeft :size="17" class="wp-dim" /><span>返回播放设置</span></span>
        </button>
        <p class="wp-sec">选集</p>
        <div class="wp-row wp-row-toggle">
          <span>自动连播</span>
          <button
            type="button"
            class="wp-switch"
            :class="{ 'is-on': autoPlayNext }"
            role="switch"
            :aria-checked="autoPlayNext"
            aria-label="自动连播"
            @click="emit('update:auto-play-next', !autoPlayNext)"
          ></button>
        </div>
        <button
          v-for="ep in episodes"
          :key="ep.id"
          type="button"
          class="wp-row"
          :class="{ 'wp-row--current': ep.id === currentEpisodeId }"
          @click="emit('select-episode', ep.id)"
        >
          <span class="wp-row-main">
            <Check v-if="ep.id === currentEpisodeId" :size="17" class="wp-check" />
            <span v-else class="wp-check-ph" />
            {{ ep.label }}
          </span>
        </button>
      </template>
    </div>

    <!-- 播放段：主态显示「倍速」行；倍速子页在本段内展开 -->
    <p class="wp-sec">播放</p>
    <div class="wp-list">
      <template v-if="view !== 'speed'">
        <button type="button" class="wp-row" @click="view = 'speed'">
          <span class="wp-row-main"><Gauge :size="17" class="wp-dim" /><span>倍速</span></span>
          <span class="wp-row-val">{{ rate }}× <ChevronRight :size="15" class="wp-dim-i" /></span>
        </button>
        <!-- 静音开关（2026-12-21 手机单排）：手机控制栏收起静音钮，
             从这里开关；桌面控制栏仍有静音钮，此行为 ≤767px 才显示 -->
        <div class="wp-row wp-row-toggle wp-mute-row">
          <span class="wp-row-main">
            <VolumeX v-if="muted" :size="17" class="wp-dim" />
            <Volume2 v-else :size="17" class="wp-dim" />
            <span>静音</span>
          </span>
          <button
            type="button"
            class="wp-switch"
            :class="{ 'is-on': muted }"
            role="switch"
            :aria-checked="muted"
            aria-label="静音"
            @click="emit('toggle-mute')"
          ></button>
        </div>
      </template>
      <template v-else>
        <button type="button" class="wp-row wp-back-row" @click="view = 'main'">
          <span class="wp-row-main"><ChevronLeft :size="17" class="wp-dim" /><span>返回播放设置</span></span>
        </button>
        <p class="wp-sec">倍速</p>
        <div class="wp-speed-seg">
          <button
            v-for="r in RATES"
            :key="r"
            type="button"
            :class="{ on: rate === r }"
            @click="emit('update:rate', r)"
          >
            {{ r }}×
          </button>
        </div>
        <p class="wp-label wp-label-row">
          <span>自定义速度</span>
          <span class="wp-val">{{ rate.toFixed(2) }}×</span>
        </p>
        <input
          class="wp-range"
          type="range"
          min="0.5"
          max="2"
          step="0.05"
          :value="rate"
          @input="emit('update:rate', Number(($event.target as HTMLInputElement).value))"
        />
      </template>
      <div class="wp-row wp-row-toggle">
        <span class="wp-row-main"><Gauge :size="17" class="wp-dim" /><span>帧率微调匹配</span></span>
        <button
          type="button"
          class="wp-switch"
          :class="{ 'is-on': microRateMatch }"
          role="switch"
          :aria-checked="microRateMatch"
          aria-label="帧率微调匹配"
          @click="emit('update:micro-rate-match', !microRateMatch)"
        ></button>
      </div>
    </div>

    <!-- 工具段：常驻（友站 f_30s：版本子页展开时下方仍见截图/播放信息；
         音轨行未加：WebPlayerView 里无音轨切换状态/能力，加行是死钮，
         属引擎能力缺口，记入 PR 未做项） -->    <p class="wp-sec">工具</p>
    <div class="wp-list">
      <button type="button" class="wp-row" @click="emit('screenshot')">
        <span class="wp-row-main"><Camera :size="17" class="wp-dim" /><span>截图</span></span>
      </button>
      <button v-if="pipSupported" type="button" class="wp-row" @click="emit('pip')">
        <span class="wp-row-main"><PictureInPicture2 :size="17" class="wp-dim" /><span>小窗播放</span></span>
      </button>
      <div class="wp-row wp-row-toggle">
        <span class="wp-row-main"><Activity :size="17" class="wp-dim" /><span>播放信息</span></span>
        <button
          type="button"
          class="wp-switch"
          :class="{ 'is-on': infoVisible }"
          role="switch"
          :aria-checked="infoVisible"
          aria-label="播放信息"
          @click="emit('update:info-visible', !infoVisible)"
        ></button>
      </div>
    </div>

  <!-- 快捷键说明（2026-12-14 四项细节 #4）：控制栏提示条与这里同一套
       文案；触屏设备没有键盘，整段不渲染（CSS 隐藏） -->
  <div class="wp-keys">
    <p class="wp-label">快捷键</p>
    <dl class="wp-key-list">
      <div class="wp-key-row"><dt>播放 / 暂停</dt><dd><kbd>空格</kbd> / <kbd>K</kbd></dd></div>
      <div class="wp-key-row"><dt>后退 / 前进 10 秒</dt><dd><kbd>←</kbd> / <kbd>→</kbd></dd></div>
      <div class="wp-key-row"><dt>上 / 下一集</dt><dd><kbd>Shift</kbd>+<kbd>←</kbd>/<kbd>→</kbd></dd></div>
      <div class="wp-key-row"><dt>音量</dt><dd><kbd>↑</kbd> / <kbd>↓</kbd></dd></div>
      <div class="wp-key-row"><dt>静音</dt><dd><kbd>M</kbd></dd></div>
      <div class="wp-key-row"><dt>全屏</dt><dd><kbd>F</kbd></dd></div>
      <div class="wp-key-row"><dt>字幕/弹幕面板</dt><dd><kbd>C</kbd>/<kbd>D</kbd></dd></div>
      <div class="wp-key-row"><dt>字幕延迟</dt><dd><kbd>Ctrl</kbd>+<kbd>−</kbd>/<kbd>+</kbd></dd></div>
      <div class="wp-key-row"><dt>关闭面板</dt><dd><kbd>Esc</kbd></dd></div>
    </dl>
  </div>

  </PlayerSheet>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Activity, Camera, Check, ChevronLeft, ChevronRight, Gauge, Layers, ListVideo, PictureInPicture2, Volume2, VolumeX } from 'lucide-vue-next'
import PlayerSheet from './PlayerSheet.vue'

export interface SourceOption {
  id: string
  label: string
  meta?: string
}
export interface EpisodeOption {
  id: string
  label: string
}
export interface InfoLine {
  label: string
  value: string
}

const props = defineProps<{
  open: boolean
  sources: SourceOption[]
  currentSourceId: string
  episodes: EpisodeOption[]
  currentEpisodeId: string
  rate: number
  /** 播放信息叠显开关：开时键值信息由播放页叠显在画面一角，不再开子页 */
  infoVisible: boolean
  /** 自动连播开关（选集子页顶部）：关后播完不自动接下一集 */
  autoPlayNext: boolean
  /** 帧率微调匹配开关（播放段）：默认关，接近整除时微调速率对齐刷新率 */
  microRateMatch: boolean
  /** 浏览器支持标准 PiP（requestPictureInPicture）时才渲染小窗行，不支持不许留假钮 */
  pipSupported: boolean
  /** 原生 <video> 静音状态镜像（手机单排时控制栏无静音钮，由本面板开关） */
  muted: boolean
  /** 打开时直接进的子页（控制栏「选集」钮 → episodes；默认 main） */
  initialView?: 'main' | 'versions' | 'episodes' | 'speed'
}>()
const emit = defineEmits<{
  'update:open': [boolean]
  'update:view': ['main' | 'versions' | 'episodes' | 'speed']
  'update:rate': [number]
  'update:info-visible': [boolean]
  'update:auto-play-next': [boolean]
  'update:micro-rate-match': [boolean]
  'select-source': [string]
  'select-episode': [string]
  'screenshot': []
  'pip': []
  'toggle-mute': []
}>()

const view = ref<'main' | 'versions' | 'episodes' | 'speed'>('main')
const RATES = [0.5, 0.75, 1, 1.25, 1.5, 2]

/** 子页变化回传父级（控制栏「选集」钮的激活态要跟上） */
watch(view, (v) => emit('update:view', v))

/** 主行右侧当前值（友站 f_30s：版本行右侧为当前源 label，如 "4K SDR HEVC"） */
const currentSourceLabel = computed(() => props.sources.find((s) => s.id === props.currentSourceId)?.label ?? '')
const currentEpisodeLabel = computed(() => props.episodes.find((ep) => ep.id === props.currentEpisodeId)?.label ?? '')

// immediate：本弹层是异步分包（#503），chunk 未到时用户已点开
// （open 先变 true、组件后挂载），不加 immediate 这次打开永远等不到
// watch 触发，initialView（如控制栏「选集」直达 episodes）会被吞掉、
// 停在 main。挂载即按当前 open/initialView 对齐一次，之后照常跟随。
watch(
  () => props.open,
  (o) => {
    if (o) view.value = props.initialView ?? 'main'
  },
  { immediate: true },
)

function onOpenChange(v: boolean): void {
  emit('update:open', v)
}
</script>

<style scoped>
.wp-sec {
  font-size: 13px;
  color: rgba(255, 255, 255, 0.5);
  margin: 18px 0 6px;
}
.wp-sec:first-child {
  margin-top: 6px;
}
.wp-list {
  display: flex;
  flex-direction: column;
  gap: 2px;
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
  padding: 12px 10px;
  border-radius: 12px;
  cursor: pointer;
}
button.wp-row:hover {
  background: rgba(255, 255, 255, 0.06);
}
/* 选中行玻璃 pill（友站 f_30s：版本/选集子页选中 pill 玻璃高亮＋✓） */
.wp-row--current {
  background: rgba(255, 255, 255, 0.1);
  border: 1px solid rgba(255, 255, 255, 0.18);
}
/* 子页返回行「‹ 返回播放设置」（友站 f_30s 子页头） */
.wp-back-row {
  color: rgba(255, 255, 255, 0.75);
}
.wp-row-toggle {
  cursor: default;
}
/* 静音行默认隐藏（桌面控制栏有静音钮），只在手机窄屏显示 */
.wp-row.wp-mute-row {
  display: none;
}
@media (max-width: 767px) {
  .wp-row.wp-mute-row {
    display: flex;
  }
}
.wp-list-mb {
  margin-bottom: 14px;
}
/* 开关模具：与全站 .set-switch 同模（44×24 轨道＋20px 钮、52×44 命中区），
   配色按本弹层深色口径：关＝白 18% 轨＋白钮，开＝白轨＋黑钮（同 .wp-seg 的 on） */
.wp-switch {
  position: relative;
  flex: none;
  width: 52px;
  height: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: none;
  cursor: pointer;
}
.wp-switch::before {
  content: '';
  position: absolute;
  left: 4px;
  top: 10px;
  width: 44px;
  height: 24px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.18);
  transition: background 0.2s ease;
}
.wp-switch::after {
  content: '';
  position: absolute;
  top: 12px;
  left: 6px;
  width: 20px;
  height: 20px;
  border-radius: 50%;
  background: #fff;
  box-shadow: var(--ax-shadow-knob);
  /* 流畅度（2027-01-01）：旋钮走 transform 合成层动画，不再逐帧改 left 触发布局 */
  transition: transform 0.2s ease;
}
.wp-switch.is-on::before {
  background: rgba(255, 255, 255, 0.92);
}
.wp-switch.is-on::after {
  transform: translateX(20px);
  background: #111;
}
.wp-row-main {
  display: flex;
  align-items: center;
  gap: 8px;
}
.wp-row-val {
  color: rgba(255, 255, 255, 0.55);
  font-size: 13.5px;
  display: inline-flex;
  align-items: center;
  gap: 2px;
}
.wp-dim {
  color: rgba(255, 255, 255, 0.4);
}
.wp-dim-i {
  color: rgba(255, 255, 255, 0.4);
  vertical-align: -2px;
}
.wp-check {
  flex: none;
}
.wp-check-ph {
  width: 17px;
  flex: none;
}
.wp-empty {
  color: rgba(255, 255, 255, 0.45);
  font-size: 13.5px;
  padding: 8px 10px;
  margin: 0;
}
/* 倍速：单行分段控制器（友站 f_30s，3×2 网格改为一行 seg） */
.wp-speed-seg {
  display: flex;
  background: rgba(255, 255, 255, 0.08);
  border-radius: 999px;
  padding: 3px;
  gap: 3px;
  margin-top: 10px;
}
.wp-speed-seg button {
  flex: 1;
  border: none;
  background: transparent;
  color: rgba(255, 255, 255, 0.65);
  font-size: 14px;
  padding: 8px 0;
  border-radius: 999px;
  cursor: pointer;
}
.wp-speed-seg button.on {
  background: rgba(255, 255, 255, 0.16);
  border: 1px solid rgba(255, 255, 255, 0.2);
  color: #fff;
  font-weight: 600;
}
.wp-label {
  font-size: 13px;
  color: rgba(255, 255, 255, 0.55);
  margin: 18px 0 8px;
}
.wp-label-row {
  display: flex;
  justify-content: space-between;
}
.wp-val {
  color: #fff;
  font-weight: 600;
}
.wp-range {
  width: 100%;
  accent-color: #fff;
}
/* 快捷键说明：与在播控制栏的提示同源（提示条写「按 X」，这里列全表）。
   触屏设备没有键盘，整段隐藏（pointer: coarse），不让手机面板变长。 */
.wp-keys {
  margin-top: 18px;
}
.wp-key-list {
  display: flex;
  flex-direction: column;
  gap: 7px;
  margin: 0;
}
.wp-key-row {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 10px;
  font-size: 13px;
  color: rgba(255, 255, 255, 0.62);
  margin: 0;
}
.wp-key-row dt {
  white-space: nowrap;
}
.wp-key-row dd {
  margin: 0;
  display: inline-flex;
  align-items: center;
  gap: 4px;
  color: #fff;
  white-space: nowrap;
}
/* 桌面双列：9 项快捷键压成 5 行，设置面板不因附表变长、不压控制条 */
@media (min-width: 768px) {
  .wp-key-list {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 8px 18px;
  }
}
.wp-key-row kbd {
  font: inherit;
  font-size: 12px;
  line-height: 1.5;
  border: 1px solid rgba(255, 255, 255, 0.22);
  border-radius: 5px;
  padding: 0 6px;
  background: rgba(255, 255, 255, 0.08);
  color: #fff;
}
@media (pointer: coarse) {
  .wp-keys {
    display: none;
  }
}
</style>
