package notify

// 审计二轮 R2 §5.1 同类漏网回归（#110 修了 tgbot 的 libraries /
// transfer_jobs / transfer_variants 三处错表名，漏了本处）：
// newmedia.go 的 libraryCollectionType 曾查生产不存在的表
// libraries（实表 emby_libraries）——每次新片入库通知都查询
// 报错、collectionType 恒 ""、libraryEmoji 的 collection_type
// 分支（movies→🎬、tvshows→📺）永不生效，只剩库名关键词兜底。
// 本测试按实表名建 schema（刻意不建 libraries 表），断言
// libraryCollectionType 能真正从 emby_libraries 读到行；旧
// 代码在此复现 relation "libraries" does not exist。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip，与
// internal/biz/audit_null_scan_test.go 同口径）；纯函数
// libraryEmoji 部分不走库。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const newmediaAuditR2Schema = `
	DROP TABLE IF EXISTS emby_libraries;
	CREATE TABLE emby_libraries (
		id bigint PRIMARY KEY, name text, collection_type text);
	INSERT INTO emby_libraries (id, name, collection_type) VALUES
		(1, '电影库', 'movies'),
		(2, '电视剧库', 'tvshows'),
		(3, '未分类库', NULL);`

func newmediaAuditPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, newmediaAuditR2Schema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func TestLibraryCollectionTypeReadsEmbyLibraries(t *testing.T) {
	pool := newmediaAuditPool(t)
	svc := &Service{Pool: pool, Log: slog.Default()}
	ctx := context.Background()

	if got := svc.libraryCollectionType(ctx, 1); got != "movies" {
		t.Errorf("library 1: got %q, want %q（旧代码查 libraries 必然报错回 \"\"）", got, "movies")
	}
	if got := svc.libraryCollectionType(ctx, 2); got != "tvshows" {
		t.Errorf("library 2: got %q, want %q", got, "tvshows")
	}
	// collection_type 为 NULL → ""（指针中转，与现行语义一致）。
	if got := svc.libraryCollectionType(ctx, 3); got != "" {
		t.Errorf("library 3 (NULL): got %q, want %q", got, "")
	}
	// 不存在的库 id → ""（no rows，不报错）。
	if got := svc.libraryCollectionType(ctx, 999); got != "" {
		t.Errorf("library 999 (missing): got %q, want %q", got, "")
	}
}

// libraryEmoji 的 collection_type 分支：库名无关键词时，
// 只有靠查到的 collection_type 才能分出 🎬/📺——旧代码下
// collectionType 恒 ""，这两分支永不生效。
func TestLibraryEmojiUsesCollectionType(t *testing.T) {
	if got := libraryEmoji("动作库", "movies"); got != "🎬" {
		t.Errorf("movies: got %q, want 🎬", got)
	}
	if got := libraryEmoji("纪录片库", "tvshows"); got != "📺" {
		t.Errorf("tvshows: got %q, want 📺", got)
	}
	if got := libraryEmoji("动作库", ""); got != "📚" {
		t.Errorf("empty type: got %q, want 📚", got)
	}
	// 库名关键词仍优先（与现行 libraryEmoji 顺序一致）。
	if got := libraryEmoji("电影库", "tvshows"); got != "🎬" {
		t.Errorf("name keyword first: got %q, want 🎬", got)
	}
}
