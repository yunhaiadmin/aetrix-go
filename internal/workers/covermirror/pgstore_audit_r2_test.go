package covermirror

// 迁移后审计第二轮 R1 读侧回归：emby_cover_mirrors.created_at
// 可空、无 DB 默认；biz 入队 INSERT 曾漏写该列（写侧已补），
// 存量/异常路径混入的 created_at=NULL 行不许让 ClaimDueRows
// 整批扫描失败——扫描侧指针中转，NULL 落零值。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const auditR2MirrorSchema = `
	DROP TABLE IF EXISTS emby_cover_mirrors;
	CREATE TABLE emby_cover_mirrors (
		source_hash text PRIMARY KEY, source_url text, source text,
		backend text, status text, mirror_rel text, content_type text,
		local_path_hint text, attempts integer, last_error_kind text,
		next_attempt_at timestamp, created_at timestamp,
		updated_at timestamp);
	INSERT INTO emby_cover_mirrors
		(source_hash, source_url, source, backend, status, attempts,
		 created_at, updated_at)
	VALUES ('h-r2', 'https://example.com/x.jpg', 'remote', 'local',
		'pending', 0, NULL, now());`

func TestClaimDueRowsNullCreatedAt(t *testing.T) {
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
	if _, err := pool.Exec(ctx, auditR2MirrorSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	store := NewPgStore(pool, t.TempDir(), 3, nil)
	rows, err := store.ClaimDueRows(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDueRows: %v（旧代码在此复现 can't scan NULL into *time.Time）", err)
	}
	if len(rows) != 1 {
		t.Fatalf("claimed = %d, want 1", len(rows))
	}
	if rows[0].SourceHash != "h-r2" {
		t.Errorf("SourceHash = %q, want h-r2", rows[0].SourceHash)
	}
}
