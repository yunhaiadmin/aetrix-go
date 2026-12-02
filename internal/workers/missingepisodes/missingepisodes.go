// Package missingepisodes 是第 3 步轻工人族的缺集检查工人。
//
// 逐项对齐 Python backend/emby_server/missing_episodes_worker.py
// （audit_once / _expected_episodes / _apply_result / _due_series /
// _invalidate_gone，规格 §13.1）：应有集＝TMDB 已播出的集
// （details 拿季表＋season_episodes 每集 air_date，air_date ≤
// 今天 Asia/Shanghai 才算；第 0 季默认不算）；实有集＝series 名下
// 可见集行的 (season, episode) 集合；TMDB 失败/无数据/预算耗尽 →
// 整部跳过、绝不把失败算成「全缺」；无 tmdb_id 的剧跳过计数；
// 同一部剧最多每 7 天重算一次（台账节流）；补齐闭环：open 变不缺
// → 台账 resolved、未完结补缺集求片置 completed 并走到货通知
// （tg_proactive_notices 直接落库，与 Python 的
// note_store_request_completed 同款门控：插件注册表、
// tg_notify_store_arrival_enabled 默认开、web_users 有
// telegram_id 才留）；部分补齐只刷新求片快照；剧不可见 → open
// 行置 resolved；状态发布 Redis 键 aetrix:missing_episodes:status
// （TTL 1800）。
//
// 与 Python 的明示差异（见规格 §13.8）：让路顺序相同，但 Go 的
// 系统负载读 /proc/loadavg（Python 用 os.getloadavg，同源）；
// 每部剧核算一事务（Python 每部 commit 一次，终态一致）；
// _mark_wake 只是 session.info 标记、无跨进程副作用，Go 不做；
// worker_registry 心跳由框架 Supervisor 的 worker_stats 替代
// （同进程观测口径）；求片快照 JSON 与缺集明细 JSON 由 Go 手工
// 拼装（季号数值升序，与 Python 的 json.dumps 逐字节同形，
// 避免 Go map 序列化按字符串排序导致 "10" 排在 "2" 前面）。
package missingepisodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// StatusCacheKey 是运行状态发布缓存键（与 Python 同名）。
const StatusCacheKey = "aetrix:missing_episodes:status"

// StatusTTLSeconds 是状态发布 TTL（秒）。
const StatusTTLSeconds = 1800

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	Enabled           bool    // MISSING_EPISODES_ENABLED，默认开
	IntervalSec       float64 // MISSING_EPISODES_INTERVAL_SEC，默认 3600，钳 60-86400
	RefreshDays       float64 // MISSING_EPISODES_REFRESH_DAYS，默认 7，钳 0-90
	MaxSeriesPerRound int     // MISSING_EPISODES_MAX_SERIES_PER_ROUND，默认 200，钳 1-5000
	MaxTmdbCalls      int     // MISSING_EPISODES_MAX_TMDB_CALLS_PER_ROUND，默认 400，钳 1-100000
	RoundBudgetSec    float64 // MISSING_EPISODES_ROUND_BUDGET_SEC，默认 600，钳 10-7200
	IncludeSpecials   bool    // MISSING_EPISODES_INCLUDE_SPECIALS，默认关
	JitterSec         float64 // MISSING_EPISODES_JITTER_SEC，默认 2，钳 0-60
	BusyPlays5Min     int     // MISSING_EPISODES_BUSY_PLAYS_5MIN，默认 30，钳 1-100000
	LoadRatio         float64 // MISSING_EPISODES_LOAD_RATIO，默认 0.85，钳 0.1-10
}

