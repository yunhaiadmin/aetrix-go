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
import { computed } from 'vue'
import { defineAsyncComponentWithChunkRecovery } from '@/utils/chunkRecovery'
import { useRoute, useRouter } from 'vue-router'

const OperationLogs = defineAsyncComponentWithChunkRecovery(() => import('./OperationLogs.vue'))
const DualDriveAudit = defineAsyncComponentWithChunkRecovery(() => import('./DualDriveAudit.vue'))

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
/* 页内视图切换（Bento 定稿的 sub-seg）：两块胶囊装在一条浅槽里，
   当前块是抬升面；提示只在选中的块里出现，不抢标题。 */
.logs-shell {
  position: relative;
  height: 100%;
  gap: 0;
}
/* 日志子页吃掉剩余高度：卡片在定稿里是撑满的 */
.logs-shell .tab-panel {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}

.tab-bar {
  position: absolute;
  top: 2px;
  right: 0;
  z-index: 3;
  display: inline-flex;
  align-items: center;
  align-self: flex-end;
  gap: 4px;
  padding: 4px;
  margin-top: 0;
  border: 1px solid var(--bx-line);
  border-radius: 999px;
  background: var(--bx-card);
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
  padding: 6px 13px;
  background: none;
  border: none;
  border-radius: 999px;
  color: var(--bx-text-2);
  font: inherit;
  font-size: var(--ax-fs-aux-sm);
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
  transition: color 160ms ease, background 160ms ease;
}
.tab-btn:hover { color: var(--bx-text-1); }
.tab-btn:focus-visible { outline: 2px solid var(--bx-butter); outline-offset: 1px; }
.tab-btn.active {
  color: var(--bx-text-1);
  font-weight: 700;
  background: var(--bx-card-hi);
  box-shadow: inset 0 0 0 1px var(--bx-line);
}
.tab-hint {
  display: none;
  font-size: var(--ax-fs-micro);
  color: var(--bx-text-3);
  font-weight: 400;
  white-space: nowrap;
}
.tab-btn.active .tab-hint { display: inline; }
.tab-panel { min-width: 0; }

@media (max-width: 640px) {
  .tab-bar { position: static; align-self: flex-start; margin-bottom: 10px; justify-content: center; }
  .logs-shell { height: auto; }
  .logs-shell .tab-panel { flex: none; display: block; }
  .tab-hint { display: none; }
}
</style>
