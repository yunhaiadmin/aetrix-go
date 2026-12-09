package browseproj

// 浏览投影 PR-1 回归（真库，MB_TEST_DATABASE_URL 门控）：
//   - DDL 幂等、算法版本键缺省与补种；
//   - 文件分歧夹具（A 有文件无海报 id 100、B 无文件有海报 id 101）
//     必须选 101（queryItems 语义；pickPrimary 会选 100）；
//   - 货架门开／关、merge_same 开／关、未绑定组、无键组、跨库同片、
//     删行／合并行／隐藏行／占位行、深页排序键；
//   - 构建幂等、覆盖校验 pure 函数、失败时 live 原样保留；
//   - 投影行不含任何 user 维度字段；对账标记差异组。
// 与 live dedupPrimaryIDs 的逐字对拍在
// internal/readapi/browseproj_equiv_test.go（能直接调 live 函数）。

import (
	"context"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const browseTestDDL = `
DROP TABLE IF EXISTS emby_browse_projection, emby_browse_projection_dirty,
	emby_browse_projection_state, emby_browse_projection_staging,
	emby_items, emby_libraries, system_configs;
CREATE TABLE emby_libraries (
	id bigint PRIMARY KEY, guid text, name text, is_enabled boolean,
	is_virtual boolean, merge_same boolean, enable_merge boolean);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, library_id bigint, item_type text,
	name text, production_year bigint, tmdb_id text, imdb_id text,
	external_ids text, poster_path text, primary_image_url text,
	file_path text, overview text, has_identity boolean,
	is_hidden boolean NOT NULL DEFAULT false,
	merged_into_id bigint, deleted_at timestamptz,
	is_announced boolean NOT NULL DEFAULT false);
CREATE TABLE system_configs (key text PRIMARY KEY, value text);
INSERT INTO emby_libraries (id, guid, name, is_enabled, is_virtual, merge_same, enable_merge)
VALUES (2, 'lib2-guid', '电影', true, false, true, false),
       (3, 'lib3-guid', '剧集', true, false, false, false),
       (4, 'lib4-guid', '停用库', false, false, true, false);
`

func browseTestPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, browseTestDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := EnsureTables(ctx, pool); err != nil {
		t.Fatalf("ensure tables: %v", err)
	}
	return pool
}

func strp(s string) *string { return &s }
func intp(n int64) *int64   { return &n }

