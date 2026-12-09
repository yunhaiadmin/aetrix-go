package readapi

// 浏览投影 PR-1 等价测试（真库，MB_TEST_DATABASE_URL 门控）：
// 构建输出 vs live dedupPrimaryIDs 在同一夹具库上的代表 id 全集
// 逐字等价（含总数），覆盖货架门开／关、merge_same 开／关、未绑
// 定组、无键组、跨库同片、删行／合并行／隐藏行／占位行。
// live 侧直接调 dedupPrimaryIDs（queryItems 普通分支的去重实
// 现），候选集按 queryItems 的 WHERE 口径在 Go 侧过滤（未隐藏／
// 未软删／非占位行／门开时 has_identity）；构建侧走
// browseproj.BuildFull 的 SQL 候选。两边输入同一夹具，输出必须
// 逐字相等。
//
// 文件分歧探针：A 有文件无海报（id 100）、B 无文件有海报
// （id 101）——live 与构建都必须选 101；选 100 即 pickPrimary
// 的答案，是错的。

import (
	"context"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/browseproj"
)

const browseEquivDDL = `
DROP TABLE IF EXISTS emby_browse_projection, emby_browse_projection_dirty,
	emby_browse_projection_state, emby_browse_projection_staging,
	emby_items, emby_libraries, system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text);`

