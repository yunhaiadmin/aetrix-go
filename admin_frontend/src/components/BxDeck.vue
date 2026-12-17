<script setup lang="ts">
/**
 * Bento 右列面板（桌面常驻 + 手机底部抽屉）
 *
 * 管理端六个「左列表 + 右详情」页（订单 / 订阅 / 会员卡码 / 邀请码 / 优惠券 / 用户）
 * 共用这一块：
 *   - >900px：就是 .bx-split 的第二列，和原来完全一样（常驻右列、J/K 切行）；
 *   - ≤900px：右列不再是接在列表最底端的一段（以前点「详情」看起来像没反应），
 *     选中后才从底部滑出抽屉——带遮罩、吸顶标题栏与明确的「返回 / 关闭」按钮。
 *
 * 交互约定与 BxPanel 同一套：遮罩 / Esc / 返回 / ✕ 都 emit('close')，由页面清掉选中；
 * 选中清空后再点同一条会重新打开。打开时锁住壳的滚动、保留列表 scrollTop，
 * 并用 useFocusTrap 把焦点锁在面板内。底部留 env(safe-area-inset-bottom)，避免
 * iOS Safari 悬浮工具栏盖住操作按钮。
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { ArrowLeft, X } from 'lucide-vue-next'
import { useFocusTrap } from '@/composables/useFocusTrap'
import { lockAdminScroll } from '@/utils/overlayScrollLock'

const props = withDefaults(
  defineProps<{
    /** 是否有选中项：桌面端只决定内容；手机端同时决定抽屉开合 */
    open?: boolean
    /** 面板主标题（桌面标题与手机吸顶标题共用） */
    title: string
    /** 无障碍名称；缺省用 title */
    label?: string
    /** 标题右侧状态胶囊的文字（空串则不显示，与原 v-if 行为一致） */
    status?: string
    /** 状态胶囊的语气类（is-mint / is-indigo / is-butter / is-coral / is-mute） */
    statusClass?: string
  }>(),
  { open: false, label: '', status: '', statusClass: 'is-mute' },
)

const emit = defineEmits<{
  /** 手机抽屉被关闭（返回 / ✕ / Esc / 点遮罩）：页面据此清空选中 */
  (e: 'close'): void
}>()

/** 与 ax-admin.css 的窄屏断点一致：≤900px 右列改抽屉 */
const NARROW_QUERY = '(max-width: 900px)'
const isNarrow = ref(false)
let mql: MediaQueryList | null = null
function onMediaChange(e: MediaQueryListEvent) {
  isNarrow.value = e.matches
}
if (typeof window !== 'undefined' && window.matchMedia) {
  mql = window.matchMedia(NARROW_QUERY)
  isNarrow.value = mql.matches
  mql.addEventListener('change', onMediaChange)
}
onBeforeUnmount(() => mql?.removeEventListener('change', onMediaChange))

const deckRef = ref<HTMLElement | null>(null)
/** 手机抽屉是否打开（桌面端永远不打开，走原来的常驻右列） */
const sheetOpen = computed(() => isNarrow.value && props.open)

useFocusTrap(deckRef, sheetOpen)

function close() {
  emit('close')
}

function isTypingTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el || !el.tagName) return false
  return el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable
}

function onWindowKey(e: KeyboardEvent) {
  if (!sheetOpen.value || e.key !== 'Escape') return
  if (isTypingTarget(e.target)) return
  // 确认框 / 对话框开着时把 Esc 让给它们（它们自己会关）
  if (document.querySelector('.el-overlay-message-box, .el-message-box, .el-overlay:not([style*="display: none"]) .el-dialog')) return
  e.preventDefault()
  e.stopPropagation()
  close()
}

let releaseScroll: (() => void) | null = null

function releaseLock() {
  releaseScroll?.()
  releaseScroll = null
  window.removeEventListener('keydown', onWindowKey)
}

watch(sheetOpen, (open) => {
  if (open) {
    window.addEventListener('keydown', onWindowKey)
    releaseScroll = lockAdminScroll()
  } else {
    releaseLock()
  }
})

onBeforeUnmount(releaseLock)
</script>

<template>
  <aside
    ref="deckRef"
    class="bx-deck bx-deck--drawer"
    :class="{ 'is-sheet-open': sheetOpen }"
    :role="sheetOpen ? 'dialog' : undefined"
    :aria-modal="sheetOpen ? 'true' : undefined"
    :aria-label="label || title"
  >
    <div class="bx-insp-head">
      <button v-if="isNarrow" type="button" class="bx-deck-back" aria-label="返回列表" @click="close">
        <ArrowLeft :size="16" />
        <span>返回</span>
      </button>
      <span class="deck-title">{{ title }}</span>
      <span v-if="status" class="bx-pill" :class="statusClass">{{ status }}</span>
      <button v-if="isNarrow" type="button" class="bx-deck-x" aria-label="关闭详情" @click="close">
        <X :size="16" />
      </button>
    </div>
    <slot />
  </aside>
  <!-- 遮罩与抽屉同处 .bx-split（.bx-app 内同一层叠上下文）：遮罩 100 层在下、抽屉 101 层在上。
       挂到 body 会被 fixed 的 .bx-app 压住，反而盖住抽屉。 -->
  <div v-if="sheetOpen" class="bx-deck-mask" aria-hidden="true" @click="close" />
</template>
