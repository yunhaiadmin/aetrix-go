<script setup lang="ts">
/**
 * 中心工作区外壳（2026-12-13 五中心重构）
 *
 * 侧栏只留 5 个顶级中心，子页面不再铺在侧栏里，而是收在这个页面顶部的
 * 标签条中：进入任一子页会先看到「它在哪个中心、同中心还有哪些页」，
 * 一个屏宽内横向滑完，不用回到侧栏找第二列。
 *
 * 路由不变：标签全是各自现有的路由地址（含 /logs?tab=audit 这类宿主页
 * 标签入口），点标签就是普通的路由跳转——深链、收藏、⌘K 与路由契约检查
 * 都照旧；本组件只负责画标签条，再把当前路由的页面渲染在下面。
 */
import { computed } from 'vue'
import { RouterLink, RouterView, useRoute } from 'vue-router'
import { Lock } from 'lucide-vue-next'
import {
  canonicalPath, hubItems, hubOf, isHubItemActive,
} from '@/composables/adminNav'
import { useAuthStore } from '@/stores/auth'

const route = useRoute()
const auth = useAuthStore()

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
      <nav class="hub-tabs" :aria-label="`${hub.title} 中心子页面`">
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
    </div>

    <RouterView />
  </div>
</template>

<style scoped>
/* 标签条 = 一块横向的「场记板」：中心铭牌固定在最左，标签在右侧滑 */
.hub-bar {
  display: flex;
  align-items: center;
  gap: 14px;
  padding: 7px 9px;
  margin-bottom: 24px;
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
  gap: 9px;
  flex: none;
  padding: 0 3px;
}

/* 中心铭牌：主色玻璃小方片 + 光晖，和侧栏当前项同一套语汇 */
.hub-glyph {
  width: 30px;
  height: 30px;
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
  line-height: 1.2;
}

.hub-mark-name {
  font-size: var(--ax-fs-aux);
  font-weight: 650;
  color: var(--au-text);
  white-space: nowrap;
}

.hub-mark-meta {
  margin-top: 2px;
  font-size: var(--ax-fs-micro);
  font-weight: 600;
  letter-spacing: 0.1em;
  color: var(--au-text-4);
  white-space: nowrap;
}

/* 标签条：细分隔线把铭牌与标签分开；横向滚动、隐藏滚动条，鼠标滚轮与触控都可滑 */
.hub-tabs {
  display: flex;
  align-items: center;
  gap: 3px;
  flex: 1;
  min-width: 0;
  overflow-x: auto;
  padding: 2px 2px 2px 14px;
  border-left: 1px solid var(--au-border);
  scrollbar-width: none;
  -ms-overflow-style: none;
  scroll-snap-type: x proximity;
  /* 右缘渐隐：告诉人“后面还有”，切掉的标签不会像被硬剪断 */
  -webkit-mask-image: linear-gradient(90deg, #000 0, #000 calc(100% - 22px), transparent 100%);
  mask-image: linear-gradient(90deg, #000 0, #000 calc(100% - 22px), transparent 100%);
}

.hub-tabs::-webkit-scrollbar { display: none; }

.hub-tab {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex: none;
  padding: 7px 11px;
  border-radius: var(--au-r-sm);
  color: var(--au-text-3);
  font-size: var(--ax-fs-aux-sm);
  font-weight: 500;
  line-height: 1.2;
  text-decoration: none;
  white-space: nowrap;
  scroll-snap-align: start;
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
  width: 14px;
  height: 14px;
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
    padding: 6px;
    margin-bottom: 18px;
  }
  .hub-mark { display: none; }
  .hub-tabs {
    padding: 2px;
    border-left: 0;
  }
  .hub-tab { padding: 7px 10px; }
}
</style>
