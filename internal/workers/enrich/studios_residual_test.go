package enrich

// 4,428 条残留空 studios 机理修复（2026-12-09）回归：
// 12-07 治本（#152）把 FillStudios 写进详情落库门 + 水位回填通道，
// 但回填翻出来的行仍有 4,428 条 done 且 studios 为空。
// 生产实查定因（三条机理，各有证据）：
//   B1 SuppressFlood 吃翻回的行：回填把行翻成 pending/-10，
//     工人重启时 startup 的 SuppressFlood 按
//     「无 file_fingerprint、有 last_scraped_at、已绑定」
//     把 pending 行直翻 done（不碰 enrich_priority），
//     行未被真刮过就又成 done、-10 纹丝不动。
//     实据：1,254 条残留是 series/-10/无指纹（其余 3,171 条
//     是 0，属工人处理过）；锚行 172318（黑袍纠察队）
//     正是 -10、done、last_scraped_at 停在 11-21。
//   B2 取数决策不认 studios 缺失（NFO 分支）：有 NFO tmdb_id
//     的行，wantDetails 只看修复请求/海报/premiere_date，
//     海报与播出日期齐全时 Op=none、详情永不取，
//     ApplyFill/FillStudios 无米下锅（与 #187 修的
//     premiere_date 断腿同款，studios 项漏了）。
//   B3 落库门 NFO-imdb 闸：TMDBID 分支里
//     (nfo == nil || nfo.ImdbID == "") 才跑
//     ApplyTmdbDetails；带 imdb 的 NFO 行即使详情取回，
//     studios/premiere 一律写不进（其余两分支本就无此闸，
//     不一致）。NFO 的 imdb 由其后 ApplyNFO 重新断言，
//     撤闸不丢 NFO 权威。
//   B4 水位一次性：已翻过、水位已过（419303/419405）的行
//     永不再翻；B1 的受害者须有自愈通道，否则只修机理
//     也救不回已 stranded 的行。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），
// TMDB 走 httptest 桩，与 airdate_legfix_test.go 同口径。

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

const studiosResidualDDL = `
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS emby_people;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, name text, production_year bigint,
	item_type text, enrich_status text, enrich_attempts bigint DEFAULT 0,
	enrich_next_retry_at timestamptz, enrich_priority bigint DEFAULT 0,
	enrich_claimed_at timestamptz, enrich_claim_token text,
	enrich_last_error text, enrich_field_refill_done boolean,
	deleted_at timestamptz, merged_into_id bigint,
	metadata_locked boolean, manual_unbound boolean,
	tmdb_id text, imdb_id text, studios text,
	poster_path text, primary_image_url text,
	overview text, genres text, aliases text,
	metadata_source text, premiere_date timestamptz,
	last_scraped_at timestamptz, date_modified timestamptz,
	file_path text, file_fingerprint text,
	community_rating double precision, repair_requested_at timestamptz,
	external_ids text);
CREATE TABLE emby_people (item_id bigint, name text);`

func residualPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	if _, err := pool.Exec(ctx, studiosResidualDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	return pool
}

