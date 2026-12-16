<script setup lang="ts">
/**
 * 中心工作区（Bento 悬浮总览版，2026-12-13 定版；2026-12-16 菜单归并两层化）
 *
 * 只做两件事：
 *   1. 顶部两层胶囊标签条 —— 上层当前中心的工作台（点台落该台默认段，
 *      当前台墨色实底），下层当前台的段（当前段暖黄油实底 + 墨色字，
 *      定稿口径），上层右侧是真实服务状态、⌘K 与外观切换；
 *      真源 composables/adminNav.ts（中心 → 工作台 → 入口）；
 *   2. 下面渲染当前路由的页面。带右列的页面（总览 / 用户）在路由 meta 上标 deck，
 *      这时正文区不滚、由页面自己分栏滚动，右列才能贴住壳的右缘。
 *
 * 路由不变：台与段全是各自现有的路由地址（含 /logs?tab=audit 这类宿主页
 * 标签入口），点标签就是普通的路由跳转——深链、收藏、⌘K 与路由契约检查
 * 都照旧。工单插件关时客服台只剩求片一段，段条整段只留求片。
 */
import { computed, inject, nextTick, onMounted, onUnmounted, provide, ref, watch } from 'vue'
import { RouterLink, RouterView, useRoute } from 'vue-router'
import { Search, Sun, Moon, Lock } from 'lucide-vue-next'
import {
  benchHome, benchItems, benchOf, canonicalPath, hubBenches, hubOf, isHubItemActive,
} from '@/composables/adminNav'
import { useAuthStore } from '@/stores/auth'
import { fetchBackendServices, type BackendServiceStatus } from '@/api/admin'

const route = useRoute()
const auth = useAuthStore()

/** 告诉页头「你在中心工作区里」：中心名已经由标签条交代过，别再写一遍 */
provide('auHubShell', true)

/** 壳提供的动作与真实计数（Layout.vue provide） */
interface BxShell {
  openPalette: () => void
  toggleTheme: () => void
  isDarkTheme: { value: boolean }
  hubCounts: { tickets: number | null; orders: number | null; media: number | null }
  ticketsPluginEnabled: { value: boolean }
}
const shell = inject<(BxShell & Record<string, unknown>) | null>('bxShell', null)

/** 不是 super 时被标记的入口：能看，保存会被服务端拒绝（与图标坞同一口径） */
const isSuper = computed(() => auth.admin?.is_super !== false)
const SUPER_ONLY_HINT = '需要超级管理员角色：可以查看，保存会被服务端拒绝'

const path = computed(() => {
  const rec = route.matched[route.matched.length - 1]
  return canonicalPath(rec?.path || route.path)
})
const tab = computed(() => route.query.tab as string | undefined)

const hub = computed(() => hubOf(path.value, tab.value))
/** 上层：当前中心的工作台；下层：当前台的段（插件显隐已在真源折算） */
const benches = computed(() => hubBenches(hub.value))
const bench = computed(() => benchOf(hub.value, path.value, tab.value))
const items = computed(() => benchItems(bench.value))

/** 带常驻右列的页面：正文区交给页面自己分栏滚动 */
const hasDeck = computed(() => Boolean(route.meta.deck))

/** 标签上的真实计数：只有工单入口带（定稿「工单 (6)」） */
function tabCount(itemPath: string): number | null {
  if (itemPath !== '/tickets') return null
  const n = shell?.hubCounts?.tickets
  return n && n > 0 ? n : null
}

// ==================== 服务状态（真实 /services/status） ====================

const services = ref<BackendServiceStatus[] | null>(null)
const serviceAt = ref('')

/**
 * 系统健康呼吸灯（v3 · 2026-12-15）
 *
 * 三态，全部由真数决定，不另造指标：
 *   - 稳态（绿点极淡）：每个服务角色都是 healthy；
 *   - 脉冲（柔和琥珀）：有服务异常 / 心跳滱后 / 无心跳——worker 心跳滱后就是
 *     队列在积压（真积压时宁可让灯闪，也不把「有待办」当成异常常态）；
 *   - 静默（灰点）：服务状态本身没拿到。
 * 悬停提示里带真实待办计数（只作参考，不参与点色）。
 */
const healthTone = computed<'ok' | 'warn' | 'mute'>(() => {
  const list = services.value
  if (!list || !list.length) return 'mute'
  return list.some((s) => s.status !== 'healthy') ? 'warn' : 'ok'
})

const backlogHint = computed(() => {
  const c = shell?.hubCounts
  if (!c) return ''
  const parts: string[] = []
  if (c.tickets != null && c.tickets > 0) parts.push(`工单 ${c.tickets}`)
  if (c.orders != null && c.orders > 0) parts.push(`待支付 ${c.orders}`)
  if (c.media != null && c.media > 0) parts.push(`待审 ${c.media}`)
  return parts.length ? ` · 待办 ${parts.join(' / ')}` : ''
})

