<template>
  <div class="sel-wrap">
    <!-- 缺集小结：口径与许愿池缺集条一致（同一只读口 + 同一落单口），
         这里只是把入口搬到剧跟前，不新开第二套求补记录 -->
    <div v-if="missingInfo?.has_missing" class="miss-bar">
      <span class="miss-text">🧩 这部剧还缺 {{ missingInfo.missing_count }} 集：{{ missingInfo.missing_text }}</span>
      <span v-if="fillState === 'mine'" class="miss-done">已求补，补齐后会通知你</span>
      <span v-else-if="fillState === 'voted'" class="miss-done">已附议求补，补齐后会通知你</span>
      <span v-else-if="fillState === 'others'" class="miss-done">已有 {{ (missingInfo.request?.vote_count || 0) + 1 }} 人求补</span>
      <span v-if="seekClosed && (fillState === 'open' || fillState === 'others')" class="miss-closed">求片系统暂时关闭，活动结束后恢复</span>
    </div>

    <div v-if="error" class="v4-err" role="alert">
      季集没加载出来：{{ error }}<br />
      <button type="button" class="v4-retry" :disabled="loading" @click="loadAll">重试</button>
    </div>
    <div v-else-if="!loading && sections.length === 0" class="v4-empty">这部剧还没有入库的集</div>

    <section v-for="sec in sections" :key="sec.key" class="season-sec">
      <div class="season-head">
        <h3 class="season-title">{{ sec.title }}</h3>
        <span class="season-count">
          已有 {{ sec.existingCount }} 集<template v-if="sec.missingNums.length"> · 缺 {{ sec.missingNums.length }} 集</template>
        </span>
        <!-- 移除整季（垃圾桶语义族 G-111）：清本季全部观看记录（进度＋
             已看标记），只清记录不删片源，先二次确认；本季没有任何
             记录时整钮不出现。与整季求补天然互斥（整季都缺＝无已有集） -->
        <button
          v-if="seasonHasRecord(sec)"
          type="button"
          class="season-remove-btn"
          @click="seasonRemoveSec = sec"
        >
          <Trash2 :size="14" />
          移除整季
        </button>
        <!-- 整季都缺：季标题处给汇总入口（落单仍是整剧一单，与逐集按钮同口） -->
        <template v-if="sec.wholeMissing && missingInfo?.has_missing">
          <button
            v-if="fillState === 'open' || fillState === 'others'"
            type="button"
            class="fill-btn"
            :disabled="fillBusy || seekClosed"
            @click="doFill"
          >{{ fillBusy ? '求补中…' : '求补本季缺集' }}</button>
          <span v-else-if="fillState === 'mine'" class="fill-done">已求补</span>
          <span v-else-if="fillState === 'voted'" class="fill-done">已附议</span>
        </template>
      </div>

      <!-- 集数条（录屏形态）：高 50/圆角 25 浅灰底、数字圆 36（白圆）、
           当前集黑底白字（深色反之）；条右端内嵌「正序/倒序」分段切换；
           滚动时吸顶（sticky，顶栏之下） -->
      <div v-if="sec.rows.length" class="ep-strip" role="group" :aria-label="`${sec.title} 集数`">
        <div class="ep-strip__nums">
          <button
            v-for="row in sec.rows"
            :key="`strip-${row.key}`"
            type="button"
            class="ep-strip__num"
            :class="{ 'ep-strip__num--on': activeNum(sec) === row.num }"
            @click="jumpToEpisode(sec, row.num)"
          >{{ row.num !== null ? String(row.num).padStart(2, '0') : '·' }}</button>
        </div>
        <div class="ep-seg" role="group" aria-label="集数排序">
          <button type="button" :class="{ on: !orderDesc }" @click="orderDesc = false">正序</button>
          <button type="button" :class="{ on: orderDesc }" @click="orderDesc = true">倒序</button>
        </div>
      </div>

      <ol class="ep-list">
        <li
          v-for="row in orderedRows(sec)"
          :id="`ep-${sec.key}-${row.num}`"
          :key="row.key"
          class="ep-row"
          :class="{ missing: row.kind === 'missing' }"
        >
          <template v-if="row.kind === 'have'">
            <!-- 集号：桌面端数字圆圈、移动端灰色大号纯文本（批 C 参考站
                 纯文字行形态；两端同一行高约 75 的单列文字行） -->
            <span class="ep-bignum" aria-hidden="true">{{ row.num !== null ? String(row.num).padStart(2, '0') : '·' }}</span>
            <span class="ep-body">
              <span class="ep-name">{{ row.name }}</span>
              <span v-if="rowMeta(row)" class="ep-meta">{{ rowMeta(row) }}</span>
            </span>
            <!-- 每集行动钮：未看集＝文字钮「标记已观看」（批 C 参考站形态，
                 点按走现行 setPlayed 真接口）；已看集＝垃圾桶态
                 （G-119：移除观看记录，先二次确认；类名与判定保持
                 trashRecordFamily.test.mjs 的 S2/S3 断言形态，别改） -->
            <button
              v-if="row.played"
              type="button"
              class="ep-eye ep-eye--trash"
              aria-label="移除观看记录"
              title="移除观看记录"
              @click="epRemoveRow = row"
            >
              <Trash2 :size="17" />
            </button>
            <button
              v-else
              type="button"
              class="ep-mark"
              aria-label="标为已看"
              title="标为已看"
              :disabled="playedBusy"
              @click="togglePlayed(row)"
            >
              标记已观看
            </button>
          </template>
          <template v-else>
            <span class="ep-bignum" aria-hidden="true">{{ row.num !== null ? String(row.num).padStart(2, '0') : '·' }}</span>
            <span class="ep-body">
              <span class="ep-line1">
                <span class="miss-badge">缺</span>
                <span class="ep-missing-label">这一集还没入库</span>
              </span>
              <span v-if="missingInfo?.has_missing" class="ep-missing-action">
                <button
                  v-if="fillState === 'open' || fillState === 'others'"
                  type="button"
                  class="fill-btn"
                  :disabled="fillBusy || seekClosed"
                  @click="doFill"
                >{{ fillBusy ? '求补中…' : '求补这集' }}</button>
                <span v-else-if="fillState === 'mine'" class="fill-done">已求补</span>
                <span v-else-if="fillState === 'voted'" class="fill-done">已附议</span>
              </span>
            </span>
          </template>
        </li>
      </ol>
    </section>

    <!-- 逐集移除观看记录二次确认（G-119）：只清记录，不删片源 -->
    <Modal
      :model-value="epRemoveRow !== null"
      size="sm"
      @update:model-value="closeEpRemove"
    >
      <template #header>
        <h3 class="modal-title">移除观看记录</h3>
      </template>
      <p class="sel-confirm-text">
        把{{ epRemoveRow?.num != null ? `第 ${epRemoveRow.num} 集` : '这一集' }}的观看记录清掉？播放进度和「已看完」标记都会清除，只清观看记录，不删片源。
      </p>
      <template #footer>
        <div class="sel-confirm-actions">
          <button type="button" class="sel-confirm-btn" @click="epRemoveRow = null">再想想</button>
          <button
            type="button"
            class="sel-confirm-btn sel-confirm-btn--danger"
            :disabled="epRemoveBusy"
            @click="confirmRemoveEpisode"
          >
            {{ epRemoveBusy ? '移除中…' : '确定移除' }}
          </button>
        </div>
      </template>
    </Modal>

    <!-- 整季移除观看记录二次确认（G-111）：只清观看记录，不删片源 -->
    <Modal
      :model-value="seasonRemoveSec !== null"
      size="sm"
      @update:model-value="closeSeasonRemove"
    >
      <template #header>
        <h3 class="modal-title">移除整季观看记录</h3>
      </template>
      <p class="sel-confirm-text">
        把「{{ seasonRemoveSec?.title }}」的观看记录清掉？本季各集的播放进度和「已看完」标记都会清除，只清观看记录，不删片源。
      </p>
      <template #footer>
        <div class="sel-confirm-actions">
          <button type="button" class="sel-confirm-btn" @click="seasonRemoveSec = null">再想想</button>
          <button
            type="button"
            class="sel-confirm-btn sel-confirm-btn--danger"
            :disabled="seasonRemoveBusy"
            @click="confirmRemoveSeason"
          >
            {{ seasonRemoveBusy ? '移除中…' : '确定移除' }}
          </button>
        </div>
      </template>
    </Modal>
  </div>
