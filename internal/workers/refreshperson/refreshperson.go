// Package refreshperson 是第 3 步轻工人族的人物刷新工人。
//
// 逐项对齐 Python backend/emby_server/refresh_person_worker.py
// （run_once / refresh_person_images / fill_from_douban / start，
// 规格 §13.3）：去重每 24h（单条窗口函数 DELETE，按 item_id,
// person_tmdb_id 分组，优先保留有头像、其次 id 最小）；补头像每
// 30m 或 kick 唤醒；同行/同条目补失败后 24h 内不再试（进程内记忆，
// 上限 20 万条、满了清空）；有 tmdb id 的按 id 降序取 50（先取
// 200 再滤试过的）→ TMDB /person/{id}（language en-US）→
// image={image_base}/w185{profile_path}；无 tmdb id 的按名字 →
// TMDB /search/person 只接受名字完全一致（多同名优先有头像、再按
// 热度第一）→ 补 person_tmdb_id（[:32]）或记 "none"；搜不到不记
// 头像；仍缺的按条目走豆瓣演职员页兜底（头像为空才写 [:1024]、
// 角色为空或是汉字演员配拼音角色才写 [:200]）；豆瓣被封时本条不算
// 试过、本轮停止。
//
// 与 Python 的明示差异（见规格 §13.8）：Go 用显式 UPDATE 逐行写回
// （Python 靠 ORM 脏检查 + 段末 commit；终态一致）；豆瓣兜底的
// 条目取数顺序按「缺头像演员最大 id 倒序」显式排序（Python 侧
// MediaItem 查询不带 ORDER BY，顺序由 PG 扫描决定）；
// kick 由 channel 实现（Python 用 threading.Event）。
package refreshperson

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/douban"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// NoTmdbMark 是名字搜不到 TMDB 人物时写的标记，之后不再按名字搜。
const NoTmdbMark = "none"

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	RefreshIntervalSec int // PERSON_REFRESH_INTERVAL_SEC，默认 86400
	FillIntervalSec    int // PERSON_FILL_INTERVAL_SEC，默认 1800
	RetryAfterSec      int // PERSON_FILL_RETRY_SEC，默认 86400
	FillBatch          int // PERSON_FILL_BATCH，默认 50
	DoubanItemsPerRun  int // PERSON_DOUBAN_ITEMS_PER_RUN，默认 10
}

func envInt(cfg *config.Config, key string, def, min int) int {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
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
		RefreshIntervalSec: envInt(cfg, "PERSON_REFRESH_INTERVAL_SEC", 86400, 1),
		FillIntervalSec:    envInt(cfg, "PERSON_FILL_INTERVAL_SEC", 1800, 1),
		RetryAfterSec:      envInt(cfg, "PERSON_FILL_RETRY_SEC", 86400, 1),
		FillBatch:          envInt(cfg, "PERSON_FILL_BATCH", 50, 1),
		DoubanItemsPerRun:  envInt(cfg, "PERSON_DOUBAN_ITEMS_PER_RUN", 10, 0),
	}
}

// Person 是一行演员。
type Person struct {
	ID           int64
	ItemID       int64
	Name         string
	Role         *string
	Image        *string
	PersonTmdbID *string
}

// PersonUpdate 是写回字段（nil = 不动）。
type PersonUpdate struct {
	Image        *string
	PersonTmdbID *string
	Role         *string
}

// DoubanItem 是豆瓣兜底的候选条目。
type DoubanItem struct {
	ID             int64
	Name           string
	ProductionYear *int
	ItemType       string
}

// Stats 是一轮统计（与 Python run_once 的返回同键）。
type Stats struct {
	Deduplicated int
	ImagesFixed  int
	ElapsedSec   float64
}

// TMDBClient 是本工人对 tmdb 包的需求。
type TMDBClient interface {
	Configured(ctx context.Context) bool
	ImageBase(ctx context.Context) string
	Person(ctx context.Context, personID string) (map[string]any, error)
	SearchPerson(ctx context.Context, name string) (map[string]any, error)
}

