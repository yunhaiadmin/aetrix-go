<script setup lang="ts">
/**
 * 中心工作区外壳（2026-12-13 五中心重构 · 12-13 精修）
 *
 * 侧栏只留 5 个顶级中心，子页面不再铺在侧栏里，而是收在这个页面顶部的
 * 标签条中：进入任一子页会先看到「它在哪个中心、同中心还有哪些页」，
 * 一个屏宽内横向滑完，不用回到侧栏找第二列。
 *
 * 路由不变：标签全是各自现有的路由地址（含 /logs?tab=audit 这类宿主页
 * 标签入口），点标签就是普通的路由跳转——深链、收藏、⌘K 与路由契约检查
 * 都照旧；本组件只负责画标签条，再把当前路由的页面渲染在下面。
 *
 * 精修要点（对着 shots-v3 的整页截图改的）：
 * - 一屏里「中心名 / 页名」原来被重复三遍（顶栏面包屑 + 铭牌 + 页头眉题）。
 *   这里 provide('auHubShell')，PageHeader 收到后收起那行重复的眉题；
 *   顶栏的「中心名 /」在宽屏由 CSS 收起（见 ax-admin.css 的 .sd-crumb 段）。
 * - 标签条右缘的硬剪切改成「有溢出才渐隐＋一颗翻页键」：滚动位置决定
 *   data-edge，首屏不画遮罩，滑到头/中间才按需淡出；真有溢出时右缘还有
 *   一颗可点的箭头，切掉的标签不会被硬剪断，也不会变成「看不见还有」。
 * - 标签收紧（内边距 7→6 / 11→8、图标 14→12），11 个页签在 1440px 下能
 *   整条放下，窄屏仍然横向滑；铭牌与标签同一条中线。
 * - 切换页面后把当前标签滑进视野：从 ⌘K 或深链进来时，落在屏外的当前标签
 *   会自己回到可见区，不用人去猜它在哪。
 */
import { computed, nextTick, onBeforeUnmount, onMounted, provide, ref, watch } from 'vue'
import { RouterLink, RouterView, useRoute } from 'vue-router'
import { ChevronLeft, ChevronRight, Lock } from 'lucide-vue-next'
import {
  canonicalPath, hubItems, hubOf, isHubItemActive,
} from '@/composables/adminNav'
import { useAuthStore } from '@/stores/auth'

const route = useRoute()
const auth = useAuthStore()

/** 告诉页头「你在中心工作区里」：中心名已经由上面两层交代过，别再写一遍 */
provide('auHubShell', true)

/** 不是 super 时被标记的入口：能看，保存会被服务端拒绝（与侧栏同一口径） */
const isSuper = computed(() => auth.admin?.is_super !== false)
const SUPER_ONLY_HINT = '需要超级管理员角色：可以查看，保存会被服务端拒绝'

/** 当前路由的「规范路径」：别名按命中的路由记录取声明的 path */
const path = computed(() => {
  const rec = route.matched[route.matched.length - 1]
  return canonicalPath(rec?.path || route.path)
})
const tab = computed(() => route.query.tab as string | undefined)

const hub = computed(() => hubOf(path.value, tab.value))
const items = computed(() => hubItems(hub.value))

// ==================== 标签条：溢出渐隐 + 当前标签入视野 ====================

const tabsRef = ref<HTMLElement | null>(null)
/** 哪一端还有内容：none 不画遮罩 / end 右侧渐隐 / start 左侧渐隐 / both 两端 */
const edge = ref<'none' | 'start' | 'end' | 'both'>('none')

function syncEdge() {
  const el = tabsRef.value
  if (!el) {
    edge.value = 'none'
    return
  }
  const max = el.scrollWidth - el.clientWidth
  if (max <= 8) {
    edge.value = 'none'
    return
  }
  const atStart = el.scrollLeft <= 8
  const atEnd = el.scrollLeft >= max - 8
  edge.value = atStart ? 'end' : atEnd ? 'start' : 'both'
}

/** 当前标签滚进视野（block: nearest 不动页面的纵向滚动） */
function revealActive() {
  const el = tabsRef.value?.querySelector<HTMLElement>('.hub-tab.active')
  el?.scrollIntoView({ inline: 'nearest', block: 'nearest' })
  syncEdge()
}

/** 边缘按钮：滑到末尾时可以回头，其余情况往右翻一屏多一点 */
function scrollTabs() {
  const el = tabsRef.value
  if (!el) return
  const dir = edge.value === 'start' ? -1 : 1
  el.scrollBy({ left: dir * Math.max(160, el.clientWidth * 0.72), behavior: 'smooth' })
}

let ro: ResizeObserver | null = null

onMounted(() => {
  syncEdge()
  revealActive()
  if (typeof ResizeObserver !== 'undefined' && tabsRef.value) {
    ro = new ResizeObserver(() => syncEdge())
    ro.observe(tabsRef.value)
  }
})