</template>

<script setup lang="ts">
/**
 * 剧集季/集列表（详情页专用）：在真实集列表里把缺集标出来并就地求补。
 *
 * 数据来源（全部复用现成口径，不新造）：
 * - 季/集：Emby 协议口 embyApi.getSeasons / getEpisodes（api/emby.ts）；
 * - 缺集：门户只读口 GET /api/user/media-seek/missing（与许愿池候选卡
 *   同一个 _missing_info_payload：台账 emby_missing_episode_records 的
 *   open 记录，missing_detail = {季号: [缺的集号]}）；
 * - 求补：POST /api/user/media-seek/missing-request —— 与许愿池「求补
 *   这些集」同一落单口：一剧一单、快照整剧缺集、他人已求时转附议。
 *   所以本页每个「求补这集 / 求补本季缺集」按钮提交的都是那一单，
 *   提交后全页按钮一起变「已求补 / 已附议」，状态一律回读后端为准。
 * - 移除观看记录（垃圾桶语义族 G-119/G-111）：已看集行右钮＝垃圾桶、
 *   季头「移除整季」钮，都走真接口 setPlayed(false)（DELETE PlayedItems，
 *   清已看标记/播放次数/断点），只清记录、不删条目不删文件，先二次确认；
 *   未看集行右钮＝「标记已观看」文字钮（批 C 参考站形态），点按 setPlayed(true) 标记已看。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { Trash2 } from 'lucide-vue-next'
import Modal from '@/components/ui/Modal.vue'
import {
  embyApi as embyProtocol,
  formatDuration,
  ticksToSeconds,
  type EmbyItem,
} from '@/api/emby'
import { mediaSeekApi, type MissingInfo } from '@/api'
import { humanizeError } from '@/composables/usePanelApi'
import { useToast } from '@/composables/useToast'

const props = defineProps<{
  /** 剧的 Emby guid（与门户收藏口的 id 同一空间） */
  seriesId: string
  /** 剧的 TMDB id（条目 ProviderIds.Tmdb）；没有就不查缺集、只列已有集 */
  tmdbId: string | null
}>()