func envFlag(cfg *config.Config, key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg.Get(key, "")))
	if raw == "" {
		return def
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func envInt(cfg *config.Config, key string, def, min, max int) int {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < min {
		v = min
	}
	if max > 0 && v > max {
		v = max
	}
	return v
}

func envFloat(cfg *config.Config, key string, def, min, max float64) float64 {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			v = f
		}
	}
	if v < min {
		v = min
	}
	if max > 0 && v > max {
		v = max
	}
	return v
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	return Config{
		Enabled:           envFlag(cfg, "MISSING_EPISODES_ENABLED", true),
		IntervalSec:       envFloat(cfg, "MISSING_EPISODES_INTERVAL_SEC", 3600, 60, 86400),
		RefreshDays:       envFloat(cfg, "MISSING_EPISODES_REFRESH_DAYS", 7, 0, 90),
		MaxSeriesPerRound: envInt(cfg, "MISSING_EPISODES_MAX_SERIES_PER_ROUND", 200, 1, 5000),
		MaxTmdbCalls:      envInt(cfg, "MISSING_EPISODES_MAX_TMDB_CALLS_PER_ROUND", 400, 1, 100000),
		RoundBudgetSec:    envFloat(cfg, "MISSING_EPISODES_ROUND_BUDGET_SEC", 600, 10, 7200),
		IncludeSpecials:   envFlag(cfg, "MISSING_EPISODES_INCLUDE_SPECIALS", false),
		JitterSec:         envFloat(cfg, "MISSING_EPISODES_JITTER_SEC", 2, 0, 60),
		BusyPlays5Min:     envInt(cfg, "MISSING_EPISODES_BUSY_PLAYS_5MIN", 30, 1, 100000),
		LoadRatio:         envFloat(cfg, "MISSING_EPISODES_LOAD_RATIO", 0.85, 0.1, 10),
	}
}

// Series 是一部可见剧。
type Series struct {
	ID        int64
	Name      string
	TmdbID    string
	LibraryID *int64
}

// Record 是一行缺集台账。
type Record struct {
	SeriesItemID    int64
	TmdbID          string
	SeriesName      string
	LibraryID       *int64
	MissingDetail   string
	MissingCount    int
	Status          string
	FirstDetectedAt *time.Time
	LastCheckedAt   *time.Time
	ResolvedAt      *time.Time
}

// ApplyOutcome 是一部剧落台账的结论计数。
type ApplyOutcome struct {
	Opened         int
	KeptOpen       int
	Resolved       int
	Clean          int
	RequestsClosed int
}

// Stats 是一轮统计（与 Python audit_once 的返回同键）。
type Stats struct {
	Ran            bool    `json:"ran"`
	Reason         string  `json:"reason"`
	Checked        int     `json:"checked"`
	Opened         int     `json:"opened"`
	KeptOpen       int     `json:"kept_open"`
	Resolved       int     `json:"resolved"`
	Clean          int     `json:"clean"`
	TmdbSkipped    int     `json:"tmdb_skipped"`
	SkippedNoTmdb  int     `json:"skipped_no_tmdb"`
	Invalidated    int     `json:"invalidated"`
	RequestsClosed int     `json:"requests_closed"`
	TmdbCalls      int     `json:"tmdb_calls"`
	Stopped        string  `json:"stopped"`
	ElapsedSec     float64 `json:"elapsed_sec"`
	StartedAt      string  `json:"started_at"`
	FinishedAt     string  `json:"finished_at"`
}

// TMDBClient 是本工人对 tmdb 包的需求。
type TMDBClient interface {
	Details(ctx context.Context, tmdbID, kind string, lang ...string) (map[string]any, error)
	SeasonEpisodes(ctx context.Context, tmdbID string, seasonNumber int, lang ...string) ([]any, error)
}

// Store 是本工人对 PG 的全部需求。
type Store interface {
	// RecentPlayStarts 近 N 分钟全站起播数（读失败按 0）。
	RecentPlayStarts(ctx context.Context, minutes int) (int, error)
	// VisibleSeries 可见剧行。
	VisibleSeries(ctx context.Context) ([]Series, error)
	// Records 全部台账行（按 series_item_id 索引）。
	Records(ctx context.Context) (map[int64]*Record, error)
	// ActualEpisodes 某剧实有集 {(季号): {集号}}。
	ActualEpisodes(ctx context.Context, seriesID int64) (map[int]map[int]bool, error)
	// ApplyResult 一部剧的核算结论落台账 + 求片快照/完成闭环（一事务）。
	ApplyResult(ctx context.Context, series Series, missing map[int][]int, now time.Time) (ApplyOutcome, error)
	// InvalidateGone 剧已不可见 → open 台账行置 resolved。
	InvalidateGone(ctx context.Context, visibleIDs map[int64]bool, now time.Time) (int, error)
}

