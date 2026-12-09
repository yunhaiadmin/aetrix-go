package enrich

// 播出日期回填「剧/电影断腿」第三修（2026-12-09）：
// 第二修（#196，已合并 d81738a）让已存 tmdb_id 的剧/电影能取回
// 详情，但落库层两段式 ApplyFill 从不写 premiere_date：ApplyFill
// 只填 overview / community_rating / genres / studios / networks /
// poster_path / backdrop_path，FillAirDates 只在经典路径
// EnrichApply 里跑。活证据：生产 id 13273《妖精的尾巴》
// tmdb 46261 详情已取回、日志 "补资料段提交 filled:[networks]"，
// networks 写上了、premiere_date 仍空。本修钉住 ApplyFill 也用
// tmdb.ExtractAirDates 写 premiere_date（并顺带补 production_year，
// 与 FillAirDates 同口径：只补缺项），走同一 fillCandidates＋
// 字段循环＋filled 列表机理。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// airdate_storedid_test.go 同口径；TMDB 走 httptest 桩，与
// announced_test.go 同口径。

import (
	"context"
	"testing"
	"time"
)

func applyfillFilledHas(filled []string, field string) bool {
	for _, f := range filled {
		if f == field {
			return true
		}
	}
	return false
}

// 剧：详情含 first_air_date、缺 premiere_date → 写上且进 filled；
// 随后 SaveItem 回写、库里再读回，证明日期真落库（不只是内存值）。
func TestApplyFillWritesPremiereDateForSeries(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `INSERT INTO emby_items
		(id, item_type, name, tmdb_id, enrich_status)
		VALUES (1, 'series', '妖精的尾巴', '46261', 'pending')`); err != nil {
		t.Fatalf("insert row: %v", err)
	}
	it := legfixItem(map[string]any{
		"id": int64(1), "item_type": "series", "name": "妖精的尾巴",
		"tmdb_id": "46261", "poster_path": "poster.jpg",
	})
	f := &Fetched{OK: true, TMDBDetails: map[string]any{
		"id": 46261, "name": "妖精的尾巴", "first_air_date": "2009-10-12",
		"poster_path": "/x.jpg",
	}}
	filled := env.ApplyFill(ctx, pool, it, f, env.detailsFetcher(ctx, it))
	want := time.Date(2009, 10, 12, 0, 0, 0, 0, time.Local)
	if got := it.TimePtr("premiere_date"); got == nil || !got.Equal(want) {
		t.Errorf("premiere_date = %v, want %v", got, want)
	}
	if !applyfillFilledHas(filled, "premiere_date") {
		t.Errorf("filled = %v, want 含 premiere_date", filled)
	}
	// year 同口径只补缺：详情年份 2009 应一并写上。
	if got := it.Year(); got == nil || *got != 2009 {
		t.Errorf("production_year = %v, want 2009", got)
	}
	if !applyfillFilledHas(filled, "production_year") {
		t.Errorf("filled = %v, want 含 production_year", filled)
	}
	// 落库：SaveItem 脏列回写后，库里能读回同一日期/年份。
	if err := SaveItem(ctx, pool, it); err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	var dbPremiere *time.Time
	var dbYear *int64
	if err := pool.QueryRow(ctx, `SELECT premiere_date, production_year
		FROM emby_items WHERE id=1`).Scan(&dbPremiere, &dbYear); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if dbPremiere == nil || !dbPremiere.Equal(want) {
		t.Errorf("库内 premiere_date = %v, want %v", dbPremiere, want)
	}
	if dbYear == nil || *dbYear != 2009 {
		t.Errorf("库内 production_year = %v, want 2009", dbYear)
	}
}

// 电影：详情含 release_date → 写上。
func TestApplyFillWritesPremiereDateForMovie(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	it := legfixItem(map[string]any{
		"id": int64(2), "item_type": "movie", "name": "搏击俱乐部",
		"tmdb_id": "550",
	})
	f := &Fetched{OK: true, TMDBDetails: map[string]any{
		"id": 550, "title": "搏击俱乐部", "release_date": "1999-10-15",
		"poster_path": "/y.jpg",
	}}
	filled := env.ApplyFill(ctx, pool, it, f, env.detailsFetcher(ctx, it))
	want := time.Date(1999, 10, 15, 0, 0, 0, 0, time.Local)
	if got := it.TimePtr("premiere_date"); got == nil || !got.Equal(want) {
		t.Errorf("premiere_date = %v, want %v", got, want)
	}
	if !applyfillFilledHas(filled, "premiere_date") {
		t.Errorf("filled = %v, want 含 premiere_date", filled)
	}
	if got := it.Year(); got == nil || *got != 1999 {
		t.Errorf("production_year = %v, want 1999", got)
	}
}