/** 已看状态变更（#9 双向同步）：逐集标记/移除、整季移除成功后通知父页。
 *  delta = 已看集数净变化：+1 多一集已看、−1 少一集已看（只清进度未变已看时为 0）。
 *  父页据此更新 UnplayedItemCount、主钮三态与 canRemoveRecord。 */
const emit = defineEmits<{
  (e: 'watched-change', payload: { delta: number; reason: 'toggle' | 'remove-episode' | 'remove-season' }): void
}>()

const toast = useToast()

interface EpRow {
  key: string
  kind: 'have' | 'missing'
  num: number | null
  name?: string
  duration?: string
  played?: boolean
  /** 原始集条目（元数据行用：时长/上集日期） */
  item?: EmbyItem
}

interface SeasonSection {
  key: string
  title: string
  seasonNumber: number | null
  existingCount: number
  missingNums: number[]
  wholeMissing: boolean
  rows: EpRow[]
}

const loading = ref(false)
const error = ref('')
const seasons = ref<EmbyItem[]>([])
const episodes = ref<EmbyItem[]>([])
const missingInfo = ref<MissingInfo | null>(null)
const fillBusy = ref(false)

let loadSeq = 0
let missingSeq = 0

function errText(err: unknown): string {
  const msg = (err as { userMessage?: string })?.userMessage
  if (msg) return msg
  if (err instanceof Error) return err.message
  return '加载失败'
}

/** 后端错误 detail 原文（求补 400/409/429 的大白话都在 detail 里） */
function errDetail(err: unknown): string {
  const detail = (err as { response?: { data?: { detail?: unknown } } })?.response?.data?.detail
  return typeof detail === 'string' ? detail : ''
}

/* 求片开关关闭态（2026-12-11 双十二暂时关闭）：missing 读口下发
   seek_enabled，明确 false 才算关闭（缺失按开启，与求片页同口径）；
   关闭时求补钮禁用＋缺集条提示，不让用户点完才吃 403。 */
const seekClosed = computed(() => missingInfo.value?.seek_enabled === false)

/** 求补状态机：与许愿池缺集条同一套（无单 / 本人单 / 已附议 / 他人单） */
const fillState = computed<'none' | 'open' | 'mine' | 'voted' | 'others'>(() => {
  const mi = missingInfo.value
  if (!mi?.has_missing) return 'none'
  if (!mi.request) return 'open'
  if (mi.request.mine) return 'mine'
  if (mi.request.voted) return 'voted'
  return 'others'
})

const sections = computed<SeasonSection[]>(() =>
  buildSections(seasons.value, episodes.value, missingInfo.value),
)

/* ---------- 批 3 片库面：正序/倒序 + 集数条（纯展示，不动数据与求补口径） ---------- */
const orderDesc = ref(false)
const activeNums = ref<Record<string, number | null>>({})

function orderedRows(sec: SeasonSection): EpRow[] {
  return orderDesc.value ? [...sec.rows].reverse() : sec.rows
}
/** 当前集：用户点选优先；默认第一集未看完的已有集，再退到第一行 */
function activeNum(sec: SeasonSection): number | null {
  const picked = activeNums.value[sec.key]
  if (picked !== undefined) return picked
  const firstUnplayed = sec.rows.find((r) => r.kind === 'have' && !r.played)
  return (firstUnplayed ?? sec.rows[0])?.num ?? null
}
function jumpToEpisode(sec: SeasonSection, num: number | null) {
  activeNums.value = { ...activeNums.value, [sec.key]: num }
  if (num === null) return
  document
    .getElementById(`ep-${sec.key}-${num}`)
    ?.scrollIntoView({ block: 'center', behavior: 'smooth' })
}
function rowDate(row: EpRow): string {
  return row.item?.PremiereDate ? row.item.PremiereDate.slice(0, 10) : ''
}
/** 元数据行（批 C 参考站形态）：时长 · 上集日期，两段都有才拼，
    没的段不出现（时长如「42 分钟」、日期如「2026-12-04」） */
