package readapi

// 单库 Latest（movie + series）UNION ALL 拆段回归：
//   - 组装形状：单库时拆成 movie / series 两段各自 ORDER BY date_added DESC
//     LIMIT N 走部分索引，外层同排序合并取前 N；多库/动态库保持原样。
//   - 真库等价（MB_TEST_DATABASE_URL 门控）：与原单条 SQL 在排序、软删、
//     隐藏、合并、身份门、库范围与 NULL date_added 上逐行一致。

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBuildLatestPlanSingleLibrarySplitShape(t *testing.T) {
	s := &Server{softDelete: true, gateShelf: true}
	plan := s.buildLatestPlan(&Library{ID: 2, Kind: "", IsEnabled: true}, 0, true, nil, 16)
	sql := plan.sql
	if strings.Count(sql, "UNION ALL") != 1 {
		t.Fatalf("single-library Latest must split into two UNION ALL segments:\n%s", sql)
	}
	for _, want := range []string{
		"item_type = 'movie'",
		"item_type = 'series'",
		" ORDER BY date_added DESC LIMIT 48)",
		" ORDER BY date_added DESC LIMIT 48",
		" AND library_id = $1",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("single-library split SQL missing %q:\n%s", want, sql)
		}
	}
	if len(plan.args) != 1 || plan.args[0] != int64(2) {
		t.Fatalf("split plan args = %v, want [2]", plan.args)
	}
	// 无 ParentId 且无单库范围：不分段（全库走 idx_item_added 已足够快）。
	all := s.buildLatestPlan(nil, 0, true, nil, 16)
	if strings.Contains(all.sql, "UNION ALL") {
		t.Errorf("global Latest must not split:\n%s", all.sql)
	}
	// 动态库按 rank 出：不分段。
	dyn := s.buildLatestPlan(&Library{ID: 17, Kind: "dynamic", IsEnabled: true}, 6, true, nil, 16)
	if strings.Contains(dyn.sql, "UNION ALL") {
		t.Errorf("dynamic Latest must not split:\n%s", dyn.sql)
	}
	// allowed 恰单库且无 ParentId：也属单库，拆分。
	scoped := s.buildLatestPlan(nil, 0, true, idSet{5: true}, 16)
	if strings.Count(scoped.sql, "UNION ALL") != 1 {
		t.Errorf("single-library scoped Latest should split:\n%s", scoped.sql)
	}
}

func latestLegacyPlanForTest(s *Server, parent *Library, allowed idSet, limit int) (string, []any) {
	b := &argBuilder{}
	where := "item_type IN ('movie','series') AND is_hidden = false AND merged_into_id IS NULL"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.gateShelf {
		where += " AND " + identityClauseSQL
	}
	if parent != nil {
		where += " AND library_id = " + b.ph(parent.ID)
	}
	if sf := scopeFilterSQL(allowed, "", b); sf != "" {
		where += " AND " + sf
	}
	return "SELECT " + itemCols + " FROM emby_items WHERE " + where +
		" ORDER BY date_added DESC LIMIT " + strconv.Itoa(limit*3), b.args
}

