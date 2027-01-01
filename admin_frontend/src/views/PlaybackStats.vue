<script setup lang="ts">
/**
 * 播放统计统一视图（2027-01-01 用户批准）：客户端 × 线路 × 成功率
 * 一页看完，服务客服自检。只复用现有量测，不新增埋点；口径真源
 * 在后端 internal/biz/playback_stats_view.go，本页把口径写在明处：
 * - 线路是订阅权益大类，不是实际入口 Host（现有量测不记入口）；
 * - 成功定义各分区不同（有效播放 / resolve ok / 网页 attempt
 *   success），分区标题下逐条写清；
 * - 样本不足（分母 < 后端下发的 min_sample）只标「样本不足」、
 *   成功率不上色，不拿小样本冒充结论；分母为 0 显示 —；
 * - relay 是进程启动以来累计值，不是窗口值，取不到明示。
 */
import { computed, onMounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { Activity, Gauge, MonitorPlay, RefreshCw, Route } from 'lucide-vue-next'
import { EmptyState, PageHeader, SectionCard } from '@/components/ui'
import { fetchPlaybackStatsView } from '@/api/playback-stats'
import type { PlaybackStatsRow, PlaybackStatsView } from '@/api/playback-stats'

const hours = ref<24 | 168>(168)
const loading = ref(false)
const view = ref<PlaybackStatsView | null>(null)
const loadError = ref('')

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    view.value = await fetchPlaybackStatsView(hours.value)
  } catch {
    loadError.value = '播放统计暂时查不到，请稍后重试'
    ElMessage.error(loadError.value)
  } finally {
    loading.value = false
  }
}

function setHours(h: 24 | 168) {
  if (hours.value === h) return
  hours.value = h
  void load()
}

const windowLabel = computed(() => (hours.value === 24 ? '近 24 小时' : '近 7 天'))
const minSample = computed(() => view.value?.min_sample ?? 20)

function rateText(row: PlaybackStatsRow): string {
  if (row.rate === null || row.rate === undefined) return '—'
  return `${(row.rate * 100).toFixed(1)}%`
}

/** 成功率上色只许样本充足时：≥97% 绿、90–97% 黄、<90% 红。 */
function rateClass(row: PlaybackStatsRow): string {
  if (!row.sufficient || row.rate === null || row.rate === undefined) return 'is-muted'
  if (row.rate >= 0.97) return 'is-good'
  if (row.rate >= 0.9) return 'is-warn'
  return 'is-bad'
}

function msText(v: number | null | undefined): string {
  if (v === null || v === undefined) return '—'
  return `${Math.round(v)} ms`
}

function numText(v: number | undefined): string {
  if (v === undefined || v === null) return '—'
  return v.toLocaleString('en-US')
}

const gate = computed(() => view.value?.web_gate_7d.data ?? null)
const relay = computed(() => view.value?.relay.data ?? null)

const GATE_REASON_TEXT: Record<string, string> = {
  insufficient_samples: '样本不足',
  success_rate_below_threshold: '成功率未达门槛',
  first_frame_samples_missing: '首帧样本缺失',
  first_frame_p50_above_threshold: '首帧 p50 超门槛',
  first_frame_p95_above_threshold: '首帧 p95 超门槛',
}

onMounted(load)
</script>