function rowMeta(row: EpRow): string {
  return [row.duration || '', rowDate(row)].filter(Boolean).join(' · ')
}
/** 标记已看（未看集文字钮；现行 setPlayed 口；失败静默回滚状态由服务端下次拉取校正） */
const playedBusy = ref(false)
async function togglePlayed(row: EpRow) {
  if (!row.item || playedBusy.value) return
  playedBusy.value = true
  const next = !row.played
  try {
    await embyProtocol.setPlayed(row.item.Id, next)
    row.played = next
    if (row.item.UserData) row.item.UserData = { ...row.item.UserData, Played: next }
    // #9：成功后才通知父页（失败不改计数）
    emit('watched-change', { delta: next ? 1 : -1, reason: 'toggle' })
  } catch {
    /* 标记失败不打断浏览；状态保持原样 */
  } finally {
    playedBusy.value = false
  }
}

/* ---------- 垃圾桶语义族：移除观看记录（G-119 逐集 / G-111 整季） ----------
   与详情页同族口径：setPlayed(false) 真接口清已看标记、播放次数与断点，
   条目随之离开继续观看；只清记录、不删条目不删文件，一律先二次确认。 */
const epRemoveRow = ref<EpRow | null>(null)
const epRemoveBusy = ref(false)
function closeEpRemove(v: boolean) {
  if (!v) epRemoveRow.value = null
}
async function confirmRemoveEpisode() {
  const row = epRemoveRow.value
  if (!row?.item || epRemoveBusy.value) return
  epRemoveBusy.value = true
  try {
    await embyProtocol.setPlayed(row.item.Id, false)
    const wasPlayed = !!row.played
    row.played = false
    if (row.item.UserData) {
      row.item.UserData = { ...row.item.UserData, Played: false, PlaybackPositionTicks: 0 }
    }
    epRemoveRow.value = null
    toast.success('观看记录已移除')
    // #9：移除的是已看集才算已看集数 −1（只清进度仍是 0）
    emit('watched-change', { delta: wasPlayed ? -1 : 0, reason: 'remove-episode' })
  } catch {
    toast.error('移除失败，请稍后再试')
  } finally {
    epRemoveBusy.value = false
  }
}

/** 本季留有记录的已有集（已看或有断点）：整季移除的对象集 */
function seasonRecordRows(sec: SeasonSection): EpRow[] {
  return sec.rows.filter(
    (r) =>
      r.kind === 'have' &&
      r.item &&
      (r.played || (r.item.UserData?.PlaybackPositionTicks || 0) > 0),
  )
}
function seasonHasRecord(sec: SeasonSection): boolean {
  return seasonRecordRows(sec).length > 0
}
const seasonRemoveSec = ref<SeasonSection | null>(null)
const seasonRemoveBusy = ref(false)
function closeSeasonRemove(v: boolean) {
  if (!v) seasonRemoveSec.value = null
}
async function confirmRemoveSeason() {
  const sec = seasonRemoveSec.value
  if (!sec || seasonRemoveBusy.value) return
  const rows = seasonRecordRows(sec)
  if (!rows.length) {
    seasonRemoveSec.value = null
    return
  }
  seasonRemoveBusy.value = true
  try {
    const results = await Promise.allSettled(
      rows.map((r) => embyProtocol.setPlayed(r.item!.Id, false)),
    )
    let failed = 0
    let delta = 0
    let succeeded = 0
    results.forEach((res, i) => {
      if (res.status === 'fulfilled') {
        const row = rows[i]
        if (row.played) delta -= 1
        row.played = false
        succeeded += 1
        if (row.item?.UserData) {
          row.item.UserData = { ...row.item.UserData, Played: false, PlaybackPositionTicks: 0 }
        }
      } else {
        failed += 1
      }
    })
    seasonRemoveSec.value = null
    if (failed) toast.error(`有 ${failed} 集没移除成功，请稍后再试`)
    else toast.success('本季观看记录已移除')
    // #9：按真正成功的集算净变化（原本已看的才算少一集已看；失败的不计入）
    if (succeeded > 0) emit('watched-change', { delta, reason: 'remove-season' })
  } finally {
    seasonRemoveBusy.value = false
  }
}

function seasonTitle(sn: number | null, fallbackName?: string): string {
  if (fallbackName && fallbackName.trim()) return fallbackName
  if (sn === 0) return '特别篇'
  if (sn !== null) return `第 ${sn} 季`
  return '季'
}