// StatusPublisher 是运行状态的跨进程发布口（Redis SETEX）。
type StatusPublisher interface {
	SetEX(ctx context.Context, key, value string, ttlSeconds int) error
}

// ErrBudgetExhausted 是单轮 TMDB 调用预算耗尽（整部放弃，下轮再来）。
var ErrBudgetExhausted = errors.New("tmdb call budget exhausted")

type callBudget struct {
	limit int
	count int
}

func (b *callBudget) take() error {
	if b.count >= b.limit {
		return ErrBudgetExhausted
	}
	b.count++
	return nil
}

// Runner 是 missing_episodes 工人。
type Runner struct {
	cfg       Config
	store     Store
	tmdb      TMDBClient
	publisher StatusPublisher
	log       *slog.Logger
	counters  *workers.Counters

	lastRound atomic.Value // Stats
	running   atomic.Bool
}

// New 建工人。
func New(cfg Config, store Store, tmdbClient TMDBClient, publisher StatusPublisher, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:       cfg,
		store:     store,
		tmdb:      tmdbClient,
		publisher: publisher,
		log:       log.With("runner", "missing_episodes"),
		counters:  workers.NewCounters(),
	}
}

func (r *Runner) Name() string                { return "missing_episodes" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// LastRound 返回最近一轮统计（无则 Stats{} + false）。
func (r *Runner) LastRound() (Stats, bool) {
	v := r.lastRound.Load()
	if v == nil {
		return Stats{}, false
	}
	st, _ := v.(Stats)
	return st, true
}

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	stats, err := r.AuditOnce(ctx)
	r.logRound(ctx, stats, err)
	return err
}

// logRound 与 Run 循环同一口径的轮次日志。ONCE 模式不走 Run 循环，
// 此前 RunOnce 不打轮次日志（与 thumbbackfill/refreshperson 的
// RunOnce 行为不一致），对拍夹具无处取 Go 侧 stats；抽成共用方法
// 后两处同口径。
func (r *Runner) logRound(ctx context.Context, stats Stats, err error) {
	if err != nil && ctx.Err() == nil {
		r.log.Warn("missing episodes round failed", "error", err)
		r.counters.Inc("round_errors")
	} else if stats.Ran {
		r.log.Info("missing episodes round",
			"checked", stats.Checked, "opened", stats.Opened,
			"kept_open", stats.KeptOpen, "resolved", stats.Resolved,
			"clean", stats.Clean, "tmdb_skipped", stats.TmdbSkipped,
			"skipped_no_tmdb", stats.SkippedNoTmdb,
			"invalidated", stats.Invalidated,
			"requests_closed", stats.RequestsClosed,
			"tmdb_calls", stats.TmdbCalls,
			"elapsed_sec", stats.ElapsedSec)
	} else if stats.Reason != "" && stats.Reason != "disabled" {
		r.log.Info("missing episodes round yielded", "reason", stats.Reason)
	}
}

// Run 是守护循环：每 IntervalSec 一轮。
func (r *Runner) Run(ctx context.Context) error {
	r.running.Store(true)
	defer r.running.Store(false)
	for {
		stats, err := r.AuditOnce(ctx)
		r.logRound(ctx, stats, err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.IntervalSec * float64(time.Second))):
		}
	}
}

// loadRatio 复刻 _load_ratio：1 分钟负载 / CPU 数（取不到按 0）。
func loadRatio() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	load1, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	n := runtime.NumCPU()
	if n < 1 {
		n = 1
	}
	return load1 / float64(n)
}

// shanghaiLoc 是 Asia/Shanghai（无夏令时，固定 +8 区与之一致）。
var shanghaiLoc = time.FixedZone("CST", 8*3600)

// todayShanghai 复刻 _today_shanghai。
func todayShanghai() time.Time {
	now := time.Now().In(shanghaiLoc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, shanghaiLoc)
}