// DoubanClient 是本工人对 douban 包的需求。
type DoubanClient interface {
	Enabled(ctx context.Context) bool
	MinInterval(ctx context.Context) time.Duration
	SetInterval(d time.Duration)
	Search(ctx context.Context, title string, year *int, kind string) (*douban.SearchResult, error)
	GetCelebrities(ctx context.Context, doubanID string) ([]douban.Celebrity, error)
}

// Store 是本工人对 PG 的全部需求。
type Store interface {
	// Deduplicate 单条窗口函数 DELETE，返回删除数。
	Deduplicate(ctx context.Context) (int, error)
	// PersonsMissingImage 有 tmdb id、头像为空的演员（id 降序，limit*4
	// 条；调用方再滤试过、取前 limit 条）。
	PersonsMissingImage(ctx context.Context, limit int) ([]Person, error)
	// PersonsWithoutTmdbID 无 tmdb id、头像为空的演员（同上）。
	PersonsWithoutTmdbID(ctx context.Context, limit int) ([]Person, error)
	// UpdatePerson 写回指定字段。
	UpdatePerson(ctx context.Context, id int64, upd PersonUpdate) error
	// ItemsNeedingDouban 豆瓣兜底候选条目（有演员缺头像、或有汉字演员
	// 却无角色名；按缺头像演员最大 id 倒序，limit*10 条）。
	ItemsNeedingDouban(ctx context.Context, limit int) ([]DoubanItem, error)
	// PersonsForItem 取某条目的全部演员行。
	PersonsForItem(ctx context.Context, itemID int64) ([]Person, error)
}

// triedMemo 是进程内「试过」记忆（monotonic 计时，上限 20 万条、满了清空）。
type triedMemo struct {
	mu         sync.Mutex
	rows       map[int64]time.Time
	items      map[int64]time.Time
	retryAfter time.Duration
}

func newTriedMemo(retryAfter time.Duration) *triedMemo {
	return &triedMemo{
		rows:       map[int64]time.Time{},
		items:      map[int64]time.Time{},
		retryAfter: retryAfter,
	}
}

func (m *triedMemo) recentlyTried(memo map[int64]time.Time, key int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := memo[key]; ok {
		return time.Since(t) < m.retryAfter
	}
	return false
}

func (m *triedMemo) markTried(memo map[int64]time.Time, key int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	memo[key] = time.Now()
	if len(memo) > 200000 {
		clear(memo)
	}
}

func (m *triedMemo) unmarkTried(memo map[int64]time.Time, key int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(memo, key)
}

// Runner 是 refresh_person 工人。
type Runner struct {
	cfg      Config
	store    Store
	tmdb     TMDBClient
	douban   DoubanClient
	memo     *triedMemo
	kickCh   chan struct{}
	log      *slog.Logger
	counters *workers.Counters
}

// New 建工人。
func New(cfg Config, store Store, tmdbClient TMDBClient, doubanClient DoubanClient, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:      cfg,
		store:    store,
		tmdb:     tmdbClient,
		douban:   doubanClient,
		memo:     newTriedMemo(time.Duration(cfg.RetryAfterSec) * time.Second),
		kickCh:   make(chan struct{}, 1),
		log:      log.With("runner", "refresh_person"),
		counters: workers.NewCounters(),
	}
}

func (r *Runner) Name() string                { return "refresh_person" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// Kick 唤醒一轮补头像（enrich 写入缺头像演员后调用；不阻塞）。
func (r *Runner) Kick() {
	select {
	case r.kickCh <- struct{}{}:
	default:
	}
}

// RunOnce 跑一轮完整轮次：去重 + 补头像（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunFull(ctx)
	return err
}

// RunFull 跑一轮完整轮次。
func (r *Runner) RunFull(ctx context.Context) (Stats, error) {
	t0 := time.Now()
	var st Stats
	deduped, err := r.store.Deduplicate(ctx)
	if err != nil {
		return st, err
	}
	st.Deduplicated = deduped
	fixed, err := r.refreshImages(ctx)
	if err != nil {
		return st, err
	}
	st.ImagesFixed = fixed
	st.ElapsedSec = time.Since(t0).Seconds()
	r.counters.Inc("rounds")
	r.counters.Add("deduplicated", int64(deduped))
	r.counters.Add("images_fixed", int64(fixed))
	r.log.Info("refresh person round",
		"deduplicated", deduped, "images_fixed", fixed,
		"elapsed_sec", st.ElapsedSec)
	return st, nil
}

