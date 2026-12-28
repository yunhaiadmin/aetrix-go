<script setup lang="ts">
/**
 * 举报与停权（活动治理 Step 2 管理端）：两页并一页
 *
 * - 举报终审：复核达标升级上来的举报（escalated）由管理员受理 / 驳回；
 * - 治理停权：恶意举报自动停权 + 管理员手动停权 / 撤销；
 * - 治理冻结（2026-11-24，O-02 补缺）：Step 4 的 GovernanceFreeze——
 *   冻结治理特权 / 解冻 / 治理审计日志，与停权是两套独立机制。
 *   后端是 governance_admin.py（/api/admin/governance/freezes 等）。
 * - 可见性复核（2026-11-24，O-02 补缺）：可见性治理队列准入 / 驳回，
 *   只留痕、不改变露出结果。后端是 admin_media_governance.py
 *   （/api/admin/emby/visibility-governance），与其余两页不同源。
 *
 * 四个标签页各自是一整页、按需加载；当前标签与 ?tab= 同步，刷新不丢（与 Welfare.vue 同一写法）。
 * 后端：backend/api/governance_report.py 的 admin_router（/api/admin/governance）。
 */
import { computed } from 'vue'
import { defineAsyncComponentWithChunkRecovery } from '@/utils/chunkRecovery'
import { useRoute, useRouter } from 'vue-router'

const GovernanceReports = defineAsyncComponentWithChunkRecovery(() => import('./GovernanceReports.vue'))
const GovernanceSuspensions = defineAsyncComponentWithChunkRecovery(() => import('./GovernanceSuspensions.vue'))
const GovernanceFreezes = defineAsyncComponentWithChunkRecovery(() => import('./GovernanceFreezes.vue'))
const GovernanceVisibility = defineAsyncComponentWithChunkRecovery(() => import('./GovernanceVisibility.vue'))

type GovernanceTab = 'reports' | 'suspensions' | 'freezes' | 'visibility'

const route = useRoute()
const router = useRouter()

const activeTab = computed<GovernanceTab>({
  get: () => (route.query.tab === 'suspensions'
    ? 'suspensions'
    : route.query.tab === 'freezes'
      ? 'freezes'
      : route.query.tab === 'visibility'
        ? 'visibility'
        : 'reports'),
  set: (tab) => {
    if (tab === activeTab.value) return
    router.replace({ query: { ...route.query, tab } })
  },
})
</script>

<template>
  <!-- 两个子页各自带 PageHeader，这里只放标签条 -->
  <div class="admin-page governance-page">
    <div class="tab-bar" role="tablist" aria-label="举报与停权">
      <button
        id="governance-tab-reports"
        type="button"
        role="tab"
        class="tab-btn"
        :class="{ active: activeTab === 'reports' }"
        :aria-selected="activeTab === 'reports'"
        aria-controls="governance-panel"
        @click="activeTab = 'reports'"
      >
        举报终审
        <span class="tab-hint">终审队列 / 受理 / 驳回</span>
      </button>
      <button
        id="governance-tab-suspensions"
        type="button"
        role="tab"
        class="tab-btn"
        :class="{ active: activeTab === 'suspensions' }"
        :aria-selected="activeTab === 'suspensions'"
        aria-controls="governance-panel"
        @click="activeTab = 'suspensions'"
      >
        治理停权
        <span class="tab-hint">停权列表 / 手动停权 / 撤销</span>
      </button>
      <button
        id="governance-tab-freezes"
        type="button"
        role="tab"
        class="tab-btn"
        :class="{ active: activeTab === 'freezes' }"
        :aria-selected="activeTab === 'freezes'"
        aria-controls="governance-panel"
        @click="activeTab = 'freezes'"
      >
        治理冻结
        <span class="tab-hint">冻结治理特权 / 解冻 / 审计日志</span>
      </button>
      <button
        id="governance-tab-visibility"
        type="button"
        role="tab"
        class="tab-btn"
        :class="{ active: activeTab === 'visibility' }"
        :aria-selected="activeTab === 'visibility'"
        aria-controls="governance-panel"
        @click="activeTab = 'visibility'"
      >
        可见性复核
        <span class="tab-hint">治理队列 / 准入 / 驳回（只留痕）</span>
      </button>
    </div>

    <div
      id="governance-panel"
      class="tab-panel"
      role="tabpanel"
      :aria-labelledby="activeTab === 'reports' ? 'governance-tab-reports' : activeTab === 'suspensions' ? 'governance-tab-suspensions' : activeTab === 'freezes' ? 'governance-tab-freezes' : 'governance-tab-visibility'"
    >
      <!-- KeepAlive：来回切标签不重拉数据、不丢筛选 -->
      <KeepAlive>
        <GovernanceReports v-if="activeTab === 'reports'" />
        <GovernanceSuspensions v-else-if="activeTab === 'suspensions'" />
        <GovernanceFreezes v-else-if="activeTab === 'freezes'" />
        <GovernanceVisibility v-else />
      </KeepAlive>
    </div>
  </div>
</template>

<style scoped>
/* 页内视图切换（2026-12-13 精修统一口径）：用「分段控件」而不是第二排标签。
   上面刚是中心标签条（胶囊行），这里再排一排带下划线的大标签会被读成同一层
   导航；带边框的分段控件明确是「同一页的几个视图」。提示文字留在段内，小一
   档、淡一档，不抢标题。与 Logs.vue / Governance.vue / Servers.vue 三处同款。 */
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

/* 窄屏：提示文字收起（标题本身已经说清楚了），只留几段切换 */
@media (max-width: 640px) {
  .tab-hint { display: none; }
  .tab-btn { padding: 6px 13px; font-size: var(--ax-fs-caption); }
}
</style>