/** Q2（2026-12-09 日历定版 A）：详情页选集区只列已播出集。
 * 未播出占位行（IsAnnounced，后端 W5/PR-2 下发）与播出日在未来的集不渲染——
 * “预计播出”只出现在日历页。播出日按后端日历口径换算（premiere_date + 8h 取
 * 自然日），与 PremiereDate 原串直接截取可能差一天，故这里做 +8h 再比今天。
 * 无播出日的集（老数据缺日期）照常显示，不因此隐藏。 */
function isUnaired(ep: EmbyItem): boolean {
  if (ep.IsAnnounced) return true
  if (!ep.PremiereDate) return false
  const t = new Date(ep.PremiereDate).getTime()
  if (!Number.isFinite(t)) return false
  const airDay = new Date(t + 8 * 3600 * 1000).toISOString().slice(0, 10)
  const now = new Date()
  const today = `${now.getFullYear()}-${String(now.getMonth() + 1).padStart(2, '0')}-${String(now.getDate()).padStart(2, '0')}`
  return airDay > today
}

function buildSections(
  seasonItems: EmbyItem[],
  episodeItems: EmbyItem[],
  missing: MissingInfo | null,
): SeasonSection[] {
  // 缺集表：{季号: [集号]} → Map<季号, 集号[]>（去重升序）
  const missingMap = new Map<number, number[]>()
  if (missing?.has_missing && missing.missing_detail) {
    for (const [k, v] of Object.entries(missing.missing_detail)) {
      const sn = Number(k)
      if (!Number.isFinite(sn) || !Array.isArray(v)) continue
      missingMap.set(sn, [...new Set(v)].sort((a, b) => a - b))
    }
  }

  // 已有集先按 SeasonId 归季，归不上的按 ParentIndexNumber 兜底
  const bySeasonId = new Map<string, EmbyItem[]>()
  const orphans: EmbyItem[] = []
  for (const ep of episodeItems) {
    if (ep.SeasonId) {
      const arr = bySeasonId.get(ep.SeasonId) || []
      arr.push(ep)
      bySeasonId.set(ep.SeasonId, arr)
    } else {
      orphans.push(ep)
    }
  }

  const coveredNums = new Set<number>()
  const out: SeasonSection[] = []

  const makeSection = (
    key: string,
    title: string,
    sn: number | null,
    eps: EmbyItem[],
  ): SeasonSection => {
    const sorted = [...eps].sort((a, b) => {
      const an = a.IndexNumber ?? Number.MAX_SAFE_INTEGER
      const bn = b.IndexNumber ?? Number.MAX_SAFE_INTEGER
      return an - bn
    })
    const haveNums = new Set(
      sorted.map((e) => e.IndexNumber).filter((n): n is number => n !== null && n !== undefined),
    )
    const missingNums =
      sn !== null ? (missingMap.get(sn) || []).filter((n) => !haveNums.has(n)) : []
    /* Q2：未播出集不进行（haveNums 仍按全部已有集算，缺集求补口径不动；
       “已有 N 集”计数只计播出集，与列表一致） */
    const visible = sorted.filter((e) => !isUnaired(e))
    const rows: EpRow[] = []
    for (const ep of visible) {
      rows.push({
        key: `have-${ep.Id}`,
        kind: 'have',
        num: ep.IndexNumber ?? null,
        name: ep.Name || '',
        duration: ep.RunTimeTicks ? formatDuration(ticksToSeconds(ep.RunTimeTicks)) : '',
        played: !!ep.UserData?.Played,
        item: ep,
      })
    }
    for (const n of missingNums) {
      rows.push({ key: `miss-${sn}-${n}`, kind: 'missing', num: n })
    }
    rows.sort((a, b) => {
      const an = a.num ?? Number.MAX_SAFE_INTEGER
      const bn = b.num ?? Number.MAX_SAFE_INTEGER
      return an - bn
    })
    return {
      key,
      title,
      seasonNumber: sn,
      existingCount: visible.length,
      missingNums,
      wholeMissing: visible.length === 0 && missingNums.length > 0,
      rows,
    }
  }

  for (const s of seasonItems) {
    const sn = s.IndexNumber ?? null
    if (sn !== null) coveredNums.add(sn)
    const eps = [...(bySeasonId.get(s.Id) || [])]
    // 无 SeasonId 的集按季号补进对应季
    for (let i = orphans.length - 1; i >= 0; i--) {
      if (sn !== null && orphans[i].ParentIndexNumber === sn) {
        eps.push(orphans[i])
        orphans.splice(i, 1)
      }
    }
    out.push(makeSection(`season-${s.Id}`, seasonTitle(sn, s.Name), sn, eps))
  }

  // 没有季条目承接的已有集（季行缺失时按季号自成一节，别把集吞了）
  const orphanByNum = new Map<number | null, EmbyItem[]>()
  for (const ep of orphans) {
    const sn = ep.ParentIndexNumber ?? null
    const arr = orphanByNum.get(sn) || []
    arr.push(ep)
    orphanByNum.set(sn, arr)
  }
  for (const [sn, eps] of orphanByNum) {
    if (sn !== null) coveredNums.add(sn)
    out.push(makeSection(`orphan-${sn}`, seasonTitle(sn), sn, eps))
  }

  // 整季都缺：台账里有这一季、库里连季行都没有 → 合成一节，集全是缺集行
  for (const [sn] of missingMap) {
    if (coveredNums.has(sn)) continue
    out.push(makeSection(`miss-season-${sn}`, seasonTitle(sn), sn, []))
  }

  // 排序：正季升序在前，特别篇（0）与未知季号殿后
  const rank = (sn: number | null): number =>
    sn === null ? 2 : sn === 0 ? 1 : 0
  out.sort((a, b) => {
    const r = rank(a.seasonNumber) - rank(b.seasonNumber)
    if (r !== 0) return r
    return (a.seasonNumber ?? 0) - (b.seasonNumber ?? 0)
  })
  return out
}

