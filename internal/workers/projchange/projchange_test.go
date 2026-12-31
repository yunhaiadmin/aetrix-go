package projchange

// projchange 回归：
//   - 纯函数（无库、CI 可跑）：FuncDDL 与迁移存档逐字一致
//     （空白归一后包含），相关列清单齐全、无关高频列不在清单；
//   - 真库（MB_TEST_DATABASE_URL 门控）：ensure 幂等（哈希门下
//     触发器 OID 不变）；无关列更新不推进指纹，相关列更新/
//     插入/删除推进；序列缺失时回落 stat 口径。

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestFuncDDLMatchesMigrationArchive(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/migrations/20261231_proj_source_version.sql")
	if err != nil {
		t.Fatalf("read migration archive: %v", err)
	}
	archive := normalizeSQL(string(raw))
	ddl := normalizeSQL(FuncDDL())
	if !strings.Contains(archive, ddl) {
		t.Fatalf("迁移存档与代码侧 DDL 不一致\narchive: %s\nddl:     %s", archive, ddl)
	}
	// 相关列必须在 UPDATE OF 清单里（漏一列 = 该列变化等兜底窗口）。
	for _, col := range itemColumns {
		if !strings.Contains(ddl, col) {
			t.Fatalf("FuncDDL 缺少相关列 %q", col)
		}
	}
	for _, col := range libraryColumns {
		if !strings.Contains(ddl, col) {
			t.Fatalf("FuncDDL 缺少库相关列 %q", col)
		}
	}
	// 无关高频列不许进清单（进了就退回整表指纹的老毛病）。
	for _, col := range []string{
		"probe_status", "enrich_status", "last_scraped_at",
		"scan_progress", "next_refresh_at", "last_refresh_status",
	} {
		if strings.Contains(ddl, col) {
			t.Fatalf("FuncDDL 不应包含无关列 %q", col)
		}
	}
}

const projChangeFixtureDDL = `
DROP TABLE IF EXISTS emby_items CASCADE;
DROP TABLE IF EXISTS emby_libraries CASCADE;
DROP TABLE IF EXISTS system_configs CASCADE;
DROP SEQUENCE IF EXISTS proj_source_version_seq;
DROP FUNCTION IF EXISTS proj_source_bump() CASCADE;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_libraries (
	id bigint PRIMARY KEY, is_enabled boolean, is_virtual boolean,
	merge_same boolean, item_count bigint, cover_path text,
	scan_progress text, next_refresh_at timestamptz);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, library_id bigint, item_type text, name text,
	production_year bigint, merged_into_id bigint, is_hidden boolean,
	deleted_at timestamptz, is_announced boolean, series_id bigint,
	season_number bigint, episode_number bigint, sort_name text,
	poster_path text, primary_image_url text, tmdb_id text, imdb_id text,
	tvdb_id text, overview text, has_identity boolean,
	date_added timestamptz, probe_status text, enrich_status text);
INSERT INTO emby_libraries (id, is_enabled, is_virtual, merge_same, item_count)
	VALUES (1, true, false, true, 1);
INSERT INTO emby_items (id, library_id, item_type, name, probe_status)
	VALUES (1, 1, 'movie', 'm1', 'pending');`

func projChangeTestPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, projChangeFixtureDDL); err != nil {
		t.Fatalf("setup fixture: %v", err)
	}
	return pool
}

func TestEnsureAndFingerprintRelevance(t *testing.T) {
	pool := projChangeTestPool(t)
	ctx := context.Background()

	// ensure 前：序列不存在 → 回落 stat 口径。
	fp, err := Fingerprint(ctx, pool)
	if err != nil {
		t.Fatalf("Fingerprint before ensure: %v", err)
	}
	if !strings.HasPrefix(fp, "stat:") {
		t.Fatalf("ensure 前应回落 stat 口径: %q", fp)
	}

	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("Ensure first: %v", err)
	}
	// 哈希门：第二次 ensure 不重放 DDL（触发器 OID 不变）。
	var oid1, oid2 uint32
	if err := pool.QueryRow(ctx, `
		SELECT oid FROM pg_trigger
		WHERE tgrelid = to_regclass('emby_items')
		  AND tgname = 'trg_proj_source_items_upd'`).Scan(&oid1); err != nil {
		t.Fatalf("查触发器 oid: %v", err)
	}
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("Ensure second: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT oid FROM pg_trigger
		WHERE tgrelid = to_regclass('emby_items')
		  AND tgname = 'trg_proj_source_items_upd'`).Scan(&oid2); err != nil {
		t.Fatalf("查触发器 oid2: %v", err)
	}
	if oid2 != oid1 {
		t.Fatalf("哈希未变时不应重建触发器：oid %d -> %d", oid1, oid2)
	}

	base, err := Fingerprint(ctx, pool)
	if err != nil {
		t.Fatalf("Fingerprint base: %v", err)
	}
	if !strings.HasPrefix(base, "seq:") {
		t.Fatalf("ensure 后应为 seq 口径: %q", base)
	}

	// 无关列更新不推进指纹（probe/enrich/扫描进度/动态库刷新）。
	for _, stmt := range []string{
		`UPDATE emby_items SET probe_status = 'done' WHERE id = 1`,
		`UPDATE emby_items SET enrich_status = 'done' WHERE id = 1`,
		`UPDATE emby_libraries SET scan_progress = '{}' WHERE id = 1`,
		`UPDATE emby_libraries SET next_refresh_at = now() WHERE id = 1`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("irrelevant update %q: %v", stmt, err)
		}
		if fp, err := Fingerprint(ctx, pool); err != nil || fp != base {
			t.Fatalf("无关列更新后指纹应不变：base=%q got=%q err=%v（%s）", base, fp, err, stmt)
		}
	}

	// 相关列更新/插入/删除逐个推进指纹。
	prev := base
	for _, stmt := range []string{
		`UPDATE emby_items SET name = 'm1x' WHERE id = 1`,
		`UPDATE emby_items SET poster_path = '/p.jpg' WHERE id = 1`,
		`UPDATE emby_libraries SET item_count = 2 WHERE id = 1`,
		`UPDATE emby_libraries SET merge_same = false WHERE id = 1`,
		`INSERT INTO emby_items (id, library_id, item_type, name) VALUES (2, 1, 'episode', 'e1')`,
		`DELETE FROM emby_items WHERE id = 2`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("relevant write %q: %v", stmt, err)
		}
		fp, err := Fingerprint(ctx, pool)
		if err != nil {
			t.Fatalf("Fingerprint after %q: %v", stmt, err)
		}
		if fp == prev {
			t.Fatalf("相关写入后指纹应推进：prev=%q got=%q（%s）", prev, fp, stmt)
		}
		prev = fp
	}
}
