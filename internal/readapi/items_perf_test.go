package readapi

// 普通分支两段式改造（片库列表性能）的回归钉：
//   - 一期候选查询只许取去重/排序所需的窄列，禁止再把 overview、
//     chapters_json、external_ids 等宽列全量拉回进程（防回退到
//     全量宽行物化——p95 8.7s 的根因）。
//   - dedupKeepIDs 在窄行上的保留口径与全行版逐项一致（海报 >
//     tmdb > 简介 > id 小者；剧集按所属剧去重键 + 季/集号）。

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCandColsNarrow(t *testing.T) {
	cols := candColsAliased("i")
	// 必须包含的窄列；优选输入一期只许 false 占位。
	for _, want := range []string{
		"i.id", "i.library_id", "i.item_type", "i.name",
		"i.production_year", "i.tmdb_id", "i.series_id", "i.season_number",
		"i.episode_number", "false AS has_poster", "false AS has_overview",
	} {
		if !strings.Contains(cols, want) {
			t.Fatalf("候选列缺 %q：%s", want, cols)
		}
	}
	// 禁止出现的宽列与逐行 detoast 表达式：overview/poster 一期
	// 一律不碰（多成员组二期 fillWinnerInputs 才回取）。
	for _, bad := range []string{
		"i.chapters_json", "i.external_ids", "i.file_path",
		"i.drive_file_id", "i.genres", "i.aliases", "i.pinyin_full",
		"i.backdrop_path", "i.overview", "i.poster_path",
		"i.primary_image_url",
	} {
		if strings.Contains(cols, bad) {
			t.Fatalf("候选列混入宽列 %q：%s", bad, cols)
		}
	}
}

func sp(s string) *string { return &s }
func ip(v int64) *int64   { return &v }

// TestCandRowsScanGated 真库验证：一期窄行 has_overview 恒 false
// 占位；二期 fillWinnerInputs 回填后与 TrimSpace 口径一致
// （有正文 = true、NULL/空串/纯空白 = false）。
func TestCandRowsScanGated(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	// 自建最小表，不依赖前序用例遗留的 emby_items schema（id 须有默认
	// 序列，才能走 TEST 里的无 id 插入；旧库可能残留 id 无默认的表）。
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_items CASCADE;
		CREATE TABLE emby_items (
			id bigserial PRIMARY KEY, guid text, library_id bigint,
			item_type text, name text, overview text, production_year bigint,
			tmdb_id text, series_id bigint, season_number bigint, episode_number bigint,
			poster_path text, primary_image_url text);
		INSERT INTO emby_items (guid, library_id, item_type, name) VALUES ('candrow-base', 1, 'movie', 'base');`); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	st := &store{pool: pool}
	var libID int64
	if err := pool.QueryRow(ctx,
		`SELECT library_id FROM emby_items WHERE library_id IS NOT NULL LIMIT 1`).Scan(&libID); err != nil {
		t.Skipf("no fixture library: %v", err)
	}
	tag := fmt.Sprintf("candrow-test-%d", os.Getpid())
	fixtures := []struct {
		suffix   string
		overview *string
		want     bool
	}{
		{"a", sp("正文简介"), true},
		{"b", nil, false},
		{"c", sp(""), false},
		{"d", sp("  \t\n "), false},
	}
	var guids []string
	cleanup := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM emby_items WHERE guid = ANY($1)`, guids)
	}
	defer cleanup()
	for _, f := range fixtures {
		guid := tag + "-" + f.suffix
		guids = append(guids, guid)
		if _, err := pool.Exec(ctx,
			`INSERT INTO emby_items (guid, library_id, item_type, name, overview)
			 VALUES ($1, $2, 'movie', $3, $4)`, guid, libID, tag, f.overview); err != nil {
			t.Fatalf("insert fixture: %v", err)
		}
	}
	rows, err := st.queryCandRows(ctx,
		"SELECT "+candColsAliased("i")+" FROM emby_items i WHERE i.guid = ANY($1) ORDER BY i.id", guids)
	if err != nil {
		t.Fatalf("queryCandRows: %v", err)
	}
	if len(rows) != len(fixtures) {
		t.Fatalf("rows = %d, want %d", len(rows), len(fixtures))
	}
	for i, f := range fixtures {
		if rows[i].HasOverview {
			t.Fatalf("fixture %s: 一期 HasOverview 应为 false 占位", f.suffix)
		}
		_ = f
	}
	// 同名同库无 tmdb 四行同组（多成员组）→ 二期回填真值。
	srv := &Server{store: st}
	_, groups := dedupGroups(rows, nil)
	if err := srv.fillWinnerInputs(ctx, groups); err != nil {
		t.Fatalf("fillWinnerInputs: %v", err)
	}
	for i, f := range fixtures {
		if rows[i].HasOverview != f.want {
			t.Fatalf("fixture %s: 回填 HasOverview = %v, want %v", f.suffix, rows[i].HasOverview, f.want)
		}
		if rows[i].ItemType != "movie" || rows[i].LibraryID == nil || *rows[i].LibraryID != libID {
			t.Fatalf("fixture %s: 窄行字段错位：%+v", f.suffix, rows[i])
		}
	}
}

