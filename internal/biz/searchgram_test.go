package biz

// searchgram_test.go — L-063 搜索字元函数族 schema 限定。
//
// 两层验证：
//  1. 纯函数（无库、CI 可跑）：DDL 文本含 public 限定调用、无未限定
//     调用；且与 deploy/migrations 下的存档文件逐条一致。
//  2. 真库（MB_TEST_DATABASE_URL 门控，未设 skip，与 census_test.go
//     同口径）：在 scratch 库上先建修前形态（未限定调用）＋带表达式
//     索引的最小表，复现 autovacuum 受限 search_path 下 ANALYZE
//     失败（红）；再跑 ensureSearchGramFunctions，复测通过（绿），
//     并校验修复前后 search_vec 输出逐行一致。

import (
	"context"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestSearchGramDDLsQualified 断言四条 DDL 全部 schema 限定、无未限定
// 的函数族内调用（函数头与调用点都须带 public. 前缀）。
func TestSearchGramDDLsQualified(t *testing.T) {
	if len(searchGramFunctionDDLs) != 4 {
		t.Fatalf("want 4 DDLs, got %d", len(searchGramFunctionDDLs))
	}
	names := []string{"aetrix_grams_of", "aetrix_item_grams", "aetrix_item_search_vec", "aetrix_search_tsquery"}
	for i, ddl := range searchGramFunctionDDLs {
		if !strings.Contains(ddl, "CREATE OR REPLACE FUNCTION public."+names[i]) {
			t.Fatalf("DDL %d (%s): header is not schema-qualified:\n%s", i, names[i], ddl)
		}
		if !strings.Contains(ddl, "IMMUTABLE") {
			t.Fatalf("DDL %d (%s): missing IMMUTABLE", i, names[i])
		}
	}
	// aetrix_item_grams 体内只许出现一次 aetrix_grams_of 调用，且必须是
	// public 限定；其余同理。未限定调用形如 " aetrix_grams_of("（前有
	// 空白/括号而非 "public."）。
	qualified := func(ddl, callee string) {
		if n := strings.Count(ddl, callee+"("); n != 1 {
			t.Fatalf("want exactly 1 %s( call, got %d:\n%s", callee, n, ddl)
		}
		if !strings.Contains(ddl, "public."+callee+"(") {
			t.Fatalf("call to %s is not schema-qualified:\n%s", callee, ddl)
		}
	}
	qualified(searchGramFunctionDDLs[1], "aetrix_grams_of")
	qualified(searchGramFunctionDDLs[2], "aetrix_item_grams")
	// aetrix_grams_of 与 aetrix_search_tsquery 体内只用内置函数，不许
	// 出现任何函数族内调用（除各自的函数头外，"aetrix_" 只出现一次）。
	for _, i := range []int{0, 3} {
		if n := strings.Count(searchGramFunctionDDLs[i], "aetrix_"); n != 1 {
			t.Fatalf("DDL %d: want exactly 1 aetrix_ occurrence (own header), got %d", i, n)
		}
	}
	// 兜底：四条 DDL 里不许出现未限定调用（行首/空白/左括号后直接跟
	// 函数名，而非 "public." 前缀）。
	unqualifiedCall := regexp.MustCompile(`[^.\w]aetrix_(grams_of|item_grams|item_search_vec|search_tsquery)\(`)
	for i, ddl := range searchGramFunctionDDLs {
		// 跳过各自的函数头行（头行是定义不是调用）。
		body := ddl[strings.Index(ddl, "\n"):]
		if loc := unqualifiedCall.FindString(body); loc != "" {
			t.Fatalf("DDL %d: unqualified call %q:\n%s", i, loc, ddl)
		}
	}
}

// TestSearchGramDDLsMatchMigrationArchive 断言 Go 侧 DDL 与
// deploy/migrations 下的存档文件逐条一致（空白归一后包含）。
func TestSearchGramDDLsMatchMigrationArchive(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/migrations/20261205_l063_search_func_qualify.sql")
	if err != nil {
		t.Fatalf("read migration archive: %v", err)
	}
	norm := func(s string) string {
		lines := strings.Split(s, "\n")
		kept := make([]string, 0, len(lines))
		for _, ln := range lines {
			if trimmed := strings.TrimSpace(ln); strings.HasPrefix(trimmed, "--") {
				continue
			}
			kept = append(kept, ln)
		}
		fields := strings.Fields(strings.Join(kept, "\n"))
		return strings.Join(fields, " ")
	}
	archive := norm(string(raw))
	for i, ddl := range searchGramFunctionDDLs {
		if !strings.Contains(archive, norm(ddl)) {
			t.Fatalf("DDL %d not found in migration archive (whitespace-normalized)", i)
		}
	}
}

// l063PrefixedDDLs 是修前形态（未限定调用）的四条 DDL，仅供
// TestSearchGramFunctionsRedGreen 复现缺陷用；生产现状以
// pg_get_functiondef 回读核对过，与此一致。
var l063PrefixedDDLs = []string{
	`CREATE OR REPLACE FUNCTION public.aetrix_grams_of(s text) RETURNS text
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
  run text;
  i int;
  grams text[] := '{}';
BEGIN
  IF s IS NULL THEN
    RETURN '';
  END IF;
  s := lower(s);
  FOR run IN SELECT m[1] FROM regexp_matches(s, '[[:alnum:]]+', 'g') AS m LOOP
    FOR i IN 1 .. char_length(run) LOOP
      grams := grams || substring(run, i, 1);
    END LOOP;
    FOR i IN 1 .. char_length(run) - 1 LOOP
      grams := grams || substring(run, i, 2);
    END LOOP;
  END LOOP;
  IF array_length(grams, 1) IS NULL THEN
    RETURN '';
  END IF;
  RETURN (SELECT string_agg(DISTINCT g, ' ') FROM unnest(grams) AS g);
END $$;`,
	`CREATE OR REPLACE FUNCTION public.aetrix_item_grams(
  p_name text, p_original_title text, p_sort_name text,
  p_aliases text, p_pinyin_full text, p_pinyin_initials text
) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT aetrix_grams_of(concat_ws(' ',
    coalesce(p_name, ''), coalesce(p_original_title, ''),
    coalesce(p_sort_name, ''), coalesce(p_aliases, ''),
    coalesce(p_pinyin_full, ''), coalesce(p_pinyin_initials, '')))
$$;`,
	`CREATE OR REPLACE FUNCTION public.aetrix_item_search_vec(
  p_name text, p_original_title text, p_sort_name text,
  p_aliases text, p_pinyin_full text, p_pinyin_initials text
) RETURNS tsvector
LANGUAGE sql IMMUTABLE AS $$
  SELECT to_tsvector('simple', aetrix_item_grams(
    p_name, p_original_title, p_sort_name,
    p_aliases, p_pinyin_full, p_pinyin_initials))
$$;`,
	`CREATE OR REPLACE FUNCTION public.aetrix_search_tsquery(variants text[])
RETURNS tsquery
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
  v text;
  run text;
  i int;
  vq text;
  parts text[] := '{}';
  grams text[];
BEGIN
  IF variants IS NULL OR array_length(variants, 1) IS NULL THEN
    RETURN NULL;
  END IF;
  FOREACH v IN ARRAY variants LOOP
    v := lower(coalesce(v, ''));
    grams := '{}';
    FOR run IN SELECT m[1] FROM regexp_matches(v, '[[:alnum:]]+', 'g') AS m LOOP
      IF char_length(run) = 1 THEN
        grams := grams || run;
      ELSE
        FOR i IN 1 .. char_length(run) - 1 LOOP
          grams := grams || substring(run, i, 2);
        END LOOP;
      END IF;
    END LOOP;
    IF array_length(grams, 1) IS NULL THEN
      RETURN NULL;
    END IF;
    SELECT string_agg(g, ' & ') INTO vq
      FROM (SELECT DISTINCT g FROM unnest(grams) AS g) d;
    parts := parts || ('(' || vq || ')');
  END LOOP;
  RETURN to_tsquery('simple', array_to_string(parts, ' | '));
END $$;`,
}

// TestSearchGramFunctionsRedGreen 在真库上先红后绿：修前形态＋表达式
// 索引的表在受限 search_path（模拟 autovacuum worker）下 ANALYZE
// 失败；跑 ensureSearchGramFunctions 后 ANALYZE 通过，且修复前后
// search_vec 输出逐行一致。MB_TEST_DATABASE_URL 未设时 skip。
func TestSearchGramFunctionsRedGreen(t *testing.T) {
	dbURL := os.Getenv("MB_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pg pool: %v", err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire conn: %v", err)
	}
	defer conn.Release()

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	// 隔离：自建 schema 与函数（用完即清，不碰生产表）。
	exec(`DROP SCHEMA IF EXISTS l063_repro CASCADE`)
	exec(`DROP FUNCTION IF EXISTS public.aetrix_grams_of(text)`)
	exec(`DROP FUNCTION IF EXISTS public.aetrix_item_grams(text, text, text, text, text, text)`)
	exec(`DROP FUNCTION IF EXISTS public.aetrix_item_search_vec(text, text, text, text, text, text)`)
	exec(`DROP FUNCTION IF EXISTS public.aetrix_search_tsquery(text[])`)
	defer func() {
		_, _ = conn.Exec(ctx, `DROP SCHEMA IF EXISTS l063_repro CASCADE`)
		_, _ = conn.Exec(ctx, `DROP FUNCTION IF EXISTS public.aetrix_grams_of(text)`)
		_, _ = conn.Exec(ctx, `DROP FUNCTION IF EXISTS public.aetrix_item_grams(text, text, text, text, text, text)`)
		_, _ = conn.Exec(ctx, `DROP FUNCTION IF EXISTS public.aetrix_item_search_vec(text, text, text, text, text, text)`)
		_, _ = conn.Exec(ctx, `DROP FUNCTION IF EXISTS public.aetrix_search_tsquery(text[])`)
	}()

	// 修前形态：未限定调用（与生产现状一致）。
	for _, ddl := range l063PrefixedDDLs {
		exec(ddl)
	}
	exec(`CREATE SCHEMA l063_repro`)
	exec(`CREATE TABLE l063_repro.emby_items (
		name text, original_title text, sort_name text,
		aliases text, pinyin_full text, pinyin_initials text)`)
	exec(`INSERT INTO l063_repro.emby_items VALUES
		('肖申克的救赎', 'The Shawshank Redemption', 'shawshank', '', 'xiaoshenkedjiushu', 'xskdjs'),
		('星际穿越', 'Interstellar', 'interstellar', '', 'xingjichuanyue', 'xjcy'),
		(NULL, NULL, NULL, NULL, NULL, NULL)`)
	exec(`CREATE INDEX idx_item_search_grams ON l063_repro.emby_items
		USING gin (public.aetrix_item_search_vec(name, original_title, sort_name, aliases, pinyin_full, pinyin_initials))`)

	searchVec := func() []string {
		t.Helper()
		rows, err := conn.Query(ctx, `SELECT public.aetrix_item_search_vec(
			name, original_title, sort_name, aliases, pinyin_full, pinyin_initials)::text
			FROM l063_repro.emby_items ORDER BY name NULLS LAST`)
		if err != nil {
			t.Fatalf("search_vec query: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out = append(out, v)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		return out
	}
	before := searchVec()

	// 红：模拟 autovacuum worker 的受限 search_path。
	exec(`SET search_path = ''`)
	var vecErr error
	_, vecErr = conn.Exec(ctx, `SELECT public.aetrix_item_search_vec('test', '', '', '', '', '')`)
	if vecErr == nil || !strings.Contains(vecErr.Error(), "does not exist") {
		t.Fatalf("RED: expected 'does not exist' under restricted search_path, got %v", vecErr)
	}
	_, analyzeErr := conn.Exec(ctx, `ANALYZE l063_repro.emby_items`)
	if analyzeErr == nil || !strings.Contains(analyzeErr.Error(), "does not exist") {
		t.Fatalf("RED: expected ANALYZE to fail under restricted search_path, got %v", analyzeErr)
	}
	exec(`RESET search_path`)

	// 绿：跑修复（与 biz 启动时同一入口）。
	srv := &Server{pool: pool, log: slog.Default()}
	if err := srv.ensureSearchGramFunctions(ctx); err != nil {
		t.Fatalf("ensureSearchGramFunctions: %v", err)
	}
	exec(`SET search_path = ''`)
	exec(`SELECT public.aetrix_item_search_vec('test', '', '', '', '', '')`)
	exec(`ANALYZE l063_repro.emby_items`)
	exec(`RESET search_path`)

	// 等价性：修复前后 search_vec 输出逐行一致；tsquery 探针亦可用。
	after := searchVec()
	if len(before) != len(after) {
		t.Fatalf("search_vec row count changed: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("search_vec row %d changed:\nbefore: %s\nafter:  %s", i, before[i], after[i])
		}
	}
	var sq *string
	if err := conn.QueryRow(ctx, `SELECT public.aetrix_search_tsquery($1)`,
		[]string{"星际"}).Scan(&sq); err != nil || sq == nil {
		t.Fatalf("search_tsquery after fix: err=%v sq=%v", err, sq)
	}
}
