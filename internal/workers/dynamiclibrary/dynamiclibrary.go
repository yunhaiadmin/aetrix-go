// Package dynamiclibrary 是 cedar-stack backend/emby_server
// /dynamic_library.py 的刷新引擎 Go 移植（第 4 步 S3-D1）：每 60
// 秒 tick，把到期的动态库按规则（TMDB 榜单 + 本地条件）重算成员
// 并以 generation 原子换代；失败保留旧成员只记状态。
//
// 与 Python 的形态差异（跨进程等价）：
//   - 总开关 ENABLE_DYNAMIC_LIBRARIES 在 Python 里同时管读面
//     （Views/Items）与调度；Go 侧只承接调度，读面仍在 Python，
//     故本工人的启停不走该 env，而走框架开关
//     GO_WORKER_DYNAMIC_LIBRARY_ENABLED（规格 §7 的
//     DYNAMIC_LIBRARY_IN_SCHEDULER 新闸登记项）；env 本身只作
//     refresh 内的跳过判定，与 Python refresh_library 同口径。
//   - facets.ensure_ready 的顺手回填（写侧维护）不移植：分支
//     判定（ready 与否）与结果口径不变，回填由扫描/刮削写路径
//     维护的水位推进。
package dynamiclibrary

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dedupcache"
)

const (
	claimLeaseMinutes = 30
	checkInterval     = 60 * time.Second
	maxLibsPerTick    = 20
)

// Config 是工人配置。Getenv 读进程环境（ENABLE_DYNAMIC_LIBRARIES /
// IDENTITY_SHELF_GATE），缺省由 ConfigFromEnv 注入 os.Getenv。
type Config struct {
	Getenv        func(string) string
	CheckInterval time.Duration
}

// Runner 是动态库刷新工人。
type Runner struct {
	pool         *pgxpool.Pool
	tmdb         chartFetcher
	cfg          Config
	log          *slog.Logger
	counters     *workers.Counters
	identityGate bool
	now          func() time.Time
}

// New 建工人。identityGate 对应 identity_gate.gate_enabled()
// （env IDENTITY_SHELF_GATE 缺省开，Python 在模块加载时读一次）。
func New(pool *pgxpool.Pool, tmdb chartFetcher, cfg Config, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = checkInterval
	}
	r := &Runner{
		pool: pool, tmdb: tmdb, cfg: cfg,
		log: log.With("runner", "dynamic_library"), counters: workers.NewCounters(),
		now: time.Now,
	}
	r.identityGate = envIntDefault(cfg.Getenv, "IDENTITY_SHELF_GATE", 1) > 0
	return r
}

func (r *Runner) Name() string                { return "dynamic_library" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// ConfigFromEnv 组装工人配置。
func ConfigFromEnv(getenv func(string) string) Config {
	return Config{Getenv: getenv, CheckInterval: checkInterval}
}

func envIntDefault(getenv func(string) string, key string, def int) int {
	if getenv == nil {
		return def
	}
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	n, err := parseIntStrict(v)
	if err != nil {
		return def
	}
	return n
}

func parseIntStrict(s string) (int, error) {
	var n int
	var neg bool
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	if i >= len(s) {
		return 0, errParse
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errParse
		}
		n = n*10 + int(s[i]-'0')
	}
	if neg {
		n = -n
	}
	return n, nil
}

var errParse = errors.New("parse int")

// Enabled 对应 dynamic_libraries_enabled()：env
// ENABLE_DYNAMIC_LIBRARIES（默认开），不在 ("0","false","no") 内。
func (r *Runner) Enabled() bool {
	v := "true"
	if r.cfg.Getenv != nil {
		if got := r.cfg.Getenv("ENABLE_DYNAMIC_LIBRARIES"); got != "" {
			v = got
		}
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no":
		return false
	}
	return true
}

// nowWall 是本包的时间口径：emby_libraries 的时间列是 naive
// timestamp（服务器本地墙钟）。以本地墙钟分量构造 UTC 定位的
// time.Time 读写，保证与 Python naive datetime 的比较逐字一致。
func (r *Runner) nowWall() time.Time {
	n := r.now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// Run 守护循环：先等一个检查间隔再 tick（Python _loop 同口径）。
func (r *Runner) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(r.cfg.CheckInterval):
		}
		r.Tick(ctx)
	}
}