func browseEquivPool(t *testing.T) *pgxpool.Pool {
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
	for _, stmt := range []string{
		browseEquivDDL, latestTestItemsDDL, projTestLibDDL,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	if err := browseproj.EnsureTables(ctx, pool); err != nil {
		t.Fatalf("ensure tables: %v", err)
	}
	return pool
}

type equivRow struct {
	id, lib   int64
	typ, name string
	year      *int64
	tmdb      *string
	poster    *string
	file      *string
	overview  *string
	identity  *bool
	hidden    bool
	merged    *int64
	deleted   bool
	announced bool
}

func equivFixture(t *testing.T, pool *pgxpool.Pool) []equivRow {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_libraries
			(id, guid, name, is_enabled, is_virtual, kind, sort_order, merge_same, enable_merge)
		VALUES (2, 'lib2-guid', '电影', true, false, '', 1, true, false),
		       (3, 'lib3-guid', '剧集', true, false, '', 2, false, false),
		       (4, 'lib4-guid', '停用库', false, false, '', 3, true, false)`); err != nil {
		t.Fatalf("libs: %v", err)
	}
	rows := []equivRow{
		{100, 2, "movie", "分歧片", intp64(2024), strptr("9001"), nil, strptr("/f/100.mkv"), strptr("简介"), boolp(true), false, nil, false, false},
		{101, 2, "movie", "分歧片", intp64(2024), strptr("9001"), strptr("/p/101.jpg"), nil, nil, boolp(true), false, nil, false, false},
		{110, 2, "movie", "胜者", intp64(2020), strptr("9002"), strptr("/p/110.jpg"), strptr("/f/110.mkv"), strptr("简介"), boolp(true), false, nil, false, false},
		{111, 2, "movie", "胜者", intp64(2020), strptr("9002"), nil, nil, nil, boolp(true), false, nil, false, false},
		{112, 2, "movie", "胜者", intp64(2020), strptr("9002"), nil, nil, strptr("简介"), boolp(true), false, nil, false, false},
		{120, 2, "series", "无键名片", intp64(2022), nil, nil, nil, nil, boolp(true), false, nil, false, false},
		{121, 2, "series", "无键名片", intp64(2022), nil, strptr("/p/121.jpg"), nil, strptr("简介"), boolp(true), false, nil, false, false},
		{130, 2, "movie", "", nil, nil, nil, nil, nil, boolp(true), false, nil, false, false},
		{140, 2, "movie", "未绑定片", intp64(2021), strptr("9006"), strptr("/p/140.jpg"), nil, strptr("简介"), boolp(false), false, nil, false, false},
		{150, 2, "movie", "跨库片", intp64(2019), strptr("9003"), strptr("/p/150.jpg"), nil, nil, boolp(true), false, nil, false, false},
		{151, 3, "movie", "跨库片", intp64(2019), strptr("9003"), nil, nil, strptr("简介"), boolp(true), false, nil, false, false},
		{160, 2, "movie", "胜者", intp64(2020), strptr("9002"), nil, nil, nil, boolp(true), false, intp64(110), false, false},
		{161, 2, "movie", "合并胜者", intp64(2023), strptr("9004"), strptr("/p/161.jpg"), nil, nil, boolp(true), false, intp64(162), false, false},
		{162, 2, "movie", "合并胜者", intp64(2023), strptr("9004"), nil, nil, nil, boolp(true), false, nil, false, false},
		{170, 2, "movie", "隐藏片", intp64(2020), strptr("9005"), strptr("/p/170.jpg"), nil, nil, boolp(true), true, nil, false, false},
		{171, 2, "movie", "软删片", intp64(2020), strptr("9005"), strptr("/p/171.jpg"), nil, nil, boolp(true), false, nil, true, false},
		{172, 2, "movie", "占位片", intp64(2020), strptr("9005"), strptr("/p/172.jpg"), nil, nil, boolp(true), false, nil, false, true},
		{173, 2, "movie", "正常片", intp64(2020), strptr("9005"), nil, nil, strptr("简介"), boolp(true), false, nil, false, false},
		{180, 2, "movie", "Banana", intp64(2020), strptr("9010"), nil, nil, nil, boolp(true), false, nil, false, false},
		{181, 2, "movie", "apple", nil, strptr("9011"), nil, nil, nil, boolp(true), false, nil, false, false},
		{182, 2, "movie", "香蕉", intp64(2021), strptr("9012"), nil, nil, nil, boolp(true), false, nil, false, false},
		{200, 3, "series", "关库剧", intp64(2021), strptr("9013"), strptr("/p/200.jpg"), nil, nil, boolp(true), false, nil, false, false},
		{201, 3, "series", "关库剧", intp64(2021), strptr("9013"), nil, nil, strptr("简介"), boolp(true), false, nil, false, false},
		{202, 3, "series", "关库剧", intp64(2021), strptr("9013"), nil, nil, nil, boolp(true), false, intp64(200), false, false},
	}
	for _, r := range rows {
		var deleted any
		if r.deleted {
			deleted = time.Now()
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_items
			  (id, guid, library_id, item_type, name, production_year,
			   tmdb_id, poster_path, file_path, overview, has_identity,
			   is_hidden, merged_into_id, deleted_at, is_announced)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
			r.id, "g"+itoa(r.id), r.lib, r.typ, r.name, r.year, r.tmdb,
			r.poster, r.file, r.overview, r.identity, r.hidden,
			r.merged, deleted, r.announced); err != nil {
			t.Fatalf("seed %d: %v", r.id, err)
		}
	}
	return rows
}

func intp64(n int64) *int64 { return &n }
func boolp(b bool) *bool    { return &b }
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// liveIDs 按 queryItems 候选口径过滤夹具行、调 live
// dedupPrimaryIDs，返回一库代表 id（升序）。
func liveIDs(t *testing.T, srv *Server, rows []equivRow, libID int64, gate bool) []int64 {
	t.Helper()
	var cands []*candRow
	for _, r := range rows {
		if r.lib != libID || (r.typ != "movie" && r.typ != "series") {
			continue
		}
		if r.hidden || r.deleted || r.announced {
			continue
		}
		if gate && (r.identity == nil || !*r.identity) {
			continue
		}
		lib := r.lib
		cands = append(cands, &candRow{
			ID:              r.id,
			LibraryID:       &lib,
			ItemType:        r.typ,
			Name:            &r.name,
			ProductionYear:  r.year,
			TmdbID:          r.tmdb,
			PosterPath:      r.poster,
			PrimaryImageURL: nil,
			HasOverview:     r.overview != nil && strings.TrimSpace(*r.overview) != "",
		})
	}
	got, err := srv.dedupPrimaryIDs(context.Background(), cands)
	if err != nil {
		t.Fatalf("dedupPrimaryIDs lib %d: %v", libID, err)
	}
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	return got
}

func buildIDs(t *testing.T, pool *pgxpool.Pool, libID int64) []int64 {
	t.Helper()
	ctx := context.Background()
	st, ok, err := browseproj.ReadState(ctx, pool, libID)
	if err != nil || !ok {
		t.Fatalf("state lib %d: ok=%v err=%v", libID, ok, err)
	}
	rows, err := browseproj.ReadProjectionRows(ctx, pool, libID, st.Gen)
	if err != nil {
		t.Fatalf("proj rows lib %d: %v", libID, err)
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ItemID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func equalBrowseIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestBrowseProjectionEquivalence(t *testing.T) {
	pool := browseEquivPool(t)
	rows := equivFixture(t, pool)
	ctx := context.Background()

	for _, tc := range []struct {
		gate    bool
		gateEnv string
		want2   []int64
		want3   []int64
	}{
		{true, "1",
			[]int64{101, 110, 121, 130, 150, 161, 173, 180, 181, 182},
			[]int64{151, 200, 201}},
		{false, "0",
			[]int64{101, 110, 121, 130, 140, 150, 161, 173, 180, 181, 182},
			[]int64{151, 200, 201}},
	} {
		if _, err := browseproj.BuildFull(ctx, pool, tc.gate); err != nil {
			t.Fatalf("BuildFull gate=%v: %v", tc.gate, err)
		}
		srv := projServer(t, pool, "", tc.gateEnv)
		for _, lib := range []struct {
			id   int64
			want []int64
		}{
			{2, tc.want2},
			{3, tc.want3},
		} {
			gotBuild := buildIDs(t, pool, lib.id)
			gotLive := liveIDs(t, srv, rows, lib.id, tc.gate)
			if !equalBrowseIDs(gotBuild, gotLive) {
				t.Fatalf("gate=%v 库 %d：构建 %v != live %v",
					tc.gate, lib.id, gotBuild, gotLive)
			}
			if !equalBrowseIDs(gotBuild, lib.want) {
				t.Fatalf("gate=%v 库 %d：构建 %v != 预期 %v",
					tc.gate, lib.id, gotBuild, lib.want)
			}
		}
		// 文件分歧探针：live 与构建都必须选 101、不选 100。
		live2 := liveIDs(t, srv, rows, 2, tc.gate)
		build2 := buildIDs(t, pool, 2)
		for _, ids := range [][]int64{live2, build2} {
			has100, has101 := false, false
			for _, id := range ids {
				if id == 100 {
					has100 = true
				}
				if id == 101 {
					has101 = true
				}
			}
			if has100 || !has101 {
				t.Fatalf("gate=%v 文件分歧组：ids=%v（live/构建须含 101、不含 100）", tc.gate, ids)
			}
		}
	}

	// 停用库 4：无状态行、无投影行。
	if _, ok, _ := browseproj.ReadState(ctx, pool, 4); ok {
		t.Fatalf("停用库 4 不应有状态行")
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM emby_browse_projection WHERE library_id = 4`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("停用库 4 投影行 = %d err=%v want 0", n, err)
	}
}