// 已有 premiere_date → 不动、filled 里不出现。
func TestApplyFillKeepsExistingPremiereDate(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	existing := time.Date(2019, 7, 26, 0, 0, 0, 0, time.Local)
	it := legfixItem(map[string]any{
		"id": int64(3), "item_type": "series", "name": "黑袍纠察队",
		"tmdb_id":         "76479",
		"production_year": int64(2019),
		"premiere_date":   existing,
	})
	f := &Fetched{OK: true, TMDBDetails: map[string]any{
		"id": 76479, "name": "黑袍纠察队", "first_air_date": "2019-07-26",
		"poster_path": "/x.jpg",
	}}
	filled := env.ApplyFill(ctx, pool, it, f, env.detailsFetcher(ctx, it))
	if got := it.TimePtr("premiere_date"); got == nil || !got.Equal(existing) {
		t.Errorf("premiere_date = %v, want 保持 %v", got, existing)
	}
	if applyfillFilledHas(filled, "premiere_date") {
		t.Errorf("filled = %v, 已有日期时不应含 premiere_date", filled)
	}
	if applyfillFilledHas(filled, "production_year") {
		t.Errorf("filled = %v, 已有年份时不应含 production_year", filled)
	}
	if got := it.Year(); got == nil || *got != 2019 {
		t.Errorf("production_year = %v, want 保持 2019", got)
	}
}

// details 为 nil（乃至 f 为 nil）→ 不 panic、不写。
func TestApplyFillNilDetailsNoPremiereDate(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	it := legfixItem(map[string]any{
		"id": int64(4), "item_type": "series", "name": "无详情剧",
		"tmdb_id": "12345",
	})
	filled := env.ApplyFill(ctx, pool, it, &Fetched{OK: true}, env.detailsFetcher(ctx, it))
	if got := it.TimePtr("premiere_date"); got != nil {
		t.Errorf("无详情时 premiere_date = %v, want nil", got)
	}
	if applyfillFilledHas(filled, "premiere_date") {
		t.Errorf("filled = %v, 无详情时不应含 premiere_date", filled)
	}

	it2 := legfixItem(map[string]any{
		"id": int64(5), "item_type": "movie", "name": "无 fetched 电影",
		"tmdb_id": "550",
	})
	filled2 := env.ApplyFill(ctx, pool, it2, nil, nil)
	if got := it2.TimePtr("premiere_date"); got != nil {
		t.Errorf("f=nil 时 premiere_date = %v, want nil", got)
	}
	if applyfillFilledHas(filled2, "premiere_date") {
		t.Errorf("filled = %v, f=nil 时不应含 premiere_date", filled2)
	}
}

// year：缺失时补、已有时不动（与 FillAirDates 同口径）。
func TestApplyFillYearFillOnlyWhenMissing(t *testing.T) {
	pool := announcedTestPool(t)
	stub := newAnnouncedStubTMDB(t)
	env := legfixEnv(t, pool, stub)
	ctx := context.Background()

	// 缺 year：详情年份 1995 应补上。
	it := legfixItem(map[string]any{
		"id": int64(6), "item_type": "series", "name": "七宗罪",
		"tmdb_id": "807",
	})
	f := &Fetched{OK: true, TMDBDetails: map[string]any{
		"id": 807, "name": "七宗罪", "first_air_date": "1995-09-22",
		"poster_path": "/x.jpg",
	}}
	filled := env.ApplyFill(ctx, pool, it, f, env.detailsFetcher(ctx, it))
	if got := it.Year(); got == nil || *got != 1995 {
		t.Errorf("缺 year 时 production_year = %v, want 1995", got)
	}
	if !applyfillFilledHas(filled, "production_year") {
		t.Errorf("filled = %v, 缺 year 时 want 含 production_year", filled)
	}

	// 已有 year 1999：详情年份 1995 不许覆盖。
	it2 := legfixItem(map[string]any{
		"id": int64(7), "item_type": "movie", "name": "搏击俱乐部",
		"tmdb_id":         "550",
		"production_year": int64(1999),
	})
	f2 := &Fetched{OK: true, TMDBDetails: map[string]any{
		"id": 550, "title": "搏击俱乐部", "release_date": "1995-09-22",
		"poster_path": "/y.jpg",
	}}
	filled2 := env.ApplyFill(ctx, pool, it2, f2, env.detailsFetcher(ctx, it2))
	if got := it2.Year(); got == nil || *got != 1999 {
		t.Errorf("已有 year 时 production_year = %v, want 保持 1999", got)
	}
	if applyfillFilledHas(filled2, "production_year") {
		t.Errorf("filled = %v, 已有 year 时不应含 production_year", filled2)
	}
}