const healthHint = computed(() => {
  if (healthTone.value === 'mute') return '服务状态暂未拿到'
  const base = healthTone.value === 'warn'
    ? '有服务异常或队列心跳滞后，值得看一眼'
    : '服务全绿'
  return `${base}${backlogHint.value}`
})

const serviceSummary = computed(() => {
  const list = services.value
  if (!list || !list.length) return { text: '服务状态暂未拿到', tone: 'is-mute' }
  const healthy = list.filter((s) => s.status === 'healthy').length
  const stamp = serviceAt.value ? ` · ${serviceAt.value}` : ''
  return healthy === list.length
    ? { text: `所有服务运行正常${stamp}`, tone: '' }
    : { text: `${healthy} / ${list.length} 服务正常${stamp}`, tone: 'is-warn' }
})

async function loadServices() {
  try {
    const res = await fetchBackendServices()
    services.value = res.services
    const d = new Date()
    serviceAt.value = `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
  } catch {
    services.value = null
  }
}

// ==================== 标签条：当前台与当前段滑进视野 ====================

const stripRef = ref<HTMLElement | null>(null)

function revealActive() {
  // 两层各自横滑：当前台、当前段居中滑进视野（贴边会被右缘淡出遮罩吃掉）
  for (const sel of ['.bx-bench-pill.active', '.bx-seg-pill.active']) {
    stripRef.value
      ?.querySelector<HTMLElement>(sel)
      ?.scrollIntoView({ inline: 'center', block: 'nearest' })
  }
}

watch(() => [path.value, tab.value, bench.value.id, items.value.length], async () => {
  await nextTick()
  revealActive()
})

onMounted(() => {
  revealActive()
  if (hub.value.id === 'pulse') void loadServices()
})

let socketTimer: ReturnType<typeof setTimeout> | undefined
watch(() => hub.value.id, (id) => {
  if (id !== 'pulse') return
  clearTimeout(socketTimer)
  socketTimer = setTimeout(() => { void loadServices() }, 0)
})
onUnmounted(() => clearTimeout(socketTimer))
</script>

<template>
  <div ref="stripRef" class="bx-strip">
    <div class="bx-strip-top">
      <!-- 上层：当前中心的工作台，点台落该台默认段（元数据台 → 识别审查） -->
      <nav class="bx-bench" :aria-label="`${hub.title} 工作台`">
        <RouterLink
          v-for="b in benches"
          :key="b.id"
          :to="benchHome(b)"
          class="bx-bench-pill"
          :class="{ active: b.id === bench.id }"
          :aria-current="b.id === bench.id ? 'true' : undefined"
        >
          {{ b.title }}
        </RouterLink>
      </nav>

      <div class="bx-strip-right">
        <!-- 服务状态：只在总览亮出来（定稿里其它中心顶栏只留 ⌘K）。
             左边那盏点就是系统健康呼吸灯：全绿时极淡稳态，异常时琥珀脉冲。 -->
        <span
          v-if="hub.id === 'pulse'"
          class="bx-sync"
          :class="serviceSummary.tone"
          :title="`${healthHint}${services ? ` · ${services.length} 个服务角色` : ''}`"
          :aria-label="healthHint"
        >
          <i :class="`is-${healthTone}`" aria-hidden="true" />{{ serviceSummary.text }}
        </span>

        <button
          type="button"
          class="bx-cmd"
          title="命令搜索（⌘K / Ctrl+K）"
          aria-label="命令搜索"
          @click="shell?.openPalette()"
        >
          <Search />
          <span>搜索页面或操作</span>
          <span class="bx-kbd">⌘K</span>
        </button>

        <button
          type="button"
          class="bx-iconbtn"
          :title="shell?.isDarkTheme?.value ? '切换到浅色外观' : '切换到深色外观'"
          aria-label="切换外观"
          @click="shell?.toggleTheme()"
        >
          <Sun v-if="shell?.isDarkTheme?.value" />
          <Moon v-else />
        </button>
      </div>
    </div>

    <!-- 下层：当前台的段，形态与归并前的标签条一致（计数/锁标跟段走） -->
    <nav class="bx-seg" :aria-label="`${bench.title} 子页面`">
      <RouterLink
        v-for="item in items"
        :key="item.to ?? item.path"
        :to="item.to ?? item.path"
        class="bx-seg-pill"
        :class="{ active: isHubItemActive(item, path, tab) }"
        :aria-current="isHubItemActive(item, path, tab) ? 'page' : undefined"
      >
        {{ item.label }}
        <span v-if="tabCount(item.path) != null" class="bx-seg-count">({{ tabCount(item.path) }})</span>
        <span v-if="item.superOnly && !isSuper" class="bx-seg-lock" :title="SUPER_ONLY_HINT">
          <Lock />
        </span>
      </RouterLink>
    </nav>
  </div>

  <div class="bx-body" :class="{ 'bx-body--deck': hasDeck }">
    <RouterView />
  </div>
</template>
