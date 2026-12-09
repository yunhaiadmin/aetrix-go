package enrich

// 播出日期回填「剧/电影断腿」第二修（2026-12-09）：
// 第一修（PR #187）只在 NFO 分支认 premiere_date，但挂载全是
// rclone 类型时 ScanfileFromItem 不设 LocalDir，FindNFO 永远
// 返回 nil，NFO 分支是死代码；无 NFO 的条目走 alias/search，
// 按名搜索命中错误 id（如“七宗罪”存 807、搜中 71018），降级
// 从严与绑定复核门再把命中＋详情一起丢弃，FillAirDates 永不跑。
// 本修钉住：已有 tmdb_id 的剧/电影缺详情时，直接按存的 id 取
// 详情，不走按名搜索。
//   - tmdbPlan：NFO 分支之后、alias/search 之前加 stored 分支，
//     限 series/movie、与 NFO 分支同一 wantDetails 条件；
//   - applyTMDBPlanResult：stored 分支自己置 TMDBID＋Details；
//   - fetchPostMain 非批量回退：同 stored 分支，取到跳过
//     alias/search，取不到落回现有流程；
//   - 反向：已绑且已填好的行不烧 TMDB；单集行为不动。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// airdate_legfix_test.go 同口径；TMDB 走 httptest 桩，与
// announced_test.go 同口径。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

func TestTmdbPlanStoredIDMissingPremiereDate(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	// 别名索引里放一个同名不同 id 的干扰项：已存 id 必须优先于 alias。
	// （测试库 DDL 无 aliases 列、buildAliasIndex 查不到行，故直接
	// 预置进程内索引；plan 只经 aliasTMDBID 取值，口径一致。）
	env.alias = &aliasIndex{
		rows: map[string]string{tmdb.NormText("测试剧"): "99999"},
		at:   time.Now(),
	}
	if got := env.aliasTMDBID(ctx, "测试剧"); got != "99999" {
		t.Fatalf("前置条件失败：aliasTMDBID(测试剧) = %q, want 99999", got)
	}

	// 剧：无 NFO、存 tmdb_id、有海报、无修复请求、缺 premiere_date。
	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year": int64(2020),
		"poster_path":     "poster.jpg",
		"tmdb_id":         "807",
	})
	plan := env.tmdbPlan(ctx, it, nil, "series", false)
	if plan.Op != "details" || plan.TMDBID != "807" || plan.Why != "stored" {
		t.Errorf("剧 plan = %+v, want Op details/TMDBID 807/Why stored", plan)
	}

	// 电影：同上。
	it = legfixItem(map[string]any{
		"id": int64(2), "item_type": "movie", "name": "测试电影",
		"production_year": int64(1995),
		"poster_path":     "poster.jpg",
		"tmdb_id":         "550",
	})
	plan = env.tmdbPlan(ctx, it, nil, "movie", false)
	if plan.Op != "details" || plan.TMDBID != "550" || plan.Why != "stored" {
		t.Errorf("电影 plan = %+v, want Op details/TMDBID 550/Why stored", plan)
	}
}

func TestTmdbPlanStoredIDCompleteIsNone(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	// 存 id＋已有 premiere_date＋有海报＋无修复请求：不烧 TMDB。
	// 2026-12-09 播出平台 PR-2：剧的“填好”含 networks。
	// 2026-12-09 PR-1 收尾：剧的“填好”同样含 studios。
	// 2026-12-09 播出平台 PR-3：剧的“填好”含两 logo 列。
	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "测试剧",
		"production_year": int64(2020),
		"poster_path":     "poster.jpg",
		"tmdb_id":         "807",
		"networks":        "HBO",
		"studios":         "制作公司",
		"studios_logos":   "/logo.png",
		"networks_logos":  "/hbo.png",
		"premiere_date":   time.Date(2020, 1, 15, 0, 0, 0, 0, time.Local),
	})
	plan := env.tmdbPlan(ctx, it, nil, "series", false)
	if plan.Op != "none" {
		t.Errorf("已填好的剧 plan = %+v, want Op none", plan)
	}
}

func TestTmdbPlanStoredIDSkipsEpisode(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	// 单集带存 id、缺 premiere_date：不得走 stored-details（单集行为不动）。
	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "episode", "name": "测试剧 S01E01",
		"production_year": int64(2020),
		"poster_path":     "poster.jpg",
		"tmdb_id":         "807",
	})
	plan := env.tmdbPlan(ctx, it, nil, "episode", false)
	if plan.Op == "details" && plan.Why == "stored" {
		t.Errorf("单集 plan = %+v, want 非 stored-details", plan)
	}
}

