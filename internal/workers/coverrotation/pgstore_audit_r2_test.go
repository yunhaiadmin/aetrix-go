package coverrotation

// 迁移后审计第二轮 R3 读侧回归：emby_libraries.cover_auto_regen
// 可空、无 DB 默认；动态库/平台库建行 INSERT 曾漏写该列
// （写侧已补），存量 NULL 行不许让 ListLibraries 扫描失败——
// 列单照 biz libColsFull 先例 COALESCE(cover_auto_regen,false)。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const auditR2LibrarySchema = `
	DROP TABLE IF EXISTS emby_libraries;
	CREATE TABLE emby_libraries (
		id bigint PRIMARY KEY, guid text, name text,
		collection_type text, kind text, cover_path text,
		cover_template text, cover_title text, cover_subtitle text,
		cover_source text, cover_refresh_mode text,
		cover_auto_regen boolean, cover_hero_fingerprint text);
	INSERT INTO emby_libraries
		(id, guid, name, collection_type, kind, cover_auto_regen)
	VALUES (1, 'g-r2', '动态库', 'movies', 'dynamic', NULL);`

func TestListLibrariesNullCoverAutoRegen(t *testing.T) {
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
	if _, err := pool.Exec(ctx, auditR2LibrarySchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	store := NewPgStore(pool)
	libs, err := store.ListLibraries(ctx)
	if err != nil {
		t.Fatalf("ListLibraries: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if len(libs) != 1 {
		t.Fatalf("libs = %d, want 1", len(libs))
	}
	if libs[0].CoverAutoRegen {
		t.Errorf("CoverAutoRegen = true, want false（NULL 按 falsy 落 false）")
	}
}
