package readapi

// 搜索 ILIKE 通配符转义回归（真库，MB_TEST_DATABASE_URL 门控）：
// 用户词里的 %/_ 按字面量匹配（dbx.EscapeLike 统一口径，
// /Items 搜索分支、SearchSurface 桥、TG 内联搜索三面同）。
// 未转义时搜 "%" 命中全表、"100%" 误命中「1000达人」、
// "a_b" 误命中「axb片」。

import (
	"context"
	"sort"
	"strings"
	"testing"
)

func TestSearchSurfaceLikeWildcardEscaped(t *testing.T) {
	s, pool := searchHintsTestServer(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, pinyin_initials_variants, has_identity)
VALUES
	(101, 'g101', 10, 'movie', '100%达人', '100%达人', '', true),
	(102, 'g102', 10, 'movie', '1000达人', '1000达人', '', true),
	(103, 'g103', 10, 'movie', 'a_b片', 'a_b片', '', true),
	(104, 'g104', 10, 'movie', 'axb片', 'axb片', '', true),
	(105, 'g105', 10, 'movie', '百分号', '百分号', 'bfh', true)`); err != nil {
		t.Fatalf("setup extra rows: %v", err)
	}
	staff := &User{IsStaff: true}
	cases := []struct {
		term      string
		wantTotal int64
		wantIDs   []int64
	}{
		{"100%", 1, []int64{101}}, // % 字面量，不误命中 1000达人
		{"a_b", 1, []int64{103}},  // _ 字面量，不误命中 axb片
		// 纯符号词：SQL 总数只数含字面量符号的行（未转义时
		// 是全表）；精排 scoreItem 对纯符号词归一化为空、
		// 恒 0 分滤掉，items 为空是既有打分口径，不在本单。
		{"%", 1, nil},
		{"_", 1, []int64{103}},
		{"达人", 2, []int64{101, 102}},
	}
	for _, c := range cases {
		total, items, err := s.SearchSurface(ctx, staff, c.term, "", true)
		if err != nil {
			t.Fatalf("term=%q err: %v", c.term, err)
		}
		var got []int64
		for _, it := range items {
			got = append(got, it.ID)
		}
		sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
		if total != c.wantTotal || len(got) != len(c.wantIDs) {
			t.Fatalf("term=%q total=%d ids=%v, want total=%d ids=%v",
				c.term, total, got, c.wantTotal, c.wantIDs)
		}
		for i := range got {
			if got[i] != c.wantIDs[i] {
				t.Fatalf("term=%q ids=%v, want %v", c.term, got, c.wantIDs)
			}
		}
	}
}

// TestCoarseOrderSQLEscapesWildcards 粗排精确/前缀档参数转义：
// 词 "100%_x" 的精确档参数须是字面量转义形、前缀档只在末尾
// 多一个有意通配 %，SQL 带 ESCAPE '\'。
func TestCoarseOrderSQLEscapesWildcards(t *testing.T) {
	s := testServer(t)
	b := &argBuilder{}
	sql := s.coarseOrderSQL("100%_x", b)
	if !strings.Contains(sql, `ESCAPE '\'`) {
		t.Fatalf("coarseOrderSQL 缺 ESCAPE 子句: %s", sql)
	}
	var exact, prefix int
	for _, a := range b.args {
		switch a {
		case `100\%\_x`:
			exact++
		case `100\%\_x%`:
			prefix++
		default:
			t.Fatalf("未转义或形态不对的粗排参数: %q (all=%v)", a, b.args)
		}
	}
	if exact == 0 || prefix == 0 || exact != prefix {
		t.Fatalf("exact=%d prefix=%d, want 相等且非零", exact, prefix)
	}
}
