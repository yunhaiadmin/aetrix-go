package enrich

// 播出日期回填「剧/电影断腿」回归（2026-12-09）：
// AirdateBackfillRecovery 把缺 premiere_date 的剧/电影翻回 pending
// 后，取数决策必须认 premiere_date 缺失、把详情取回来，
// ApplyTmdbDetails/FillAirDates 才能把日期写回。钉住：
//   - tmdbPlan NFO 分支：有海报、无修复请求、缺 premiere_date 的
//     剧/电影应得 Op "details"（此前为 "none"，详情永不取、
//     回 done 后日期仍空、水位已过、永不再翻）；
//   - fetchPostMain 非批量回退分支（单条目段或批量开关关时
//     的活路）：同上情形必须真的调 TMDB 取回详情；
//   - EnrichApply：详情取回后，缺 premiere_date 的行必须把
//     first_air_date/release_date 写进 premiere_date（落库门
//     detailsNeededFor 本身已含该项，此处钉住整条链不断）。
//   - 反向：各项齐全（有海报＋有 premiere_date＋无修复请求）
//     时仍为 Op "none"，不为已填好的行多烧一次 TMDB。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// airdate_backfill_test.go 同口径；TMDB 走 httptest 桩
// （TMDB_API_BASE 指桩、TMDB_API_KEY=testkey、EMBY_TMDB_CACHE=0），
// 与 announced_test.go 同口径。

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func legfixItem(row map[string]any) *Item {
	return NewItemFromRow(row)
}

// legfixEnv 在 announcedTestEnv 的基础上补齐 NewEnv 才初始化的
// 进程内缓存 map（sysCache 等）：tmdbPlan 经 itemLibLang 回落到
// sysValue，缺 map 会 panic；这是测试脚手架，不动生产构造。
func legfixEnv(t *testing.T, pool *pgxpool.Pool, stub *announcedStubTMDB) *Env {
	t.Helper()
	env := announcedTestEnv(t, pool, stub)
	env.sysCache = map[string]sysCacheEntry{}
	env.parentWaits = map[int64]int{}
	env.parityDone = map[[2]int64]bool{}
	env.imageTried = map[int64]time.Time{}
	env.stageCounts = map[string]int64{}
	return env
}

func TestTmdbPlanNFOMissingPremiereDate(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()
	nfo := &NFOData{TmdbID: "12345"}

	base := map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year": int64(2020),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"studios":         "制作公司",
		"tmdb_id":         "12345",
	}

	// 缺 premiere_date：必须取详情。
	it := legfixItem(base)
	plan := env.tmdbPlan(ctx, it, nfo, "series", false)
	if plan.Op != "details" || plan.TMDBID != "12345" {
		t.Errorf("缺 premiere_date 的剧 plan = %+v, want Op details/TMDBID 12345", plan)
	}

	// 同情形电影分支。
	movie := map[string]any{
		"id": int64(2), "item_type": "movie", "name": "测试电影",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt7654321",
		"studios":         "制作公司",
		"tmdb_id":         "67890",
	}
	it = legfixItem(movie)
	plan = env.tmdbPlan(ctx, it, &NFOData{TmdbID: "67890"}, "movie", false)
	if plan.Op != "details" || plan.TMDBID != "67890" {
		t.Errorf("缺 premiere_date 的电影 plan = %+v, want Op details/TMDBID 67890", plan)
	}

	// 已有 premiere_date：不取（不为已填好的行烧 TMDB）。
	// 2026-12-09 播出平台 PR-2：剧的“填好”含 networks。
	// 2026-12-09 播出平台 PR-3：剧的“填好”含两 logo 列。
	withDate := map[string]any{}
	for k, v := range base {
		withDate[k] = v
	}
	withDate["premiere_date"] = time.Date(2020, 1, 15, 0, 0, 0, 0, time.Local)
	withDate["networks"] = "HBO"
	withDate["studios_logos"] = "/logo.png"
	withDate["networks_logos"] = "/hbo.png"
	it = legfixItem(withDate)
	plan = env.tmdbPlan(ctx, it, nfo, "series", false)
	if plan.Op != "none" {
		t.Errorf("已有 premiere_date 的剧 plan = %+v, want Op none", plan)
	}

	// 无海报时本来就取（旧行为不变）。
	noPoster := map[string]any{}
	for k, v := range base {
		noPoster[k] = v
	}
	delete(noPoster, "poster_path")
	it = legfixItem(noPoster)
	plan = env.tmdbPlan(ctx, it, nfo, "series", false)
	if plan.Op != "details" {
		t.Errorf("无海报的剧 plan = %+v, want Op details", plan)
	}
}

