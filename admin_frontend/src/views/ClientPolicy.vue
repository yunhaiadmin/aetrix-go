<script setup lang="ts">
/**
 * 客户端策略（v2.26.0）
 *
 * 一句话回答「客户端这边到底允许做什么」：
 *
 * - **播放路径**：Drive 302 直链 / 中继的只读状态（服务端转码已于 2026-10-24 删除，不再有转码策略）；
 * - **下载与设备**：是否允许下载、每人几台设备、超限是拒绝还是自动踢最久未用的、
 *   安全日志保留多久（这组 SystemConfig 键的唯一写入口，「系统设置」只读回显）。
 *
 * 策略落在 SystemConfig 里，EM 与 EA 共用同一个库 → 面板上改完，出流的 EA 立刻生效。
 * 判定口径：**管理员不受限**（排障时不能被自己的策略挡住）；所有开关缺省 = 与升级前一致。
 */
import { computed, onMounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { toAdminError } from '@/utils/errorMessage'
import {
  Activity, AlertTriangle, Download, Info, RefreshCw, Save,
  Server, Smartphone, Zap,
} from 'lucide-vue-next'
import { AdvancedSettings, EmptyState, PageHeader, SectionCard, StatTile } from '@/components/ui'
import {
  fetchPlayLines, fetchPlayRisk, fetchPlaybackPolicy,
  updatePlaybackPolicy,
} from '@/api/admin'
import { fmtBytes } from '@/composables/useDangerOps'
// 下载与设备风控落在经济设置里：这批 SystemConfig 键的唯一写入口（系统设置页只读回显）
import { fetchEconomySettings, updateEconomySettings } from '@/api/economy'
import type {
  PlaybackPolicy, PlaybackRuntime,
  PlayLinesSnapshot, PlayRiskSnapshot,
} from '@/types'
import { useAuthStore } from '@/stores/auth'
import NoticePanel from '@/components/NoticePanel.vue'

const auth = useAuthStore()
// 这两组策略都由服务端限定为超级管理员（见 backend/admin_roles.py 的前缀规则），
// 所以只有一个口径：不是 super 就只读
const isSuper = computed(() => auth.admin?.is_super !== false)

const loading = ref(false)
/** 主策略读不到（整页没法展示）时显示错误态 */
const loadError = ref(false)
const savingAll = ref(false)

const policy = ref<PlaybackPolicy>({
  drive_direct_play_enabled: true,
  drive_relay_enabled: false,
  mount_direct_play_enabled: true,
})
const runtime = ref<PlaybackRuntime | null>(null)
/** 主策略还没读到（首屏加载中 / 读取失败）：总览与徽标不许把默认值当现行状态 */
const policyUnknown = computed(() => !runtime.value || loadError.value)
/** 下载与设备配置还没读到：同上 */
const opsUnknown = computed(() => opsError.value || (loading.value && !savedOps.value))

/** 下载与设备风控：这批 SystemConfig 键的唯一写入口（系统设置页只读回显） */
const ops = ref({ allow_download: 'true', device_limit_per_user: '0', device_limit_auto_evict: 'false', login_log_retention_days: '' })
/** 下载与设备配置没读到：表单里不是生效值，禁止保存（否则会用空值覆盖线上配置） */
const opsError = ref(false)

/**
 * 保存快照（对齐 Settings 样板：统一保存条＋未保存提示，不再每组各放一个保存钮）。
 * load 完成后把两组值各存一份快照，脏判定与改动计数都跟快照比；
 * 哪组保存成功就只刷新哪组的快照，失败的那组保持未保存状态。
 */
const savedOps = ref<typeof ops.value | null>(null)
const savedPolicy = ref<PlaybackPolicy | null>(null)

function snapshot() {
  savedOps.value = { ...ops.value }
  savedPolicy.value = { ...policy.value }
}

function countDirty(cur: object, saved: object | null): number {
  if (!saved) return 0
  const c = cur as Record<string, unknown>
  const s = saved as Record<string, unknown>
  let n = 0
  for (const k of Object.keys(c)) if (c[k] !== s[k]) n++
  return n
}

const opsDirty = computed(() => countDirty(ops.value, savedOps.value) > 0)
const policyDirty = computed(() => countDirty(policy.value, savedPolicy.value) > 0)
const dirtyCount = computed(
  () => countDirty(ops.value, savedOps.value) + countDirty(policy.value, savedPolicy.value),
)
const anyDirty = computed(() => dirtyCount.value > 0)


const PLAYBACK_NODE_LABEL: Record<string, string> = {
  ea: '分离部署的 EA 节点',
  external: '已有 Emby 服',
  panel: '面板自己（一体化）',
}

async function load() {
  loading.value = true
  loadError.value = false
  try {
    const [p, s, ln, rk] = await Promise.all([
      fetchPlaybackPolicy(),
      fetchEconomySettings().catch(() => null),
      fetchPlayLines().catch(() => null),
      fetchPlayRisk().catch(() => null),
    ])
    policy.value = p.policy
    runtime.value = p.runtime
    playLines.value = ln
    playRisk.value = rk
    opsError.value = !s
    if (s) {
      ops.value = {
        allow_download: s.settings.allow_download ?? '',
        device_limit_per_user: s.settings.device_limit_per_user ?? '',
        device_limit_auto_evict: s.settings.device_limit_auto_evict ?? '',
        login_log_retention_days: s.settings.login_log_retention_days ?? '',
      }
    }
  } catch {
    /* 拦截器已提示；运行态都没拿到说明主策略没读到 */
    loadError.value = !runtime.value
  } finally {
    /* 以本次读到的（或保留的）值作保存快照，脏判定从这一刻起算 */
    snapshot()
    loading.value = false
  }
}

onMounted(load)

// ==================== 播放线路可观测（Phase 3） ====================
// 播放路径只读展示。这里**不改任何线路配置**，只回答每条线路能不能用。
// 只回答“这会儿每条线路怎么样”：能不能用、是不是在降级、有多少人多少流量、效果如何。

const playLines = ref<PlayLinesSnapshot | null>(null)

// ==================== 播放风控看板（只读） ====================
// 同一文件多人同时播（叠播）最容易被谷歌 usercontent 限速；Drive API 403/429
// 说明配额/风控在收紧。这里只展示，不改任何配置（调参走 env）。
const playRisk = ref<PlayRiskSnapshot | null>(null)
const riskHitRate = computed(() => {
  const r = playRisk.value?.exists_cache_hit_rate
  return r == null ? '—' : `${Math.round(r * 100)}%`
})
const riskScopeLabel = computed(() =>
  playRisk.value?.scope === 'all_processes' ? '全进程合计（Redis）' : '仅面板本进程（Redis 不可用）',
)
const riskSince = computed(() => {
  const t = playRisk.value?.since
  return t ? new Date(t * 1000).toLocaleString('zh-CN', { hour12: false }) : '—'
})
const riskDriveErrors = computed(() =>
  (playRisk.value?.counters.drive_403 ?? 0) + (playRisk.value?.counters.drive_429 ?? 0),
)
function riskItemName(it: PlayRiskSnapshot['top_items'][number]) {
  const n = it.name || `#${it.item_id}`
  return it.series_name ? `${it.series_name} · ${n}` : n
}

/** 本机文件整文件直发不走本服务响应体，流量口径不包含它 */
const lineBytesHint = '流量 = 本进程经手的出流量（不含整文件直发）'

async function savePolicyGroup(): Promise<boolean> {
  try {
    const res = await updatePlaybackPolicy(policy.value)
    policy.value = res.policy
    savedPolicy.value = { ...policy.value }
    // 播放路径卡的文案/口径随策略变化，顺手刷新只读观测卡。
    try {
      playLines.value = await fetchPlayLines()
    } catch {
      /* 观测卡刷新失败不挡保存结果 */
    }
    ElMessage.success('播放策略已保存')
    return true
  } catch (e) {
    ElMessage.error(toAdminError(e, '保存失败'))
    return false
  }
}

async function saveOpsGroup(): Promise<boolean> {
  if (opsError.value) return false
  try {
    await updateEconomySettings({ ...ops.value })
    savedOps.value = { ...ops.value }
    ElMessage.success('下载与设备策略已保存')
    return true
  } catch (e) {
    ElMessage.error(toAdminError(e, '保存失败'))
    return false
  }
}

/**
 * 统一保存（Settings 样板）：两组策略各自独立 endpoint，哪组脏了存哪组、按顺序逐个存；
 * 某组失败就停在那里，那组保持未保存状态，保存条继续挂着。
 */
async function saveAll() {
  if (savingAll.value) return
  savingAll.value = true
  try {
    if (opsDirty.value && !(await saveOpsGroup())) return
    if (policyDirty.value && !(await savePolicyGroup())) return
  } finally {
    savingAll.value = false
  }
}

/** 放弃：两组都回到最近一次快照（服务端当前值） */
function discardAll() {
  if (savedOps.value) ops.value = { ...savedOps.value }
  if (savedPolicy.value) policy.value = { ...savedPolicy.value }
}


</script>

<template>
  <div class="admin-page client-policy">
    <PageHeader
      eyebrow="系统与节点"
      title="客户端策略"
      description="下载与设备、播放线路：改完对面板与出流的节点同时生效（管理员不受这些策略限制）。服务端不转码。"
    >
      <template #actions>
        <el-button :loading="loading" @click="load">
          <RefreshCw :size="14" class="btn-ico" />刷新
        </el-button>
      </template>
    </PageHeader>

    <el-alert v-if="!isSuper" type="warning" :closable="false" show-icon>
      <template #title>保存需要超级管理员角色</template>
      <template #default>你可以查看当前策略，但保存会被服务端拒绝（这些策略会改变所有人的播放体验）。</template>
    </el-alert>

    <!-- 统一保存条（Settings 样板）：全页改动只在这里存一次，两组策略按顺序逐个提交 -->
    <div v-if="anyDirty" class="savebar" role="status">
      <span class="savebar-text">有 <strong>{{ dirtyCount }}</strong> 处改动还没保存</span>
      <span class="savebar-actions">
        <el-button size="small" @click="discardAll">放弃</el-button>
        <el-button
          size="small"
          type="primary"
          :loading="savingAll"
          :disabled="!isSuper || opsError"
          :title="opsError ? '下载与设备配置读取失败，请先刷新再保存' : ''"
          @click="saveAll"
        >
          <Save :size="14" class="btn-ico" />全部保存
        </el-button>
      </span>
    </div>

    <!-- 首屏骨架 -->
    <div v-if="loading && !runtime" class="cp-skeleton" aria-busy="true" aria-label="加载中">
      <div v-for="n in 5" :key="n" class="au-skeleton sk-tile" />
      <div class="au-skeleton sk-wide" />
    </div>

    <el-alert
      v-else-if="loadError"
      type="error"
      show-icon
      :closable="false"
      title="播放策略加载失败"
      description="下面显示的是默认值，请勿直接保存。点右上角「刷新」重试。"
    />

    <!-- 核心策略总览（Bento 首屏）：四张状态瓦片把「现在是什么状态」一次摊开，
         下面再分「下载与设备」与「协议通道 / 播放路径」两组 -->
    <div class="cp-overview">
      <StatTile
        label="当前出流"
        :icon="Server"
        :value="runtime ? PLAYBACK_NODE_LABEL[runtime.playback_node] || runtime.playback_node : '—'"
        :hint="runtime ? '分离部署时这里是面板本机' : '运行态未读到，点右上角刷新'"
        class="text-tile"
      />
      <StatTile
        label="下载"
        :icon="Download"
        :value="opsUnknown ? '—' : ops.allow_download === 'true' ? '允许' : '拦截'"
        :tone="!opsUnknown && ops.allow_download !== 'true' ? 'warn' : 'plain'"
        :hint="opsUnknown ? '配置没读到，见下方提示' : '客户端下载（含 /Items/{id}/File），管理员不受限'"
      />
      <StatTile
        label="设备上限（台 / 人）"
        :icon="Smartphone"
        :value="opsUnknown ? '—' : ops.device_limit_per_user && ops.device_limit_per_user !== '0' ? ops.device_limit_per_user : '不限'"
        :hint="opsUnknown ? '配置没读到，见下方提示' : ops.device_limit_auto_evict === 'true' ? '超限自动踢最久未用的设备' : '超限直接拒绝新设备'"
      />
      <StatTile
        label="Drive 302 直链"
        :icon="Zap"
        :value="policyUnknown ? '—' : policy.drive_direct_play_enabled ? '已开启' : '已关闭'"
        :tone="policyUnknown ? 'plain' : policy.drive_direct_play_enabled ? 'ok' : 'warn'"
        :hint="policyUnknown ? '策略没读到，点右上角刷新' : policy.drive_relay_enabled ? '服务器中继同时开启' : '服务器中继未开启'"
      />
      <StatTile
        label="挂载源 302 直链"
        :icon="Zap"
        :value="policyUnknown ? '—' : policy.mount_direct_play_enabled ? '已开启' : '已关闭'"
        :tone="policyUnknown ? 'plain' : policy.mount_direct_play_enabled ? 'ok' : 'warn'"
        :hint="policyUnknown ? '策略没读到，点右上角刷新' : '不可直连时自动回落挂载中继'"
      />
    </div>

    <div class="cp-bento">
      <!-- 下载与设备：这批配置键的唯一写入口（系统设置页只读回显） -->
      <SectionCard
        title="下载与设备"
        :icon="Download"
        description="下载与设备风控的唯一配置入口，在本页直接修改并保存。"
        class="cp-main-card"
      >
        <el-alert
          v-if="opsError"
          type="error"
          show-icon
          :closable="false"
          class="cp-ops-alert"
          title="下载与设备配置读取失败"
          description="下面不是当前生效值，已禁止保存；点右上角「刷新」重新读取。"
        />
        <div class="cp-field">
          <div class="cp-field-main">
            <label class="cp-label">允许下载</label>
            <p class="cp-hint">
              关闭后客户端下载（含 <code>/Items/{id}/File</code>）一并拦截，管理员不受限。
            </p>
          </div>
          <el-switch
            :model-value="ops.allow_download === 'true'"
            :disabled="!isSuper"
            @update:model-value="(v: string | number | boolean) => (ops.allow_download = v ? 'true' : 'false')"
          />
        </div>

        <div class="cp-field">
          <div class="cp-field-main">
            <label class="cp-label">设备上限（台 / 人）</label>
            <p class="cp-hint">0 或不填表示不限；只统计近 30 天活跃设备。</p>
          </div>
          <el-input v-model="ops.device_limit_per_user" class="cp-num" :disabled="!isSuper" />
        </div>

        <!-- 配置瘦身第 3 批：低频调优项收进高级折叠（默认收起） -->
        <AdvancedSettings
          count="2 项"
          description="调了也不影响主流程的参数：设备超限时的自动踢人策略、日志保留期。"
        >
          <div class="cp-field">
            <div class="cp-field-main">
              <label class="cp-label">超限自动踢人</label>
              <p class="cp-hint">
                开启则自动移除最久未使用的设备；关闭则直接拒绝新设备登录。
              </p>
            </div>
            <el-switch
              :model-value="ops.device_limit_auto_evict === 'true'"
              :disabled="!isSuper"
              @update:model-value="(v: string | number | boolean) => (ops.device_limit_auto_evict = v ? 'true' : 'false')"
            />
          </div>

          <div class="cp-field">
            <div class="cp-field-main">
              <label class="cp-label">日志保留（天）</label>
              <p class="cp-hint">登录与安全日志的保留期，未设置时默认 90 天。</p>
            </div>
            <el-input v-model="ops.login_log_retention_days" class="cp-num" :disabled="!isSuper" />
          </div>
        </AdvancedSettings>

        <template #footer>
          <span class="cp-save-hint cp-inline-icon">
            <Smartphone :size="13" /> 逐台设备与登录日志在「设备与安全 / 登录日志」；这里只决定「多一台设备时怎么处理」。
          </span>
        </template>
      </SectionCard>

    <!-- 协议通道：302 直链与服务器中继并成一张卡，三个开关可交互切换并跟统一保存条提交 -->
      <SectionCard
        title="协议通道"
        :icon="Zap"
        meta="可在此页切换"
        description="三条出流通道按这里的开关实时生效；出问题先看「播放风控」的计数。"
      >
        <div class="cp-proto">
          <div class="cp-proto-head">
            <span class="cp-label">Drive 文件 302 直链</span>
            <span class="cp-proto-side">
              <span class="au-badge" :class="!policyUnknown && policy.drive_direct_play_enabled ? 'au-badge-green' : 'au-badge-muted'">
                {{ policyUnknown ? '未读到' : policy.drive_direct_play_enabled ? '已开启' : '已关闭' }}
              </span>
              <el-switch
                :model-value="policy.drive_direct_play_enabled"
                :disabled="!isSuper || policyUnknown"
                @update:model-value="(v: string | number | boolean) => (policy.drive_direct_play_enabled = Boolean(v))"
              />
            </span>
          </div>
          <p class="cp-hint">
            开启（默认）：Drive 文件直接 302 到谷歌直链，播放器自拉，字节不经服务器。
            关闭后纯 Drive 文件不再 302（开启下方服务器中继时走中继，否则不可播）；挂载条目不受影响。
          </p>
        </div>

        <div class="cp-proto">
          <div class="cp-proto-head">
            <span class="cp-label">挂载源 302 直链</span>
            <span class="cp-proto-side">
              <span class="au-badge" :class="!policyUnknown && policy.mount_direct_play_enabled ? 'au-badge-green' : 'au-badge-muted'">
                {{ policyUnknown ? '未读到' : policy.mount_direct_play_enabled ? '已开启' : '已关闭' }}
              </span>
              <el-switch
                :model-value="policy.mount_direct_play_enabled"
                :disabled="!isSuper || policyUnknown"
                @update:model-value="(v: string | number | boolean) => (policy.mount_direct_play_enabled = Boolean(v))"
              />
            </span>
          </div>
          <p class="cp-hint">
            开启（默认）：mount:// 挂载条目优先 302 到挂载源直链（目标公网可直连且无需私有请求头）；
            rclone rc 内网地址、115 / 139 等不可直连的来源自动回落服务器中继，网页软解也会确定性换回挂载中继取字节。
            关闭后挂载条目只提供挂载中继。
          </p>
        </div>

        <div class="cp-proto">
          <div class="cp-proto-head">
            <span class="cp-label">服务器中继（自有盘文件专用）</span>
            <span class="cp-proto-side">
              <span class="au-badge" :class="!policyUnknown && policy.drive_relay_enabled ? 'au-badge-green' : 'au-badge-muted'">
                {{ policyUnknown ? '未读到' : policy.drive_relay_enabled ? '已开启' : '已关闭' }}
              </span>
              <el-switch
                :model-value="policy.drive_relay_enabled"
                :disabled="!isSuper || policyUnknown"
                @update:model-value="(v: string | number | boolean) => (policy.drive_relay_enabled = Boolean(v))"
              />
            </span>
          </div>
          <p class="cp-hint">
            开启后服务器用子账号身份取流、走自有带宽发给用户，用于带 drive_file_id 的
            纯 Drive 文件条目（绑盘 / BYOS）：共享 Drive 中继、BYOS 中继与本人副本中继。
            挂载中继常开、不受本开关影响；中继出问题先看「播放风控」里的 Drive 403 / 429 计数。
          </p>
        </div>
      </SectionCard>
    </div>

    <!-- 播放可观测（2026-10 简化）：单路径，只读 -->
    <SectionCard
      title="播放路径"
      :icon="Activity"
      :meta="playLines ? playLines.label : (loading ? '加载中…' : '')"
      :description="playLines?.scope_note || lineBytesHint"
    >
      <p class="cp-hint cp-lead">服务端不做转码。</p>

      <div v-if="playLines" class="line-card">
        <div class="line-head">
          <span class="au-badge au-badge-amber">{{ playLines.label }}</span>
          <p class="line-summary">{{ playLines.summary }}</p>
        </div>
        <div class="tile-grid">
          <StatTile label="播放请求（本进程）" :value="playLines.requests" />
          <StatTile label="出流量（本进程）" :value="fmtBytes(playLines.bytes_out)" />
        </div>
      </div>
      <EmptyState
        v-else-if="!loading"
        compact
        :icon="Activity"
        title="播放路径数据读取失败"
        description="下方策略与配置不受影响；点右上角「刷新」重试。"
      />
    </SectionCard>

    <!-- 播放风控看板（2026-10-21）：叠播 + Drive 调用计数，只读 -->
    <SectionCard
      title="播放风控"
      :icon="AlertTriangle"
      :meta="playRisk ? riskScopeLabel : (loading ? '加载中…' : '')"
      description="同一文件多人同时播（叠播）最容易被谷歌限速；Drive 403/429 说明配额或风控在收紧。只读，调参走环境变量。"
    >
      <template v-if="playRisk">
        <div class="tile-grid">
          <StatTile
            label="正在播放"
            :value="playRisk.active_sessions ?? '—'"
            :hint="`${Math.round(playRisk.window_seconds / 60)} 分钟内有上报`"
          />
          <StatTile
            label="叠播文件"
            :value="playRisk.stacked_items"
            :tone="playRisk.stacked_items > 0 ? 'warn' : 'plain'"
            :hint="`同时 ≥${playRisk.stack_threshold} 人`"
          />
          <StatTile
            label="存在性检查命中率"
            :value="riskHitRate"
            :hint="`命中 ${playRisk.counters.exists_cache_hit} / 实查 ${playRisk.counters.exists_cache_miss}；缓存 ${playRisk.exists_cache_ttl_sec ?? '—'}s`"
          />
          <StatTile
            label="Drive 403 / 429"
            :value="`${playRisk.counters.drive_403} / ${playRisk.counters.drive_429}`"
            :tone="riskDriveErrors > 0 ? 'danger' : 'plain'"
            hint="配额与风控的直接信号"
          />
        </div>
        <!-- 其余计数收成一行小字：数字仍全在，占位从四张瓦片降到一条 -->
        <div class="cp-mini">
          <span class="cp-mini-item">
            302 跳转 <b>{{ playRisk.counters.redirect_302 }}</b>
          </span>
          <span class="cp-mini-item" :class="{ 'is-warn': playRisk.counters.exists_404 > 0 }">
            文件不存在 404 <b>{{ playRisk.counters.exists_404 }}</b>
          </span>
          <span class="cp-mini-item" :class="{ 'is-warn': playRisk.counters.exists_503 > 0 }">
            暂不可用 503 <b>{{ playRisk.counters.exists_503 }}</b>
          </span>
        </div>
        <p class="cp-hint">计数起点：{{ riskSince }}（{{ riskScopeLabel }}）</p>
        <div v-if="playRisk.top_items.length" class="risk-list">
          <div class="cache-list-head">同时在播 Top {{ playRisk.top_items.length }}</div>
          <div v-for="it in playRisk.top_items" :key="it.item_id" class="risk-row" :class="{ 'is-stacked': it.stacked }">
            <span class="risk-name">{{ riskItemName(it) }}</span>
            <span v-if="!it.is_drive" class="au-badge au-badge-muted">非 Drive</span>
            <span class="au-badge" :class="it.stacked ? 'au-badge-amber' : 'au-badge-muted'">
              {{ it.viewers }} 人{{ it.stacked ? ' · 叠播' : '' }}
            </span>
          </div>
        </div>
        <p v-else class="cp-hint">现在没有正在播放的会话。</p>
      </template>
      <EmptyState
        v-else-if="!loading"
        compact
        :icon="AlertTriangle"
        title="播放风控数据读取失败"
        description="不影响播放；点右上角「刷新」重试。"
      />
    </SectionCard>


    <NoticePanel
      title="为什么这些策略在这里，而系统设置在别处"
      summary="客户端能力与站点运营设置各归其位"
      :icon="Info"
      storage-key="client-policy-scope"
    >
      <div class="policy-guide">
        这里只放「客户端能做什么」（下载与设备、播放路径）；
        「站点怎么运营」（注册、支付、付费墙、邀请返利）仍然在系统设置里。
      </div>
    </NoticePanel>

    <p v-if="!isSuper" class="readonly-foot">
      <AlertTriangle :size="13" />
      当前账号不是超级管理员：这一页可以查看，保存会被服务端拒绝（这些策略会改变所有人的播放体验）。
    </p>
  </div>
</template>

<style scoped>
.client-policy { gap: 16px; }
.btn-ico { margin-right: 4px; }
.policy-guide { line-height: 1.7; }

/* ===== Bento 分组：核心策略总览 + 左宽（下载与设备）右窄（协议/播放）===== */
.cp-overview {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(190px, 1fr));
  gap: 12px;
}
.cp-bento {
  display: grid;
  grid-template-columns: minmax(0, 1.2fr) minmax(0, 1fr);
  gap: 16px;
  align-items: start;
}
.cp-main-card { min-width: 0; }

