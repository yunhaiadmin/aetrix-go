package readapi

// 批 2 /Studios 100 倍：批量 facet cover 对拍测试。
//
// 目标：FacetCoversFor 一次批量查询算出的派生封面，必须与逐名
// resolveFacetCover 逐字一致（primary/backdrop/tag 全等），
// 否则 /Studios 冷启动修完会悄悄改响应内容。生产实测基线
// （2026-12-10 05:00:43Z 分段日志）：studio_items_ms=199,959、
// total_ms=200,057，16,064 厂牌逐名解析占 99.95%。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// facetcover_backdrop_test 同口径。

import (
	"context"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

const facetBatchDDL = `
DROP TABLE IF EXISTS emby_item_facets;
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint, kind text, value text);`

type facetBatchItem struct {
	id          int64
	studios     []string // facet 行（studio kind）
	genres      []string // facet 行（genre kind）
	itemType    string
	sortName    string
	added       string // timestamptz 字面量
	lastAdded   string // 为空 = 与 added 相同
	posterURL   string
	backdropURL string
	posterPath  string
	mergedInto  *int64
	hidden      bool
	deleted     bool
}

func i64p(v int64) *int64 { return &v }

// facetBatchSeed 是对拍种子：覆盖子串重叠名（Paramount /
// Paramount Pictures）、合并副本在集内/不在集内、隐藏行、
// 软删行、episode 排除、last_content_added_at 越位、
// 本地海报路径、无图工作室、genre。
var facetBatchSeed = []facetBatchItem{
	// Paramount 池：104 合并副本（原条 101 在集内，跳过）、
	// 103 无图、101 首条有海报、114/115 跨名成员。
	{104, []string{"Paramount"}, nil, "movie", "m104", "2026-12-06 12:00:00+00", "", "https://img/p104.jpg", "https://img/b104.jpg", "", i64p(101), false, false},
	{103, []string{"Paramount"}, nil, "movie", "m103", "2026-12-06 11:00:00+00", "", "", "", "", nil, false, false},
	{101, []string{"Paramount"}, nil, "movie", "zeta", "2026-12-06 10:00:00+00", "", "https://img/p101.jpg", "", "", nil, false, false},
	{114, []string{"Paramount", "Paramount Pictures"}, nil, "movie", "alpha", "2026-12-06 10:00:00+00", "", "https://img/p114.jpg", "", "", nil, false, false},
	{115, []string{"Paramount", "Paramount Pictures"}, nil, "movie", "zulu", "2026-12-06 09:00:00+00", "", "https://img/p115.jpg", "https://img/b115.jpg", "", nil, false, false},
	{102, []string{"Paramount"}, nil, "movie", "mike", "2026-12-06 09:00:00+00", "", "https://img/p102.jpg", "https://img/b102.jpg", "", nil, false, false},
	{105, []string{"Paramount"}, nil, "movie", "m105", "2026-12-06 08:00:00+00", "", "https://img/p105.jpg", "https://img/b105.jpg", "", i64p(999), false, false},
	// 副本的原条不在集内：副本可作代表。
	{106, []string{"LonelyCopy"}, nil, "movie", "m106", "2026-12-06 10:00:00+00", "", "https://img/p106.jpg", "https://img/b106.jpg", "", i64p(999), false, false},
	// 无图工作室。
	{107, []string{"NoImages"}, nil, "movie", "m107", "2026-12-06 10:00:00+00", "", "", "", "", nil, false, false},
	{108, []string{"NoImages"}, nil, "movie", "m108", "2026-12-06 09:00:00+00", "", "", "", "", nil, false, false},
	// 隐藏行在最前：必须跳过。
	{109, []string{"HiddenFirst"}, nil, "movie", "m109", "2026-12-06 12:00:00+00", "", "https://img/p109.jpg", "https://img/b109.jpg", "", nil, true, false},
	{110, []string{"HiddenFirst"}, nil, "movie", "m110", "2026-12-06 10:00:00+00", "", "https://img/p110.jpg", "", "", nil, false, false},
	// 软删行在最前：必须跳过。
	{111, []string{"DeletedFirst"}, nil, "movie", "m111", "2026-12-06 12:00:00+00", "", "https://img/p111.jpg", "https://img/b111.jpg", "", nil, false, true},
	{112, []string{"DeletedFirst"}, nil, "movie", "m112", "2026-12-06 10:00:00+00", "", "https://img/p112.jpg", "https://img/b112.jpg", "", nil, false, false},
	// 只有 episode 成员：派生封面只认 movie/series。
	{113, []string{"EpisodeOnly"}, nil, "episode", "m113", "2026-12-06 10:00:00+00", "", "https://img/p113.jpg", "", "", nil, false, false},
	// last_content_added_at 越位：118 的 date_added 最老，
	// 但 last_content_added_at 最新，必须排第一。
	{118, []string{"FreshFirst"}, nil, "movie", "m118", "2026-12-01 10:00:00+00", "2026-12-07 10:00:00+00", "https://img/p118.jpg", "", "", nil, false, false},
	{119, []string{"FreshFirst"}, nil, "movie", "m119", "2026-12-06 09:00:00+00", "", "https://img/p119.jpg", "https://img/b119.jpg", "", nil, false, false},
	// 本地海报路径（不存在的文件）：hasPoster 为真，tag 派生
	// 走 stat 失败回退分支，不许崩。
	{120, []string{"LocalPath"}, nil, "movie", "m120", "2026-12-06 10:00:00+00", "", "", "", "/nonexistent/p120.jpg", nil, false, false},
	// genre 对照。
	{121, nil, []string{"动作"}, "movie", "m121", "2026-12-06 10:00:00+00", "", "https://img/p121.jpg", "", "", nil, false, false},
	{122, nil, []string{"动作"}, "movie", "m122", "2026-12-06 09:00:00+00", "", "https://img/p122.jpg", "https://img/b122.jpg", "", nil, false, false},
}

// facetBatchExpected 是种子对应的逐名口径期望
// （primaryID/backdropID；tag 由行派生，对拍时另比）。
var facetBatchExpected = map[string][2]int64{
	"Paramount":          {101, 115},
	"Paramount Pictures": {114, 115},
	"LonelyCopy":         {106, 106},
	"NoImages":           {0, 0},
	"HiddenFirst":        {110, 0},
	"DeletedFirst":       {112, 112},
	"EpisodeOnly":        {0, 0},
	"FreshFirst":         {118, 119},
	"LocalPath":          {120, 0},
	"NoSuchStudio":       {0, 0},
	"paramount":          {101, 115}, // 小写名：facetCondition 含匹配
	"动作":                 {121, 122},
	"NoSuchGenre":        {0, 0},
}

func facetBatchPool(t *testing.T, watermark string) *pgxpool.Pool {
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
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, facetBatchDDL); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	if _, err := pool.Exec(ctx, latestTestItemsDDL); err != nil {
		t.Fatalf("setup items table: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES ('item_facets_backfill_max_id', $1)`, watermark); err != nil {
		t.Fatalf("setup watermark: %v", err)
	}
	for _, it := range facetBatchSeed {
		last := it.lastAdded
		if last == "" {
			last = it.added
		}
		studiosCol := ""
		for i, s := range it.studios {
			if i > 0 {
				studiosCol += ","
			}
			studiosCol += s
		}
		genresCol := ""
		for i, s := range it.genres {
			if i > 0 {
				genresCol += ","
			}
			genresCol += s
		}
		var posterURL, backdropURL, posterPath, deletedAt any
		if it.posterURL != "" {
			posterURL = it.posterURL
		}
		if it.backdropURL != "" {
			backdropURL = it.backdropURL
		}
		if it.posterPath != "" {
			posterPath = it.posterPath
		}
		if it.deleted {
			deletedAt = "2026-12-06 10:00:00+00"
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_items
			(id, guid, library_id, item_type, name, sort_name, studios, genres,
			 poster_path, primary_image_url, backdrop_path, backdrop_image_url,
			 date_added, last_content_added_at, is_hidden, merged_into_id, deleted_at)
			VALUES ($1, $2, 1, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
			it.id, "g"+strconv.FormatInt(it.id, 10), it.itemType, "item-"+strconv.FormatInt(it.id, 10), it.sortName,
			studiosCol, genresCol, posterPath, posterURL, nil, backdropURL,
			it.added, last, it.hidden, it.mergedInto, deletedAt); err != nil {
			t.Fatalf("insert item %d: %v", it.id, err)
		}
		for _, v := range it.studios {
			if _, err := pool.Exec(ctx,
				`INSERT INTO emby_item_facets (item_id, kind, value) VALUES ($1, 'studio', $2)`,
				it.id, v); err != nil {
				t.Fatalf("insert facet %d/%s: %v", it.id, v, err)
			}
		}
		for _, v := range it.genres {
			if _, err := pool.Exec(ctx,
				`INSERT INTO emby_item_facets (item_id, kind, value) VALUES ($1, 'genre', $2)`,
				it.id, v); err != nil {
				t.Fatalf("insert facet %d/%s: %v", it.id, v, err)
			}
		}
	}
	return pool
}

func facetBatchServers(t *testing.T, watermark string) (*Server, *Server) {
	t.Helper()
	pool := facetBatchPool(t, watermark)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	// 同一 pool、两个 Server：缓存各自独立，对拍时互不干扰。
	return New(pool, cfg), New(pool, cfg)
}

func assertFacetCover(t *testing.T, what string, got facetCover, want [2]int64) {
	t.Helper()
	if got.primaryID != want[0] || got.backdropID != want[1] {
		t.Errorf("%s: primary/backdrop = %d/%d, want %d/%d",
			what, got.primaryID, got.backdropID, want[0], want[1])
	}
}

// TestFacetCoversForParity 是本批的核心对拍：批量路径与逐名
// 路径对全部种子名逐字一致（含 tag），且与硬编码期望一致。
func TestFacetCoversForParity(t *testing.T) {
	srvBatch, srvSingle := facetBatchServers(t, "999")
	ctx := context.Background()

	studioNames := []string{"Paramount", "Paramount Pictures", "LonelyCopy",
		"NoImages", "HiddenFirst", "DeletedFirst", "EpisodeOnly",
		"FreshFirst", "LocalPath", "NoSuchStudio", "paramount"}
	genreNames := []string{"动作", "NoSuchGenre"}

	batchStudio := srvBatch.FacetCoversFor(ctx, "Studio", studioNames)
	batchGenre := srvBatch.FacetCoversFor(ctx, "Genre", genreNames)
	if len(batchStudio) != len(studioNames) {
		t.Fatalf("batch studio 返回 %d 项，want %d（缺名即丢封面）",
			len(batchStudio), len(studioNames))
	}
	if len(batchGenre) != len(genreNames) {
		t.Fatalf("batch genre 返回 %d 项，want %d", len(batchGenre), len(genreNames))
	}
	for _, name := range studioNames {
		want := facetBatchExpected[name]
		assertFacetCover(t, "batch Studio/"+name, batchStudio[name], want)
		single := srvSingle.facetCoverFor(ctx, "studio", name)
		if single != batchStudio[name] {
			t.Errorf("Studio/%s：batch %+v ≠ 逐名 %+v（批量改了挑选即回归）",
				name, batchStudio[name], single)
		}
	}
	for _, name := range genreNames {
		want := facetBatchExpected[name]
		assertFacetCover(t, "batch Genre/"+name, batchGenre[name], want)
		single := srvSingle.facetCoverFor(ctx, "genre", name)
		if single != batchGenre[name] {
			t.Errorf("Genre/%s：batch %+v ≠ 逐名 %+v", name, batchGenre[name], single)
		}
	}
	// 批量回填缓存：同一进程内逐名取应命中缓存（tag 一致即同源）。
	for _, name := range studioNames {
		if got := srvBatch.facetCoverFor(ctx, "studio", name); got != batchStudio[name] {
			t.Errorf("缓存回填 Studio/%s：facetCoverFor %+v ≠ 批量 %+v",
				name, got, batchStudio[name])
		}
	}
}

// TestFacetCoversForUnknownKind：Network 等无派生封面的 kind
// 返回空 map，且不触发批量查询。
func TestFacetCoversForUnknownKind(t *testing.T) {
	srv, _ := facetBatchServers(t, "999")
	got := srv.FacetCoversFor(context.Background(), "Network", []string{"HBO", "Netflix"})
	if len(got) != 0 {
		t.Fatalf("Network 返回 %v，want 空（无派生封面）", got)
	}
	if n := srv.facetCoverBatchRuns.Load(); n != 0 {
		t.Fatalf("batchRuns = %d，want 0（未知 kind 不许查库）", n)
	}
}

// TestFacetCoversForNotReady：facets 未就绪时退回逐名 ILIKE
// 口径，结果仍与逐名一致，且批量查询一次也不跑。
func TestFacetCoversForNotReady(t *testing.T) {
	srvBatch, srvSingle := facetBatchServers(t, "0")
	ctx := context.Background()
	names := []string{"Paramount", "Paramount Pictures", "HiddenFirst", "DeletedFirst"}
	got := srvBatch.FacetCoversFor(ctx, "Studio", names)
	for _, name := range names {
		want := facetBatchExpected[name]
		assertFacetCover(t, "not-ready Studio/"+name, got[name], want)
		if single := srvSingle.facetCoverFor(ctx, "studio", name); single != got[name] {
			t.Errorf("not-ready Studio/%s：回退 %+v ≠ 逐名 %+v", name, got[name], single)
		}
	}
	if n := srvBatch.facetCoverBatchRuns.Load(); n != 0 {
		t.Fatalf("batchRuns = %d，want 0（未就绪不许走批量）", n)
	}
}

// TestFacetCoversForSingleflight：并发冷重建只跑一次批量查询，
// 各路结果一致；第二次调用走缓存，不再跑批量。
func TestFacetCoversForSingleflight(t *testing.T) {
	srv, _ := facetBatchServers(t, "999")
	ctx := context.Background()
	names := []string{"Paramount", "Paramount Pictures", "LonelyCopy", "FreshFirst"}
	const n = 8
	var wg sync.WaitGroup
	results := make([]map[string]facetCover, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = srv.FacetCoversFor(ctx, "Studio", names)
		}(i)
	}
	wg.Wait()
	for i := 1; i < n; i++ {
		for _, name := range names {
			if results[i][name] != results[0][name] {
				t.Fatalf("并发第 %d 路 Studio/%s = %+v，与首路 %+v 不一致",
					i, name, results[i][name], results[0][name])
			}
		}
	}
	if runs := srv.facetCoverBatchRuns.Load(); runs != 1 {
		t.Fatalf("batchRuns = %d，want 1（8 路并发冷重建必须合并为一次）", runs)
	}
	srv.FacetCoversFor(ctx, "Studio", names)
	if runs := srv.facetCoverBatchRuns.Load(); runs != 1 {
		t.Fatalf("二次调用后 batchRuns = %d，want 1（缓存命中不许再跑批量）", runs)
	}
}

// TestFacetCoverNameHits：名→关联表值的映射必须与
// facetCondition 的匹配规则一致（小写相等或包含）。
func TestFacetCoverNameHits(t *testing.T) {
	values := []string{"Paramount", "Paramount Pictures", "A24", "A24 Films", "动作"}
	got := facetCoverNameHits([]string{"Paramount", "a24", "动作", "", "NoSuch"}, values)
	want := map[string][]string{
		"Paramount": {"Paramount", "Paramount Pictures"},
		"a24":       {"A24", "A24 Films"},
		"动作":        {"动作"},
		// "NoSuch" 无命中：不进映射（调用方按无封面处理）。
	}
	if len(got) != len(want) {
		t.Fatalf("映射 %d 项，want %d：%v", len(got), len(want), got)
	}
	for name, w := range want {
		g := got[name]
		if len(g) != len(w) {
			t.Fatalf("%q 命中 %v，want %v", name, g, w)
		}
		for i := range w {
			if g[i] != w[i] {
				t.Fatalf("%q 命中 %v，want %v", name, g, w)
			}
		}
	}
	if _, ok := got[""]; ok {
		t.Fatalf("空名不应进映射：%v", got)
	}
}

// naiveNameHits 是 facetCoverNameHits 的朴素参照实现（逐对比较，
// 批 2 原版算法）：只作对拍基准，不用于生产路径。
func naiveNameHits(wanted, values []string) map[string][]string {
	out := make(map[string][]string, len(wanted))
	for _, w := range wanted {
		t := strings.TrimSpace(w)
		if t == "" {
			continue
		}
		lw := strings.ToLower(t)
		for _, v := range values {
			lv := strings.ToLower(v)
			if lv == lw || strings.Contains(lv, lw) {
				out[w] = append(out[w], v)
			}
		}
	}
	return out
}

// TestFacetCoverNameHitsEquivalence 随机对拍：新实现（子串枚举）
// 必须与朴素逐对比较逐字一致（含顺序、大小写、空名、重复名、
// 子串重叠、中文）。种子固定，可复现。2000 组随机输入。
func TestFacetCoverNameHitsEquivalence(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	tokens := []string{"Paramount", "paramount", "PARAMOUNT", "Pictures", "A24", "a24", "Films", "动作", "动作片", "片", "", " ", "Warner", "Warner Bros", "Bros", "x", "xx", "Xx", "é", "Éclair", "  Paramount  ", "Paramount", "a"}
	for i := 0; i < 2000; i++ {
		nw := 1 + rng.Intn(8)
		nv := 1 + rng.Intn(8)
		wanted := make([]string, 0, nw)
		values := make([]string, 0, nv)
		for j := 0; j < nw; j++ {
			wanted = append(wanted, tokens[rng.Intn(len(tokens))])
		}
		for j := 0; j < nv; j++ {
			values = append(values, tokens[rng.Intn(len(tokens))])
		}
		got := facetCoverNameHits(wanted, values)
		want := naiveNameHits(wanted, values)
		if len(got) != len(want) {
			t.Fatalf("case %d: 映射 %d 项，want %d：got=%v want=%v", i, len(got), len(want), got, want)
		}
		for name, w := range want {
			g := got[name]
			if len(g) != len(w) {
				t.Fatalf("case %d: %q 命中 %v，want %v", i, name, g, w)
			}
			for k := range w {
				if g[k] != w[k] {
					t.Fatalf("case %d: %q 命中 %v，want %v", i, name, g, w)
				}
			}
		}
	}
}

// TestFacetCoverNameHitsScale 规模回归：16,064 名生产量级下
// facetCoverNameHits 必须在 10 秒内完成（批 2 原版 O(n²) 实测
// 本机 44.6 秒，必红；子串枚举版应 <1 秒）。
func TestFacetCoverNameHitsScale(t *testing.T) {
	const n = 16064
	first := []string{"Paramount", "Warner", "Disney", "Universal", "Columbia", "MGM", "Lionsgate", "A24", "Silver", "Golden", "Red", "Blue", "Iron", "Crown", "Atlas", "Beacon", "Harbor", "Summit"}
	second := []string{"Pictures", "Films", "Entertainment", "Productions", "Media", "Studios", "Works", "Releasing"}
	values := make([]string, 0, n)
	seen := map[string]bool{}
	for i := 0; len(values) < n; i++ {
		name := first[i%len(first)] + " " + second[(i/len(first))%len(second)] + " " + strconv.Itoa(i)
		if seen[name] {
			continue
		}
		seen[name] = true
		values = append(values, name)
	}
	start := time.Now()
	hits := facetCoverNameHits(values, values)
	elapsed := time.Since(start)
	if elapsed > 10*time.Second {
		t.Fatalf("16,064 名匹配耗时 %s，超过 10 秒上限", elapsed)
	}
	if len(hits) != n {
		t.Fatalf("映射 %d 项，want %d", len(hits), n)
	}
	t.Logf("16,064 名 facetCoverNameHits 耗时 %s", elapsed)
}

// TestFacetCoversForSubsetOnly：批量只算请求缺失集
// （2026-12-17 /Studios 尖峰治本子集口径）：只请求一个名
// 时，未请求名的封面不许被顺带算出回填缓存——旧实现恒算
// kind 全部值（生产 studio 16,092 名），窗口查询成员行
// 与缓存回填全额付出。子集结果与逐名口径逐字一致由
// TestFacetCoversForParity 覆盖。
func TestFacetCoversForSubsetOnly(t *testing.T) {
	srv, _ := facetBatchServers(t, "999")
	ctx := context.Background()
	got := srv.FacetCoversFor(ctx, "Studio", []string{"Paramount"})
	assertFacetCover(t, "subset Studio/Paramount", got["Paramount"],
		facetBatchExpected["Paramount"])
	if _, ok := srv.facetCovers.peek("studio:LonelyCopy"); ok {
		t.Fatal("未请求的 LonelyCopy 被顺带算出回填（子集口径回归）")
	}
	if _, ok := srv.facetCovers.peek("studio:Paramount"); !ok {
		t.Fatal("请求的 Paramount 应已回填缓存")
	}
}
