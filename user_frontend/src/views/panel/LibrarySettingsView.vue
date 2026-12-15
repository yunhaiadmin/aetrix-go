<script setup lang="ts">
/**
 * 媒体库设置（/library/settings，学习规格）
 * 三区块：①默认主题——主题逐行，选中态为大圆角卡（粗竖条＋粗标题）、
 * 未选态为裸行（细竖线＋常规字重），点卡即切换并保存，下方清单
 * 随主题换；②首页分区——只有显隐开关（分区在首页的位置固定，
 * 不给假排序）；③片库——显隐开关＋拖拽/上下钮排序。每次变更即保存。
 * （2026-12-15 功能盘点：删「继续观看」假开关——首页该行独立供数、
 * 设置从无消费者；分区与片库拆组，混排 sort 不再冒充可跨组排序。）数据走 /api/user/media-library/settings
 * （GET 读整包、PUT 存整包并回最新完整结果，以回包为准回填）。
 * 保存失败：回滚到上次已确认状态并弹错提示，不静默吞。
 * 数值口径：时长/缓动走 --ax-dur-* / --ax-ease-*、按压 --ax-press-*；
 * 几何按 2026-12-04 晚实测对齐（本页局部值，不动全局令牌/组件）：
 * 主题卡圆角 20px、选中竖条 10×36 黑胶囊/未选 4×25 灰、集合行高
 * 59px＋1px 分隔、开关轨道 40×21＋20px 钮（52×44 命中区保留，
 * 配色换片库面 --ax-s-* 等价位）。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { Check, ChevronDown, ChevronUp, GripVertical } from 'lucide-vue-next'
import StreamShell from '@/components/stream/StreamShell.vue'
import { useToast } from '@/composables/useToast'
import {
  embyApi,
  type LibrarySettings,
  type LibrarySettingsSection,
} from '@/api'

defineOptions({ name: 'LibrarySettingsView' })

const toast = useToast()

const loading = ref(true)
const loadError = ref('')
const saving = ref(false)
/** 保存成功后的轻反馈（「已保存」淡入淡出，不弹 toast 打扰连续操作） */
const savedFlash = ref(false)
let savedTimer: ReturnType<typeof setTimeout> | undefined
/** 保存串行化：请求在飞时又有变更，只标记待重发，不锁界面 */
let persistQueued = false

/** 当前展示状态（sections 已按 sort 升序排好） */
const settings = ref<LibrarySettings | null>(null)
/** 上次已确认状态（GET 或最近一次 PUT 回包）：保存失败时回滚到这里 */
const confirmed = ref<LibrarySettings | null>(null)

const themes = computed(() => settings.value?.themes ?? [])
const sections = computed(() => settings.value?.sections ?? [])
/** 首页分区（kind=section）：位置在首页固定，只管显隐 */
const homeSections = computed(() => sections.value.filter((s) => s.kind === 'section'))
/** 片库（kind=library）：显隐＋排序，排序只在片库之间生效 */
const libraries = computed(() => sections.value.filter((s) => s.kind === 'library'))
const defaultTheme = computed(() => settings.value?.default_theme ?? '')

function errText(err: unknown): string {
  const msg = (err as { userMessage?: string })?.userMessage
  if (msg) return msg
  if (err instanceof Error) return err.message
  return '加载失败'
}

function adopt(data: LibrarySettings) {
  const sorted = [...data.sections].sort((a, b) => a.sort - b.sort)
  // 分组呈现：分区在前、片库在后（组内保持 sort 序），保存时同序回传
  const grouped = [
    ...sorted.filter((s) => s.kind === 'section'),
    ...sorted.filter((s) => s.kind === 'library'),
  ]
  settings.value = { ...data, sections: grouped }
  confirmed.value = JSON.parse(JSON.stringify(settings.value)) as LibrarySettings
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    adopt(await embyApi.getLibrarySettings())
  } catch (err) {
    loadError.value = errText(err)
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  void load()
})

/** 保存整包：乐观更新已在调用方落到 settings，这里负责发请求、
    成功以回包为准回填、失败回滚到 confirmed 并给可见提示 */
