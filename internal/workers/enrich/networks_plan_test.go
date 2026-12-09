package enrich

// 播出平台 PR-2（2026-12-09）取数决策回归：B2 同款——有海报＋
// 有播出日期＋有 studios 但缺 networks 的剧，取数决策必须认
// networks 缺失、取回详情，否则回填翻队白跑。只对剧认缺失：
// 电影详情天生无 networks 字段，缺失不取。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// studios_residual_test.go 同口径（复用其 residualPool /
// residualEnv / newResidualStubTMDB）。

import (
	"context"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// tmdbPlan 的 NFO 分支必须认 networks 缺失（仅剧）。
func TestTmdbPlanNFOFetchesDetailsWhenNetworksMissing(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()
	nfo := &NFOData{TmdbID: "12345", ImdbID: "tt1234567"}

	base := map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"premiere_date":   time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"studios":         "制作公司",
		"tmdb_id":         "12345",
		// networks 空：缺失
	}
	it := NewItemFromRow(base)
	plan := env.tmdbPlan(ctx, it, nfo, "series", false)
	if plan.Op != "details" || plan.TMDBID != "12345" {
		t.Errorf("缺 networks 的剧 plan = %+v, want Op details/TMDBID 12345", plan)
	}

	// networks 已有＋其余齐全：仍为 none，不多烧 TMDB。
	// 2026-12-09 播出平台 PR-3：“其余齐全”含两 logo 列。
	withNetworks := map[string]any{}
	for k, v := range base {
		withNetworks[k] = v
	}
	withNetworks["networks"] = "HBO"
	withNetworks["studios_logos"] = "/logo.png"
	withNetworks["networks_logos"] = "/hbo.png"
	it = NewItemFromRow(withNetworks)
	plan = env.tmdbPlan(ctx, it, nfo, "series", false)
	if plan.Op != "none" {
		t.Errorf("networks 齐全的剧 plan = %+v, want Op none", plan)
	}

	// 电影缺 networks：仍为 none（电影详情天生无该字段）。
	// 2026-12-09 播出平台 PR-3：电影的“齐全”含 studios_logos。
	movie := map[string]any{}
	for k, v := range base {
		movie[k] = v
	}
	movie["item_type"] = "movie"
	movie["name"] = "测试电影"
	movie["studios_logos"] = "/logo.png"
	it = NewItemFromRow(movie)
	plan = env.tmdbPlan(ctx, it, nfo, "movie", false)
	if plan.Op != "none" {
		t.Errorf("缺 networks 的电影 plan = %+v, want Op none", plan)
	}
}

// tmdbPlan 的已存 id 分支（rclone 挂载无 NFO 的主路）同样
// 必须认 networks 缺失（仅剧）。
func TestTmdbPlanStoredFetchesDetailsWhenNetworksMissing(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	base := map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"premiere_date":   time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"studios":         "制作公司",
		"tmdb_id":         "12345",
		// networks 空：缺失；无 NFO，走已存 id 分支
	}
	it := NewItemFromRow(base)
	plan := env.tmdbPlan(ctx, it, nil, "series", false)
	if plan.Op != "details" || plan.TMDBID != "12345" {
		t.Errorf("缺 networks 的剧（已存 id）plan = %+v, want Op details/TMDBID 12345", plan)
	}

	withNetworks := map[string]any{}
	for k, v := range base {
		withNetworks[k] = v
	}
	withNetworks["networks"] = "HBO"
	// 2026-12-09 播出平台 PR-3：“齐全”含两 logo 列。
	withNetworks["studios_logos"] = "/logo.png"
	withNetworks["networks_logos"] = "/hbo.png"
	it = NewItemFromRow(withNetworks)
	plan = env.tmdbPlan(ctx, it, nil, "series", false)
	if plan.Op != "none" {
		t.Errorf("networks 齐全的剧（已存 id）plan = %+v, want Op none", plan)
	}
}

// 非批量回退（fetchPostMain NFO 分支）同情形必须真取详情。
func TestFetchPostMainNFOFetchesDetailsWhenNetworksMissing(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	stub.details["/tv/12345"] = map[string]any{
		"id": 12345, "name": "测试剧", "first_air_date": "2021-03-04",
		"poster_path": "/y.jpg",
		"networks": []any{
			map[string]any{"id": float64(49), "name": "HBO"},
		},
		"credits": map[string]any{"cast": []any{}},
	}
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	it := NewItemFromRow(map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year": int64(2021),
		"poster_path":     "poster.jpg",
		"imdb_id":         "tt1234567",
		"aliases":         "测试剧",
		"premiere_date":   time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"studios":         "制作公司",
		"tmdb_id":         "12345",
		// networks 空
	})
	f := &Fetched{OK: true, NFO: &NFOData{TmdbID: "12345", ImdbID: "tt1234567"}, TMDBID: "12345"}
	tc := &tmdbCtx{Kind: "series", NeedsRepair: false, Plan: &tmdbPlan{Op: "none"}}
	env.fetchPostMain(ctx, it, f, tc, nil, libLang{})
	if f.TMDBDetails == nil {
		t.Fatalf("缺 networks 的剧非批量回退未取详情，f.TMDBDetails=nil；桩收到路径 %v", stub.paths)
	}
	if names := tmdb.NetworksFromDetails(f.TMDBDetails); len(names) == 0 || names[0] != "HBO" {
		t.Errorf("取回的详情无播出网络：%v", f.TMDBDetails["networks"])
	}
}
