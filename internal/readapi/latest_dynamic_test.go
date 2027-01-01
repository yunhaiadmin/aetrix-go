package readapi

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 动态库 Latest 回归（2026-12-02 生产实证）：动态库（kind='dynamic'）
// 成员住 emby_dynamic_library_items 当前代，条目本体 library_id 是
// 原库——旧 handleLatest 对 ParentId 只拼 library_id 直查，动态库
// Latest 恒空。本文件钉住 buildLatestPlan 的查询口径：
//   - 动态库：JOIN 成员表当前代、按成员 rank 出（对齐 Python
//     get_items 的动态分支；Latest 无 SortBy 概念）；
//   - 普通库：library_id 直查 + date_added 序，逐字不变；
//   - 虚拟库：不走动态分支（虚拟判定先于 dynamic），行为不变；
//   - 动态总开关关 / 库停用：回落直查（与 Python get_latest 现行
//     结果一致——成员不在本体库下，直查恒空）。

func TestLatestDynamicApplies(t *testing.T) {
	dyn := &Library{ID: 17, Kind: "dynamic", IsEnabled: true}
	cases := []struct {
		name string
		lib  *Library
		on   bool
		want bool
	}{
		{"dynamic enabled", dyn, true, true},
		{"dynamic switch off", dyn, false, false},
		{"dynamic lib disabled", &Library{ID: 17, Kind: "dynamic", IsEnabled: false}, true, false},
		{"virtual wins over dynamic", &Library{ID: 17, Kind: "dynamic", IsEnabled: true, IsVirtual: true}, true, false},
		{"normal library", &Library{ID: 2, Kind: "", IsEnabled: true}, true, false},
		{"virtual library", &Library{ID: 3, IsEnabled: true, IsVirtual: true}, true, false},
	}
	for _, c := range cases {
		if got := latestDynamicApplies(c.lib, c.on); got != c.want {
			t.Errorf("%s: latestDynamicApplies = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBuildLatestPlanDynamic(t *testing.T) {
	s := &Server{softDelete: true, gateShelf: true}
	lib := &Library{ID: 17, Kind: "dynamic", IsEnabled: true}
	allowed := idSet{2: true, 3: true}
	plan := s.buildLatestPlan(lib, 6, true, allowed, 16)
	sql := plan.sql
	for _, want := range []string{
		"SELECT i.id, i.guid, i.library_id",
		" FROM emby_items i JOIN emby_dynamic_library_items dyn" +
			" ON dyn.item_id = i.id AND dyn.library_id = $1 AND dyn.generation = $2",
		" AND deleted_at IS NULL",
		" AND " + identityClauseSQL,
		"i.library_id = ANY($3)",
		" ORDER BY dyn.rank ASC, i.id ASC LIMIT 48",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("dynamic plan SQL missing %q:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, " AND library_id = $") {
		t.Errorf("dynamic plan must not filter by the dynamic library's own id:\n%s", sql)
	}
	if len(plan.args) != 3 || plan.args[0] != int64(17) || plan.args[1] != int64(6) {
		t.Fatalf("dynamic plan args = %v, want [17 6 <scope ids>]", plan.args)
	}
}

func TestBuildLatestPlanNormalLibrary(t *testing.T) {
	s := &Server{softDelete: true, gateShelf: true}
	lib := &Library{ID: 2, Kind: "", IsEnabled: true}
	plan := s.buildLatestPlan(lib, 0, true, nil, 16)
	sql := plan.sql
	for _, want := range []string{
		"SELECT " + itemCols + " FROM emby_items WHERE ",
		" AND library_id = $1",
		" ORDER BY date_added DESC LIMIT 48",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("normal plan SQL missing %q:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "emby_dynamic_library_items") {
		t.Errorf("normal plan must not join the dynamic member table:\n%s", sql)
	}
	if len(plan.args) != 1 || plan.args[0] != int64(2) {
		t.Fatalf("normal plan args = %v, want [2]", plan.args)
	}
}

func TestBuildLatestPlanVirtualAndDisabledDynamicFallBack(t *testing.T) {
	s := &Server{}
	libs := []*Library{
		{ID: 21, Kind: "dynamic", IsEnabled: true, IsVirtual: true}, // 虚拟优先
		{ID: 22, Kind: "dynamic", IsEnabled: false},                 // 库停用
	}
	for _, lib := range libs {
		plan := s.buildLatestPlan(lib, 6, true, nil, 16)
		if strings.Contains(plan.sql, "emby_dynamic_library_items") ||
			!strings.Contains(plan.sql, " AND library_id = $1") ||
			!strings.Contains(plan.sql, " ORDER BY date_added DESC") {
			t.Errorf("lib %d must fall back to the plain library plan:\n%s", lib.ID, plan.sql)
		}
	}
	// 动态总开关关：同样回落直查。
	plan := s.buildLatestPlan(&Library{ID: 23, Kind: "dynamic", IsEnabled: true}, 6, false, nil, 16)
	if strings.Contains(plan.sql, "emby_dynamic_library_items") ||
		!strings.Contains(plan.sql, " AND library_id = $1") {
		t.Errorf("dynamic switch off must fall back to the plain library plan:\n%s", plan.sql)
	}
}

func TestBuildLatestPlanNoParent(t *testing.T) {
	s := &Server{}
	plan := s.buildLatestPlan(nil, 0, true, nil, 16)
	if strings.Contains(plan.sql, "library_id = $") ||
		strings.Contains(plan.sql, "emby_dynamic_library_items") ||
		!strings.Contains(plan.sql, " ORDER BY date_added DESC LIMIT 48") {
		t.Errorf("no-parent plan changed:\n%s", plan.sql)
	}
	if len(plan.args) != 0 {
		t.Fatalf("no-parent plan args = %v, want none", plan.args)
	}
}

// ---- 门控行为测试：需 DATABASE_URL 指向一张草稿 PG（与本仓
// dv40_parity_test 同口径，未给时跳过）。本地用便携 PG 验过
// 红→绿；CI 无库时只跑上面的组装单测。

const latestTestItemsDDL = `
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, guid text NOT NULL, library_id bigint,
	item_type text NOT NULL, name text, original_title text, sort_name text,
	file_path text, drive_file_id text, size bigint, container text,
	duration_ticks bigint, metadata_runtime_ticks bigint, bitrate bigint,
	width bigint, height bigint, video_codec text, audio_codec text,
	video_resolution text, media_source text, production_year bigint,
	premiere_date timestamptz, date_added timestamptz,
	community_rating double precision, official_rating text, overview text,
	genres text, tags text, studios text, countries text, languages text,
	aliases text, pinyin_full text, pinyin_initials text,
	pinyin_initials_variants text, platforms text,
	poster_path text, primary_image_url text, backdrop_path text,
	backdrop_image_url text, poster_blur_hash text, backdrop_blur_hash text,
	series_id bigint, parent_id bigint, season_number bigint,
	episode_number bigint, tmdb_id text, imdb_id text, tvdb_id text, external_ids text,
	metadata_source text, chapters_json text,
	is_hidden boolean NOT NULL DEFAULT false, has_identity boolean,
	is_announced boolean NOT NULL DEFAULT false,
	merged_into_id bigint, deleted_at timestamptz,
	last_content_added_at timestamptz
)`

const latestTestDynDDL = `
CREATE TABLE emby_dynamic_library_items (
	id bigint PRIMARY KEY, library_id bigint NOT NULL, item_id bigint NOT NULL,
	rank bigint NOT NULL DEFAULT 0, source text, generation bigint NOT NULL DEFAULT 1,
	created_at timestamptz
)`

func TestLatestPlanAgainstPG(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set: skipping Latest plan behavioral test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS emby_dynamic_library_items",
		"DROP TABLE IF EXISTS emby_items",
		latestTestItemsDDL, latestTestDynDDL,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DROP TABLE IF EXISTS emby_dynamic_library_items")
		_, _ = pool.Exec(ctx, "DROP TABLE IF EXISTS emby_items")
	}()

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// 条目：101/102 属普通库 2；201/202/203 是动态库 17 的成员（本体
	// 分属库 2/3），date_added 序刻意与 rank 序相反；204 只在旧代。
	items := []struct {
		id, lib int64
		added   time.Time
	}{
		{101, 2, base.Add(3 * time.Hour)},
		{102, 2, base.Add(1 * time.Hour)},
		{201, 2, base.Add(10 * time.Hour)},
		{202, 3, base.Add(30 * time.Hour)},
		{203, 2, base.Add(20 * time.Hour)},
		{204, 3, base.Add(40 * time.Hour)},
	}
	for _, it := range items {
		_, err := pool.Exec(ctx,
			`INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, date_added, has_identity)
			 VALUES ($1, $2, $3, 'movie', $4, $4, $5, true)`,
			it.id, "guid-"+strconv.FormatInt(it.id, 10), it.lib, "item-"+strconv.FormatInt(it.id, 10), it.added)
		if err != nil {
			t.Fatalf("insert item %d: %v", it.id, err)
		}
	}
	members := []struct{ id, item, rank, gen int64 }{
		{1, 204, 1, 5}, // 旧代成员：当前代查询必须看不到
		{2, 201, 2, 6},
		{3, 202, 1, 6},
		{4, 203, 3, 6},
	}
	for _, m := range members {
		_, err := pool.Exec(ctx,
			`INSERT INTO emby_dynamic_library_items (id, library_id, item_id, rank, generation)
			 VALUES ($1, 17, $2, $3, $4)`, m.id, m.item, m.rank, m.gen)
		if err != nil {
			t.Fatalf("insert member %d: %v", m.id, err)
		}
	}

	s := &Server{store: newStore(pool, false)}
	gen, err := s.currentGeneration(ctx, 17)
	if err != nil {
		t.Fatalf("currentGeneration: %v", err)
	}
	if gen != 6 {
		t.Fatalf("currentGeneration = %d, want 6", gen)
	}

	run := func(parent *Library, gen int64, dynamicOn bool) []int64 {
		plan := s.buildLatestPlan(parent, gen, dynamicOn, nil, 16)
		rows, err := s.store.queryItems(ctx, plan.sql, plan.args...)
		if err != nil {
			t.Fatalf("queryItems: %v (sql: %s)", err, plan.sql)
		}
		ids := make([]int64, 0, len(rows))
		for _, it := range rows {
			ids = append(ids, it.ID)
		}
		return ids
	}

	// 动态库：成员非空、按 rank 出（202 第一、201 第二、203 第三，
	// 与 date_added 序相反）、旧代 204 不出现。
	got := run(&Library{ID: 17, Kind: "dynamic", IsEnabled: true}, gen, true)
	want := []int64{202, 201, 203}
	if !equalIDs(got, want) {
		t.Errorf("dynamic Latest ids = %v, want %v (rank order, current generation)", got, want)
	}
	// 普通库：date_added 倒序，本体成员全出（含同属动态库成员的条目）。
	got = run(&Library{ID: 2, Kind: "", IsEnabled: true}, 0, true)
	want = []int64{203, 201, 101, 102}
	if !equalIDs(got, want) {
		t.Errorf("normal Latest ids = %v, want %v (date_added DESC)", got, want)
	}
	// 虚拟库：维持直查口径（本体无此 library_id 的行 → 空）。
	got = run(&Library{ID: 17, Kind: "dynamic", IsEnabled: true, IsVirtual: true}, gen, true)
	if len(got) != 0 {
		t.Errorf("virtual Latest ids = %v, want empty (plain library_id filter)", got)
	}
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
