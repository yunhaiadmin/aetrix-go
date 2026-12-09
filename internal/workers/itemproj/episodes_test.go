package itemproj

import (
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/dedup"
)

func spv(s string) *string { return &s }
func ipv(v int64) *int64   { return &v }

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"三体 (2023":  "三体",
		"ＳＡＯ":      "sao", // NFKC 全角转半角 + 小写
		"K-On! 2010": "kon2010",
		"":            "",
		"!!!":         "",
	}
	for in, want := range cases {
		if got := dedup.NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSeriesDedupKey(t *testing.T) {
	lib := int64(2)
	year := int64(2023)
	// tmdb 优先（去空白）。
	if got := seriesDedupKey(&seriesRow{
		LibraryID: &lib, TmdbID: spv(" 12345 "), Name: spv("三体"), ProductionYear: &year,
	}, 1001); got != "lib2|series|tmdb|12345" {
		t.Fatalf("tmdb key: %q", got)
	}
	// 无 tmdb 走归一剧名 + 年份。
	if got := seriesDedupKey(&seriesRow{
		LibraryID: &lib, Name: spv("狂飙"), ProductionYear: &year,
	}, 1002); got != "lib2|series|name|狂飙|2023" {
		t.Fatalf("name key: %q", got)
	}
	// 剧行缺失回 raw。
	if got := seriesDedupKey(nil, 777); got != "__raw__|777" {
		t.Fatalf("missing series key: %q", got)
	}
	// 两键皆空（名归一后为空）回 raw。
	if got := seriesDedupKey(&seriesRow{LibraryID: &lib, Name: spv("!!!")}, 888); got != "__raw__|888" {
		t.Fatalf("empty name key: %q", got)
	}
}

func TestEpisodeGroupKey(t *testing.T) {
	keys := map[int64]string{1001: "lib2|series|tmdb|12345"}
	c := episodeCand{SeriesID: ipv(1001), SeasonNumber: ipv(1), EpisodeNumber: ipv(2)}
	if got := episodeGroupKey(c, keys); got != "episode|lib2|series|tmdb|12345|1|2" {
		t.Fatalf("group key: %q", got)
	}
	// 无剧 + 季集号空 → __raw__|0|0|0。
	if got := episodeGroupKey(episodeCand{}, keys); got != "episode|__raw__|0|0|0" {
		t.Fatalf("raw group key: %q", got)
	}
	// series 不在键表（剧行缺失）→ __raw__|<id>。
	c2 := episodeCand{SeriesID: ipv(9999), SeasonNumber: ipv(3)}
	if got := episodeGroupKey(c2, keys); got != "episode|__raw__|9999|3|0" {
		t.Fatalf("missing series group key: %q", got)
	}
}

func cand(id int64, series, season, episode int64, poster, tmdb, overview bool) episodeCand {
	return episodeCand{
		ID: id, LibraryID: 2,
		SeriesID: &series, SeasonNumber: &season, EpisodeNumber: &episode,
		SortName: spv("x"), HasPoster: poster, HasTmdb: tmdb, HasOverview: overview,
		HasIdentity: true,
	}
}

func TestComputeEpisodeRowsWinner(t *testing.T) {
	keys := map[int64]string{1001: "lib2|series|tmdb|12345"}
	titles := map[int64]string{1001: "santi"}
	cands := []episodeCand{
		cand(2003, 1001, 1, 1, false, false, false),
		cand(2002, 1001, 1, 1, false, true, true),
		cand(2001, 1001, 1, 1, true, false, false), // 海报胜出（压过 tmdb+简介）
		cand(2004, 1001, 1, 2, false, false, false),
		cand(2005, 1001, 1, 2, false, true, false), // tmdb 胜出
		cand(2006, 1001, 1, 3, false, false, true),
		cand(2007, 1001, 1, 3, false, false, false), // 简介胜出方是 2006
	}
	rows := computeEpisodeRows(cands, keys, titles, true)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3: %+v", len(rows), rows)
	}
	wantIDs := []int64{2001, 2005, 2006}
	for i, id := range wantIDs {
		if rows[i].ItemID != id {
			t.Fatalf("row %d = %d, want %d", i, rows[i].ItemID, id)
		}
	}
	// 键正确性：分组键、剧名 title_key、季集号都物化进胜出行。
	r := rows[0]
	if r.SeriesKey != "episode|lib2|series|tmdb|12345|1|1" {
		t.Fatalf("series key: %q", r.SeriesKey)
	}
	if r.SeriesTitleKey != "santi" {
		t.Fatalf("series title key: %q", r.SeriesTitleKey)
	}
	if *r.SeasonNumber != 1 || *r.EpisodeNumber != 1 {
		t.Fatalf("season/episode: %v/%v", r.SeasonNumber, r.EpisodeNumber)
	}
}

func TestComputeEpisodeRowsSameFlagsSmallestID(t *testing.T) {
	keys := map[int64]string{1001: "K"}
	cands := []episodeCand{
		cand(2010, 1001, 1, 1, true, true, true),
		cand(2009, 1001, 1, 1, true, true, true), // 同标记取小 id
	}
	rows := computeEpisodeRows(cands, keys, nil, true)
	if len(rows) != 1 || rows[0].ItemID != 2009 {
		t.Fatalf("rows: %+v", rows)
	}
}

func TestComputeEpisodeRowsMergeOffKeepsAll(t *testing.T) {
	keys := map[int64]string{1001: "K"}
	cands := []episodeCand{
		cand(2001, 1001, 1, 1, true, false, false),
		cand(2002, 1001, 1, 1, false, false, false),
	}
	rows := computeEpisodeRows(cands, keys, nil, false)
	if len(rows) != 2 {
		t.Fatalf("merge off should keep all: %+v", rows)
	}
}

func TestConfigFromEnvShelfGate(t *testing.T) {
	// 缺省开（与 readapi 的 IDENTITY_SHELF_GATE 缺省一致）。
	t.Setenv("IDENTITY_SHELF_GATE", "")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !ConfigFromEnv(cfg).ShelfGate {
		t.Fatal("shelf gate should default on")
	}
	t.Setenv("IDENTITY_SHELF_GATE", "0")
	cfg, err = config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if ConfigFromEnv(cfg).ShelfGate {
		t.Fatal("shelf gate should be off with IDENTITY_SHELF_GATE=0")
	}
}
