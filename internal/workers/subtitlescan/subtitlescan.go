// Package subtitlescan 是第 3 步轻工人族第一个工人：外挂字幕扫描游标。
//
// 逐项对齐 Python backend/emby_server/subtitle_scan_worker.py 的
// _scan_once（规格 §13.1）：SystemConfig 游标 subtitle_scan_cursor、
// id>游标升序取 movie/episode 活条目（file_path 非空）、到尾绕回；
// 目录不可访问（mount:// 等）返回「未知」跳过、绝不按无字幕处理；
// DB 外挂字幕集合与探测集合不一致才更新（删旧建新、stream_index
// 从现存最大+1、第一条 is_default）；更新后同步 subtitle_languages
// （全部字幕轨语言去重排序逗号拼接，无则 NULL）。
//
// 与 Python 的明示差异（见规格 §13.4）：
//   - 事务粒度：Python 一会话攒 100 条一提交；Go 每条目一事务提交
//     （终态一致；单条目失败只回滚该条，不影响已提交的批次）；
//   - 探测可并行（FanOut 有界池），写回按 id 顺序串行。
package subtitlescan

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/tokenbucket"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// CursorKey 是游标在 system_configs 里的键（与 Python 逐字一致）。
const CursorKey = "subtitle_scan_cursor"

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	Enabled     bool    // SUBTITLE_SCAN_ENABLED，默认开
	IntervalSec float64 // SUBTITLE_SCAN_INTERVAL_SEC，默认 43200，钳 >=3600
	BatchLimit  int     // SUBTITLE_SCAN_BATCH_LIMIT，默认 10000，钳 100-100000
	Concurrency int     // GO_WORKER_SUBTITLE_SCAN_CONCURRENCY，默认 4（探测池大小）
	PollSeconds int     // GO_WORKER_SUBTITLE_SCAN_POLL_SEC，默认 43200（守护循环间隔）
	RatePerSec  float64 // GO_WORKER_SUBTITLE_SCAN_RATE，默认 0=不限速
}

func envFlag(cfg *config.Config, key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg.Get(key, "")))
	if raw == "" {
		return def
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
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

func envFloat(cfg *config.Config, key string, def, min float64) float64 {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			v = f
		}
	}
	if v < min {
		v = min
	}
	return v
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	return Config{
		Enabled:     envFlag(cfg, "SUBTITLE_SCAN_ENABLED", true),
		IntervalSec: envFloat(cfg, "SUBTITLE_SCAN_INTERVAL_SEC", 43200, 3600),
		BatchLimit:  envInt(cfg, "SUBTITLE_SCAN_BATCH_LIMIT", 10000, 100, 100000),
		Concurrency: envInt(cfg, "GO_WORKER_SUBTITLE_SCAN_CONCURRENCY", 4, 1, 0),
		PollSeconds: envInt(cfg, "GO_WORKER_SUBTITLE_SCAN_POLL_SEC", 43200, 1, 0),
		RatePerSec:  envFloat(cfg, "GO_WORKER_SUBTITLE_SCAN_RATE", 0, 0),
	}
}

// ItemRow 是一条待扫条目。
type ItemRow struct {
	ID       int64
	Name     string
	FilePath string
}

// MatchedSubtitle 是一条探测到的外挂字幕（语言，路径），
// 顺序即目录序（与 Python os.listdir → match_subtitle_names 同源）。
type MatchedSubtitle struct {
	Language string
	Path     string
}

// Store 是本工人对 PG 的全部需求（接口隔离便于单测用假实现）。
type Store interface {
	// Cursor 读游标（缺失/非法按 0，与 Python 一致）。
	Cursor(ctx context.Context) (int64, error)
	// FetchBatch 取 id>after 的一批条目（id 升序）。
	FetchBatch(ctx context.Context, after int64, limit int) ([]ItemRow, error)
	// DBExternalSubtitles 读某条目 DB 里已记录的外挂字幕路径集合。
	DBExternalSubtitles(ctx context.Context, itemID int64) (map[string]bool, error)
	// UpdateExternalSubtitles 删旧建新外挂字幕轨并同步 subtitle_languages
	// （单条目一事务；streams 为空时只删不建）。返回写入后的字幕轨数。
	UpdateExternalSubtitles(ctx context.Context, item ItemRow, streams []MatchedSubtitle) (int, error)
	// SaveCursor 提交游标（单键自带事务）。
	SaveCursor(ctx context.Context, cursor int64) error
}

// DetectFunc 探测视频同目录下的外挂字幕（目录序）：
// 返回 (nil, true) 表示「未知」（目录不可访问），调用方跳过。
type DetectFunc func(filePath string) ([]MatchedSubtitle, bool)

