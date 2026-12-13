<script setup lang="ts">
/**
 * 操作日志（Bento 悬浮总览版 · 系统与节点定稿，2026-12-13）
 *
 * 版式对着 work/design-system-page.html：页头 + 常用筛选 chips + 一张圆角
 * 审计卡片（操作 / 操作人 / 目标 / 详情 / IP / 时间），操作类型用语义色胶囊。
 * 关键字与操作类型仍走共享 FilterBar（统一标准第 4 条），chips 是它的快捷版。
 *
 * 数据口径不变：行来自 GET /logs（新后端 {items,total}、旧后端数组都吃），
 * 关键字只在当前页已加载的行里查（后端只提供操作类型过滤）。
 */
import { computed, onMounted, ref } from 'vue'
import { formatServerTime } from '@/utils/serverTime'
import { AUDIT_ACTION_LABELS, actionLabel, targetTypeLabel } from '@/utils/auditLabels'
import { RefreshCw } from 'lucide-vue-next'
import { fetchLogs } from '@/api/admin'
import type { AdminLogRow } from '@/types'
import FilterBar from '@/components/FilterBar.vue'
import type { AppliedFilter, FilterConfig } from '@/components/FilterBar.vue'

const logs = ref<AdminLogRow[]>([])
const loading = ref(false)
const loadError = ref('')
const actionFilter = ref('')
const page = ref(1)
const PAGE_SIZE = 100
const total = ref(0)
const keyword = ref('')

/** 前端筛选：按操作人 / 目标 / 详情关键字（后端只提供 action 过滤） */
const visibleLogs = computed(() => {
  const kw = keyword.value.trim().toLowerCase()
  if (!kw) return logs.value
  return logs.value.filter((l) => {
    const haystack = [l.admin_name, l.action, l.target_type, l.target_id, l.ip_address, JSON.stringify(l.details ?? '')]
      .join(' ')
      .toLowerCase()
    return haystack.includes(kw)
  })
})

/** 高频操作作为快捷筛选项，其余可在下拉中搜索 */
const QUICK_ACTIONS = [
  'economy_mark_order_paid',
  'grant_subscription',
  'update_user',
  'economy_refund_order',
]

/** 详情字段中文（英文键不上界面，未收录的键原样兜底） */
const DETAIL_KEY_LABEL: Record<string, string> = {
  name: '名称',
  title: '标题',
  username: '用户名',
  target_username: '目标用户名',
  user_id: '用户ID',
  kind: '类型',
  type: '类型',
  code: '码',
  code_type: '码类型',
  is_decoy: '诱饵码',
  order_id: '订单ID',
  key_id: '密钥ID',
  days: '天数',
  add_days: '增加天数',
  duration_days: '时长（天）',
  count: '数量',
  amount: '金额',
  price: '价格',
  max_uses: '最大使用次数',
  affected: '影响条数',
  ok: '成功',
  deleted: '已删除',
  matched: '命中',
  verified: '已核验',
  result: '结果',
  error: '错误',
  reason: '原因',
  status: '状态',
  closed: '已关闭',
  already_closed: '原本已关闭',
  enabled: '启用',
  is_active: '启用',
  mode: '模式',
  level: '等级',
  channel: '渠道',
  device_id: '设备ID',
  server: '服务器',
  target: '目标',
  realm_id: '服',
  plan_id: '套餐ID',
  rule_id: '规则ID',
  event_type: '事件',
  scopes: '权限范围',
  whitelist: '白名单',
  force: '强制',
  item_type: '条目类型',
  sa_file: '账号文件',
  chat_id: '群ID',
  winner_count: '中奖人数',
  distributed: '已发放',
  updated: '已更新',
  access_mode: '访问模式',
  mount_health_ok: '挂载健康',
  play_sign_ttl: '播放签名有效期',
}

function targetText(row: AdminLogRow): string {
  if (!row.target_type) return ''
  const label = targetTypeLabel(row.target_type)
  return row.target_id === null || row.target_id === undefined
    ? label
    : `${label} #${row.target_id}`
}