// browseFixture 灌夹具（库 2 merge_same 开、库 3 merge_same 关）：
//   - 100/101 文件分歧组（同 tmdb 9001）：100 有文件无海报、101 无文件有海报；
//   - 110/111/112 同 tmdb 9002：110 有海报＋tmdb（胜）、111 只有 tmdb、112 只有简介；
//   - 120/121 同名同年无 tmdb（name 键）：121 海报胜；
//   - 130 无键组（名空、无 tmdb）：独占 __raw__|130；
//   - 140 未绑定组（无身份）：门开时排除、门关时入选；
//   - 150/151 跨库同片（tmdb 9003 在库 2 与库 3 各一）：两库各留代表；
//   - 160 合并行（merged_into_id=110）：开库里不胜出（111/110 在组里，110 胜）；
//     161 合并行且有海报、162 未合并无海报（同 tmdb 9004）：live 语义下 161 当选；
//   - 170 隐藏行、171 软删行、172 占位行（同 tmdb 9005 各一，另 173 正常行当选）；
//   - 180/181/182 深页排序组：名分别为 Banana / apple / 香蕉，年 2020/NULL/2021。
func browseFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	type row struct {
		id, lib   int64
		typ, name string
		year      *int64
		tmdb      *string
		poster    *string
		file      *string
		overview  *string
		identity  bool
		hidden    bool
		merged    *int64
		deleted   bool
		announced bool
	}
	rows := []row{
		{100, 2, "movie", "分歧片", intp(2024), strp("9001"), nil, strp("/f/100.mkv"), strp("简介"), true, false, nil, false, false},
		{101, 2, "movie", "分歧片", intp(2024), strp("9001"), strp("/p/101.jpg"), nil, nil, true, false, nil, false, false},
		{110, 2, "movie", "胜者", intp(2020), strp("9002"), strp("/p/110.jpg"), strp("/f/110.mkv"), strp("简介"), true, false, nil, false, false},
		{111, 2, "movie", "胜者", intp(2020), strp("9002"), nil, nil, nil, true, false, nil, false, false},
		{112, 2, "movie", "胜者", intp(2020), strp("9002"), nil, nil, strp("简介"), true, false, nil, false, false},
		{120, 2, "series", "无键名片", intp(2022), nil, nil, nil, nil, true, false, nil, false, false},
		{121, 2, "series", "无键名片", intp(2022), nil, strp("/p/121.jpg"), nil, strp("简介"), true, false, nil, false, false},
		{130, 2, "movie", "", nil, nil, nil, nil, nil, true, false, nil, false, false},
		{140, 2, "movie", "未绑定片", intp(2021), strp("9006"), strp("/p/140.jpg"), nil, strp("简介"), false, false, nil, false, false},
		{150, 2, "movie", "跨库片", intp(2019), strp("9003"), strp("/p/150.jpg"), nil, nil, true, false, nil, false, false},
		{151, 3, "movie", "跨库片", intp(2019), strp("9003"), nil, nil, strp("简介"), true, false, nil, false, false},
		{160, 2, "movie", "胜者", intp(2020), strp("9002"), nil, nil, nil, true, false, intp(110), false, false},
		{161, 2, "movie", "合并胜者", intp(2023), strp("9004"), strp("/p/161.jpg"), nil, nil, true, false, intp(162), false, false},
		{162, 2, "movie", "合并胜者", intp(2023), strp("9004"), nil, nil, nil, true, false, nil, false, false},
		{170, 2, "movie", "隐藏片", intp(2020), strp("9005"), strp("/p/170.jpg"), nil, nil, true, true, nil, false, false},
		{171, 2, "movie", "软删片", intp(2020), strp("9005"), strp("/p/171.jpg"), nil, nil, true, false, nil, true, false},
		{172, 2, "movie", "占位片", intp(2020), strp("9005"), strp("/p/172.jpg"), nil, nil, true, false, nil, false, true},
		{173, 2, "movie", "正常片", intp(2020), strp("9005"), nil, nil, strp("简介"), true, false, nil, false, false},
		{180, 2, "movie", "Banana", intp(2020), strp("9010"), nil, nil, nil, true, false, nil, false, false},
		{181, 2, "movie", "apple", nil, strp("9011"), nil, nil, nil, true, false, nil, false, false},
		{182, 2, "movie", "香蕉", intp(2021), strp("9012"), nil, nil, nil, true, false, nil, false, false},
		// 库 3（merge_same 关）：同 tmdb 9013 双副本全保留；合并行 202 剔除。
		{200, 3, "series", "关库剧", intp(2021), strp("9013"), strp("/p/200.jpg"), nil, nil, true, false, nil, false, false},
		{201, 3, "series", "关库剧", intp(2021), strp("9013"), nil, nil, strp("简介"), true, false, nil, false, false},
		{202, 3, "series", "关库剧", intp(2021), strp("9013"), nil, nil, nil, true, false, intp(200), false, false},
	}
	for _, r := range rows {
		var deleted any
		if r.deleted {
			deleted = time.Now()
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_items
			  (id, library_id, item_type, name, production_year, tmdb_id,
			   poster_path, file_path, overview, has_identity, is_hidden,
			   merged_into_id, deleted_at, is_announced)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			r.id, r.lib, r.typ, r.name, r.year, r.tmdb, r.poster,
			r.file, r.overview, r.identity, r.hidden, r.merged,
			deleted, r.announced); err != nil {
			t.Fatalf("seed %d: %v", r.id, err)
		}
	}
}