async function loadMissing(): Promise<void> {
  const tmdbId = props.tmdbId
  if (!tmdbId) {
    missingInfo.value = null
    return
  }
  const seq = ++missingSeq
  try {
    const r = await mediaSeekApi.missing(tmdbId)
    if (seq !== missingSeq) return
    missingInfo.value = r
  } catch {
    // 缺集是附加信息：查不到就不标缺集，绝不挡季集主列表
    if (seq !== missingSeq) return
    missingInfo.value = null
  }
}

async function loadAll(): Promise<void> {
  const seq = ++loadSeq
  loading.value = true
  error.value = ''
  try {
    const [ss, eps] = await Promise.all([
      embyProtocol.getSeasons(props.seriesId),
      embyProtocol.getEpisodes(props.seriesId),
    ])
    if (seq !== loadSeq) return
    seasons.value = ss
    episodes.value = eps
  } catch (err) {
    if (seq !== loadSeq) return
    error.value = errText(err)
    seasons.value = []
    episodes.value = []
  } finally {
    if (seq === loadSeq) loading.value = false
  }
  void loadMissing()
}

/** 逐集 / 整季按钮同口：落整剧一单（或转附议），回读最新状态为准 */
async function doFill(): Promise<void> {
  const tmdbId = props.tmdbId
  if (!tmdbId || fillBusy.value || seekClosed.value) return
  fillBusy.value = true
  try {
    const r = await mediaSeekApi.requestMissing(tmdbId)
    toast.success(r.message || '求补已提交')
    await loadMissing()
  } catch (e) {
    toast.error(errDetail(e) || humanizeError(e))
  } finally {
    fillBusy.value = false
  }
}

/** 反向同步（#9）：父页「移除观看记录」成功后后端已级联清空全部集记录，
 *  这里把本地每行已看标记与断点一并复位（含「移除整季」钮的显隐），
 *  不必等重新拉取季集。 */
function resetWatched() {
  for (const ep of episodes.value) {
    if (ep.UserData) ep.UserData = { ...ep.UserData, Played: false, PlaybackPositionTicks: 0 }
  }
}
defineExpose({ resetWatched })

onMounted(() => {
  void loadAll()
})

watch(
  () => props.seriesId,
  () => {
    missingInfo.value = null
    void loadAll()
  },
)
watch(
  () => props.tmdbId,
  () => {
    void loadMissing()
  },
)
</script>

<style scoped>
/* 批 3 片库面皮：颜色/底走 --ax-s-* 令牌（详情页在 StreamShell 内渲染）；
   在非片库面语境（如旧引用）下令牌有字面兜底，不破版。 */