/* 协议通道里的两条通道：各自一个头行（名称 + 状态徽标）+ 说明 */
.cp-proto + .cp-proto {
  margin-top: 14px;
  padding-top: 14px;
  border-top: 1px solid var(--au-border);
}
.cp-proto-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  margin-bottom: 4px;
}
.cp-proto-side {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  flex: none;
}

/* 播放风控的次级计数：一行小字，不再各占一张瓦片 */
.cp-mini {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 20px;
  margin-top: 12px;
  font-size: var(--ax-fs-aux-sm);
  color: var(--au-text-3);
}
.cp-mini-item b {
  margin-left: 4px;
  font-weight: 650;
  font-variant-numeric: tabular-nums;
  color: var(--au-text);
}
.cp-mini-item.is-warn b { color: var(--au-warning); }

@media (max-width: 1080px) {
  .cp-bento { grid-template-columns: minmax(0, 1fr); }
}

/* ===== 骨架 / 瓦片网格 ===== */
.cp-skeleton {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: 12px;
}
.sk-tile { height: 92px; border-radius: var(--au-r-lg); }
.sk-wide { grid-column: 1 / -1; height: 260px; border-radius: var(--au-r-lg); }
.tile-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: 12px;
}
/* 值是短文字（可用 / 面板自己）：字号收一档 */
.text-tile :deep(.au-stat__value) { font-size: var(--ax-fs-lead); }

