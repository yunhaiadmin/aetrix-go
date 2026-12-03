package proto

// INSERT 漏列扫荡回归（与 teams.plan_streams 同类）：
// emby_transfer_jobs.reschedule_count 生产为 NOT NULL 无默认
// （Python emby_server/models.py:1980，ORM default=0），
// createSourceJob 的 INSERT 曾漏写该列——生产 schema 下插入
// 当下即撞非空约束。schema 照生产关键约束自建（该列
// NOT NULL 无默认），MB_TEST_DATABASE_URL 门控（未设 skip）。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCreateSourceJobInsertRescheduleCount(t *testing.T) {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_transfer_jobs;
		CREATE TABLE emby_transfer_jobs (
			id bigserial PRIMARY KEY,
			item_id bigint NOT NULL, trigger text NOT NULL,
			drive_id text, provider text NOT NULL,
			owner_scope text NOT NULL, owner_ref text,
			dest_drive_id text, status text NOT NULL,
			attempts integer NOT NULL,
			reschedule_count integer NOT NULL,
			gate_rebuild boolean, cooldown_until timestamp,
			created_at timestamp, updated_at timestamp);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool}
	jobID, err := s.createSourceJob(ctx, &s5Item{ID: 777}, "drive-1")
	if err != nil {
		t.Fatalf("createSourceJob: %v", err)
	}
	if jobID == 0 {
		t.Fatalf("job id 未回填")
	}
	var resched, attempts int64
	var status, trigger string
	if err := pool.QueryRow(ctx,
		`SELECT reschedule_count, attempts, status, trigger
		 FROM emby_transfer_jobs WHERE id = $1`, jobID,
	).Scan(&resched, &attempts, &status, &trigger); err != nil {
		t.Fatal(err)
	}
	if resched != 0 {
		t.Errorf("reschedule_count = %d, want 0（ORM default）", resched)
	}
	if attempts != 0 || status != "pending" || trigger != "auto" {
		t.Errorf("job = attempts %d status %q trigger %q, want 0/pending/auto",
			attempts, status, trigger)
	}
}