.sel-wrap {
  margin-top: 12px;
}
.miss-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 10px;
  padding: 10px 12px;
  border: 1px dashed var(--ax-s-border, #e5e5e5);
  border-radius: 12px;
  background: var(--ax-s-card-soft, #f5f5f5);
  margin-bottom: 14px;
}
.miss-text {
  font-size: 13px;
  line-height: 1.5;
  color: var(--ax-s-text, #27251e);
}
.miss-done {
  font-size: 12.5px;
  color: var(--ax-s-text, #016a71);
  font-weight: 600;
}
.miss-closed {
  font-size: 12.5px;
  color: var(--ax-danger, #dc2626);
  font-weight: 600;
}
.season-sec {
  margin-top: 26px;
}
.season-sec:first-of-type {
  margin-top: 4px;
}
.season-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 10px;
  margin-bottom: 10px;
}
.season-title {
  font-size: 17px;
  font-weight: 700;
  color: var(--ax-s-text, #27251e);
  margin: 0;
}
.season-count {
  font-size: 13px;
  color: var(--ax-s-text-2, #6f6a5e);
}
.season-head .fill-btn,
.season-head .fill-done {
  margin-left: auto;
}
.season-head .fill-btn {
  margin-left: 0;
}
/* 集数条：高 50/圆角 25/浅灰底；数字圆 36；滚动吸顶（顶栏之下） */
.ep-strip {
  display: flex;
  align-items: center;
  gap: 6px;
  height: 50px;
  padding: 0 8px 0 10px;
  border-radius: 25px;
  background: var(--ax-s-strip-bg, #f0f0f0);
  margin-bottom: 16px;
  position: sticky;
  top: 76px;
  z-index: 6;
}
.ep-strip__nums {
  display: flex;
  align-items: center;
  gap: 5px;
  flex: 1 1 auto;
  min-width: 0;
  overflow-x: auto;
  overscroll-behavior-x: contain;
  scrollbar-width: none;
  /* 两端渐隐：与片库面其他横滑容器同口径（mask 淡出到页面底色） */
  -webkit-mask-image: linear-gradient(to right, transparent 0, #000 16px, #000 calc(100% - 16px), transparent 100%);
  mask-image: linear-gradient(to right, transparent 0, #000 16px, #000 calc(100% - 16px), transparent 100%);
}
.ep-strip__nums::-webkit-scrollbar {
  display: none;
}
/* 条内「正序/倒序」分段切换（录屏形态）：激活 = 白胶囊 + 阴影 */
.ep-seg {
  flex: none;
  display: flex;
  gap: 2px;
  margin-left: 4px;
}
.ep-seg button {
  height: 36px;
  padding: 0 15px;
  border: none;
  border-radius: 18px;
  background: transparent;
  color: var(--ax-s-text-2, #6f6a5e);
  font-size: 13.5px;
  font-family: inherit;
  cursor: pointer;
}
.ep-seg button.on {
  background: var(--ax-s-pill-active-bg, #ffffff);
  color: var(--ax-s-text, #111111);
  font-weight: 600;
  box-shadow: var(--ax-shadow-seg, 0 1px 4px rgba(0, 0, 0, 0.12));
}
.ep-strip__num {
  flex: 0 0 36px;
  width: 36px;
  height: 36px;
  border-radius: 50%;
  border: none;
  background: var(--ax-s-strip-num-bg, transparent);
  color: var(--ax-s-strip-num-text, #111111);
  font-size: 14px;
  font-family: inherit;
  cursor: pointer;
}
.ep-strip__num--on {
  background: var(--ax-s-strip-current-bg, #111111);
  color: var(--ax-s-strip-current-text, #ffffff);
  font-weight: 700;
}
/* 纯文字行（批 C 参考站形态）：单列、行高约 75、集号圆圈（桌面）/
   灰色大号数字（移动）、标题 20 粗、元数据行「时长 · 上集日期」 */
.ep-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
}
.ep-row {
  display: flex;
  align-items: center;
  gap: 16px;
  padding: 12px 4px;
  min-width: 0;
  border-bottom: 1px solid var(--ax-s-divider, #eeeeee);
  scroll-margin-top: 140px;
  animation: ep-in 0.4s ease both;
  /* 长列表瘦身（2026-12-29 线 B）：长剧集的屏外集行跳过渲染与绘制；
     估高=上下 12＋集号圆 52＋底边线 1；渲染过一次后 auto 记住真实高度。
     只挂在行上（吸顶 .ep-strip 是 sticky，不挂）。 */
  content-visibility: auto;
  contain-intrinsic-size: auto 77px;
}
@keyframes ep-in {
  from { opacity: 0; transform: translateY(6px); }
  to { opacity: 1; transform: none; }
}
@media (prefers-reduced-motion: reduce) {
  .ep-row { animation: none; }
}
/* 集号：桌面端 52px 数字圆圈（灰底灰字），移动端见下方媒体查询改纯文本 */
.ep-bignum {
  display: inline-flex;
  flex: none;
  width: 52px;
  height: 52px;
  border-radius: 50%;
  background: var(--ax-s-card-soft, #f5f5f5);
  color: var(--ax-s-text-2, #6f6a5e);
  font-size: 28px;
  font-weight: 700;
  align-items: center;
  justify-content: center;
  align-self: center;
}
/* 每集行动钮：未看集「标记已观看」文字钮；已看集垃圾桶态（G-119，
   桌面与移动均可见，参考站每行都有行动钮） */
.ep-mark {
  flex: none;
  align-self: center;
  font-size: 13px;
  font-weight: 600;
  color: var(--ax-s-text, #111111);
  background: var(--ax-s-pill-active-bg, #ffffff);
  border: 1px solid var(--ax-s-border, #e5e5e5);
  border-radius: 999px;
  padding: 7px 14px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.ep-mark:disabled {
  opacity: 0.55;
  cursor: wait;
}
.ep-eye {
  display: inline-flex;
  flex: none;
  width: 38px;
  height: 38px;
  border-radius: 50%;
  border: 1px solid var(--ax-s-border, #e5e5e5);
  background: transparent;
  color: var(--ax-s-text-2, #6f6a5e);
  align-items: center;
  justify-content: center;
  cursor: pointer;
  font-family: inherit;
  align-self: center;
}
.ep-eye--on {
  color: var(--ax-s-text, #111111);
  border-color: var(--ax-s-text, #111111);
}
/* 已看集垃圾桶态（G-119）：与详情页移除钮同危险色口径 */
.ep-eye--trash {
  color: var(--ax-danger, #d92d20);
}
/* 移除整季钮（G-111）：描边胶囊，与求补钮同几何（13px/600/6px 14px/999px） */
.season-remove-btn {
  margin-left: auto;
  display: inline-flex;
  align-items: center;
  gap: 5px;
  font-size: 13px;
  font-weight: 600;
  color: var(--ax-s-text, #111111);
  background: transparent;
  border: 1px solid var(--ax-s-border, #e5e5e5);
  border-radius: 999px;
  padding: 6px 14px;
  cursor: pointer;
  font-family: inherit;
}
/* 移除确认弹窗（与详情页 md-confirm 同值，作用域独立一份） */
.sel-confirm-text {
  margin: 0;
  font-size: 15px;
  line-height: 1.65;
  color: var(--ax-s-text, #27251e);
}
.sel-confirm-actions {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
}
.sel-confirm-btn {
  height: 42px;
  padding: 0 20px;
  border-radius: 21px;
  border: 1px solid var(--ax-s-border, #e5e5e5);
  background: transparent;
  color: var(--ax-s-text, #27251e);
  font-size: 14.5px;
  font-weight: 600;
  font-family: inherit;
  cursor: pointer;
}
.sel-confirm-btn--danger {
  background: var(--ax-danger, #d92d20);
  border-color: var(--ax-danger, #d92d20);
  color: #fff;
}
.sel-confirm-btn--danger:disabled {
  opacity: 0.55;
  cursor: wait;
}
.ep-row.missing {
  opacity: 0.85;
}
.ep-body {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding-top: 2px;
}
.ep-line1 {
  display: flex;
  align-items: baseline;
  gap: 8px;
  min-width: 0;
}
.ep-name {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 20px;
  font-weight: 700;
  color: var(--ax-s-text, #27251e);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ep-meta {
  font-size: 14px;
  color: var(--ax-s-text-2, #6f6a5e);
}
.ep-missing-label {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 16px;
  font-weight: 600;
  color: var(--ax-s-text-2, #6f6a5e);
}
.ep-missing-action {
  margin-top: 2px;
}
.miss-badge {
  flex: 0 0 auto;
  font-size: 12px;
  font-weight: 700;
  color: #fff;
  background: var(--ax-s-text-2, #a8a29a);
  border-radius: 6px;
  padding: 2px 8px;
}
.fill-btn {
  flex: 0 0 auto;
  font-size: 13px;
  font-weight: 600;
  color: var(--ax-s-text, #111111);
  background: var(--ax-s-pill-active-bg, #ffffff);
  border: 1px solid var(--ax-s-border, #e5e5e5);
  border-radius: 999px;
  padding: 6px 14px;
  cursor: pointer;
  font-family: inherit;
}
.fill-btn:disabled {
  opacity: 0.55;
  cursor: wait;
}
.fill-done {
  flex: 0 0 auto;
  font-size: 13px;
  font-weight: 600;
  color: var(--ax-s-text, #016a71);
}
/* 手机列表形态（批 C 参考站纯文字行）：集号为灰色大号纯文本
   （无圆圈底）、标题 20 粗、元数据行、每行「标记已观看」文字钮 */
@media (max-width: 767px) {
  /* 吸顶时叠在详情页播放行之下（#5：播放行 top = safe + 68、高 51，
     底边 = safe + 119）→ 本条贴 safe + 126 */
  .ep-strip {
    top: calc(env(safe-area-inset-top, 0px) + 126px);
  }
  .ep-bignum {
    width: auto;
    height: auto;
    background: transparent;
    font-size: 28px;
  }
  .ep-row {
    gap: 12px;
    padding: 13px 2px;
    /* 手机估高：上下 13＋集号 52＋底边线 1 */
    contain-intrinsic-size: auto 79px;
    /* 跳转定位时让开吸顶播放行（底 safe + 119）＋集数条（50） */
    scroll-margin-top: calc(env(safe-area-inset-top, 0px) + 186px);
  }
}
</style>