/* ===== 表单行：左说明、右控件 ===== */
.cp-field {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 14px 0;
  border-bottom: 1px solid var(--au-border);
}
.cp-field:first-child { padding-top: 0; }
.cp-field:last-child { border-bottom: none; padding-bottom: 0; }
.cp-field.is-column { flex-direction: column; align-items: stretch; gap: 8px; }
.cp-field-main { min-width: 0; flex: 1 1 auto; }
.cp-label { font-size: var(--ax-fs-aux); font-weight: 500; color: var(--au-text); }
.cp-hint { margin: 4px 0 0; font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); line-height: 1.7; }
.cp-lead { margin: 0 0 14px; color: var(--au-text-2); }
.cp-stats-foot { margin: 10px 0 6px; }
.cp-value { font-size: var(--ax-fs-aux-sm); color: var(--au-text-2); text-align: right; word-break: break-all; }
.cp-unit { font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); white-space: nowrap; }
.cp-num { width: 140px; flex: none; }
.cp-input { width: 280px; flex: none; }

/* 热门判定规则的两个数字框：并排时不被压扁，窄屏允许换行 */
.num-pair { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; min-width: 0; }
.num-pair .el-input-number { flex: none; width: 120px; }

/* ===== 统一保存条（与 Settings 样板同款） ===== */
.cp-ops-alert { margin-bottom: 12px; }
.savebar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 10px 12px;
  border: 1px solid var(--au-primary-border);
  border-radius: var(--au-r-md);
  /* 设计稿口径 · 实色平面：实色底、描边保留主色（语义不变） */
  background: var(--au-surface-2);
}
.savebar-text { font-size: var(--ax-fs-aux); color: var(--au-text-2); }
.savebar-text strong { color: var(--au-primary); }
.savebar-actions { display: flex; align-items: center; gap: 8px; flex: none; }
/* Batch D 入口收敛：页内互链（UA 两处 / 下载与设备只读提示） */
.cp-link { color: var(--au-accent); font-weight: 700; text-decoration: none; }
.cp-link:hover { text-decoration: underline; }
.cp-inline-icon { display: inline-flex; align-items: center; gap: 6px; }
.danger-jump {
  color: var(--au-text-3);
  text-decoration: none;
  font-size: var(--ax-fs-aux-sm);
}
.danger-jump:hover { color: var(--au-danger); text-decoration: underline; }