func TestLatestSplitUnionAllEquivalent(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS emby_items",
		"CREATE INDEX IF NOT EXISTS idx_item_lib_type_added ON emby_items (library_id, item_type, date_added) WHERE item_type IN ('movie','series') AND deleted_at IS NULL",
	} {
		if strings.HasPrefix(stmt, "CREATE INDEX") {
			continue // 表尚未建，下方建完表后再建索引
		}
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	if _, err := pool.Exec(ctx, latestTestItemsDDL); err != nil {
		t.Fatalf("create emby_items: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE INDEX idx_item_lib_type_added ON emby_items (library_id, item_type, date_added)
		WHERE item_type IN ('movie','series') AND deleted_at IS NULL`); err != nil {
		t.Fatalf("create idx_item_lib_type_added: %v", err)
	}
	defer func() { _, _ = pool.Exec(ctx, "DROP TABLE IF EXISTS emby_items") }()

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	type seedRow struct {
		id       int64
		lib      int64
		typ      string
		added    *time.Time
		hidden   bool
		identity *bool
		merged   *int64
		deleted  bool
	}
	boolp := func(v bool) *bool { return &v }
	mergedp := func(v int64) *int64 { return &v }
	timep := func(v time.Time) *time.Time { return &v }
	rows := []seedRow{
		{1001, 2, "movie", timep(base.Add(10 * time.Hour)), false, boolp(true), nil, false},
		{1002, 2, "series", timep(base.Add(30 * time.Hour)), false, boolp(true), nil, false},
		{1003, 2, "episode", timep(base.Add(40 * time.Hour)), false, boolp(true), nil, false},
		{1004, 2, "movie", timep(base.Add(50 * time.Hour)), false, boolp(true), nil, true},
		{1005, 2, "series", timep(base.Add(60 * time.Hour)), true, boolp(true), nil, false},
		{1006, 2, "movie", timep(base.Add(70 * time.Hour)), false, boolp(true), mergedp(999), false},
		{1007, 2, "movie", timep(base.Add(80 * time.Hour)), false, boolp(false), nil, false},
		{1008, 2, "series", timep(base.Add(5 * time.Hour)), false, boolp(true), nil, false},
		{1010, 3, "movie", timep(base.Add(90 * time.Hour)), false, boolp(true), nil, false},
		{1011, 2, "series", timep(base.Add(1 * time.Hour)), false, boolp(true), nil, false},
		{1012, 2, "movie", nil, false, boolp(true), nil, false},
		{1013, 2, "movie", timep(base.Add(15 * time.Hour)), false, boolp(true), nil, false},
		{1020, 3, "movie", timep(base.Add(100 * time.Hour)), false, boolp(true), nil, false},
		{1021, 3, "episode", timep(base.Add(110 * time.Hour)), false, boolp(true), nil, false},
		{1022, 3, "series", timep(base.Add(2 * time.Hour)), false, boolp(true), nil, false},
	}
	for _, r := range rows {
		var deletedAt *time.Time
		if r.deleted {
			deletedAt = timep(base.Add(1000 * time.Hour))
		}
		_, err := pool.Exec(ctx,
			`INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, date_added,
			 is_hidden, has_identity, merged_into_id, deleted_at)
			 VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, $9, $10)`,
			r.id, "guid-"+strconv.FormatInt(r.id, 10), r.lib, r.typ, "item-"+strconv.FormatInt(r.id, 10),
			r.added, r.hidden, r.identity, r.merged, deletedAt)
		if err != nil {
			t.Fatalf("insert item %d: %v", r.id, err)
		}
	}

	runIDs := func(sql string, args ...any) []int64 {
		items, err := newStore(pool, true).queryItems(ctx, sql, args...)
		if err != nil {
			t.Fatalf("queryItems: %v\nsql: %s", err, sql)
		}
		ids := make([]int64, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.ID)
		}
		return ids
	}

	parent2 := &Library{ID: 2, Kind: "", IsEnabled: true}
	cases := []struct {
		name    string
		parent  *Library
		allowed idSet
		soft    bool
		gate    bool
		limit   int
	}{
		{"lib2 split gate on", parent2, nil, true, true, 1},
		{"lib2 split limit2", parent2, nil, true, true, 2},
		{"lib2 split limit3", parent2, nil, true, true, 3},
		{"lib2 split scoped superset", parent2, idSet{2: true, 3: true}, true, true, 2},
		{"lib2 split gate off", parent2, nil, true, false, 2},
		{"lib2 softdelete off split", parent2, nil, false, true, 2},
		{"single allowed lib no parent", nil, idSet{2: true}, true, true, 2},
		{"multi allowed no parent", nil, idSet{2: true, 3: true}, true, true, 3},
		{"global no filter", nil, nil, true, true, 3},
	}
	for _, c := range cases {
		s := &Server{
			store:      newStore(pool, c.soft),
			softDelete: c.soft,
			gateShelf:  c.gate,
			log:        nil,
		}
		plan := s.buildLatestPlan(c.parent, 0, true, c.allowed, c.limit)
		legacySQL, legacyArgs := latestLegacyPlanForTest(s, c.parent, c.allowed, c.limit)
		got := runIDs(plan.sql, plan.args...)
		want := runIDs(legacySQL, legacyArgs...)
		if !equalIDs(got, want) {
			t.Errorf("%s: split ids = %v, legacy ids = %v\nsplit sql: %s\nlegacy sql: %s",
				c.name, got, want, plan.sql, legacySQL)
		}
		shouldSplit := c.parent != nil || (c.allowed != nil && len(c.allowed) == 1)
		if hasSplit := strings.Contains(plan.sql, "UNION ALL"); hasSplit != shouldSplit {
			t.Errorf("%s: hasSplit=%v want %v\nsql: %s", c.name, hasSplit, shouldSplit, plan.sql)
		}
	}
}