async function persist() {
  if (!settings.value) return
  if (saving.value) {
    persistQueued = true
    return
  }
  saving.value = true
  const prevTheme = confirmed.value?.default_theme
  const payload = {
    default_theme: settings.value.default_theme,
    // 切主题时 sections 仍是切换前主题的清单：带 sections_theme 标明归属，
    // 后端据此把清单存到旧主题、回包返回新主题的清单
    ...(prevTheme && prevTheme !== settings.value.default_theme
      ? { sections_theme: prevTheme }
      : {}),
    sections: settings.value.sections.map((s, i) => ({
      key: s.key,
      visible: s.visible,
      sort: i,
    })),
  }
  try {
    const latest = await embyApi.updateLibrarySettings(payload)
    if (persistQueued) {
      // 在飞期间又有变更：以本地最新展示为准继续发，回包只更新已确认基线，
      // 不回填覆盖用户刚做的操作（主题切换的 sections 归属仍由下一次 payload 带）
      confirmed.value = JSON.parse(JSON.stringify({ ...latest, sections: [...latest.sections].sort((a, b) => a.sort - b.sort) })) as LibrarySettings
    } else {
      adopt(latest)
      savedFlash.value = true
      clearTimeout(savedTimer)
      savedTimer = setTimeout(() => (savedFlash.value = false), 1600)
    }
  } catch {
    persistQueued = false
    if (confirmed.value) {
      settings.value = JSON.parse(JSON.stringify(confirmed.value)) as LibrarySettings
    }
    toast.error('保存失败，已恢复之前的设置')
  } finally {
    saving.value = false
    if (persistQueued) {
      persistQueued = false
      void persist()
    }
  }
}

onBeforeUnmount(() => clearTimeout(savedTimer))

function pickTheme(key: string) {
  if (!settings.value || saving.value || key === defaultTheme.value) return
  settings.value = { ...settings.value, default_theme: key }
  void persist()
}

function toggleSection(section: LibrarySettingsSection) {
  if (!settings.value) return
  settings.value = {
    ...settings.value,
    sections: settings.value.sections.map((s) =>
      s.key === section.key ? { ...s, visible: !s.visible } : s,
    ),
  }
  void persist()
}

/** 片库重排后与分区拼回整包（分区恒在前） */
function setLibraries(list: LibrarySettingsSection[]) {
  if (!settings.value) return
  settings.value = { ...settings.value, sections: [...homeSections.value, ...list] }
}

function moveSection(section: LibrarySettingsSection, dir: -1 | 1) {
  if (!settings.value) return
  const list = [...libraries.value]
  const idx = list.findIndex((s) => s.key === section.key)
  const next = idx + dir
  if (idx < 0 || next < 0 || next >= list.length) return
  ;[list[idx], list[next]] = [list[next], list[idx]]
  setLibraries(list)
  void persist()
}

/* ---------- 拖拽排序（把手长按拖动，松手落位保存；上下按钮保留作键盘/无障碍路径） ---------- */
const dragKey = ref('')
const dragDy = ref(0)
const dragTarget = ref(-1)
let dragStartY = 0
let dragFrom = -1
let dragRowH = 60

function onDragStart(event: PointerEvent, section: LibrarySettingsSection, idx: number) {
  if (!settings.value) return
  const row = (event.currentTarget as HTMLElement).closest('.ls-row') as HTMLElement | null
  dragRowH = row?.offsetHeight || 60
  dragKey.value = section.key
  dragFrom = idx
  dragTarget.value = idx
  dragStartY = event.clientY
  dragDy.value = 0
  ;(event.currentTarget as HTMLElement).setPointerCapture(event.pointerId)
}

function onDragMove(event: PointerEvent) {
  if (!dragKey.value || !settings.value) return
  const dy = event.clientY - dragStartY
  dragDy.value = dy
  const offset = Math.round(dy / dragRowH)
  dragTarget.value = Math.min(
    libraries.value.length - 1,
    Math.max(0, dragFrom + offset),
  )
}

function onDragEnd() {
  if (!dragKey.value || !settings.value) return
  const from = dragFrom
  const to = dragTarget.value
  dragKey.value = ''
  dragDy.value = 0
  dragTarget.value = -1
  dragFrom = -1
  if (to < 0 || to === from) return
  const list = [...libraries.value]
  const [moved] = list.splice(from, 1)
  list.splice(to, 0, moved)
  setLibraries(list)
  void persist()
}