func TestFetchPostMainStoredIDMissingPremiereDate(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	stub.series["/tv/807"] = map[string]any{
		"id": 807, "name": "七宗罪", "first_air_date": "1995-09-22",
		"poster_path": "/x.jpg", "cast": []any{},
		"credits": map[string]any{"cast": []any{}},
	}
	stub.series["/movie/550"] = map[string]any{
		"id": 550, "title": "搏击俱乐部", "release_date": "1999-10-15",
		"poster_path": "/y.jpg", "cast": []any{},
		"credits": map[string]any{"cast": []any{}},
	}
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	// 剧：非批量回退（bo=nil）、无 NFO，详情必须按存的 807 取回，
	// 且没走搜索（TMDBHit 保持 nil）。
	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "七宗罪",
		"production_year": int64(1995),
		"poster_path":     "poster.jpg",
		"tmdb_id":         "807",
	})
	f := &Fetched{OK: true}
	tc := &tmdbCtx{Kind: "series", NeedsRepair: false, Plan: &tmdbPlan{Op: "details", TMDBID: "807", Why: "stored"}}
	env.fetchPostMain(ctx, it, f, tc, nil, libLang{})
	if f.TMDBDetails == nil {
		t.Fatalf("剧：非批量回退未取详情，f.TMDBDetails=nil；桩收到路径 %v", stub.paths)
	}
	if got, _ := f.TMDBDetails["first_air_date"].(string); got != "1995-09-22" {
		t.Errorf("剧：详情 first_air_date = %q, want 1995-09-22", got)
	}
	if f.TMDBID != "807" {
		t.Errorf("剧：f.TMDBID = %q, want 807", f.TMDBID)
	}
	if f.TMDBHit != nil {
		t.Errorf("剧：f.TMDBHit = %v, want nil（stored 场景没走搜索）", f.TMDBHit)
	}
	for _, p := range stub.paths {
		if strings.HasPrefix(p, "/search/") {
			t.Errorf("剧：stored 场景走了搜索，桩收到 %q，全量 %v", p, stub.paths)
		}
	}

	// 电影：同上。
	it = legfixItem(map[string]any{
		"id": int64(2), "item_type": "movie", "name": "搏击俱乐部",
		"production_year": int64(1999),
		"poster_path":     "poster.jpg",
		"tmdb_id":         "550",
	})
	f = &Fetched{OK: true}
	tc = &tmdbCtx{Kind: "movie", NeedsRepair: false, Plan: &tmdbPlan{Op: "details", TMDBID: "550", Why: "stored"}}
	env.fetchPostMain(ctx, it, f, tc, nil, libLang{})
	if f.TMDBDetails == nil {
		t.Fatalf("电影：非批量回退未取详情，f.TMDBDetails=nil；桩收到路径 %v", stub.paths)
	}
	if got, _ := f.TMDBDetails["release_date"].(string); got != "1999-10-15" {
		t.Errorf("电影：详情 release_date = %q, want 1999-10-15", got)
	}
	if f.TMDBHit != nil {
		t.Errorf("电影：f.TMDBHit = %v, want nil（stored 场景没走搜索）", f.TMDBHit)
	}
}

func TestApplyTMDBPlanResultStored(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "七宗罪",
		"production_year": int64(1995),
		"poster_path":     "poster.jpg",
		"tmdb_id":         "807",
	})
	plan := &tmdbPlan{Op: "details", TMDBID: "807", Why: "stored", Kind: "series"}
	bo := &batchOut{Details: map[string]any{
		"id": 807, "name": "七宗罪", "first_air_date": "1995-09-22",
	}}
	f := &Fetched{OK: true}
	env.applyTMDBPlanResult(ctx, f, it, plan, bo)
	if f.TMDBID != "807" {
		t.Errorf("stored 分支未置 TMDBID：f.TMDBID = %q, want 807", f.TMDBID)
	}
	if f.TMDBDetails == nil {
		t.Errorf("stored 分支未置 TMDBDetails")
	} else if got, _ := f.TMDBDetails["first_air_date"].(string); got != "1995-09-22" {
		t.Errorf("stored 详情 first_air_date = %q, want 1995-09-22", got)
	}
	if f.TMDBHit != nil {
		t.Errorf("stored 分支不应有 hit：f.TMDBHit = %v", f.TMDBHit)
	}
}

func TestEnrichApplyWritesPremiereDateFromStoredDetails(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	// 无 NFO：详情来自 stored id 分支，照样写回 premiere_date。
	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "七宗罪",
		"production_year":  int64(1995),
		"poster_path":      "poster.jpg",
		"imdb_id":          "tt0114369",
		"studios":          "制作公司",
		"tmdb_id":          "807",
		"genres":           "剧情",
		"overview":         "简介",
		"community_rating": float64(8.0),
		"metadata_source":  "tmdb",
	})
	f := &Fetched{
		OK:     true,
		TMDBID: "807",
		TMDBDetails: map[string]any{
			"id": 807, "name": "七宗罪", "first_air_date": "1995-09-22",
			"poster_path": "/x.jpg",
		},
	}
	if _, err := env.EnrichApply(ctx, pool, it, f); err != nil {
		t.Fatalf("EnrichApply: %v", err)
	}
	got := it.TimePtr("premiere_date")
	want := time.Date(1995, 9, 22, 0, 0, 0, 0, time.Local)
	if got == nil || !got.Equal(want) {
		t.Errorf("premiere_date = %v, want %v", got, want)
	}
}