func isoNow() string { return time.Now().Format("2006-01-02T15:04:05") }

// AuditOnce 跑一轮缺集核算，返回本轮统计（任何情况下都返回，不抛——
// 除非上游 PG/TMDB 抛了非瞬态异常，此时由调用方记日志）。
func (r *Runner) AuditOnce(ctx context.Context) (Stats, error) {
	started := time.Now()
	stats := Stats{StartedAt: isoNow()}
	defer func() {
		stats.ElapsedSec = round2(time.Since(started).Seconds())
		stats.FinishedAt = isoNow()
		r.lastRound.Store(stats)
		r.publishStatus(ctx, stats)
	}()

	if !r.cfg.Enabled {
		stats.Reason = "disabled"
		return stats, nil
	}
	if loadRatio() > r.cfg.LoadRatio {
		stats.Reason = "load"
		return stats, nil
	}
	plays, err := r.store.RecentPlayStarts(ctx, 5)
	if err != nil {
		plays = 0
	}
	if plays >= r.cfg.BusyPlays5Min {
		stats.Reason = "busy"
		return stats, nil
	}
	now := time.Now()
	today := todayShanghai()
	due, skippedNoTmdb, err := r.dueSeries(ctx, now)
	if err != nil {
		return stats, err
	}
	stats.SkippedNoTmdb = skippedNoTmdb
	budget := &callBudget{limit: r.cfg.MaxTmdbCalls}
	for _, series := range due {
		if time.Since(started) > time.Duration(r.cfg.RoundBudgetSec*float64(time.Second)) {
			stats.Stopped = "round_budget"
			break
		}
		expected, err := r.expectedEpisodes(ctx, series.TmdbID, budget, today)
		if err != nil {
			if errors.Is(err, ErrBudgetExhausted) {
				stats.Stopped = "tmdb_budget"
				break
			}
			return stats, err
		}
		if expected == nil {
			stats.TmdbSkipped++
			continue
		}
		actual, err := r.store.ActualEpisodes(ctx, series.ID)
		if err != nil {
			r.log.Warn("missing episodes actual read failed",
				"series", series.ID, "error", err)
			stats.TmdbSkipped++
			continue
		}
		missing := ComputeMissing(expected, actual)
		outcome, err := r.store.ApplyResult(ctx, series, missing, now)
		if err != nil {
			r.log.Warn("missing episodes apply failed",
				"series", series.ID, "error", err)
			stats.TmdbSkipped++
			continue
		}
		stats.Checked++
		stats.Opened += outcome.Opened
		stats.KeptOpen += outcome.KeptOpen
		stats.Resolved += outcome.Resolved
		stats.Clean += outcome.Clean
		stats.RequestsClosed += outcome.RequestsClosed
		if r.cfg.JitterSec > 0 {
			jitter := time.Duration(rand.Float64() * r.cfg.JitterSec * float64(time.Second))
			select {
			case <-ctx.Done():
				stats.TmdbCalls = budget.count
				return stats, nil
			case <-time.After(jitter):
			}
		}
	}
	stats.TmdbCalls = budget.count
	visibleIDs := map[int64]bool{}
	all, err := r.store.VisibleSeries(ctx)
	if err != nil {
		return stats, err
	}
	for _, s := range all {
		if strings.TrimSpace(s.TmdbID) != "" {
			visibleIDs[s.ID] = true
		}
	}
	n, err := r.store.InvalidateGone(ctx, visibleIDs, now)
	if err != nil {
		r.log.Warn("missing episodes invalidate failed", "error", err)
	} else {
		stats.Invalidated = n
	}
	stats.Ran = true
	return stats, nil
}