func TestFetchPostMainNFOMissingPremiereDate(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	stub.series["/tv/12345"] = map[string]any{
		"id": 12345, "name": "测试剧", "first_air_date": "2020-01-15",
		"poster_path": "/x.jpg", "cast": []any{},
		"credits": map[string]any{"cast": []any{}},
	}
	stub.series["/movie/67890"] = map[string]any{
		"id": 67890, "title": "测试电影", "release_date": "2021-03-04",
		"poster_path": "/y.jpg", "cast": []any{},
		"credits": map[string]any{"cast": []any{}},
	}
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	// 剧：非批量回退（bo=nil）必须取回详情。
	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year": int64(2020),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"aliases":         "测试剧",
		"studios":         "制作公司",
		"tmdb_id":         "12345",
	})
	f := &Fetched{OK: true, NFO: &NFOData{TmdbID: "12345"}, TMDBID: "12345"}
	tc := &tmdbCtx{Kind: "series", NeedsRepair: false, Plan: &tmdbPlan{Op: "none"}}
	env.fetchPostMain(ctx, it, f, tc, nil, libLang{})
	if f.TMDBDetails == nil {
		t.Fatalf("剧：非批量回退未取详情，f.TMDBDetails=nil；桩收到路径 %v", stub.paths)
	}
	if got, _ := f.TMDBDetails["first_air_date"].(string); got != "2020-01-15" {
		t.Errorf("剧：详情 first_air_date = %q, want 2020-01-15", got)
	}

	// 电影：同上。
	it = legfixItem(map[string]any{
		"id": int64(2), "item_type": "movie", "name": "测试电影",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt7654321",
		"aliases":         "测试电影",
		"studios":         "制作公司",
		"tmdb_id":         "67890",
	})
	f = &Fetched{OK: true, NFO: &NFOData{TmdbID: "67890"}, TMDBID: "67890"}
	tc = &tmdbCtx{Kind: "movie", NeedsRepair: false, Plan: &tmdbPlan{Op: "none"}}
	env.fetchPostMain(ctx, it, f, tc, nil, libLang{})
	if f.TMDBDetails == nil {
		t.Fatalf("电影：非批量回退未取详情，f.TMDBDetails=nil；桩收到路径 %v", stub.paths)
	}
	if got, _ := f.TMDBDetails["release_date"].(string); got != "2021-03-04" {
		t.Errorf("电影：详情 release_date = %q, want 2021-03-04", got)
	}
}

func TestEnrichApplyWritesPremiereDateFromDetails(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year":  int64(2020),
		"poster_path":      "poster.jpg",
		"imdb_id":          "tt1234567",
		"studios":          "制作公司",
		"tmdb_id":          "12345",
		"genres":           "剧情",
		"overview":         "简介",
		"community_rating": float64(8.0),
		"metadata_source":  "tmdb",
	})
	f := &Fetched{
		OK:     true,
		NFO:    &NFOData{TmdbID: "12345"},
		TMDBID: "12345",
		TMDBDetails: map[string]any{
			"id": 12345, "name": "测试剧", "first_air_date": "2020-01-15",
			"poster_path": "/x.jpg",
		},
	}
	if _, err := env.EnrichApply(ctx, pool, it, f); err != nil {
		t.Fatalf("EnrichApply: %v", err)
	}
	got := it.TimePtr("premiere_date")
	want := time.Date(2020, 1, 15, 0, 0, 0, 0, time.Local)
	if got == nil || !got.Equal(want) {
		t.Errorf("premiere_date = %v, want %v", got, want)
	}
}