/** 拖拽中各行位移：被拖行跟手，其余行给目标位让位 */
function rowStyle(section: LibrarySettingsSection, idx: number) {
  if (!dragKey.value) return undefined
  if (section.key === dragKey.value) {
    return { transform: `translateY(${dragDy.value}px)`, zIndex: 2 }
  }
  const from = dragFrom
  const to = dragTarget.value
  if (from < to && idx > from && idx <= to) return { transform: `translateY(${-dragRowH}px)` }
  if (from > to && idx >= to && idx < from) return { transform: `translateY(${dragRowH}px)` }
  return undefined
}
</script>

<template>
  <StreamShell>
    <div class="ls-wrap">
      <h1 class="ls-h1">媒体库设置</h1>

      <div v-if="loadError" class="ls-error" role="alert">
        设置没加载出来：{{ loadError }}<br />
        <button type="button" class="ls-retry" :disabled="loading" @click="load">
          {{ loading ? '正在重试…' : '重试' }}
        </button>
      </div>

      <!-- 加载中不渲染占位（骨架已删，站内口径）：只留页面底色与标题 -->
      <template v-else-if="settings">
        <!-- 默认主题 -->
        <section class="ls-group">
          <h2 class="ls-gtitle">默认主题</h2>
          <div v-if="themes.length" class="ls-themes" role="radiogroup" aria-label="默认主题">
            <button
              v-for="theme in themes"
              :key="theme.key"
              type="button"
              class="ls-theme"
              :class="{ 'ls-theme--on': theme.key === defaultTheme }"
              role="radio"
              :aria-checked="theme.key === defaultTheme"
              :disabled="saving"
              @click="pickTheme(theme.key)"
            >
              <span class="ls-theme__bar" aria-hidden="true"></span>
              <span class="ls-theme__title">{{ theme.title }}</span>
              <Check v-if="theme.key === defaultTheme" class="ls-theme__check" :size="18" aria-hidden="true" />
            </button>
          </div>
          <p v-else class="ls-empty">暂无可设置的主题</p>
        </section>

        <!-- 首页分区：位置固定，只管显隐 -->
        <section v-if="homeSections.length" class="ls-group">
          <div class="ls-ghead">
            <h2 class="ls-gtitle">首页分区</h2>
            <span class="ls-saved" :class="{ 'is-show': savedFlash }" aria-live="polite">已保存</span>
          </div>
          <p class="ls-note">关掉的只是不在首页出现，内容本身还在。</p>
          <div class="ls-sections">
            <div
              v-for="section in homeSections"
              :key="section.key"
              class="ls-row"
              :class="{ 'is-hidden': !section.visible }"
            >
              <span class="ls-row__name">
                <span class="ls-row__title">{{ section.title }}</span>
              </span>
              <button
                type="button"
                class="ls-switch"
                :class="{ 'is-on': section.visible }"
                role="switch"
                :aria-checked="section.visible"
                :aria-label="section.title"
                @click="toggleSection(section)"
              ></button>
            </div>
          </div>
        </section>

        <!-- 片库：显隐＋排序（排序只在片库之间生效，含第三方客户端） -->
        <section class="ls-group">
          <div class="ls-ghead">
            <h2 class="ls-gtitle">片库</h2>
            <span v-if="!homeSections.length" class="ls-saved" :class="{ 'is-show': savedFlash }" aria-live="polite">已保存</span>
          </div>
          <p class="ls-note">关掉的只是不在首页出现，片库本身还在。拖把手或用上下钮调整顺序。</p>
          <div v-if="libraries.length" class="ls-sections" :class="{ 'is-dragging': dragKey }">
            <div
              v-for="(section, idx) in libraries"
              :key="section.key"
              class="ls-row"
              :class="{ 'is-hidden': !section.visible, 'is-drag': section.key === dragKey }"
              :style="rowStyle(section, idx)"
            >
              <span
                class="ls-drag"
                aria-hidden="true"
                @pointerdown.prevent="onDragStart($event, section, idx)"
                @pointermove="onDragMove"
                @pointerup="onDragEnd"
                @pointercancel="onDragEnd"
              >
                <GripVertical :size="18" />
              </span>
              <span class="ls-row__name">
                <span class="ls-row__title">{{ section.title }}</span>
              </span>
              <span class="ls-row__moves">
                <button
                  type="button"
                  class="ls-move"
                  :disabled="idx === 0"
                  :aria-label="`上移 ${section.title}`"
                  @click="moveSection(section, -1)"
                >
                  <ChevronUp :size="17" />
                </button>
                <button
                  type="button"
                  class="ls-move"
                  :disabled="idx === libraries.length - 1"
                  :aria-label="`下移 ${section.title}`"
                  @click="moveSection(section, 1)"
                >
                  <ChevronDown :size="17" />
                </button>
              </span>
              <button
                type="button"
                class="ls-switch"
                :class="{ 'is-on': section.visible }"
                role="switch"
                :aria-checked="section.visible"
                :aria-label="section.title"
                @click="toggleSection(section)"
              ></button>
            </div>
          </div>
          <p v-else class="ls-empty">当前主题下暂无片库</p>
        </section>
      </template>
    </div>
  </StreamShell>
