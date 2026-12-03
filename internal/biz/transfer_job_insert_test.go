package biz

// INSERT 漏列扫荡回归（与 teams.plan_streams 同类）：
// emby_transfer_jobs.reschedule_count 生产为 NOT NULL 无默认
// （Python emby_server/models.py:1980，ORM default=0），
// createManualTransferJob 的 INSERT 曾漏写该列——生产 schema
// 下插入当下即撞非空约束。schema 照生产关键约束自建（该列
// NOT NULL 无默认），MB_TEST_DATABASE_URL 门控（未设 skip）。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const transferJobsTestSchema = `
	DROP TABLE IF EXISTS emby_transfer_jobs;
	DROP TABLE IF EXISTS emby_transfer_variants;
	CREATE TABLE emby_transfer_variants (
		id bigserial PRIMARY KEY, item_id bigint,
		owner_scope text, status text);
	CREATE TABLE emby_transfer_jobs (
		id bigserial PRIMARY KEY,
		item_id bigint NOT NULL, trigger text NOT NULL,
		drive_id text, provider text NOT NULL,
		owner_scope text NOT NULL, owner_ref text,
		dest_drive_id text, status text NOT NULL,
		attempts integer NOT NULL,
		reschedule_count integer NOT NULL,
		gate_rebuild boolean, cooldown_until timestamp,
		created_at timestamp, updated_at timestamp);`

func TestCreateManualTransferJobInsertRescheduleCount(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	t.Setenv("TRANSFER_VARIANT_ENABLED", "1")
	// 唤醒 publish 尽力而为：给坏 URL 让 riskRedis 直接返回 nil，
	// 测试不依赖 Redis。
	t.Setenv("REDIS_URL", "://bad")
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, transferJobsTestSchema); err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool}
	job, terr := s.createManualTransferJob(ctx, 4242, "file-abc", "drive-1", false)
	if terr != nil {
		t.Fatalf("createManualTransferJob: kind=%s msg=%s", terr.kind, terr.msg)
	}
	if job.id == 0 {
		t.Fatalf("job id 未回填")
	}
	var resched, attempts int64
	var status, trigger string
	if err := pool.QueryRow(ctx,
		`SELECT reschedule_count, attempts, status, trigger
		 FROM emby_transfer_jobs WHERE id = $1`, job.id,
	).Scan(&resched, &attempts, &status, &trigger); err != nil {
		t.Fatal(err)
	}
	if resched != 0 {
		t.Errorf("reschedule_count = %d, want 0（ORM default）", resched)
	}
	if attempts != 0 || status != "pending" || trigger != "manual" {
		t.Errorf("job = attempts %d status %q trigger %q, want 0/pending/manual",
			attempts, status, trigger)
	}
}
