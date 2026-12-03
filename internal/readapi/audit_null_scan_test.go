package readapi

// 迁移后审计 R1 第一轮（2026-12-04）读侧 NULL 扫描硬化回归：
//   - R5：emby_people.sort_order 可空，三处读点（prefetch 的
//     people 分支、peopleRows、personByID）其余文本列都用了
//     指针，唯 sort_order 扫进普通 int64——演员行 sort_order
//     为 NULL 时条目演员段整段读取失败。
//
// 修法统一按 #99 模式：*int64 中转扫，NULL 落 0。不改查询
// 列单、不动写侧。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）；测试
// schema 的 sort_order 照生产设为可空、无默认。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const auditPeopleDDL = `
	DROP TABLE IF EXISTS emby_people;
	CREATE TABLE emby_people (
		id bigint PRIMARY KEY, item_id bigint, name text, role text,
		image text, sort_order bigint, person_tmdb_id text);
	INSERT INTO emby_people
		(id, item_id, name, role, image, sort_order, person_tmdb_id)
	VALUES (1, 100, '演员甲', 'Actor', NULL, NULL, '999'),
		(2, 100, '演员乙', 'Director', 'img-2', 5, '888');`

func auditPeoplePool(t *testing.T, extraDDL string) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, auditPeopleDDL+extraDDL); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func TestPeopleRowsNullSortOrder(t *testing.T) {
	pool := auditPeoplePool(t, "")
	ctx := context.Background()
	s := &Server{store: &store{pool: pool}, log: slog.Default()}
	dc := s.newDtoCtx(ctx, nil)
	out := dc.peopleRows(100)
	if len(out) != 2 {
		t.Fatalf("peopleRows: got %d rows, want 2（旧代码 NULL 行扫描失败整段回 nil）", len(out))
	}
	byID := map[int64]int64{}
	for _, p := range out {
		byID[p.ID] = p.SortOrder
	}
	if byID[1] != 0 {
		t.Errorf("person 1 SortOrder = %d, want 0（NULL 落 0）", byID[1])
	}
	if byID[2] != 5 {
		t.Errorf("person 2 SortOrder = %d, want 5", byID[2])
	}
}

func TestPersonByIDNullSortOrder(t *testing.T) {
	pool := auditPeoplePool(t, "")
	ctx := context.Background()
	s := &Server{store: &store{pool: pool}, log: slog.Default()}
	dc := s.newDtoCtx(ctx, nil)
	p := dc.personByID(1)
	if p == nil {
		t.Fatal("personByID: nil（旧代码在此复现 NULL 扫描失败）")
	}
	if p.SortOrder != 0 {
		t.Errorf("SortOrder = %d, want 0（NULL 落 0）", p.SortOrder)
	}
}

func TestPrefetchPeopleNullSortOrder(t *testing.T) {
	pool := auditPeoplePool(t, "\nDROP TABLE IF EXISTS emby_items;"+latestTestItemsDDL+`;
		INSERT INTO emby_items (id, guid, item_type, name)
		VALUES (100, 'guid-100', 'movie', '片一');`)
	ctx := context.Background()
	s := &Server{store: &store{pool: pool}, log: slog.Default()}
	dc := s.newDtoCtx(ctx, nil)
	err := dc.prefetch([]*Item{{ID: 100, ItemType: "movie"}})
	if err != nil {
		t.Fatalf("prefetch: %v（旧代码 people 分支在此复现 NULL 扫描失败）", err)
	}
	got := dc.people[100]
	if len(got) != 2 {
		t.Fatalf("prefetch people: got %d rows, want 2", len(got))
	}
	byID := map[int64]int64{}
	for _, p := range got {
		byID[p.ID] = p.SortOrder
	}
	if byID[1] != 0 {
		t.Errorf("person 1 SortOrder = %d, want 0（NULL 落 0）", byID[1])
	}
	if byID[2] != 5 {
		t.Errorf("person 2 SortOrder = %d, want 5", byID[2])
	}
}
