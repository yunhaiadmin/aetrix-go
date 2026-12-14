package biz

// #358 深审 P2-1 回归：识别审查重复处置落账守卫。
// 顺序重复有 irevLoadPending 的 409 挡着，但落账 UPDATE 无状态
// 条件：两个并发处置（忽略+重跑、或连点两次确认）都能通过
// pending 检查，后写覆盖先写。守卫口径：irevMarkResolved 只许
// pending→终态，重复落账必须报错，调用方据此回 409。
// 真库自证：MB_TEST_DATABASE_URL 未设时跳过。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestIrevMarkResolvedRepeatGuard(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_identify_review_tasks;
		CREATE TABLE emby_identify_review_tasks (
			id bigserial PRIMARY KEY, item_id bigint, status text,
			resolved_by bigint, resolved_at timestamp,
			resolved_tmdb_id text, updated_at timestamp);
		INSERT INTO emby_identify_review_tasks (id, item_id, status)
		VALUES (1, 100, 'pending')`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool}
	if err := s.irevMarkResolved(ctx, 1, 9, "ignored", nil); err != nil {
		t.Fatalf("首次落账应成功: %v", err)
	}
	if err := s.irevMarkResolved(ctx, 1, 9, "requeued", nil); err == nil {
		t.Fatal("重复落账应报错（旧口径无状态条件，后写覆盖先写）")
	}
	var status string
	if err := pool.QueryRow(ctx,
		`SELECT status FROM emby_identify_review_tasks WHERE id = 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "ignored" {
		t.Fatalf("状态应保持首次处置 ignored，实际 %s", status)
	}
}