</template>

<style scoped>
.ls-wrap {
  /* 桌面限宽居中：设置清单拉满 1296px 时开关离标题太远（改前实测） */
  max-width: 880px;
  margin: 0 auto;
  padding: 22px clamp(16px, 5vw, 40px) 40px;
}
.ls-h1 {
  margin: 0;
  font-size: var(--ax-fs-h1-app);
  font-weight: var(--ax-fw-black);
  line-height: 1.05;
  letter-spacing: -0.01em;
  color: var(--ax-s-text);
}
@media (max-width: 768px) {
  .ls-h1 {
    /* 与收藏页标题同尺（站内实测 30px），改前 40px 占首屏过重 */
    font-size: 30px;
  }
}
.ls-group {
  margin-top: 28px;
}
.ls-ghead {
  display: flex;
  align-items: baseline;
  gap: 10px;
}
.ls-saved {
  font-size: var(--ax-fs-aux);
  color: var(--ax-s-text-2);
  opacity: 0;
  transition: opacity var(--ax-dur-base) var(--ax-ease-standard);
}
.ls-saved.is-show {
  opacity: 1;
}
.ls-gtitle {
  margin: 0 0 12px;
  font-size: var(--ax-fs-title);
  font-weight: var(--ax-fw-bold);
  color: var(--ax-s-text);
}
.ls-error {
  margin-top: 36px;
  font-size: 15px;
  color: var(--ax-s-text-2);
}
.ls-retry {
  margin-top: 12px;
  height: 44px;
  padding: 0 26px;
  border-radius: 22px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-text);
  font-size: 15px;
  font-weight: var(--ax-fw-semibold);
  font-family: inherit;
  cursor: pointer;
}
.ls-empty {
  margin: 0;
  font-size: 15px;
  color: var(--ax-s-text-2);
}