/* ===== 播放路径 ===== */
.line-card {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 14px;
  /* 设计稿口径 · 实色平面 */
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-md);
  background: var(--au-surface-2);
}
.line-head { display: flex; align-items: flex-start; gap: 10px; flex-wrap: wrap; }
.line-summary { margin: 0; flex: 1 1 240px; font-size: var(--ax-fs-aux-sm); color: var(--au-text-2); line-height: 1.7; }
.line-ready {
  display: flex;
  flex-direction: column;
  gap: 4px;
  margin: 0;
  padding: 0;
  list-style: none;
  font-size: var(--ax-fs-aux-sm);
  line-height: 1.7;
  color: var(--au-text-3);
}
.line-key { display: inline-block; min-width: 64px; color: var(--au-text-2); font-weight: 500; }

/* ===== 播放风控 ===== */
.risk-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid var(--au-border);
}
.risk-row {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: var(--ax-fs-aux-sm);
  color: var(--au-text-2);
}
.risk-row.is-stacked .risk-name { color: var(--au-text); font-weight: 600; }
.risk-name { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

/* ===== 本地缓存条目 ===== */
.cache-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: 14px;
  padding-top: 14px;
  border-top: 1px solid var(--au-border);
}
.cache-list-head { font-size: var(--ax-fs-aux-sm); color: var(--au-text-3); margin-bottom: 2px; }
.cache-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 8px 10px;
  /* 设计稿口径 · 实色平面 */
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-sm);
  background: var(--au-surface-2);
}
.cache-item .ci-name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: var(--ax-fs-aux);
  color: var(--au-text);
}
.cache-item .ci-meta {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex-shrink: 0;
  font-size: var(--ax-fs-aux-sm);
  color: var(--au-text-3);
  font-variant-numeric: tabular-nums;
}

