package itemproj

import "testing"

// C1 写侧影子（movie/series 全库 SortName 序）纯逻辑钉：
// 成员行全保留（近 C 变体是先过滤后去重，只存赢家无法复现），
// is_winner 只标纯 C 形态（本轮货架门模式下）的赢家。

func msCand(id int64, tmdb string, poster, identity bool) movieSeriesCand {
	c := movieSeriesCand{
		ID: id, LibraryID: 2, ItemType: "movie",
		Name: spv("片"), SortName: spv("pian"),
		HasPoster: poster, HasIdentity: identity,
	}
	if tmdb != "" {
		c.TmdbID = spv(tmdb)
		c.HasTmdb = true
	}
	return c
}

func msRowByID(rows []movieSeriesRow, id int64) movieSeriesRow {
	for _, r := range rows {
		if r.ItemID == id {
			return r
		}
	}
	return movieSeriesRow{ItemID: -1}
}

func TestComputeMovieSeriesRowsKeepsMembersShelfOn(t *testing.T) {
	// 同组三成员：未绑定带海报、绑定无海报、绑定带海报。
	// 货架门开：成员全保留，赢家只在绑定成员里选。
	cands := []movieSeriesCand{
		msCand(101, "t1", true, false),
		msCand(102, "t1", false, true),
		msCand(103, "t1", true, true),
	}
	rows := computeMovieSeriesRows(cands, true, true)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3 members kept: %+v", len(rows), rows)
	}
	if msRowByID(rows, 101).IsWinner || msRowByID(rows, 102).IsWinner ||
		!msRowByID(rows, 103).IsWinner {
		t.Fatalf("shelf-on winner should be 103 only: %+v", rows)
	}
	for _, r := range rows {
		if r.DedupKey != "lib2|movie|tmdb|t1" {
			t.Fatalf("dedup key = %q", r.DedupKey)
		}
	}
	if msRowByID(rows, 101).HasIdentity {
		t.Fatal("unbound member must carry has_identity=false")
	}
}

func TestComputeMovieSeriesRowsShelfOffWinner(t *testing.T) {
	// 货架门关：未绑定成员也参与选主，海报胜出。
	cands := []movieSeriesCand{
		msCand(101, "t1", true, false),
		msCand(102, "t1", false, true),
	}
	rows := computeMovieSeriesRows(cands, true, false)
	if !msRowByID(rows, 101).IsWinner || msRowByID(rows, 102).IsWinner {
		t.Fatalf("shelf-off winner should be 101 only: %+v", rows)
	}
}

func TestComputeMovieSeriesRowsUnboundGroupNoWinnerShelfOn(t *testing.T) {
	rows := computeMovieSeriesRows([]movieSeriesCand{msCand(101, "t1", true, false)}, true, true)
	if len(rows) != 1 || rows[0].IsWinner {
		t.Fatalf("unbound-only group must have no winner shelf-on: %+v", rows)
	}
}

func TestComputeMovieSeriesRowsMergeOffRawKeys(t *testing.T) {
	// merge_same 关：不归一，键为 raw，绑定成员全是赢家。
	cands := []movieSeriesCand{
		msCand(101, "t1", true, true),
		msCand(102, "t1", false, true),
		msCand(103, "t1", false, false),
	}
	rows := computeMovieSeriesRows(cands, false, true)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for _, r := range rows {
		want := "lib2|movie|tmdb|t1"
		if r.DedupKey == want {
			t.Fatalf("merge-off key must be raw, got %q", r.DedupKey)
		}
	}
	if !msRowByID(rows, 101).IsWinner || !msRowByID(rows, 102).IsWinner ||
		msRowByID(rows, 103).IsWinner {
		t.Fatalf("merge-off winners wrong: %+v", rows)
	}
}

func TestComputeMovieSeriesRowsNameKeyAndRawFallback(t *testing.T) {
	year := int64(2023)
	a := msCand(101, "", false, true)
	a.Name, a.ProductionYear = spv("狂飙"), &year
	b := msCand(102, "", false, true)
	b.Name = spv("!!!")
	rows := computeMovieSeriesRows([]movieSeriesCand{a, b}, true, true)
	if got := msRowByID(rows, 101).DedupKey; got != "lib2|movie|name|狂飙|2023" {
		t.Fatalf("name key = %q", got)
	}
	if got := msRowByID(rows, 102).DedupKey; got != "__raw__|102" {
		t.Fatalf("raw key = %q", got)
	}
}

func TestComputeMovieSeriesRowsCarriesProviderAndRankFields(t *testing.T) {
	c := msCand(101, "t1", true, true)
	c.ImdbID, c.TvdbID = spv("tt9"), spv("tv7")
	c.HasOverview = true
	c.SortName = nil
	rows := computeMovieSeriesRows([]movieSeriesCand{c}, true, true)
	r := rows[0]
	if r.TmdbID == nil || *r.TmdbID != "t1" || r.ImdbID == nil || *r.ImdbID != "tt9" ||
		r.TvdbID == nil || *r.TvdbID != "tv7" {
		t.Fatalf("provider ids not carried: %+v", r)
	}
	if !r.HasPoster || !r.HasTmdb || !r.HasOverview || !r.HasIdentity || !r.IsWinner {
		t.Fatalf("rank/identity flags wrong: %+v", r)
	}
	if r.SortName != nil {
		t.Fatalf("NULL sort_name must stay NULL: %+v", r)
	}
	if r.ItemType != "movie" || r.LibraryID != 2 {
		t.Fatalf("type/lib wrong: %+v", r)
	}
}

func TestEqualMovieSeriesRowDirtyFields(t *testing.T) {
	base := computeMovieSeriesRows([]movieSeriesCand{msCand(101, "t1", true, true)}, true, true)[0]
	if !equalMovieSeriesRow(base, base) {
		t.Fatal("identical rows must be equal")
	}
	mut := base
	mut.SortName = spv("zzz")
	if equalMovieSeriesRow(base, mut) {
		t.Fatal("sort_name change must be dirty")
	}
	mut = base
	mut.ImdbID = spv("tt1")
	if equalMovieSeriesRow(base, mut) {
		t.Fatal("imdb change must be dirty")
	}
	mut = base
	mut.IsWinner = false
	if equalMovieSeriesRow(base, mut) {
		t.Fatal("winner flip must be dirty")
	}
	mut = base
	mut.HasIdentity = false
	if equalMovieSeriesRow(base, mut) {
		t.Fatal("identity change must be dirty")
	}
	mut = base
	mut.DedupKey = "lib2|movie|tmdb|t2"
	if equalMovieSeriesRow(base, mut) {
		t.Fatal("dedup key change must be dirty")
	}
}
