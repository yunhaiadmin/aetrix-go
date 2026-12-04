package tgbot

// 迁移后审计第二轮附带发现回归：queries.go 的 userJobs /
// latestJob 曾查生产不存在的表 transfer_jobs（实表
// emby_transfer_jobs），searchhelp.go 的 resolveScopeIDs 曾查
// libraries（实表 emby_libraries）——相关 TG 功能在生产必然
// 报错（查询失败被吞成空结果）。修复时同文件复查另发现
// NewestReadyVariant 两处查 transfer_variants（实表
// emby_transfer_variants），一并改对并纳入本测试。本测试按
// 实表名建 schema，断言各处查询能真正读到行。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const auditR2TgbotSchema = `
	DROP TABLE IF EXISTS emby_transfer_jobs;
	CREATE TABLE emby_transfer_jobs (
		id bigserial PRIMARY KEY, item_id bigint, trigger text,
		owner_scope text, owner_ref text, dest_drive_id text,
		status text, error_kind text, created_at timestamp);
	INSERT INTO emby_transfer_jobs
		(item_id, trigger, owner_scope, owner_ref, dest_drive_id,
		 status, error_kind, created_at)
	VALUES (7, 'manual', 'user', '42', 'drive-x', 'ready', NULL, now());
	DROP TABLE IF EXISTS emby_libraries;
	CREATE TABLE emby_libraries (id bigint PRIMARY KEY, name text);
	INSERT INTO emby_libraries (id, name) VALUES (5, '库五');
	DROP TABLE IF EXISTS emby_transfer_variants;
	CREATE TABLE emby_transfer_variants (
		id bigserial PRIMARY KEY, item_id bigint, owner_scope text,
		owner_ref text, status text, variant_drive_id text,
		share_revoked_at timestamp);
	INSERT INTO emby_transfer_variants
		(item_id, owner_scope, owner_ref, status, variant_drive_id,
		 share_revoked_at)
	VALUES (7, 'user', '42', 'ready', 'drive-x', NULL),
		(7, 'source', '42', 'ready', 'drive-x', NULL);`

func auditR2TgbotBot(t *testing.T) *Bot {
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
	if _, err := pool.Exec(ctx, auditR2TgbotSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return &Bot{Pool: pool}
}

func TestUserJobsReadsTransferJobs(t *testing.T) {
	b := auditR2TgbotBot(t)
	jobs := b.userJobs(context.Background(), 42, nil)
	if len(jobs) != 1 {
		t.Fatalf("userJobs = %d 条, want 1（旧代码查 transfer_jobs 必然报错回空）", len(jobs))
	}
	if jobs[0].Status != "ready" {
		t.Errorf("Status = %q, want ready", jobs[0].Status)
	}
}

func TestLatestJobReadsTransferJobs(t *testing.T) {
	b := auditR2TgbotBot(t)
	j := b.latestJob(context.Background(), 42, 7)
	if j == nil {
		t.Fatal("latestJob = nil（旧代码查 transfer_jobs 必然报错回 nil）")
	}
	if j.Status != "ready" {
		t.Errorf("Status = %q, want ready", j.Status)
	}
}

func TestNewestReadyVariantReadsVariants(t *testing.T) {
	b := auditR2TgbotBot(t)
	v := b.NewestReadyVariant(context.Background(), 7, "user", "42")
	if v == nil {
		t.Fatal("NewestReadyVariant(user) = nil（旧代码查 transfer_variants 必然报错回 nil）")
	}
	v2 := b.NewestReadyVariant(context.Background(), 7, "source", "42")
	if v2 == nil {
		t.Fatal("NewestReadyVariant(source) = nil（旧代码查 transfer_variants 必然报错回 nil）")
	}
}

func TestResolveScopeIDsReadsLibraries(t *testing.T) {
	b := auditR2TgbotBot(t)
	got := b.resolveScopeIDs(context.Background(), []int64{5, 6})
	if len(got) != 1 || got[0] != 5 {
		t.Errorf("resolveScopeIDs = %v, want [5]（旧代码查 libraries 必然报错回空）", got)
	}
}
