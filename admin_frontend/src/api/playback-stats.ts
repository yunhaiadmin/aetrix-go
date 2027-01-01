/** 播放统计统一视图 API（GET /api/admin/playback/stats-view）。
 * 口径真源在后端 internal/biz/playback_stats_view.go 文件头：
 * 客户端×线路矩阵（权益线路、非实际入口）、起播 resolve 事件、
 * 网页播放 pipeline + 7 天门槛、relay 热缓存累计。样本门槛
 * min_sample 由后端下发，前端不写死。 */
import { get } from '@/utils/request'

export interface PlaybackStatsRow {
  dim_a: string
  dim_b: string
  total: number
  success: number
  failed: number
  /** 分母为 0 时为 null（显示 —，不冒充 0%） */
  rate: number | null
  /** 样本达到 min_sample 才可按好坏解读 */
  sufficient: boolean
  avg_resolve_ms?: number | null
  max_resolve_ms?: number | null
  abandoned?: number
  gate_blocked?: number
  incomplete?: number
  first_frame_p50_ms?: number | null
  first_frame_p95_ms?: number | null
}

export interface PlaybackStatsSection<T> {
  data?: T
  error?: string
}

export interface PlaybackResolveData {
  rows: PlaybackStatsRow[]
  by_error_kind: Array<{ error_kind: string; total: number }>
}

export interface PlaybackWebGate {
  window_days: number
  attempts_eligible: number
  success: number
  failure: number
  success_rate: number | null
  first_frame_p50_ms: number | null
  first_frame_p95_ms: number | null
  gate_pass: boolean
  gate_reasons: string[]
  thresholds: {
    min_attempts_eligible: number
    min_success_rate: number
    first_frame_p50_ms_max: number
    first_frame_p95_ms_max: number
  }
}

export interface PlaybackRelayStats {
  hit_requests?: number
  miss_requests?: number
  hit_bytes?: number
  segments_written?: number
  segments_evicted?: number
  prefetch_fetched?: number
  prefetch_hit_requests?: number
  hit_rate: number | null
  [key: string]: unknown
}

export interface PlaybackStatsView {
  window_hours: number
  since: string
  until: string
  min_sample: number
  client_line: PlaybackStatsSection<PlaybackStatsRow[]>
  resolve: PlaybackStatsSection<PlaybackResolveData>
  web: PlaybackStatsSection<PlaybackStatsRow[]>
  web_gate_7d: PlaybackStatsSection<PlaybackWebGate>
  relay: PlaybackStatsSection<PlaybackRelayStats>
}

export const fetchPlaybackStatsView = (hours: 24 | 168) =>
  get<PlaybackStatsView>('/playback/stats-view', { hours })
