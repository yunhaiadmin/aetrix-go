package biz

// DV-73 第 4 项回归：items/search（手动绑定 TMDB 的条目搜索）
// 漏过滤软删条目。Python 口径（admin_scrape.search_items_for_
// bind + soft_delete._hide_soft_deleted 全局 ORM 钩子）：
//   - 所有 MediaItem ORM SELECT 自动拼 deleted_at IS NULL，
//     软删条目不出现在搜索结果里；
//   - merged 副本（merged_into_id 非空）钩子不管、本端点也
//     没显式加过滤——照样出现在结果里（与 unidentified 端点
//     显式双过滤的口径不同，勿多滤）。
//
// Go 侧此前的手写 SQL 两样都没拼，软删条目会漏进管理端搜索
// 结果。本测试按 cedar models 的列名建最小 emby_items 表，
// 逐格钉住三类行：正常行在、软删行不在、merged 副本在。
// 真库门控与 dv78/mb1318 同口径：MB_TEST_DATABASE_URL 未设
// 自动 skip。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDV73ItemsSearchSoftDeleteFilter(t *testing.T) {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_items;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY,
			name text NOT NULL,
			production_year bigint,
			item_type varchar(20) NOT NULL,
			tmdb_id varchar(50),
			metadata_locked boolean,
			manual_unbound boolean,
			deleted_at timestamptz,
			merged_into_id bigint);
		INSERT INTO emby_items
			(id, name, production_year, item_type, tmdb_id,
			 metadata_locked, manual_unbound, deleted_at, merged_into_id)
		VALUES
			(1, 'DV73 检索片', 2020, 'movie',  '101', false, false, NULL, NULL),
			(2, 'DV73 检索片', 2020, 'movie',  '102', false, false, now(), NULL),
			(3, 'DV73 检索片', 2021, 'movie',  '103', false, false, NULL, 1),
			(4, 'DV73 检索片', 2022, 'series', '104', false, false, NULL, NULL),
			(5, 'DV73 检索片', 2020, 'episode', NULL, false, false, NULL, NULL),
			(6, '别的片',       2020, 'movie',  '106', false, false, NULL, NULL);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}

	idsOf := func(items []any) []int64 {
		ids := []int64{}
		for _, it := range items {
			obj, ok := it.(*PyObj)
			if !ok {
				t.Fatalf("item type %T, want *PyObj", it)
			}
			v, has := obj.Get("id")
			if !has {
				t.Fatalf("item missing id key")
			}
			ids = append(ids, v.(int64))
		}
		return ids
	}
	eq := func(got, want []int64) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	// 无年份：id DESC；软删行 2 不在、merged 副本 3 在、
	// episode 行 5 与不匹配关键词的行 6 不在。
	items, err := s.queryBindSearchItems(ctx, "DV73 检索片", nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if got, want := idsOf(items), []int64{4, 3, 1}; !eq(got, want) {
		t.Errorf("no-year ids = %v, want %v（软删行 2 应滤掉、merged 副本 3 应保留）", got, want)
	}

	// 带年份 2021：只剩 merged 副本行 3（年份过滤与可见口径叠加）。
	y2021 := int64(2021)
	items, err = s.queryBindSearchItems(ctx, "DV73 检索片", &y2021)
	if err != nil {
		t.Fatalf("query year: %v", err)
	}
	if got, want := idsOf(items), []int64{3}; !eq(got, want) {
		t.Errorf("year=2021 ids = %v, want %v", got, want)
	}
}