// residualEnv 与 legfixEnv 同口径：TMDB 桩 + 补齐进程内缓存 map。
func residualEnv(t *testing.T, pool *pgxpool.Pool, stub *residualStubTMDB) *Env {
	t.Helper()
	t.Setenv("TMDB_API_BASE", stub.srv.URL)
	t.Setenv("TMDB_API_KEY", "testkey")
	t.Setenv("EMBY_TMDB_CACHE", "0")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	sys := workers.NewSysConfig(pool)
	env := &Env{
		Pool:   pool,
		Sys:    sys,
		Tuning: NewTuning(sys),
		TMDB:   tmdb.New(cfg, sys, nil),
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	env.sysCache = map[string]sysCacheEntry{}
	env.parentWaits = map[int64]int{}
	env.parityDone = map[[2]int64]bool{}
	env.imageTried = map[int64]time.Time{}
	env.stageCounts = map[string]int64{}
	return env
}

// residualStubTMDB：/search/tv|movie 与 /tv|movie/{id} 详情。
type residualStubTMDB struct {
	srv     *httptest.Server
	paths   []string
	details map[string]map[string]any
	hits    map[string]map[string]any
}

func newResidualStubTMDB(t *testing.T) *residualStubTMDB {
	t.Helper()
	st := &residualStubTMDB{
		details: map[string]map[string]any{},
		hits:    map[string]map[string]any{},
	}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.paths = append(st.paths, r.URL.Path)
		var body []byte
		if h, ok := st.hits[r.URL.Path]; ok {
			body, _ = json.Marshal(map[string]any{"results": []any{h}})
		} else if d, ok := st.details[r.URL.Path]; ok {
			body, _ = json.Marshal(d)
		} else {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status_code":34,"status_message":"not found"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(st.srv.Close)
	return st
}

// boysDetails 是锚行《黑袍纠察队》（tmdb 76479）的 TMDB 详情
// 形状：出品公司与公开数据一致。
func boysDetails() map[string]any {
	return map[string]any{
		"id": 76479, "name": "黑袍纠察队", "first_air_date": "2019-07-26",
		"poster_path": "/x.jpg",
		"production_companies": []any{
			map[string]any{"id": float64(2), "name": "Sony Pictures Television"},
			map[string]any{"id": float64(3), "name": "Amazon MGM Studios"},
			map[string]any{"id": float64(4), "name": "Original Film"},
			map[string]any{"id": float64(5), "name": "Point Grey Pictures"},
			map[string]any{"id": float64(6), "name": "Kripke Enterprises"},
		},
		"credits": map[string]any{"cast": []any{}},
	}
}

// B1：SuppressFlood 不许吃回填翻回的行（pending/-10），
// 但仍须翻真正的启动洪水行（pending/0、无指纹、已绑定）。
func TestSuppressFloodSkipsBackfillFlipped(t *testing.T) {
	pool := residualPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, item_type, enrich_status, enrich_priority,
			tmdb_id, file_fingerprint, last_scraped_at)
		VALUES
		(301, '翻回的剧', 'series', 'pending', -10, '76479', NULL, now() - interval '30 days'),
		(302, '翻回的电影', 'movie', 'pending', -10, '12345', NULL, now() - interval '30 days'),
		(303, '真正的洪水行', 'series', 'pending', 0, '99999', NULL, now() - interval '30 days'),
		(304, '有指纹的行', 'movie', 'pending', 0, '12345', 'fp1', now() - interval '30 days'),
		(305, '未绑定的行', 'series', 'pending', 0, NULL, NULL, now() - interval '30 days')`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	env := &Env{
		Pool: pool,
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if n := env.SuppressFlood(ctx); n != 1 {
		t.Fatalf("SuppressFlood 翻了 %d 条, want 1（只翻真正的洪水行 303）", n)
	}
	for _, tc := range []struct {
		id   int64
		want string
	}{
		{301, "pending"}, // 回填翻回的剧：不许吃
		{302, "pending"}, // 回填翻回的电影：不许吃
		{303, "done"},    // 真正的洪水行：照旧翻 done
		{304, "pending"}, // 有指纹：不碰
		{305, "pending"}, // 未绑定：不碰
	} {
		var st string
		if err := pool.QueryRow(ctx, `SELECT enrich_status FROM emby_items WHERE id=$1`, tc.id).Scan(&st); err != nil {
			t.Fatalf("read %d: %v", tc.id, err)
		}
		if st != tc.want {
			t.Errorf("条目 %d 状态 = %s, want %s", tc.id, st, tc.want)
		}
	}
}

// B2a：tmdbPlan 的 NFO 分支必须认 studios 缺失。
func TestTmdbPlanNFOFetchesDetailsWhenStudiosMissing(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()
	nfo := &NFOData{TmdbID: "12345", ImdbID: "tt1234567"}

	base := map[string]any{
		"id": int64(1), "item_type": "movie", "name": "测试电影",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"premiere_date":   time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"tmdb_id":         "12345",
		// studios 空：缺失
	}
	it := NewItemFromRow(base)
	plan := env.tmdbPlan(ctx, it, nfo, "movie", false)
	if plan.Op != "details" || plan.TMDBID != "12345" {
		t.Errorf("缺 studios 的电影 plan = %+v, want Op details/TMDBID 12345", plan)
	}

	// studios 已有＋其余齐全：仍为 none，不多烧 TMDB。
	// 2026-12-09 播出平台 PR-3：电影的“齐全”含 studios_logos
	//（networks_logos 仅剧认，电影空位不算缺）。
	withStudios := map[string]any{}
	for k, v := range base {
		withStudios[k] = v
	}
	withStudios["studios"] = "制作公司"
	withStudios["studios_logos"] = "/logo.png"
	it = NewItemFromRow(withStudios)
	plan = env.tmdbPlan(ctx, it, nfo, "movie", false)
	if plan.Op != "none" {
		t.Errorf("studios 齐全的电影 plan = %+v, want Op none", plan)
	}
}

// B2c：tmdbPlan 的已存 id 分支（rclone 挂载无 NFO 的主路）同样
// 必须认 studios 缺失。PR-1 的 B2 只修了 NFO 分支；已存 id 分支
// 的注释写着“与 NFO 分支同一 wantDetails 条件”，实际条件里没有
// studios 项——海报＋播出日期齐全但缺 studios 的行会计划 none，
// studios 回填翻队白跑（2026-12-09 收尾）。
func TestTmdbPlanStoredFetchesDetailsWhenStudiosMissing(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	// 电影：networks 缺失不触发（仅剧认），studios 空是唯一触发项。
	base := map[string]any{
		"id": int64(1), "item_type": "movie", "name": "测试电影",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"premiere_date":   time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"tmdb_id":         "12345",
		// studios 空：缺失；无 NFO，走已存 id 分支
	}
	it := NewItemFromRow(base)
	plan := env.tmdbPlan(ctx, it, nil, "movie", false)
	if plan.Op != "details" || plan.TMDBID != "12345" {
		t.Errorf("缺 studios 的电影（已存 id）plan = %+v, want Op details/TMDBID 12345", plan)
	}

	// studios 已有＋其余齐全：仍为 none，不多烧 TMDB。
	// 2026-12-09 播出平台 PR-3：电影的“齐全”含 studios_logos。
	withStudios := map[string]any{}
	for k, v := range base {
		withStudios[k] = v
	}
	withStudios["studios"] = "制作公司"
	withStudios["studios_logos"] = "/logo.png"
	it = NewItemFromRow(withStudios)
	plan = env.tmdbPlan(ctx, it, nil, "movie", false)
	if plan.Op != "none" {
		t.Errorf("studios 齐全的电影（已存 id）plan = %+v, want Op none", plan)
	}

	// 剧：networks 已有，studios 空是唯一触发项。
	series := map[string]any{}
	for k, v := range base {
		series[k] = v
	}
	series["item_type"] = "series"
	series["name"] = "测试剧"
	series["networks"] = "HBO"
	it = NewItemFromRow(series)
	plan = env.tmdbPlan(ctx, it, nil, "series", false)
	if plan.Op != "details" || plan.TMDBID != "12345" {
		t.Errorf("缺 studios 的剧（已存 id，networks 已有）plan = %+v, want Op details/TMDBID 12345", plan)
	}
}

// B2b：非批量回退（fetchPostMain NFO 分支）同情形必须真取详情。
func TestFetchPostMainNFOFetchesDetailsWhenStudiosMissing(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	stub.details["/movie/12345"] = map[string]any{
		"id": 12345, "title": "测试电影", "release_date": "2021-03-04",
		"poster_path": "/y.jpg",
		"production_companies": []any{
			map[string]any{"id": float64(4), "name": "Paramount"},
		},
		"credits": map[string]any{"cast": []any{}},
	}
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	it := NewItemFromRow(map[string]any{
		"id": int64(1), "item_type": "movie", "name": "测试电影",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"aliases":         "测试电影",
		"premiere_date":   time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"tmdb_id":         "12345",
		// studios 空
	})
	f := &Fetched{OK: true, NFO: &NFOData{TmdbID: "12345", ImdbID: "tt1234567"}, TMDBID: "12345"}
	tc := &tmdbCtx{Kind: "movie", NeedsRepair: false, Plan: &tmdbPlan{Op: "none"}}
	env.fetchPostMain(ctx, it, f, tc, nil, libLang{})
	if f.TMDBDetails == nil {
		t.Fatalf("缺 studios 的电影非批量回退未取详情，f.TMDBDetails=nil；桩收到路径 %v", stub.paths)
	}
	if names := tmdb.StudiosFromDetails(f.TMDBDetails); len(names) == 0 || names[0] != "Paramount" {
		t.Errorf("取回的详情无出品公司：%v", f.TMDBDetails["production_companies"])
	}
}

// B3：EnrichApply 里带 imdb 的 NFO 行，详情取回后 studios 必须写回，
// 且 NFO 的 imdb 仍胜出（ApplyNFO 在后断言）。
func TestEnrichApplyWritesStudiosDespiteNFOImdb(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	it := NewItemFromRow(map[string]any{
		"id": int64(1), "item_type": "series", "name": "黑袍纠察队",
		"production_year": int64(2019),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1190634",
		"tmdb_id":         "76479",
		"genres":          "剧情",
		"overview":        "简介",
		"metadata_source": "tmdb",
		// studios 空；premiere_date 已有，排除 W1 干扰
		"premiere_date": time.Date(2019, 7, 26, 0, 0, 0, 0, time.Local),
	})
	det := boysDetails()
	det["imdb_id"] = "tt9999999" // 与 NFO 的 tt1190634 不同：NFO 必须胜出
	f := &Fetched{
		OK:     true,
		NFO:    &NFOData{TmdbID: "76479", ImdbID: "tt1190634"},
		TMDBID: "76479",
		TMDBDetails: det,
	}
	if _, err := env.EnrichApply(ctx, pool, it, f); err != nil {
		t.Fatalf("EnrichApply: %v", err)
	}
	wantStudios := "Sony Pictures Television,Amazon MGM Studios,Original Film,Point Grey Pictures,Kripke Enterprises"
	if got := it.Str("studios"); got != wantStudios {
		t.Errorf("studios = %q, want %q", got, wantStudios)
	}
	if got := it.Str("imdb_id"); got != "tt1190634" {
		t.Errorf("imdb_id = %q, want NFO 的 tt1190634（NFO 权威不许丢）", got)
	}
}

// B4：水位之下的 SuppressFlood 受害行（done/-10/studios 空）
// 须能被重新翻回（自愈通道），且只翻一次。
func TestStudiosBackfillRescuesEatenFlips(t *testing.T) {
	pool := residualPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES
			('enrich_studios_backfill', '1'),
			('studios_backfill_max_id', '419303');
		INSERT INTO emby_items (id, name, production_year, item_type, enrich_status,
			enrich_priority, tmdb_id, studios, metadata_locked, manual_unbound, deleted_at)
		VALUES
		(172318, '黑袍纠察队', 2019, 'series', 'done', -10, '76479', NULL, false, false, NULL),
		(172319, '已填好的剧', 2020, 'series', 'done', -10, '76480', 'Paramount', false, false, NULL),
		(172320, '未被吃的正常行', 2020, 'series', 'done', 0, '76481', NULL, false, false, NULL)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	env := &Env{
		Pool:   pool,
		Sys:    workers.NewSysConfig(pool),
		Tuning: NewTuning(workers.NewSysConfig(pool)),
		TMDB:   &tmdb.Client{},
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if n := env.StudiosBackfillRecovery(ctx); n < 1 {
		t.Fatalf("StudiosBackfillRecovery 翻了 %d 条, want ≥1（受害行 172318 须被翻回）", n)
	}
	var st string
	var prio int64
	if err := pool.QueryRow(ctx, `SELECT enrich_status, enrich_priority FROM emby_items WHERE id=172318`).Scan(&st, &prio); err != nil {
		t.Fatalf("read 172318: %v", err)
	}
	if st != "pending" || prio != -10 {
		t.Errorf("受害行 172318 = %s/%d, want pending/-10", st, prio)
	}
	// studios 已有：不许动；水位之下、优先级 0 的行：不许由本通道翻。
	for _, tc := range []struct {
		id   int64
		want string
	}{
		{172319, "done"},
		{172320, "done"},
	} {
		if err := pool.QueryRow(ctx, `SELECT enrich_status FROM emby_items WHERE id=$1`, tc.id).Scan(&st); err != nil {
			t.Fatalf("read %d: %v", tc.id, err)
		}
		if st != tc.want {
			t.Errorf("条目 %d 状态 = %s, want %s", tc.id, st, tc.want)
		}
	}
	// 自愈通道只翻一次：受害行被工人认领处理后（模拟：改回 done/0），
	// 下一轮不再重复翻。
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET enrich_status='done', enrich_priority=0, studios='Sony Pictures Television' WHERE id=172318`); err != nil {
		t.Fatalf("simulate processed: %v", err)
	}
	if n := env.StudiosBackfillRecovery(ctx); n != 0 {
		t.Errorf("处理完的受害行又被翻 %d 条, want 0（自愈通道只翻一次）", n)
	}
}