// RunOnce 跑一轮 tick（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	r.Tick(ctx)
	return nil
}

// Tick 对应 _tick：刷到期动态库（next_refresh_at 升序，单轮 ≤20）。
func (r *Runner) Tick(ctx context.Context) {
	r.counters.Inc("ticks")
	if !r.Enabled() {
		return
	}
	now := r.nowWall()
	rows, err := r.pool.Query(ctx, `
		SELECT id FROM emby_libraries
		 WHERE kind = 'dynamic' AND is_enabled
		   AND next_refresh_at IS NOT NULL AND next_refresh_at <= $1
		 ORDER BY next_refresh_at
		 LIMIT $2`, now, maxLibsPerTick)
	if err != nil {
		r.log.Warn("动态库调度查询失败", "error", err)
		return
	}
	var dueIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			dueIDs = append(dueIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		r.log.Warn("动态库调度查询失败", "error", err)
		return
	}
	for _, libID := range dueIDs {
		lib, err := r.loadLibrary(ctx, libID)
		if err != nil {
			r.log.Warn("动态库加载失败", "library_id", libID, "error", err)
			continue
		}
		if lib == nil {
			continue
		}
		res, err := r.RefreshLibrary(ctx, lib, true)
		if err != nil {
			r.log.Warn("动态库定时刷新异常", "library_id", libID, "error", err)
			r.counters.Inc("refresh_errors")
			continue
		}
		switch res.Status {
		case "failed":
			r.log.Warn("动态库定时刷新失败", "library_id", libID, "error", res.Error)
			r.counters.Inc("refresh_failed")
		case "ok":
			r.log.Info("动态库定时刷新完成", "library_id", libID, "stats", res.Stats)
			r.counters.Inc("refresh_ok")
		}
	}
}

type libraryRow struct {
	ID       int64
	Kind     string
	Rule     *string
	ItemCount int
}

func (r *Runner) loadLibrary(ctx context.Context, id int64) (*libraryRow, error) {
	var lib libraryRow
	var itemCount *int
	err := r.pool.QueryRow(ctx,
		`SELECT id, COALESCE(kind,''), dynamic_rule, item_count
		   FROM emby_libraries WHERE id = $1`, id).
		Scan(&lib.ID, &lib.Kind, &lib.Rule, &itemCount)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if itemCount != nil {
		lib.ItemCount = *itemCount
	}
	return &lib, nil
}

// RefreshResult 对应 refresh_library 的返回摘要。
type RefreshResult struct {
	Status string // ok / failed / skipped
	Reason string
	Error  string
	Stats  *refreshStats
	Gen    int
}

// RefreshLibrary 对应 refresh_library：claim 抢占用 → 算成员 →
// 原子换代；失败保留旧成员。
func (r *Runner) RefreshLibrary(ctx context.Context, lib *libraryRow, claim bool) (*RefreshResult, error) {
	if !r.Enabled() {
		return &RefreshResult{Status: "skipped", Reason: "disabled"}, nil
	}
	if lib.Kind != KindDynamic {
		return &RefreshResult{Status: "skipped", Reason: "not_dynamic"}, nil
	}
	now := r.nowWall()
	if claim {
		lease := now.Add(claimLeaseMinutes * time.Minute)
		tag, err := r.pool.Exec(ctx, `
			UPDATE emby_libraries
			   SET last_refresh_status = 'running', next_refresh_at = $1
			 WHERE id = $2
			   AND (last_refresh_status IS NULL
			        OR last_refresh_status <> 'running'
			        OR next_refresh_at IS NULL
			        OR next_refresh_at <= $3)`, lease, lib.ID, now)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return &RefreshResult{Status: "skipped", Reason: "already_running"}, nil
		}
	}

	fail := func(message string, rule *Rule) (*RefreshResult, error) {
		errText := truncateRunes(message, 500)
		var next *time.Time
		if rule != nil {
			next = ComputeNextRefresh(rule, r.nowWall())
		}
		var err error
		if next != nil {
			_, err = r.pool.Exec(ctx, `
				UPDATE emby_libraries
				   SET last_refresh_status = 'failed', last_refresh_error = $1,
				       next_refresh_at = $2
				 WHERE id = $3`, errText, *next, lib.ID)
		} else {
			_, err = r.pool.Exec(ctx, `
				UPDATE emby_libraries
				   SET last_refresh_status = 'failed', last_refresh_error = $1
				 WHERE id = $2`, errText, lib.ID)
		}
		if err != nil {
			return nil, err
		}
		return &RefreshResult{Status: "failed", Error: message}, nil
	}

	rule, err := ParseRule(lib.Rule, r.tmdb != nil && r.tmdb.Configured(ctx))
	if err != nil {
		var re *ruleError
		if errors.As(err, &re) {
			return fail(re.Msg, nil)
		}
		return nil, err
	}

	result, err := r.ComputeMembers(ctx, rule)
	if err != nil {
		var ce *ChartError
		if errors.As(err, &ce) {
			return fail(ce.Msg, rule)
		}
		r.log.Warn("动态库计算异常", "library_id", lib.ID, "error", err)
		return fail("计算异常："+err.Error(), rule)
	}
	if len(result.Members) == 0 {
		return fail("本次计算成员为空，已保留上次成员", rule)
	}

	statsJSON, err := json.Marshal(result.Stats)
	if err != nil {
		return nil, err
	}
	gen, err := r.swapGeneration(ctx, lib, rule, result, string(statsJSON), now)
	if err != nil {
		r.log.Warn("动态库换代失败", "library_id", lib.ID, "error", err)
		return fail("换代失败："+err.Error(), rule)
	}
	return &RefreshResult{Status: "ok", Stats: &result.Stats, Gen: gen}, nil
}

