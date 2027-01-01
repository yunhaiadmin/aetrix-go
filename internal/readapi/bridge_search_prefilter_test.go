package readapi

// 工程攻坚批 6c：SearchHints/UnifiedSearch 字元预筛等价
// 回归（真库，MB_TEST_DATABASE_URL 门控）。预筛是 gram
// 超集收窄＋ILIKE recheck，结果集/总数与无预筛口径一致：
// 1 字、2 字、多字、拼音、纯符号（回落）、空词、类型过滤。

import (
	"context"
	"os"
	"sort"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func searchHintsTestServer(t *testing.T) (*Server, *pgxpool.Pool) {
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
	gramDDL, err := os.ReadFile("../../deploy/migrations/20261205_l063_search_func_qualify.sql")
	if err != nil {
		t.Fatalf("read gram ddl: %v", err)
	}
	ddl := "DROP TABLE IF EXISTS emby_items CASCADE;\n" + latestTestItemsDDL + ";\n" +
		string(gramDDL) + `
INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, original_title, aliases, pinyin_full, pinyin_initials, pinyin_initials_variants, has_identity)
VALUES
	(1, 'g1', 10, 'series', '师兄啊师兄', '师兄啊师兄', NULL, NULL, 'shixiongashixiong', 'sxasx', '', true),
	(2, 'g2', 10, 'movie', '龙珠超', '龙珠超', 'Dragon Ball Super', NULL, 'longzhuchao', 'lzc', '', true),
	(3, 'g3', 10, 'movie', '师兄出马', '师兄出马', NULL, NULL, 'shixiongchuma', 'sxcm', '', true),
	(4, 'g4', 10, 'episode', '师兄啊师兄 第1集', '师兄啊师兄', NULL, NULL, NULL, NULL, '', true),
	(5, 'g5', 10, 'movie', '无关影片', '无关影片', NULL, '师兄别名', NULL, NULL, '', true),
	(6, 'g6', 10, 'movie', '隐藏师兄', '隐藏师兄', NULL, NULL, NULL, NULL, '', true);
INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, original_title, aliases, pinyin_full, pinyin_initials, pinyin_initials_variants, has_identity)
VALUES (7, 'g7', 10, 'movie', '长津湖', '长津湖', NULL, NULL, 'zhangjinhu', 'zjh', 'cjh', true);
UPDATE emby_items SET is_hidden = true WHERE id = 6;
`
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatalf("setup: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg), pool
}

func TestSearchSurfacePrefilterEquivalence(t *testing.T) {
	s, _ := searchHintsTestServer(t)
	ctx := context.Background()
	staff := &User{IsStaff: true}
	cases := []struct {
		term, types string
		wantIDs     []int64
	}{
		{"师兄", "", []int64{1, 3, 4, 5}},
		{"龙", "", []int64{2}},
		{"师", "movie", []int64{3, 5}},
		{"shixiong", "", []int64{1, 3}},
		{"dragon", "", []int64{2}},
		{"cjh", "", []int64{7}}, // 多音字变体首字母（主串 zjh）
		{"zjh", "", []int64{7}},
		{"不存在词", "", nil},
		{"!!!", "", nil},
	}
	for _, c := range cases {
		total, items, err := s.SearchSurface(ctx, staff, c.term, c.types, true)
		if err != nil {
			t.Fatalf("term=%q err: %v", c.term, err)
		}
		var got []int64
		for _, it := range items {
			got = append(got, it.ID)
		}
		sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
		if total != int64(len(c.wantIDs)) {
			t.Errorf("term=%q types=%q total=%d want %d", c.term, c.types, total, len(c.wantIDs))
		}
		if len(got) != len(c.wantIDs) {
			t.Errorf("term=%q types=%q ids=%v want %v", c.term, c.types, got, c.wantIDs)
			continue
		}
		for i := range got {
			if got[i] != c.wantIDs[i] {
				t.Errorf("term=%q types=%q ids=%v want %v", c.term, c.types, got, c.wantIDs)
				break
			}
		}
	}
}