func projIDs(t *testing.T, pool *pgxpool.Pool, libID int64) []int64 {
	t.Helper()
	ctx := context.Background()
	st, ok, err := ReadState(ctx, pool, libID)
	if err != nil || !ok {
		t.Fatalf("state lib %d: ok=%v err=%v", libID, ok, err)
	}
	rows, err := ReadProjectionRows(ctx, pool, libID, st.Gen)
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

func equalIDs(a, b []int64) bool {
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

func TestEnsureTablesIdempotent(t *testing.T) {
	pool := browseTestPool(t)
	ctx := context.Background()
	if err := EnsureTables(ctx, pool); err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	var n int
	for _, tbl := range []string{"emby_browse_projection", "emby_browse_projection_dirty",
		"emby_browse_projection_state", "emby_browse_projection_staging"} {
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM information_schema.tables
			 WHERE table_schema = 'public' AND table_name = $1`, tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s: n=%d err=%v", tbl, n, err)
		}
	}
	// 投影行不含任何 user 维度字段（设计 §5 第 4 条，表结构部分）。
	rows, err := pool.Query(ctx, `
		SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = 'public'
		  AND table_name LIKE 'emby_browse_projection%'`)
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var tbl, col string
		if err := rows.Scan(&tbl, &col); err != nil {
			t.Fatalf("scan columns: %v", err)
		}
		switch col {
		case "user_id", "web_user_id", "user_data", "token", "user_guid":
			t.Fatalf("投影表 %s 含 user 维度字段 %s", tbl, col)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("columns err: %v", err)
	}
}

func TestAlgoVersionKey(t *testing.T) {
	pool := browseTestPool(t)
	ctx := context.Background()
	v, err := ReadAlgoVersion(ctx, pool)
	if err != nil || v != DefaultAlgoVersion {
		t.Fatalf("缺省版本 = %d,%v want %d", v, err, DefaultAlgoVersion)
	}
	if err := EnsureAlgoVersion(ctx, pool); err != nil {
		t.Fatalf("ensure key: %v", err)
	}
	v, _ = ReadAlgoVersion(ctx, pool)
	if v != 1 {
		t.Fatalf("补种后版本 = %d want 1", v)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE system_configs SET value = 'x' WHERE key = $1`, AlgoVersionKey); err != nil {
		t.Fatalf("poison key: %v", err)
	}
	v, _ = ReadAlgoVersion(ctx, pool)
	if v != DefaultAlgoVersion {
		t.Fatalf("非法值回落 = %d want %d", v, DefaultAlgoVersion)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE system_configs SET value = '3' WHERE key = $1`, AlgoVersionKey); err != nil {
		t.Fatalf("bump key: %v", err)
	}
	v, _ = ReadAlgoVersion(ctx, pool)
	if v != 3 {
		t.Fatalf("升版后 = %d want 3", v)
	}
	// 补种不改写存量。
	if err := EnsureAlgoVersion(ctx, pool); err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	v, _ = ReadAlgoVersion(ctx, pool)
	if v != 3 {
		t.Fatalf("补种改写存量 = %d want 3", v)
	}
}

func TestBuildFullFileDivergence(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	stats, err := BuildFull(ctx, pool, true)
	if err != nil {
		t.Fatalf("BuildFull gate-on: %v", err)
	}
	if stats.Libraries != 2 || stats.Rows != 13 {
		t.Fatalf("stats = %+v want 2 库 13 行", stats)
	}
	// 硬门：文件分歧组必须选 101（有海报、无文件），不是 100。
	got2 := projIDs(t, pool, 2)
	want2 := []int64{101, 110, 121, 130, 150, 161, 173, 180, 181, 182}
	if !equalIDs(got2, want2) {
		t.Fatalf("库 2 代表 = %v want %v", got2, want2)
	}
	if got2[0] == 100 {
		t.Fatalf("文件分歧组选了 100（pickPrimary 答案），want 101")
	}
	// 库 3（merge_same 关）：同组双副本全保留、合并行剔除；跨库同片各留代表。
	got3 := projIDs(t, pool, 3)
	want3 := []int64{151, 200, 201}
	if !equalIDs(got3, want3) {
		t.Fatalf("库 3 代表 = %v want %v", got3, want3)
	}
	// 键物化正确：分歧组键、名键组、无键组、关库 __raw__ 键。
	var key string
	if err := pool.QueryRow(ctx,
		`SELECT dedup_key FROM emby_browse_projection WHERE item_id = 101`).Scan(&key); err != nil || key != "lib2|movie|tmdb|9001" {
		t.Fatalf("101 key = %q err=%v", key, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT dedup_key FROM emby_browse_projection WHERE item_id = 130`).Scan(&key); err != nil || key != "__raw__|130" {
		t.Fatalf("130 key = %q err=%v", key, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT dedup_key FROM emby_browse_projection WHERE item_id = 200`).Scan(&key); err != nil || key != "__raw__|200" {
		t.Fatalf("200 key = %q err=%v", key, err)
	}
	// 状态行：行数／门模式／算法版本／gen。
	st, ok, _ := ReadState(ctx, pool, 2)
	if !ok || st.RowCount != 10 || !st.ShelfGate || st.AlgoVersion != 1 || st.Gen != 1 {
		t.Fatalf("state lib2 = %+v ok=%v", st, ok)
	}
	// title_key 是 pinyin 全拼：香蕉 → xiangjiao。
	var tk string
	if err := pool.QueryRow(ctx,
		`SELECT title_key FROM emby_browse_projection WHERE item_id = 182`).Scan(&tk); err != nil || tk != "xiangjiao" {
		t.Fatalf("182 title_key = %q err=%v want xiangjiao", tk, err)
	}
}

func TestBuildFullGateOff(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	if _, err := BuildFull(ctx, pool, false); err != nil {
		t.Fatalf("BuildFull gate-off: %v", err)
	}
	// 门关：未绑定组 140 入选；其余与门开一致。
	got2 := projIDs(t, pool, 2)
	want2 := []int64{101, 110, 121, 130, 140, 150, 161, 173, 180, 181, 182}
	if !equalIDs(got2, want2) {
		t.Fatalf("门关库 2 代表 = %v want %v", got2, want2)
	}
	st, _, _ := ReadState(ctx, pool, 2)
	if st.ShelfGate {
		t.Fatalf("门关构建的状态行 shelf_gate=true，want false")
	}
}

// TestBuildFullIsBoundFromHasIdentity 钉死 is_bound 取 has_identity
// 物化列、不重算（设计 §3.1）：门关构建里——
//   - 140：tmdb 有值（9006）但 has_identity=false → is_bound 须 false；
//   - 130：无 tmdb/imdb/external 但 has_identity=true → is_bound 须 true；
//   - 101：tmdb 有值且 has_identity=true → is_bound 须 true（对照）。
//
// 门开时 140 进不了候选，故断言放门关构建里做。
func TestBuildFullIsBoundFromHasIdentity(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	if _, err := BuildFull(ctx, pool, false); err != nil {
		t.Fatalf("BuildFull gate-off: %v", err)
	}
	bound := func(id int64) bool {
		t.Helper()
		var b bool
		if err := pool.QueryRow(ctx,
			`SELECT is_bound FROM emby_browse_projection WHERE item_id = $1`, id).Scan(&b); err != nil {
			t.Fatalf("is_bound %d: %v", id, err)
		}
		return b
	}
	if bound(140) {
		t.Fatalf("140 is_bound=true want false（tmdb 有值但 has_identity=false）")
	}
	if !bound(130) {
		t.Fatalf("130 is_bound=false want true（无身份字段但 has_identity=true）")
	}
	if !bound(101) {
		t.Fatalf("101 is_bound=false want true（tmdb 有值且 has_identity=true）")
	}
}

// TestReadStateDBErrorSurfaced 钉死 ReadState 只把 ErrNoRows 当无行：
// 已关连接池调 ReadState 须返回错误而非 ok=false（真 DB 错不许
// 被当成“无状态行”，否则对账会把整库报缺失并全库打脏）。
func TestReadStateDBErrorSurfaced(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	pool.Close()
	_, ok, err := ReadState(ctx, pool, 2)
	if err == nil {
		t.Fatalf("已关连接池的 ReadState 回 err=nil ok=%v，want 错误原样返回", ok)
	}
	if ok {
		t.Fatalf("已关连接池的 ReadState 回 ok=true，want false")
	}
}

func TestBuildFullSortKeys(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	if _, err := BuildFull(ctx, pool, true); err != nil {
		t.Fatalf("BuildFull: %v", err)
	}
	// title 序：按 (title_key, item_id)——apple < banana < xiangjiao…；
	// 全库 title 序只断言 180/181/182 三者相对次序。
	rows, err := pool.Query(ctx, `
		SELECT item_id FROM emby_browse_projection
		WHERE library_id = 2 AND item_id IN (180,181,182)
		ORDER BY title_key ASC, item_id ASC`)
	if err != nil {
		t.Fatalf("title order: %v", err)
	}
	var titleOrder []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan: %v", err)
		}
		titleOrder = append(titleOrder, id)
	}
	rows.Close()
	if !equalIDs(titleOrder, []int64{181, 180, 182}) {
		t.Fatalf("title 序 = %v want [181 apple 180 banana 182 香蕉]", titleOrder)
	}
	// 年份序：year_key DESC NULLS LAST, item_id——2021(182) > 2020(180) > NULL(181)。
	rows, err = pool.Query(ctx, `
		SELECT item_id FROM emby_browse_projection
		WHERE library_id = 2 AND item_id IN (180,181,182)
		ORDER BY year_key DESC NULLS LAST, item_id ASC`)
	if err != nil {
		t.Fatalf("year order: %v", err)
	}
	var yearOrder []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan: %v", err)
		}
		yearOrder = append(yearOrder, id)
	}
	rows.Close()
	if !equalIDs(yearOrder, []int64{182, 180, 181}) {
		t.Fatalf("年份序 = %v want [182 2021, 180 2020, 181 NULL]", yearOrder)
	}
}

func TestBuildFullIdempotent(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	s1, err := BuildFull(ctx, pool, true)
	if err != nil {
		t.Fatalf("build 1: %v", err)
	}
	before := projIDs(t, pool, 2)
	s2, err := BuildFull(ctx, pool, true)
	if err != nil {
		t.Fatalf("build 2: %v", err)
	}
	after := projIDs(t, pool, 2)
	if !equalIDs(before, after) {
		t.Fatalf("重复构建代表变了：%v -> %v", before, after)
	}
	if s1.Rows != s2.Rows {
		t.Fatalf("重复构建行数变了：%d -> %d", s1.Rows, s2.Rows)
	}
	// gen 依设计每轮 +1（行集一致、代际推进）。
	st, _, _ := ReadState(ctx, pool, 2)
	if st.Gen != 2 {
		t.Fatalf("二轮 gen = %d want 2", st.Gen)
	}
	// 旧代行已清：投影表里只有 gen=2 的行。
	var oldGen int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM emby_browse_projection WHERE gen <> 2`).Scan(&oldGen); err != nil || oldGen != 0 {
		t.Fatalf("旧代残留 = %d err=%v", oldGen, err)
	}
}

func TestCheckCoverageMismatch(t *testing.T) {
	// 覆盖校验 pure 部分：行数不等必须报错。
	ctx := context.Background()
	pool := browseTestPool(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `TRUNCATE emby_browse_projection_staging`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO emby_browse_projection_staging
		  (library_id, dedup_key, item_id, item_type, title_key, computed_at, gen)
		VALUES (2, 'lib2|movie|tmdb|1', 1, 'movie', 'a', NOW(), 1)`); err != nil {
		t.Fatalf("insert staging: %v", err)
	}
	want := map[int64][]ProjectionRow{2: {
		{LibraryID: 2, DedupKey: "lib2|movie|tmdb|1", ItemID: 1},
		{LibraryID: 2, DedupKey: "lib2|movie|tmdb|2", ItemID: 2},
	}}
	if err := checkCoverage(ctx, tx, want); err == nil {
		t.Fatalf("staging 1 行 vs 预期 2 行，checkCoverage 未报错")
	}
	if err := checkCoverage(ctx, tx, map[int64][]ProjectionRow{2: {
		{LibraryID: 2, DedupKey: "lib2|movie|tmdb|1", ItemID: 1},
	}}); err != nil {
		t.Fatalf("行数一致时 checkCoverage 报错：%v", err)
	}
}

func TestBuildFullFailureKeepsLive(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	if _, err := BuildFull(ctx, pool, true); err != nil {
		t.Fatalf("build 1: %v", err)
	}
	before := projIDs(t, pool, 2)
	// 毁掉目标库表，让构建在取库阶段失败；live 行必须原样保留。
	if _, err := pool.Exec(ctx, `DROP TABLE emby_libraries`); err != nil {
		t.Fatalf("drop libs: %v", err)
	}
	if _, err := BuildFull(ctx, pool, true); err == nil {
		t.Fatalf("取库失败的构建未报错")
	}
	after := projIDs(t, pool, 2)
	if !equalIDs(before, after) {
		t.Fatalf("失败构建改动了 live：%v -> %v", before, after)
	}
}

func TestReconcileLibrary(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	if _, err := BuildFull(ctx, pool, true); err != nil {
		t.Fatalf("build: %v", err)
	}
	// 干净时对账零差异、零打脏。
	rep, err := ReconcileLibrary(ctx, pool, 2, true, 50, true)
	if err != nil {
		t.Fatalf("reconcile clean: %v", err)
	}
	if rep.LiveCount != 10 || rep.ProjCount != 10 || len(rep.MissingIDs) != 0 ||
		len(rep.ExtraIDs) != 0 || rep.SampleMismatches != 0 || rep.MarkedDirty != 0 {
		t.Fatalf("干净对账报告异常：%+v", rep)
	}
	// 篡改：删投影行 110、改 121 的 title_key、插多余行 999。
	if _, err := pool.Exec(ctx, `
		DELETE FROM emby_browse_projection WHERE item_id = 110;
		UPDATE emby_browse_projection SET title_key = 'bogus' WHERE item_id = 121;
		INSERT INTO emby_browse_projection
		  (library_id, dedup_key, item_id, item_type, title_key, computed_at, gen)
		VALUES (2, 'lib2|movie|tmdb|9999', 999, 'movie', 'ghost', NOW(), 1)`); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	rep, err = ReconcileLibrary(ctx, pool, 2, true, 50, true)
	if err != nil {
		t.Fatalf("reconcile dirty: %v", err)
	}
	if !equalIDs(rep.MissingIDs, []int64{110}) {
		t.Fatalf("MissingIDs = %v want [110]", rep.MissingIDs)
	}
	if !equalIDs(rep.ExtraIDs, []int64{999}) {
		t.Fatalf("ExtraIDs = %v want [999]", rep.ExtraIDs)
	}
	if rep.SampleMismatches != 1 {
		t.Fatalf("SampleMismatches = %d want 1（121 键被改）", rep.SampleMismatches)
	}
	// 差异组已打脏：110 组（110/111/112/160）＋121 组（120/121
	// 同组，整组打脏）＋999。
	var dirty []int64
	rows, err := pool.Query(ctx,
		`SELECT item_id FROM emby_browse_projection_dirty ORDER BY item_id`)
	if err != nil {
		t.Fatalf("dirty read: %v", err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan dirty: %v", err)
		}
		dirty = append(dirty, id)
	}
	rows.Close()
	wantDirty := []int64{110, 111, 112, 120, 121, 160, 999}
	if !equalIDs(dirty, wantDirty) {
		t.Fatalf("脏队 = %v want %v", dirty, wantDirty)
	}
	// dry-run 只出报告、不写脏队。
	if _, err := pool.Exec(ctx, `TRUNCATE emby_browse_projection_dirty`); err != nil {
		t.Fatalf("truncate dirty: %v", err)
	}
	rep, err = ReconcileLibrary(ctx, pool, 2, true, 50, false)
	if err != nil {
		t.Fatalf("reconcile dry-run: %v", err)
	}
	if rep.MarkedDirty != 0 {
		t.Fatalf("dry-run 打脏 = %d want 0", rep.MarkedDirty)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM emby_browse_projection_dirty`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("dry-run 后脏队 = %d err=%v want 0", n, err)
	}
}

func TestBrowseTablesDiskSize(t *testing.T) {
	pool := browseTestPool(t)
	browseFixture(t, pool)
	ctx := context.Background()
	size := func() (int64, map[string]int64) {
		var total int64
		per := map[string]int64{}
		for _, tbl := range []string{"emby_browse_projection", "emby_browse_projection_dirty",
			"emby_browse_projection_state", "emby_browse_projection_staging"} {
			var n int64
			if err := pool.QueryRow(ctx,
				`SELECT pg_total_relation_size($1)`, tbl).Scan(&n); err != nil {
				t.Fatalf("size %s: %v", tbl, err)
			}
			per[tbl] = n
			total += n
		}
		return total, per
	}
	emptyTotal, emptyPer := size()
	if _, err := BuildFull(ctx, pool, true); err != nil {
		t.Fatalf("build: %v", err)
	}
	fullTotal, fullPer := size()
	t.Logf("磁盘实测：空表四张合计 %d 字节 %v；全量构建后（13 行代表）合计 %d 字节 %v",
		emptyTotal, emptyPer, fullTotal, fullPer)
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM emby_browse_projection`).Scan(&rows); err != nil || rows != 13 {
		t.Fatalf("投影行数 = %d err=%v want 13", rows, err)
	}
}
