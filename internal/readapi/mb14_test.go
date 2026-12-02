package readapi

// MB-14 回归（深挖报告 go-port-missed-behaviors-20261202）：
// Python get_items 在搜索成功后同步调 search_stats.record_search_term
// 落 emby_search_term_stats（best-effort：自带 commit、失败只记日志）；
// Go readapi 的 queryItems 曾明确跳过，导致 Go 接管读流量后热搜统计
// 断供（热门搜索词/联想词读该表）。本文件钉住归一化口径与 upsert：
//   normalize = 空白折叠 + casefold + 截 100 字符（Python
//   search_stats.normalize）；display_term = 空白折叠后的原文
//   （不 casefold）截 100；按 (term_key, day) 累加并刷新
//   display_term / last_seen_at。

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMB14NormalizeSearchTerm(t *testing.T) {
	cases := []struct{ in, key, display string }{
		{"  海贼王   路飞 ", "海贼王 路飞", "海贼王 路飞"},
		{"One  Piece", "one piece", "One Piece"},
		{"ABC", "abc", "ABC"},
		{"ß", "ss", "ß"}, // casefold 全折叠（x/text cases.Fold）
		{"a\tb\nc", "a b c", "a b c"},
	}
	for _, c := range cases {
		key, display := normalizeSearchTerm(c.in)
		if key != c.key || display != c.display {
			t.Fatalf("normalizeSearchTerm(%q) = (%q, %q), want (%q, %q)",
				c.in, key, display, c.key, c.display)
		}
	}
	// 截断 100 字符（按 rune）。
	long := strings.Repeat("长", 150)
	key, display := normalizeSearchTerm(long)
	if len([]rune(key)) != 100 || len([]rune(display)) != 100 {
		t.Fatalf("截断后 key/display 应为 100 runes，实得 %d/%d",
			len([]rune(key)), len([]rune(display)))
	}
	// 全空白 → 空（调用方据此跳过）。
	if key, _ := normalizeSearchTerm("   "); key != "" {
		t.Fatalf("全空白应归一为空，实得 %q", key)
	}
}

func TestMB14RecordSearchTermUpserts(t *testing.T) {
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
		DROP TABLE IF EXISTS emby_search_term_stats;
		CREATE TABLE emby_search_term_stats (
			id bigserial PRIMARY KEY, term_key varchar(255),
			display_term varchar(255), day date, count bigint,
			last_seen_at timestamp,
			CONSTRAINT uq_search_term_day UNIQUE (term_key, day));`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{store: &store{pool: pool}, log: slog.Default()}
	s.recordSearchTerm(ctx, "  海贼王  路飞 ")
	s.recordSearchTerm(ctx, "海贼王 路飞") // 同 key 同日 → 累加
	s.recordSearchTerm(ctx, "   ")        // 空 → 跳过
	var (
		cnt     int64
		display string
		seen    any
	)
	if err := pool.QueryRow(ctx, `
		SELECT max(count), max(display_term), max(last_seen_at)
		FROM emby_search_term_stats`).Scan(&cnt, &display, &seen); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM emby_search_term_stats`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("应只有 1 行（同 key 同日合并），实得 %d", rows)
	}
	if cnt != 2 {
		t.Fatalf("count 应累加为 2，实得 %d", cnt)
	}
	if display != "海贼王 路飞" {
		t.Fatalf("display_term 应为最近一次折叠原文，实得 %q", display)
	}
	if seen == nil {
		t.Fatalf("last_seen_at 应非 NULL")
	}
}