<template>
  <div class="playback-stats">
    <PageHeader
      title="播放统计"
      :description="`客户端 × 线路 × 成功率统一视图（${windowLabel}），客服自检先看这里分清全站、单客户端还是单线路问题。`"
    >
      <template #actions>
        <div class="ps-actions">
          <div class="ps-toggle" role="group" aria-label="时间窗">
            <button type="button" :class="{ 'is-on': hours === 24 }" @click="setHours(24)">24 小时</button>
            <button type="button" :class="{ 'is-on': hours === 168 }" @click="setHours(168)">7 天</button>
          </div>
          <button type="button" class="ps-refresh" :disabled="loading" @click="load">
            <RefreshCw :size="14" /> 刷新
          </button>
        </div>
      </template>
    </PageHeader>

    <p v-if="view" class="ps-window">
      窗口 {{ view.since.replace('T', ' ') }} 至 {{ view.until.replace('T', ' ') }}（服务器时间）；
      分母小于 {{ minSample }} 的行标「样本不足」，成功率不上色、不作结论。
    </p>
    <EmptyState v-if="loadError && !view" :title="loadError" description="接口恢复后点刷新即可，不影响其它页面。" />

    <template v-if="view">
      <!-- 客户端 × 线路矩阵 -->
      <SectionCard
        title="客户端 × 线路"
        :icon="Route"
        :meta="windowLabel"
        description="第三方客户端会话（emby_playback_sessions）。线路为订阅权益大类，不是实际入口；成功 = 有效播放（有播放位置或会话持续 ≥30 秒），未达 = 未起播/秒退。"
      >
        <p v-if="view.client_line.error" class="ps-error">{{ view.client_line.error }}</p>
        <EmptyState
          v-else-if="!view.client_line.data?.length"
          title="窗口内没有客户端会话"
          description="没有样本就不下结论，等有播放后再看。"
        />
        <div v-else class="ps-table-wrap">
          <table class="ps-table">
            <thead>
              <tr><th>客户端</th><th>线路（权益）</th><th>会话</th><th>有效播放</th><th>未起播/秒退</th><th>成功率</th></tr>
            </thead>
            <tbody>
              <tr v-for="row in view.client_line.data" :key="`${row.dim_a}|${row.dim_b}`">
                <td>{{ row.dim_a }}</td>
                <td>{{ row.dim_b }}</td>
                <td>{{ numText(row.total) }}</td>
                <td>{{ numText(row.success) }}</td>
                <td>{{ numText(row.failed) }}</td>
                <td>
                  <span class="ps-rate" :class="rateClass(row)">{{ rateText(row) }}</span>
                  <span v-if="!row.sufficient" class="ps-tag">样本不足</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </SectionCard>

      <!-- 起播 resolve 事件 -->
      <SectionCard
        title="起播 resolve 事件"
        :icon="Activity"
        :meta="windowLabel"
        description="emby_play_start_events 按来源 × 取流方式分组，成功 = resolve 结果 ok。写入侧 60 秒同键节流去重，计数是起播事件数、不是取流请求数。"
      >
        <p v-if="view.resolve.error" class="ps-error">{{ view.resolve.error }}</p>
        <EmptyState
          v-else-if="!view.resolve.data?.rows.length"
          title="窗口内没有起播事件"
          description="没有样本就不下结论。"
        />
        <template v-else>
          <div class="ps-table-wrap">
            <table class="ps-table">
              <thead>
                <tr><th>来源</th><th>取流方式</th><th>事件</th><th>ok</th><th>error</th><th>成功率</th><th>resolve 均值</th><th>最大值</th></tr>
              </thead>
              <tbody>
                <tr v-for="row in view.resolve.data.rows" :key="`${row.dim_a}|${row.dim_b}`">
                  <td>{{ row.dim_a }}</td>
                  <td>{{ row.dim_b }}</td>
                  <td>{{ numText(row.total) }}</td>
                  <td>{{ numText(row.success) }}</td>
                  <td>{{ numText(row.failed) }}</td>
                  <td>
                    <span class="ps-rate" :class="rateClass(row)">{{ rateText(row) }}</span>
                    <span v-if="!row.sufficient" class="ps-tag">样本不足</span>
                  </td>
                  <td>{{ msText(row.avg_resolve_ms) }}</td>
                  <td>{{ msText(row.max_resolve_ms) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <p v-if="view.resolve.data.by_error_kind.length" class="ps-note">
            error_kind 分布：
            <span v-for="e in view.resolve.data.by_error_kind" :key="e.error_kind" class="ps-chip">
              {{ e.error_kind }} × {{ numText(e.total) }}
            </span>
          </p>
        </template>
      </SectionCard>

      <!-- 网页播放 -->
      <SectionCard
        title="网页播放"
        :icon="MonitorPlay"
        :meta="windowLabel"
        description="web_player_attempts 按管线分组。成功率分母 = success + failure；放弃、门禁拦截、未终态单列不进分母。首帧为 success 的 p50 / p95。"
      >
        <p v-if="view.web.error" class="ps-error">{{ view.web.error }}</p>
        <EmptyState
          v-else-if="!view.web.data?.length"
          title="窗口内没有网页播放 attempt"
          description="没有样本就不下结论。"
        />
        <div v-else class="ps-table-wrap">
          <table class="ps-table">
            <thead>
              <tr><th>管线</th><th>eligible</th><th>success</th><th>failure</th><th>成功率</th><th>首帧 p50</th><th>首帧 p95</th><th>放弃/门禁/未终态</th></tr>
            </thead>
            <tbody>
              <tr v-for="row in view.web.data" :key="row.dim_a">
                <td>{{ row.dim_a }}</td>
                <td>{{ numText(row.total) }}</td>
                <td>{{ numText(row.success) }}</td>
                <td>{{ numText(row.failed) }}</td>
                <td>
                  <span class="ps-rate" :class="rateClass(row)">{{ rateText(row) }}</span>
                  <span v-if="!row.sufficient" class="ps-tag">样本不足</span>
                </td>
                <td>{{ msText(row.first_frame_p50_ms) }}</td>
                <td>{{ msText(row.first_frame_p95_ms) }}</td>
                <td>{{ numText(row.abandoned) }} / {{ numText(row.gate_blocked) }} / {{ numText(row.incomplete) }}</td>
              </tr>
            </tbody>
          </table>
        </div>

        <div class="ps-gate">
          <p v-if="view.web_gate_7d.error" class="ps-error">7 天门槛汇总：{{ view.web_gate_7d.error }}</p>
          <template v-else-if="gate">
            <strong>网页播放 7 天门槛：{{ gate.gate_pass ? '已过门槛' : '未过门槛' }}</strong>
            <span>
              eligible {{ numText(gate.attempts_eligible) }} / 需 {{ gate.thresholds.min_attempts_eligible }}，
              成功率 {{ gate.success_rate === null ? '—' : `${(gate.success_rate * 100).toFixed(1)}%` }}
              / 需 {{ (gate.thresholds.min_success_rate * 100).toFixed(0) }}%，
              首帧 p50 {{ msText(gate.first_frame_p50_ms) }} / p95 {{ msText(gate.first_frame_p95_ms) }}
            </span>
            <span v-if="gate.gate_reasons.length" class="ps-tag">
              {{ gate.gate_reasons.map((r) => GATE_REASON_TEXT[r] ?? r).join('、') }}
            </span>
          </template>
        </div>
      </SectionCard>

      <!-- relay 热缓存 -->
      <SectionCard
        title="relay 热缓存"
        :icon="Gauge"
        meta="进程启动以来累计"
        description="proto 进程内嵌 relay 的累计计数，不是窗口值；重启清零。命中率 = hit / (hit + miss)。"
      >
        <p v-if="view.relay.error" class="ps-error">relay 统计取不到（proto 内网统计口无响应），其余分区不受影响。</p>
        <div v-else-if="relay" class="ps-relay">
          <div><span>命中率</span><strong>{{ relay.hit_rate === null ? '—' : `${(relay.hit_rate * 100).toFixed(1)}%` }}</strong></div>
          <div><span>hit 请求</span><strong>{{ numText(relay.hit_requests) }}</strong></div>
          <div><span>miss 请求</span><strong>{{ numText(relay.miss_requests) }}</strong></div>
          <div><span>预读命中</span><strong>{{ numText(relay.prefetch_hit_requests) }}</strong></div>
          <div><span>写入分段</span><strong>{{ numText(relay.segments_written) }}</strong></div>
          <div><span>淘汰分段</span><strong>{{ numText(relay.segments_evicted) }}</strong></div>
        </div>
      </SectionCard>
    </template>
  </div>
</template>

<style scoped>
.playback-stats {
  display: flex;
  flex-direction: column;
  gap: 14px;
  min-width: 0;
}
.ps-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.ps-toggle {
  display: inline-flex;
  border: 1px solid var(--au-border);
  border-radius: 999px;
  overflow: hidden;
}
.ps-toggle button,
.ps-refresh {
  border: 0;
  background: transparent;
  color: var(--au-text-2);
  font-size: var(--ax-fs-aux-sm);
  padding: 6px 14px;
  cursor: pointer;
}
.ps-toggle button.is-on {
  background: var(--au-surface-2);
  color: var(--au-text);
  font-weight: 700;
}
.ps-refresh {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  border: 1px solid var(--au-border);
  border-radius: 999px;
}
.ps-refresh:disabled {
  opacity: 0.55;
  cursor: default;
}
.ps-window,
.ps-note {
  margin: 0;
  color: var(--au-text-3);
  font-size: var(--ax-fs-aux-sm);
  line-height: 1.6;
}
.ps-error {
  margin: 0;
  color: var(--au-danger);
  font-size: var(--ax-fs-aux);
}
.ps-table-wrap {
  overflow-x: auto;
  max-width: 100%;
}
.ps-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--ax-fs-aux);
  color: var(--au-text);
  white-space: nowrap;
}
.ps-table th,
.ps-table td {
  text-align: left;
  padding: 8px 10px;
  border-bottom: 1px solid var(--au-border);
}
.ps-table th {
  color: var(--au-text-3);
  font-weight: 700;
}
.ps-rate {
  font-weight: 700;
  font-variant-numeric: tabular-nums;
}
.ps-rate.is-good { color: var(--bx-mint); }
.ps-rate.is-warn { color: var(--bx-amber); }
.ps-rate.is-bad { color: var(--bx-coral); }
.ps-rate.is-muted { color: var(--au-text-3); }
.ps-tag {
  margin-left: 6px;
  padding: 1px 7px;
  border-radius: 999px;
  border: 1px solid var(--au-warning-border);
  background: var(--au-warning-soft);
  color: var(--au-warning);
  font-size: var(--ax-fs-aux-sm);
  white-space: nowrap;
}
.ps-chip {
  display: inline-block;
  margin: 2px 4px 2px 0;
  padding: 1px 8px;
  border-radius: 999px;
  background: var(--au-surface-2);
  color: var(--au-text-2);
}
.ps-gate {
  margin-top: 12px;
  display: flex;
  flex-wrap: wrap;
  gap: 6px 12px;
  align-items: center;
  color: var(--au-text-2);
  font-size: var(--ax-fs-aux);
  line-height: 1.6;
}
.ps-relay {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(120px, 1fr));
  gap: 10px;
}
.ps-relay div {
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 10px 12px;
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-md);
  background: var(--au-surface-2);
}
.ps-relay span {
  color: var(--au-text-3);
  font-size: var(--ax-fs-aux-sm);
}
@media (max-width: 640px) {
  .ps-table th,
  .ps-table td {
    padding: 8px 6px;
  }
}
.ps-relay strong {
  color: var(--au-text);
  font-size: var(--ax-fs-body);
  font-variant-numeric: tabular-nums;
}
</style>