// dueSeries 复刻 _due_series：到期待核算的剧（带 tmdb）＋无 tmdb 跳过数。
func (r *Runner) dueSeries(ctx context.Context, now time.Time) ([]Series, int, error) {
	all, err := r.store.VisibleSeries(ctx)
	if err != nil {
		return nil, 0, err
	}
	records, err := r.store.Records(ctx)
	if err != nil {
		return nil, 0, err
	}
	horizon := now.Add(-time.Duration(r.cfg.RefreshDays * 24 * float64(time.Hour)))
	type ranked struct {
		rank int
		ts   time.Time
		s    Series
	}
	var due []ranked
	skipped := 0
	for _, s := range all {
		if strings.TrimSpace(s.TmdbID) == "" {
			skipped++
			continue
		}
		rec := records[s.ID]
		if rec == nil {
			due = append(due, ranked{rank: 0, ts: time.Time{}, s: s})
		} else if rec.LastCheckedAt == nil || !rec.LastCheckedAt.After(horizon) {
			ts := time.Time{}
			if rec.LastCheckedAt != nil {
				ts = *rec.LastCheckedAt
			}
			due = append(due, ranked{rank: 1, ts: ts, s: s})
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if due[i].rank != due[j].rank {
			return due[i].rank < due[j].rank
		}
		if !due[i].ts.Equal(due[j].ts) {
			return due[i].ts.Before(due[j].ts)
		}
		return due[i].s.ID < due[j].s.ID
	})
	limit := r.cfg.MaxSeriesPerRound
	if len(due) > limit {
		due = due[:limit]
	}
	out := make([]Series, len(due))
	for i, d := range due {
		out[i] = d.s
	}
	return out, skipped, nil
}

// expectedEpisodes 复刻 _expected_episodes：TMDB 应有集；拿不全返回 nil。
func (r *Runner) expectedEpisodes(ctx context.Context, tmdbID string, budget *callBudget, today time.Time) (map[int]map[int]bool, error) {
	if err := budget.take(); err != nil {
		return nil, err
	}
	details, err := r.tmdb.Details(ctx, tmdbID, "series")
	if err != nil {
		if tmdb.IsTransient(err) {
			return nil, nil
		}
		return nil, err
	}
	if details == nil {
		return nil, nil
	}
	rawSeasons, ok := details["seasons"].([]any)
	if !ok {
		return nil, nil
	}
	expected := map[int]map[int]bool{}
	for _, entry := range rawSeasons {
		em, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		sn, ok := toInt(em["season_number"])
		if !ok {
			continue
		}
		if sn < 0 {
			continue
		}
		if sn == 0 && !r.cfg.IncludeSpecials {
			continue
		}
		if err := budget.take(); err != nil {
			return nil, err
		}
		eps, err := r.tmdb.SeasonEpisodes(ctx, tmdbID, sn)
		if err != nil {
			if tmdb.IsTransient(err) {
				return nil, nil
			}
			return nil, err
		}
		if eps == nil {
			return nil, nil
		}
		aired := map[int]bool{}
		for _, epRaw := range eps {
			ep, ok := epRaw.(map[string]any)
			if !ok {
				continue
			}
			en, ok := toInt(ep["episode_number"])
			if !ok {
				continue
			}
			air := ParseAirDate(ep["air_date"])
			if air.IsZero() || air.After(today) {
				continue
			}
			aired[en] = true
		}
		expected[sn] = aired
	}
	return expected, nil
}

// runtimeStatus 复刻 runtime_status。
func (r *Runner) runtimeStatus(stats Stats) map[string]any {
	return map[string]any{
		"running":     r.running.Load(),
		"enabled":     r.cfg.Enabled,
		"last_round":  stats,
		"reported_at": isoNow(),
	}
}

// publishStatus 复刻 _publish_status：状态发布失败不影响核算本体。
func (r *Runner) publishStatus(ctx context.Context, stats Stats) {
	if r.publisher == nil {
		return
	}
	raw, err := json.Marshal(r.runtimeStatus(stats))
	if err != nil {
		return
	}
	_ = r.publisher.SetEX(ctx, "rb:"+StatusCacheKey, string(raw), StatusTTLSeconds)
}

func round2(f float64) float64 {
	return float64(int(f*100+0.5)) / 100
}

// strVal 把 JSON 载荷里的标量转字符串（tmdb id 等）。
func strVal(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return fmt.Sprint(v)
	}
}