// 锚行端到端（定性）：当前代码下，剧行经批量取数＋两段式
// 补资料段／经典落库，studios 应能写回。跑通即说明剧行
// 的工人路径本身是通的、残留主因在 B1/B4（翻出即被吃、
// 水位已过不再翻）；跑不通即工人路径另有活断腿。
func TestAnchorSeriesStudiosEndToEnd(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	stub.hits["/search/tv"] = map[string]any{
		"id": 76479, "name": "黑袍纠察队", "first_air_date": "2019-07-26",
		"poster_path": "/x.jpg",
	}
	stub.details["/tv/76479"] = boysDetails()
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	// 锚行形状：done 残留翻回后的 pending 态。
	it := NewItemFromRow(map[string]any{
		"id": int64(172318), "item_type": "series", "name": "黑袍纠察队",
		"production_year": int64(2019),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1190634",
		"tmdb_id":         "76479",
		"genres":          "剧情",
		"overview":        "简介",
		"metadata_source": "tmdb",
		"enrich_status":   "pending",
		"enrich_priority": int64(-10),
	})
	sc := NewScanContext()
	sf := env.ScanfileFromItem(ctx, it)
	inherit := env.InheritParentInfo(ctx, it)
	fc := env.FolderTitleCandidate(ctx, it)
	f, tc := env.FetchPre(ctx, it, sc, sf, inherit, fc)
	if tc == nil {
		t.Fatalf("FetchPre 终结了锚行（tc=nil），f=%+v", f)
	}
	plans := map[string]*tmdbPlan{"172318": tc.Plan}
	outs := env.RunTMDBBatch(ctx, plans, []string{"172318"})
	f = env.FetchPost(ctx, it, f, tc, outs["172318"])
	if f.TMDBDetails == nil {
		t.Fatalf("批量取数未取回详情；桩收到路径 %v", stub.paths)
	}
	// 两段式补资料段（生产默认路径）。
	filled := env.ApplyFill(ctx, pool, it, f, env.detailsFetcher(ctx, it))
	found := false
	for _, fd := range filled {
		if fd == "studios" {
			found = true
		}
	}
	if !found || it.Str("studios") == "" {
		t.Errorf("ApplyFill 未填 studios：filled=%v studios=%q", filled, it.Str("studios"))
	}

	// 经典路径同样应写回。
	it2 := NewItemFromRow(map[string]any{
		"id": int64(172318), "item_type": "series", "name": "黑袍纠察队",
		"production_year": int64(2019),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1190634",
		"tmdb_id":         "76479",
		"genres":          "剧情",
		"overview":        "简介",
		"metadata_source": "tmdb",
		"enrich_status":   "pending",
		"enrich_priority": int64(-10),
	})
	f2 := &Fetched{OK: true, TMDBDetails: boysDetails()}
	if _, err := env.EnrichApply(ctx, pool, it2, f2); err != nil {
		t.Fatalf("EnrichApply: %v", err)
	}
	if got := it2.Str("studios"); got == "" {
		t.Errorf("经典路径 EnrichApply 未写 studios")
	}
}