// Result 是一轮的计数（口径与 Python _scan_once 的 (checked, updated) 一致）。
type Result struct {
	Checked int
	Updated int
	LastID  int64
}

// Runner 是 subtitle_scan 工人。
type Runner struct {
	cfg      Config
	store    Store
	detect   DetectFunc
	log      *slog.Logger
	counters *workers.Counters
	limiter  *tokenbucket.Limiter
}

// New 建工人。detect 为 nil 时用默认本机目录探测。
func New(cfg Config, store Store, detect DetectFunc, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	if detect == nil {
		detect = DetectExternalSubtitles
	}
	r := &Runner{
		cfg:      cfg,
		store:    store,
		detect:   detect,
		log:      log.With("runner", "subtitle_scan"),
		counters: workers.NewCounters(),
	}
	if cfg.RatePerSec > 0 {
		r.limiter = tokenbucket.New(cfg.RatePerSec, 1)
	}
	return r
}

func (r *Runner) Name() string                { return "subtitle_scan" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx)
	return err
}

// Run 是守护循环：先跑一轮，之后每 PollSeconds 一轮。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("subtitle scan round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.PollSeconds) * time.Second):
		}
	}
}

// RunBatch 跑一轮游标扫描。
func (r *Runner) RunBatch(ctx context.Context) (Result, error) {
	var res Result
	r.counters.Inc("rounds")
	if !r.cfg.Enabled {
		return res, nil
	}
	lastID, err := r.store.Cursor(ctx)
	if err != nil {
		return res, err
	}
	items, err := r.store.FetchBatch(ctx, lastID, r.cfg.BatchLimit)
	if err != nil {
		return res, err
	}
	if len(items) == 0 && lastID > 0 {
		// 到尾了：绕回从头扫。
		lastID = 0
		items, err = r.store.FetchBatch(ctx, 0, r.cfg.BatchLimit)
		if err != nil {
			return res, err
		}
	}
	maxID := lastID
	// 探测可并行（纯本机 listdir），写回按 id 顺序串行。
	type outcome struct {
		item    ItemRow
		matched []MatchedSubtitle
		unknown bool
	}
	outcomes := make([]outcome, len(items))
	for i, item := range items {
		// 预填未知：任务因取消未跑时保持未知，绝不被误判为「无字幕」删轨。
		outcomes[i] = outcome{item: item, unknown: true}
	}
	tasks := make([]func(ctx context.Context) error, len(items))
	for i, item := range items {
		i, item := i, item
		tasks[i] = func(ctx context.Context) error {
			if r.limiter != nil {
				if err := r.limiter.Wait(ctx); err != nil {
					return err
				}
			}
			matched, unknown := r.detect(item.FilePath)
			outcomes[i] = outcome{item: item, matched: matched, unknown: unknown}
			return nil
		}
	}
	workers.FanOut(ctx, r.cfg.Concurrency, tasks)

	for _, oc := range outcomes {
		if err := ctx.Err(); err != nil {
			// 停机：像 Python 的 _stop_event break 一样停下，
			// 游标仍按已扫到的 maxID 持久化，不当错误。
			break
		}
		if oc.unknown {
			// 未知（目录不可访问）不推进游标：与 Python 的
			// continue 在 finally 之前同口径。
			continue
		}
		if oc.item.ID > maxID {
			maxID = oc.item.ID
		}
		res.Checked++
		current, err := r.store.DBExternalSubtitles(ctx, oc.item.ID)
		if err != nil {
			r.log.Warn("subtitle scan read failed", "item_id", oc.item.ID, "error", err)
			continue
		}
		detected := make(map[string]bool, len(oc.matched))
		for _, m := range oc.matched {
			detected[m.Path] = true
		}
		if setsEqual(current, detected) {
			continue
		}
		if _, err := r.store.UpdateExternalSubtitles(ctx, oc.item, oc.matched); err != nil {
			r.log.Warn("subtitle scan update failed", "item_id", oc.item.ID, "error", err)
			continue
		}
		res.Updated++
	}
	res.LastID = maxID
	r.counters.Add("checked", int64(res.Checked))
	r.counters.Add("updated", int64(res.Updated))
	if maxID > lastID {
		if err := r.store.SaveCursor(ctx, maxID); err != nil {
			return res, err
		}
	}
	if res.Checked > 0 || res.Updated > 0 {
		r.log.Info("subtitle scan round",
			"checked", res.Checked, "updated", res.Updated, "last_id", res.LastID)
	}
	return res, nil
}

func setsEqual(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}