// BenchmarkDedupKeepIDsLarge 进程侧去重基准：11.8 万窄行
// （对应库 2 递归剧集形态的候选量级）。
func BenchmarkDedupKeepIDsLarge(b *testing.B) {
	const series = 3000
	rows := make([]*candRow, 0, 118000)
	skm := map[int64]string{}
	for s := int64(1); s <= series; s++ {
		skm[s] = fmt.Sprintf("lib2|series|tmdb|%d", 100000+s)
		for e := int64(1); e <= 39; e++ {
			rows = append(rows, &candRow{
				ID: s*1000 + e, LibraryID: ip(2), ItemType: "episode",
				SeriesID: ip(s), SeasonNumber: ip(1), EpisodeNumber: ip(e),
			})
		}
	}
	// 每剧再塞一份同集重复（无海报 vs 有海报）制造去重压力。
	for s := int64(1); s <= series; s++ {
		rows = append(rows, &candRow{
			ID: 9000000 + s, LibraryID: ip(2), ItemType: "episode",
			SeriesID: ip(s), SeasonNumber: ip(1), EpisodeNumber: ip(1),
			HasPoster: true,
		})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		keep := dedupKeepIDs(rows, skm)
		if len(keep) != series*39 {
			b.Fatalf("keep = %d, want %d", len(keep), series*39)
		}
	}
}

func TestDedupKeepIDsCandRows(t *testing.T) {
	// 同 tmdb 的两份电影：有海报的胜出（哪怕 id 更大）。
	rows := []*candRow{
		{ID: 3, LibraryID: ip(2), ItemType: "movie", TmdbID: sp("100"), Name: sp("A")},
		{ID: 5, LibraryID: ip(2), ItemType: "movie", TmdbID: sp("100"), Name: sp("A"), HasPoster: true},
		// 无 tmdb 按名+年去重：有简介的胜出。
		{ID: 9, LibraryID: ip(2), ItemType: "series", Name: sp("剧 X"), ProductionYear: ip(2020), HasOverview: true},
		{ID: 7, LibraryID: ip(2), ItemType: "series", Name: sp("剧 X"), ProductionYear: ip(2020)},
		// 质量全等 → id 小者胜。
		{ID: 21, LibraryID: ip(2), ItemType: "movie", TmdbID: sp("200"), Name: sp("B")},
		{ID: 20, LibraryID: ip(2), ItemType: "movie", TmdbID: sp("200"), Name: sp("B")},
		// 剧集：同剧同季同集只留一份（有海报者），异集号各留。
		{ID: 31, LibraryID: ip(2), ItemType: "episode", SeriesID: ip(9), SeasonNumber: ip(1), EpisodeNumber: ip(1)},
		{ID: 32, LibraryID: ip(2), ItemType: "episode", SeriesID: ip(9), SeasonNumber: ip(1), EpisodeNumber: ip(1), HasPoster: true},
		{ID: 33, LibraryID: ip(2), ItemType: "episode", SeriesID: ip(9), SeasonNumber: ip(1), EpisodeNumber: ip(2)},
		// season 不参与去重，各自保留。
		{ID: 41, LibraryID: ip(2), ItemType: "season", SeriesID: ip(9), SeasonNumber: ip(1)},
	}
	// 系列 9 的去重键（与 rows 中 series 行 9 的键一致形态即可，
	// dedupKeepIDs 只用它拼剧集键）。
	skm := map[int64]string{9: "lib2|series|name|剧x|2020"}
	keep := dedupKeepIDs(rows, skm)
	want := map[int64]bool{5: true, 9: true, 20: true, 32: true, 33: true, 41: true}
	if len(keep) != len(want) {
		t.Fatalf("keep 数量 = %d, want %d: %v", len(keep), len(want), keep)
	}
	for id := range want {
		if !keep[id] {
			t.Fatalf("id %d 应保留，keep=%v", id, keep)
		}
	}
}
