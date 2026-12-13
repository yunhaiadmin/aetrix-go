<script setup lang="ts">
/**
 * 操作日志（外壳）：两页并一页
 *
 * - 操作日志：管理员操作审计流水（原操作日志页，OperationLogs.vue）；
 * - 双盘审计：个人盘 + 贡献池全程留痕只读查询（DualDriveAudit.vue，
 *   原独立页 /admin/audit 应用户布局纪律并入本页，旧地址跳到本标签）。
 *
 * 两个标签页各自是一整页、按需加载；当前标签与 ?tab= 同步，刷新不丢
 * （与 Governance.vue 同一写法）。
 */
import { computed, defineAsyncComponent } from 'vue'
import { useRoute, useRouter } from 'vue-router'

const OperationLogs = defineAsyncComponent(() => import('./OperationLogs.vue'))
const DualDriveAudit = defineAsyncComponent(() => import('./DualDriveAudit.vue'))

type LogsTab = 'logs' | 'audit'

const route = useRoute()
const router = useRouter()

const activeTab = computed<LogsTab>({
  get: () => (route.query.tab === 'audit' ? 'audit' : 'logs'),
  set: (tab) => {
    if (tab === activeTab.value) return
    router.replace({ query: { ...route.query, tab } })
  },
})
</script>

<template>
  <!-- 两个子页各自带 PageHeader，这里只放标签条 -->
  <div class="admin-page logs-shell">
    <div class="tab-bar" role="tablist" aria-label="操作日志">
      <button
        id="logs-tab-logs"
        type="button"
        role="tab"
        class="tab-btn"
        :class="{ active: activeTab === 'logs' }"
        :aria-selected="activeTab === 'logs'"
        aria-controls="logs-panel"
        @click="activeTab = 'logs'"
      >
        操作日志
        <span class="tab-hint">管理员操作审计流水</span>
      </button>
      <button
        id="logs-tab-audit"
        type="button"
        role="tab"
        class="tab-btn"
        :class="{ active: activeTab === 'audit' }"
        :aria-selected="activeTab === 'audit'"
        aria-controls="logs-panel"
        @click="activeTab = 'audit'"
      >
        双盘审计
        <span class="tab-hint">个人盘 + 贡献池留痕 · 只读查询</span>
      </button>
    </div>

    <div
      id="logs-panel"
      class="tab-panel"
      role="tabpanel"
      :aria-labelledby="activeTab === 'logs' ? 'logs-tab-logs' : 'logs-tab-audit'"
    >
      <!-- KeepAlive：来回切标签不重拉数据、不丢筛选 -->
      <KeepAlive>
        <OperationLogs v-if="activeTab === 'logs'" />
        <DualDriveAudit v-else />
      </KeepAlive>
    </div>
  </div>
</template>

<style scoped>
/* 页内视图切换：用「分段控件」而不是第二排标签——上面刚是中心标签条（胶囊），
   这里再排一排胶囊会读成同一层导航；带边框的分段控件明确是「同一页的两个视图」。
   提示文字仍留在段内，小一档、淡一档，不抢标题。 */
.tab-bar {
  display: inline-flex;
  align-items: center;
  /* 父级 .admin-page 是 flex 列：不给 align-self 会被拉成满宽（一块空条） */
  align-self: flex-start;
  gap: 2px;
  padding: 3px;
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-full);
  background: var(--au-glass-soft);
  box-shadow: var(--au-rim-soft);
  max-width: 100%;
  overflow-x: auto;
  scrollbar-width: none;
}
.tab-bar::-webkit-scrollbar { display: none; }

.tab-btn {
  display: inline-flex;
  align-items: baseline;
  gap: 7px;
  flex: none;
  padding: 5px 12px;
  background: none;
  border: none;
  border-radius: var(--au-r-full);
  color: var(--au-text-3);
  font: inherit;
  font-size: var(--ax-fs-aux-sm);
  font-weight: 500;
  cursor: pointer;
  white-space: nowrap;
  transition: color var(--au-fast) var(--au-ease), background var(--au-fast) var(--au-ease),
    box-shadow var(--au-fast) var(--au-ease);
}
.tab-btn:hover { color: var(--au-text); }
.tab-btn:focus-visible { outline: 2px solid var(--au-border-focus); outline-offset: 1px; }
.tab-btn.active {
  color: var(--au-text);
  font-weight: 600;
  background: var(--au-surface);
  box-shadow: var(--au-shadow-1), inset 0 0 0 1px var(--au-border);
}
/* 提示只在选中段显示：未选中的段只留标签，控件一行永远放得下（四段带长提示
   会顶出右缘，被切掉的段不适合当导航）；选中段的提示正好说明「现在看的是什么」 */
.tab-hint {
  display: none;
  font-size: var(--ax-fs-micro);
  color: var(--au-text-4);
  font-weight: 400;
  white-space: nowrap;
}
.tab-btn.active .tab-hint { display: inline; color: var(--au-text-3); }
.tab-panel { min-width: 0; }
/* 段间发丝分隔线：未选中的段没有底色，靠这条线才读得出「几段」，不会被读成
   一整句（举报终审 … 治理停权 … 一眼分开）；选中段两侧不画线。 */
.tab-btn + .tab-btn { position: relative; }
.tab-btn + .tab-btn::before {
  content: '';
  position: absolute;
  left: -1px;
  top: 22%;
  bottom: 22%;
  width: 1px;
  background: var(--au-border);
}
.tab-btn.active::before,
.tab-btn.active + .tab-btn::before { opacity: 0; }

/* 窄屏：提示文字收起（标题本身已经说清楚了），只留两段切换 */
@media (max-width: 640px) {
  .tab-hint { display: none; }
  .tab-btn { padding: 6px 13px; font-size: var(--ax-fs-caption); }
}
</style>