/* ---------- 默认主题：选中＝大圆角卡（粗竖条＋粗标题），未选＝裸行（细竖线） ---------- */
.ls-themes {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.ls-theme {
  display: flex;
  align-items: center;
  gap: 14px;
  width: 100%;
  min-height: 58px;
  padding: 14px 18px;
  border: 1px solid transparent;
  /* 圆角 20px 为实测值（全局 --ax-radius-card 24px 不动，本页局部收） */
  border-radius: 20px;
  background: transparent;
  color: var(--ax-s-text);
  font-family: inherit;
  text-align: left;
  cursor: pointer;
  transition:
    background-color var(--ax-dur-base) var(--ax-ease-standard),
    border-color var(--ax-dur-base) var(--ax-ease-standard),
    scale var(--ax-press-dur) var(--ax-ease-spring);
}
.ls-theme:active {
  scale: var(--ax-press-scale);
}
.ls-theme:disabled {
  cursor: default;
}
.ls-theme__bar {
  flex: none;
  /* 未选竖条实测约 4×25 灰 */
  width: 4px;
  height: 25px;
  border-radius: var(--ax-radius-pill);
  background: var(--ax-s-border);
  transition:
    width var(--ax-dur-base) var(--ax-ease-standard),
    height var(--ax-dur-base) var(--ax-ease-standard),
    background-color var(--ax-dur-base) var(--ax-ease-standard);
}
.ls-theme__check {
  margin-left: auto;
  flex: none;
  color: var(--ax-s-text);
}
.ls-theme__title {
  font-size: 17px;
  font-weight: var(--ax-fw-medium);
  transition: font-weight var(--ax-dur-base) var(--ax-ease-standard);
}
.ls-theme--on {
  background: var(--ax-s-panel-bg);
  border-color: var(--ax-s-border);
  box-shadow: var(--ax-s-shadow-pill);
}
.ls-theme--on .ls-theme__bar {
  /* 选中竖条实测约 10×36 黑色全圆角胶囊 */
  width: 10px;
  height: 36px;
  background: var(--ax-s-text);
}
.ls-theme--on .ls-theme__title {
  font-weight: var(--ax-fw-bold);
}

/* ---------- 集合行 ---------- */
.ls-sections {
  border: 1px solid var(--ax-s-border);
  border-radius: var(--ax-radius-card);
  background: var(--ax-s-panel-bg);
  overflow: hidden;
}
.ls-row {
  display: flex;
  align-items: center;
  gap: 8px;
  /* 行高实测约 59px */
  min-height: 59px;
  padding: 8px 10px 8px 8px;
  position: relative;
  background: var(--ax-s-panel-bg);
  transition: transform var(--ax-dur-base) var(--ax-ease-standard);
}
.ls-sections.is-dragging .ls-row {
  transition: transform var(--ax-dur-base) var(--ax-ease-standard);
}
.ls-row.is-drag {
  transition: none;
  box-shadow: var(--ax-s-shadow-pill);
  border-radius: 14px;
}
.ls-drag {
  display: inline-flex;
  flex: none;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 44px;
  color: var(--ax-s-text-2);
  opacity: 0.55;
  cursor: grab;
  touch-action: none;
  -webkit-tap-highlight-color: transparent;
}
.ls-row.is-hidden .ls-row__title {
  color: var(--ax-s-text-2);
}
.ls-row + .ls-row {
  border-top: 1px solid var(--ax-s-divider);
}
.ls-note {
  margin: -4px 0 12px;
  font-size: var(--ax-fs-aux);
  color: var(--ax-s-text-2);
}
.ls-row__name {
  display: flex;
  flex: 1;
  min-width: 0;
  align-items: baseline;
  gap: 7px;
}
.ls-row__title {
  min-width: 0;
  font-size: 16px;
  font-weight: var(--ax-fw-medium);
  color: var(--ax-s-text);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ls-row__moves {
  display: flex;
  flex: none;
  gap: 2px;
}
.ls-move {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 36px;
  height: 44px;
  padding: 0;
  border: none;
  border-radius: 50%;
  background: transparent;
  color: var(--ax-s-text-2);
  cursor: pointer;
  transition: scale var(--ax-press-dur) var(--ax-ease-spring);
}
.ls-move:active {
  scale: var(--ax-press-scale);
}
.ls-move:disabled {
  opacity: 0.35;
  cursor: default;
}

/* 开关：本页局部尺寸（实测轨道 40×21＋20px 钮、52×44 命中区保留；
   全站同模 44×24 不动），配色换片库面等价位：关＝--ax-s-slider-bg
   灰轨＋--ax-s-strip-num-bg 钮，开＝--ax-s-text 轨（浅态黑/深态白，
   钮色随 strip-num 双态令牌自动反转） */
.ls-switch {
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
.ls-switch::before {
  content: '';
  position: absolute;
  left: 4px;
  top: 11.5px;
  width: 40px;
  height: 21px;
  border-radius: var(--ax-radius-pill);
  background: var(--ax-s-slider-bg);
  transition: background var(--ax-dur-ui) var(--ax-ease-standard);
}
.ls-switch::after {
  content: '';
  position: absolute;
  top: 12px;
  left: 6px;
  width: 20px;
  height: 20px;
  border-radius: 50%;
  background: var(--ax-s-strip-num-bg);
  box-shadow: var(--ax-shadow-seg);
  transition: left var(--ax-dur-ui) var(--ax-ease-standard);
}
.ls-switch.is-on::before {
  background: var(--ax-s-text);
}
.ls-switch.is-on::after {
  left: 22px;
}
/* 保存中不再置灰开关：连续操作走串行队列，界面保持可点 */

@media (prefers-reduced-motion: reduce) {
  .ls-theme,
  .ls-theme__bar,
  .ls-theme__title,
  .ls-move,
  .ls-switch::before,
  .ls-switch::after {
    transition: none;
  }
}
</style>