// swapGeneration 原子换代：新一代整批插入 → 删旧代 → 更新库行
// 状态 → bump 去重缓存版本，单事务提交。
func (r *Runner) swapGeneration(ctx context.Context, lib *libraryRow,
	rule *Rule, result *computeResult, statsJSON string, now time.Time) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var curGen *int
	if err := tx.QueryRow(ctx, `
		SELECT MAX(generation) FROM emby_dynamic_library_items
		 WHERE library_id = $1`, lib.ID).Scan(&curGen); err != nil {
		return 0, err
	}
	gen := 1
	if curGen != nil {
		gen = *curGen + 1
	}
	for _, m := range result.Members {
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_dynamic_library_items
				(library_id, item_id, rank, source, generation, created_at)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			lib.ID, m.ItemID, m.Rank, m.Source, gen, now); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM emby_dynamic_library_items
		 WHERE library_id = $1 AND generation < $2`, lib.ID, gen); err != nil {
		return 0, err
	}
	next := ComputeNextRefresh(rule, now)
	if _, err := tx.Exec(ctx, `
		UPDATE emby_libraries
		   SET item_count = $1, last_refresh_at = $2,
		       last_refresh_status = 'ok', last_refresh_error = NULL,
		       refresh_stats = $3, next_refresh_at = $4
		 WHERE id = $5`,
		len(result.Members), now, statsJSON, next, lib.ID); err != nil {
		return 0, err
	}
	if _, err := dedupcache.BumpTx(ctx, tx, []int64{lib.ID}, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return gen, nil
}

// ComputeNextRefresh 对应 compute_next_refresh（本地 naive 时间）。
func ComputeNextRefresh(rule *Rule, base time.Time) *time.Time {
	refresh := rule.Refresh
	mode := refresh.Mode
	if mode == "" {
		mode = "daily"
	}
	if mode == "manual" {
		return nil
	}
	if mode == "hourly" {
		next := base.Add(time.Hour)
		return &next
	}
	timeStr := refresh.Time
	if timeStr == "" {
		timeStr = DefaultRefreshTime
	}
	hour := int(timeStr[0]-'0')*10 + int(timeStr[1]-'0')
	minute := int(timeStr[3]-'0')*10 + int(timeStr[4]-'0')
	at := time.Date(base.Year(), base.Month(), base.Day(), hour, minute, 0, 0, base.Location())
	if mode == "daily" {
		if at.After(base) {
			return &at
		}
		next := at.AddDate(0, 0, 1)
		return &next
	}
	// weekly：Python weekday() 周一=0；Go Weekday() 周日=0。
	weekday := refresh.Weekday
	pyWeekday := (int(base.Weekday()) + 6) % 7
	delta := pyMod(weekday-pyWeekday, 7)
	candidate := at.AddDate(0, 0, delta)
	if !candidate.After(base) {
		candidate = candidate.AddDate(0, 0, 7)
	}
	return &candidate
}

func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}