function detailValue(v: unknown): string {
  if (v === null || v === undefined) return '—'
  if (typeof v === 'boolean') return v ? '是' : '否'
  if (typeof v === 'object') return JSON.stringify(v)
  return String(v)
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const params: Record<string, unknown> = { limit: PAGE_SIZE, offset: (page.value - 1) * PAGE_SIZE }
    if (actionFilter.value) params.action_filter = actionFilter.value
    const res: unknown = await fetchLogs(params)
    // 容错解析：新后端回信封 {items, total}（#438 定版），旧后端回数组
    if (Array.isArray(res)) {
      logs.value = res as AdminLogRow[]
      total.value = (res as AdminLogRow[]).length
    } else {
      const env = res as { items?: AdminLogRow[]; total?: number }
      logs.value = env.items ?? []
      total.value = typeof env.total === 'number' ? env.total : logs.value.length
    }
  } catch (e) {
    // 查询失败拦截器不弹提示（见 utils/request.ts），由卡片错误态兜底
    loadError.value = e instanceof Error ? e.message : '加载失败'
    logs.value = []
  } finally {
    loading.value = false
  }
}

function loadFromStart() {
  page.value = 1
  void load()
}

function onPageChange(p: number) {
  page.value = p
  void load()
}

onMounted(load)

function toggleQuick(a: string) {
  actionFilter.value = actionFilter.value === a ? '' : a
  loadFromStart()
}

/**
 * FilterBar 声明式筛选配置（统一标准第 4 条）：
 * 关键字是已加载行内的前端过滤、逐键即时生效，走 debounced + debounceMs: 0 逐键同步；
 * 操作类型选项多且需可搜索，FilterBar 的标准 select 不支持 filterable，
 * 用 custom 插槽保留原 el-select 本体（字段与 @change 口径不变）。
 */
const opFilters = computed<FilterConfig[]>(() => [
  { key: 'action', label: '操作类型', type: 'custom', value: actionFilter.value },
])

const appliedOpFilters = computed<AppliedFilter[]>(() => {
  const items: AppliedFilter[] = []
  if (keyword.value.trim()) {
    items.push({ key: 'keyword', label: '关键词', text: keyword.value.trim() })
  }
  if (actionFilter.value) {
    items.push({
      key: 'action',
      label: '操作类型',
      text: actionLabel(actionFilter.value) ?? actionFilter.value,
    })
  }
  return items
})

function clearOpFilters() {
  keyword.value = ''
  if (actionFilter.value) {
    actionFilter.value = ''
    loadFromStart()
  }
}

function removeOpFilterChip(key: string) {
  if (key === 'keyword') {
    keyword.value = ''
  } else if (key === 'action') {
    actionFilter.value = ''
    loadFromStart()
  }
}

const metaText = computed(() =>
  keyword.value.trim()
    ? `本页筛出 ${visibleLogs.value.length} / ${logs.value.length} 条 · 共 ${total.value} 条`
    : `共 ${total.value} 条`,
)

const pageCount = computed(() => Math.max(1, Math.ceil(total.value / PAGE_SIZE)))

function fmtDate(s: string): string {
  return formatServerTime(s, true)
}

function detailText(log: AdminLogRow): string {
  if (!log.details) return ''
  const parts: string[] = []
  for (const [k, v] of Object.entries(log.details)) {
    parts.push(`${DETAIL_KEY_LABEL[k] ?? k}=${detailValue(v)}`)
  }
  return parts.join(' ')
}

/** 操作类型 → 胶囊语义色（授予走薄荷、工单/权限走靛蓝、退款/补单走黄油、扫描走天蓝） */
function tagTone(action: string): string {
  if (/grant|extend|coupon/.test(action)) return 't-mint'
  if (/ticket|admin|api_key|message/.test(action)) return 't-indigo'
  if (/order|refund|wallet|mark_order/.test(action)) return 't-butter'
  if (/emby|library|media|scan|identify|seek/.test(action)) return 't-sky'
  if (/delete|disable|ban/.test(action)) return 't-coral'
  return 't-mute'
}
</script>