code {
  padding: 1px 5px;
  border-radius: var(--au-r-sm);
  background: var(--au-surface-2);
  font-family: var(--font-mono);
  font-size: var(--ax-fs-micro);
}
.readonly-foot {
  display: flex;
  align-items: center;
  gap: 6px;
  margin: 0;
  font-size: var(--ax-fs-aux-sm);
  color: var(--au-warning);
}

@media (max-width: 768px) {
  .cp-overview { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
  /* 左说明右控件 → 上下排，控件铺满 */
  .cp-field { flex-direction: column; align-items: stretch; gap: 10px; }
  .cp-field > .el-switch { align-self: flex-start; }
  .cp-num,
  .cp-input { width: 100%; }
  .cp-value { text-align: left; }
  .cache-item { flex-direction: column; align-items: flex-start; gap: 4px; }
  .cache-item .ci-name { max-width: 100%; }
  .cache-item .ci-meta { flex-wrap: wrap; }
  .savebar { flex-wrap: wrap; }
  .savebar-actions { flex: 1 1 100%; }
  .savebar-actions .el-button { flex: 1 1 0; }
  /*
    窄屏下响应式层会把 .el-input-number 统一拉成 100%：两个数字框挤在同一行里会
    互相抢宽度，数字被两侧的加减按钮盖住。这里让它们各占可读的最小宽度。
  */
  .num-pair { width: 100%; }
  .num-pair .el-input-number {
    flex: 1 1 112px;
    width: auto !important;
    min-width: 112px;
  }
}
</style>