// RunFillOnly 只跑补头像（短间隔轮次）。
func (r *Runner) RunFillOnly(ctx context.Context) (int, error) {
	fixed, err := r.refreshImages(ctx)
	if err != nil {
		return 0, err
	}
	r.counters.Inc("fill_rounds")
	r.counters.Add("images_fixed", int64(fixed))
	if fixed > 0 {
		r.log.Info("refresh person fill", "images_fixed", fixed)
	}
	return fixed, nil
}

// Run 是守护循环：启动即跑一轮完整轮次，之后补头像走短间隔（或被
// kick 唤醒），去重仍按全量间隔。
func (r *Runner) Run(ctx context.Context) error {
	if _, err := r.RunFull(ctx); err != nil && ctx.Err() == nil {
		r.log.Warn("refresh person round failed", "error", err)
		r.counters.Inc("round_errors")
	}
	lastFull := time.Now()
	waitSec := r.cfg.FillIntervalSec
	if r.cfg.RefreshIntervalSec < waitSec {
		waitSec = r.cfg.RefreshIntervalSec
	}
	if waitSec < 1 {
		waitSec = 1
	}
	for {
		timer := time.NewTimer(time.Duration(waitSec) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-r.kickCh:
			timer.Stop()
		case <-timer.C:
		}
		if time.Since(lastFull) >= time.Duration(r.cfg.RefreshIntervalSec)*time.Second {
			lastFull = time.Now()
			if _, err := r.RunFull(ctx); err != nil && ctx.Err() == nil {
				r.log.Warn("refresh person round failed", "error", err)
				r.counters.Inc("round_errors")
			}
		} else {
			if _, err := r.RunFillOnly(ctx); err != nil && ctx.Err() == nil {
				r.log.Warn("refresh person fill failed", "error", err)
				r.counters.Inc("round_errors")
			}
		}
	}
}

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

// searchPersonByName 复刻 _search_person_by_name：只接受名字完全一致的
// 结果；多同名优先有头像、再按热度第一。
func (r *Runner) searchPersonByName(ctx context.Context, name string) (map[string]any, error) {
	data, err := r.tmdb.SearchPerson(ctx, name)
	if err != nil {
		return nil, err
	}
	raw, _ := data["results"].([]any)
	var exact []map[string]any
	for _, h := range raw {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(strVal(hm["name"])) == strings.TrimSpace(name) {
			exact = append(exact, hm)
		}
	}
	if len(exact) == 0 {
		return nil, nil
	}
	for _, h := range exact {
		if strVal(h["profile_path"]) != "" {
			return h, nil
		}
	}
	return exact[0], nil
}

func truncRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// refreshImages 补全缺失的演员头像（TMDB + 豆瓣兜底）。
func (r *Runner) refreshImages(ctx context.Context) (int, error) {
	fixed := 0
	if r.tmdb != nil && r.tmdb.Configured(ctx) {
		base := r.tmdb.ImageBase(ctx)
		withID, err := r.store.PersonsMissingImage(ctx, r.cfg.FillBatch)
		if err != nil {
			return fixed, err
		}
		processed := 0
		for _, p := range withID {
			if r.memo.recentlyTried(r.memo.rows, p.ID) {
				continue
			}
			if processed >= r.cfg.FillBatch {
				break
			}
			processed++
			r.memo.markTried(r.memo.rows, p.ID)
			tmdbID := ""
			if p.PersonTmdbID != nil {
				tmdbID = *p.PersonTmdbID
			}
			data, err := r.tmdb.Person(ctx, tmdbID)
			if err != nil {
				r.log.Debug("refresh person image failed", "name", p.Name, "error", err)
				continue
			}
			profile := strVal(data["profile_path"])
			if profile != "" {
				img := base + "/w185" + profile
				if err := r.store.UpdatePerson(ctx, p.ID, PersonUpdate{Image: &img}); err != nil {
					return fixed, err
				}
				fixed++
			}
		}
		withoutID, err := r.store.PersonsWithoutTmdbID(ctx, r.cfg.FillBatch)
		if err != nil {
			return fixed, err
		}
		processed = 0
		for _, p := range withoutID {
			if r.memo.recentlyTried(r.memo.rows, p.ID) {
				continue
			}
			if processed >= r.cfg.FillBatch {
				break
			}
			processed++
			r.memo.markTried(r.memo.rows, p.ID)
			hit, err := r.searchPersonByName(ctx, p.Name)
			if err != nil {
				r.log.Debug("search person by name failed", "name", p.Name, "error", err)
				continue
			}
			if hit == nil {
				mark := NoTmdbMark
				if err := r.store.UpdatePerson(ctx, p.ID, PersonUpdate{PersonTmdbID: &mark}); err != nil {
					return fixed, err
				}
				continue
			}
			id := truncRunes(strVal(hit["id"]), 32)
			if id == "" {
				id = NoTmdbMark
			}
			upd := PersonUpdate{PersonTmdbID: &id}
			if profile := strVal(hit["profile_path"]); profile != "" {
				img := base + "/w185" + profile
				upd.Image = &img
				fixed++
			}
			if err := r.store.UpdatePerson(ctx, p.ID, upd); err != nil {
				return fixed, err
			}
		}
	}
	doubanFixed, err := r.fillFromDouban(ctx)
	if err != nil {
		r.log.Debug("fill from douban failed", "error", err)
	}
	fixed += doubanFixed
	return fixed, nil
}

// fillFromDouban 豆瓣兜底：按条目取演职员页，按名字补头像与中文角色名。
func (r *Runner) fillFromDouban(ctx context.Context) (int, error) {
	if r.douban == nil {
		return 0, nil
	}
	limit := r.cfg.DoubanItemsPerRun
	if limit <= 0 {
		return 0, nil
	}
	if !r.douban.Enabled(ctx) {
		return 0, nil
	}
	r.douban.SetInterval(r.douban.MinInterval(ctx))
	fixed := 0
	candidates, err := r.store.ItemsNeedingDouban(ctx, limit)
	if err != nil {
		return fixed, err
	}
	var items []DoubanItem
	for _, it := range candidates {
		if r.memo.recentlyTried(r.memo.items, it.ID) {
			continue
		}
		items = append(items, it)
		if len(items) >= limit {
			break
		}
	}
	for _, item := range items {
		r.memo.markTried(r.memo.items, item.ID)
		if !douban.HasCJK(item.Name) {
			continue
		}
		hit, err := r.douban.Search(ctx, item.Name, item.ProductionYear, item.ItemType)
		if err != nil {
			if douban.IsBanned(err) {
				// 被封禁：本条不算试过，本轮停止。
				r.memo.unmarkTried(r.memo.items, item.ID)
				break
			}
			return fixed, err
		}
		if hit == nil || hit.ID == "" {
			continue
		}
		celebs, err := r.douban.GetCelebrities(ctx, hit.ID)
		if err != nil {
			if douban.IsBanned(err) {
				r.memo.unmarkTried(r.memo.items, item.ID)
				break
			}
			return fixed, err
		}
		if len(celebs) == 0 {
			continue
		}
		rows, err := r.store.PersonsForItem(ctx, item.ID)
		if err != nil {
			return fixed, err
		}
		for _, p := range rows {
			var c *douban.Celebrity
			for i := range celebs {
				if douban.NameMatches(p.Name, celebs[i].Name) {
					c = &celebs[i]
					break
				}
			}
			if c == nil {
				continue
			}
			upd := PersonUpdate{}
			changed := false
			if c.Image != "" && (p.Image == nil || *p.Image == "") {
				img := truncRunes(c.Image, 1024)
				upd.Image = &img
				fixed++
				changed = true
			}
			role := ""
			if p.Role != nil {
				role = *p.Role
			}
			if c.Role != "" && (role == "" || tmdb.IsRomanizedRole(p.Name, role)) {
				rl := truncRunes(c.Role, 200)
				upd.Role = &rl
				changed = true
			}
			if changed {
				if err := r.store.UpdatePerson(ctx, p.ID, upd); err != nil {
					return fixed, err
				}
			}
		}
	}
	return fixed, nil
}