onBeforeUnmount(() => {
  ro?.disconnect()
  ro = null
})

watch(() => [path.value, tab.value, items.value.length], async () => {
  await nextTick()
  revealActive()
})
</script>

<template>
  <div class="hub-shell">
    <div class="hub-bar">
      <div class="hub-mark">
        <span class="hub-glyph"><component :is="hub.icon" /></span>
        <span class="hub-mark-text">
          <span class="hub-mark-name">{{ hub.title }}</span>
          <span class="hub-mark-meta">{{ hub.en }} · {{ items.length }} 个页面</span>
        </span>
      </div>
      <nav
        ref="tabsRef"
        class="hub-tabs"
        :data-edge="edge"
        :aria-label="`${hub.title} 中心子页面`"
        @scroll.passive="syncEdge"
      >
        <RouterLink
          v-for="item in items"
          :key="item.to ?? item.path"
          :to="item.to ?? item.path"
          class="hub-tab"
          :class="{ active: isHubItemActive(item, path, tab) }"
          :aria-current="isHubItemActive(item, path, tab) ? 'page' : undefined"
        >
          <component :is="item.icon" class="hub-tab-ico" />
          <span class="hub-tab-label">{{ item.label }}</span>
          <span v-if="item.superOnly && !isSuper" class="hub-tab-lock" :title="SUPER_ONLY_HINT">
            <Lock />
          </span>
        </RouterLink>
      </nav>
      <!-- 溢出时右缘给一颗翻页键：渐隐之外还有一个看得见、点得着的「还有」 -->
      <button
        v-if="edge !== 'none'"
        type="button"
        class="hub-more"
        :aria-label="edge === 'start' ? '往前翻页签' : '往后翻页签'"
        @click="scrollTabs"
      >
        <ChevronLeft v-if="edge === 'start'" />
        <ChevronRight v-else />
      </button>
    </div>

    <RouterView />
  </div>
</template>

<style scoped>
/* 标签条 = 一块横向的「场记板」：中心铭牌固定在最左，标签在右侧滑 */
.hub-bar {
  position: relative;
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 6px 8px;
  margin-bottom: 18px;
  border: 1px solid var(--au-glass-border);
  border-radius: var(--au-r-lg);
  background:
    linear-gradient(168deg, rgba(255, 255, 255, 0.05) 0%, rgba(255, 255, 255, 0.006) 42%, transparent 70%),
    var(--au-glass-soft);
  box-shadow: var(--au-rim-soft);
  -webkit-backdrop-filter: blur(20px) saturate(1.3);
  backdrop-filter: blur(20px) saturate(1.3);
}

html[data-theme='light'] .hub-bar {
  background:
    linear-gradient(168deg, rgba(255, 255, 255, 0.9) 0%, rgba(255, 255, 255, 0.5) 46%, rgba(255, 255, 255, 0.34) 100%),
    var(--au-glass-soft);
}

.hub-mark {
  display: flex;
  align-items: center;
  gap: 8px;
  flex: none;
  padding: 0 2px 0 1px;
}

/* 中心铭牌：主色玻璃小方片 + 光晖，和侧栏当前项同一套语汇 */
.hub-glyph {
  width: 28px;
  height: 28px;
  flex: none;
  display: grid;
  place-items: center;
  border-radius: var(--au-r-sm);
  color: var(--au-primary);
  background: linear-gradient(150deg, var(--au-primary-soft), rgba(140, 166, 255, 0.03));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.12), 0 8px 22px -12px var(--au-primary-glow);
}

.hub-glyph svg { width: 15px; height: 15px; }

.hub-mark-text {
  display: flex;
  flex-direction: column;
  min-width: 0;
  line-height: 1.18;
}

.hub-mark-name {
  font-size: var(--ax-fs-aux);
  font-weight: 650;
  color: var(--au-text);
  white-space: nowrap;
}

.hub-mark-meta {
  margin-top: 1px;
  font-size: var(--ax-fs-micro);
  font-weight: 600;
  letter-spacing: 0.08em;
  color: var(--au-text-4);
  white-space: nowrap;
}

/* 标签条：细分隔线把铭牌与标签分开；横向滚动、隐藏滚动条，鼠标滚轮与触控都可滑。
   右缘（以及滑到中段时的左缘）渐隐由 data-edge 决定：没有溢出就不画遮罩。 */
.hub-tabs {
  display: flex;
  align-items: center;
  gap: 2px;
  flex: 1;
  min-width: 0;
  overflow-x: auto;
  padding: 2px 6px 2px 12px;
  border-left: 1px solid var(--au-border);
  scrollbar-width: none;
  -ms-overflow-style: none;
}

.hub-tabs::-webkit-scrollbar { display: none; }