<template>
  <div class="bx-logpage">
    <div class="bx-pagehead has-viewtabs">
      <div>
        <h1 class="bx-h1">操作日志</h1>
        <p class="bx-sub">每一次管理操作都会留下审计记录 · 后端按操作类型筛选并分页，关键字只在当前页已加载的记录里查</p>
      </div>
    </div>

    <!-- 筛选一律走共享 FilterBar（统一标准第 4 条），外面套一层 Bento 卡片 -->
    <div class="bx-filterbar">
      <FilterBar
        :search="{
          value: keyword,
          placeholder: '搜索操作人 / 目标 / 详情',
          mode: 'debounced',
          debounceMs: 0,
        }"
        :filters="opFilters"
        :applied-filters="appliedOpFilters"
        :loading="loading"
        @update:search="keyword = $event"
        @remove-chip="removeOpFilterChip"
        @clear="clearOpFilters"
      >
        <template #filter-action>
          <el-select
            v-model="actionFilter"
            style="width: 190px; max-width: 100%"
            placeholder="全部操作类型"
            clearable
            filterable
            @change="loadFromStart"
          >
            <el-option v-for="(label, key) in AUDIT_ACTION_LABELS" :key="key" :label="label" :value="key" />
          </el-select>
        </template>
      </FilterBar>
    </div>

    <div class="bx-logcard">
      <div class="bx-log-strip">
        <div class="bx-chips" role="group" aria-label="常用操作快捷筛选">
          <span>常用筛选：</span>
          <button
            v-for="a in QUICK_ACTIONS"
            :key="a"
            type="button"
            class="bx-chip"
            :class="{ on: actionFilter === a }"
            :aria-pressed="actionFilter === a"
            @click="toggleQuick(a)"
          >{{ actionLabel(a) }}</button>
        </div>
        <div style="display: flex; align-items: center; gap: 10px">
          <span style="color: var(--bx-text-3); font-size: 12px">{{ loading ? '加载中…' : metaText }}</span>
          <button type="button" class="bx-btn" :disabled="loading" @click="load">
            <RefreshCw />刷新
          </button>
        </div>
      </div>

      <div class="bx-log-head">
        <div>操作</div>
        <div>操作人</div>
        <div>目标</div>
        <div>详情</div>
        <div>IP</div>
        <div style="text-align: right">时间</div>
      </div>

      <div v-if="loading && !visibleLogs.length" class="bx-empty">审计流水加载中…</div>
      <div v-else-if="loadError" class="bx-empty">
        {{ loadError }}
        <button type="button" class="bx-btn" style="margin-left: 8px" @click="load">重试</button>
      </div>
      <div v-else-if="!visibleLogs.length" class="bx-empty">
        {{ keyword || actionFilter ? '没有匹配的日志' : '暂无操作日志' }}
      </div>

      <div class="bx-rows">
        <div v-for="row in visibleLogs" :key="row.id" class="bx-log-row">
          <div>
            <span v-if="actionLabel(row.action)" class="bx-tag" :class="tagTone(row.action)">
              {{ actionLabel(row.action) }}
            </span>
            <!-- 未收录的动作码：不裁字、不编中文，等宽小字原样亮出来 -->
            <span v-else style="font-family: var(--font-mono); color: var(--bx-text-3); word-break: break-all">{{ row.action }}</span>
          </div>
          <div class="bx-log-dim bx-dim">{{ row.admin_name || '—' }}</div>
          <div>{{ targetText(row) || '—' }}</div>
          <div style="min-width: 0">
            <span v-if="detailText(row)" style="font-family: var(--font-mono); font-size: 11px; word-break: break-all">{{ detailText(row) }}</span>
            <span v-else class="bx-dim">—</span>
            <div v-if="row.error_hint" style="margin-top: 5px; padding-left: 8px; border-left: 2px solid var(--bx-indigo)">
              <div style="color: #a5b4fc; font-weight: 600">{{ row.error_hint.title }}</div>
              <div style="color: var(--bx-text-2)">{{ row.error_hint.what }}</div>
            </div>
          </div>
          <div class="bx-log-ip bx-dim" style="font-family: var(--font-mono)">{{ row.ip_address || '—' }}</div>
          <time>{{ fmtDate(row.created_at) }}</time>
        </div>
      </div>
      <div class="bx-tablefoot">
        <span>{{ metaText }}</span>
        <div class="bx-pager">
          <button type="button" :disabled="page <= 1 || loading" @click="onPageChange(page - 1)">上一页</button>
          <span>第 {{ page }} / {{ pageCount }} 页</span>
          <button type="button" :disabled="page >= pageCount || loading" @click="onPageChange(page + 1)">下一页</button>
        </div>
      </div>
    </div>
  </div>
</template>