/* 翻页键：玻璃小圆扣在右缘，下面垫一层从左往右的渐隐，页签滑到它后面不会
   被硬切；只在本条真的有溢出时出现（edge !== none） */
.hub-more {
  position: absolute;
  right: 6px;
  top: 50%;
  transform: translateY(-50%);
  width: 22px;
  height: 22px;
  display: inline-grid;
  place-items: center;
  padding: 0;
  border: 1px solid var(--au-glass-border);
  border-radius: 50%;
  background: var(--au-glass-strong);
  color: var(--au-text-3);
  cursor: pointer;
  -webkit-backdrop-filter: blur(10px);
  backdrop-filter: blur(10px);
  box-shadow: var(--au-rim-soft), -10px 0 14px -8px rgba(0, 0, 0, 0.55);
  transition: color var(--au-fast) var(--au-ease), border-color var(--au-fast) var(--au-ease);
}

.hub-more svg { width: 13px; height: 13px; }

@media (hover: hover) and (pointer: fine) {
  .hub-more:hover { color: var(--au-text); border-color: var(--au-glass-border-hover); }
}

.hub-more:focus-visible { outline: 2px solid var(--au-border-focus); outline-offset: 1px; }

.hub-tabs[data-edge='end'] {
  -webkit-mask-image: linear-gradient(90deg, #000 0, #000 calc(100% - 28px), transparent 100%);
  mask-image: linear-gradient(90deg, #000 0, #000 calc(100% - 28px), transparent 100%);
}

.hub-tabs[data-edge='start'] {
  -webkit-mask-image: linear-gradient(90deg, transparent 0, #000 28px);
  mask-image: linear-gradient(90deg, transparent 0, #000 28px);
}

.hub-tabs[data-edge='both'] {
  -webkit-mask-image: linear-gradient(90deg, transparent 0, #000 28px, #000 calc(100% - 28px), transparent 100%);
  mask-image: linear-gradient(90deg, transparent 0, #000 28px, #000 calc(100% - 28px), transparent 100%);
}

.hub-tab {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex: none;
  padding: 6px 8px;
  border-radius: var(--au-r-sm);
  color: var(--au-text-3);
  font-size: var(--ax-fs-aux-sm);
  font-weight: 500;
  line-height: 1.2;
  text-decoration: none;
  white-space: nowrap;
  transition: background var(--au-fast) var(--au-ease), color var(--au-fast) var(--au-ease),
    box-shadow var(--au-fast) var(--au-ease);
}

@media (hover: hover) and (pointer: fine) {
  .hub-tab:hover {
    background: var(--au-violet-soft);
    color: var(--au-text);
  }
}

/* 当前标签：主色淡底 + 内描边，不用大面积实色（标签条本身已经够亮） */
.hub-tab.active {
  background: linear-gradient(120deg, var(--au-primary-soft) 0%, rgba(140, 166, 255, 0.04) 84%);
  color: var(--au-text);
  font-weight: 600;
  box-shadow: inset 0 0 0 1px var(--au-primary-border), 0 0 22px -14px var(--au-primary-glow);
}

.hub-tab:focus-visible {
  outline: 2px solid var(--au-border-focus);
  outline-offset: -2px;
}

.hub-tab-ico {
  width: 12px;
  height: 12px;
  flex: none;
  color: var(--au-text-4);
  transition: color var(--au-fast) var(--au-ease);
}

.hub-tab.active .hub-tab-ico {
  color: var(--au-primary);
  filter: drop-shadow(0 0 6px var(--au-primary-glow));
}

.hub-tab-lock {
  display: inline-grid;
  place-items: center;
  color: var(--au-text-4);
}

.hub-tab-lock svg { width: 11px; height: 11px; }

/* 窄屏：只留标签条，中心铭牌收进顶栏面包屑；标签继续横向滑 */
@media (max-width: 940px) {
  .hub-bar {
    gap: 0;
    padding: 5px;
    margin-bottom: 16px;
  }
  .hub-mark { display: none; }
  .hub-tabs {
    padding: 1px 0;
    border-left: 0;
  }
  .hub-tab { padding: 7px 8px; }
  /* 窄屏渐隐收窄：后一个标签的图标会从渐隐里透出一点，读得出「后面还有」 */
  .hub-tabs[data-edge='end'] {
    -webkit-mask-image: linear-gradient(90deg, #000 0, #000 calc(100% - 24px), transparent 100%);
    mask-image: linear-gradient(90deg, #000 0, #000 calc(100% - 24px), transparent 100%);
  }
  .hub-tabs[data-edge='both'] {
    -webkit-mask-image: linear-gradient(90deg, transparent 0, #000 24px, #000 calc(100% - 24px), transparent 100%);
    mask-image: linear-gradient(90deg, transparent 0, #000 24px, #000 calc(100% - 24px), transparent 100%);
  }
}
</style>
