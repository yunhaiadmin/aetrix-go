package builtin

// #358 深审 P2-1 回归：工单重复关单守卫。
// 旧口径 hAdminClose 无条件 UPDATE + 无条件通知：连点两次确认
// 关同一张单，用户收到两份「工单已关闭」+ 两张 TG 卡。守卫
// 口径：closeTicketOnce 条件 UPDATE，首次 closedNow=true，
// 重复 closedNow=false（调用方据此只记审计、不再通知）。
// 真库自证：MB_TEST_DATABASE_URL 未设时跳过。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCloseTicketOnceRepeatGuard(t *testing.T) {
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
		DROP TABLE IF EXISTS tickets;
		CREATE TABLE tickets (
			id bigserial PRIMARY KEY, user_id bigint, title text,
			category text, status text, priority text,
			created_at timestamp, updated_at timestamp);
		INSERT INTO tickets (id, user_id, title, category, status, priority, created_at, updated_at)
		VALUES (1, 7, '守卫测试工单', 'other', 'open', 'medium', now(), now())`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	m := &ticketsModule{deps: &Deps{Pool: pool}}

	closeOnce := func() bool {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		ownerID, title, closedNow, err := m.closeTicketOnce(ctx, tx, 1, nil)
		if err != nil {
			t.Fatalf("closeTicketOnce: %v", err)
		}
		if ownerID != 7 || title != "守卫测试工单" {
			t.Fatalf("owner/title 不符: %d %q", ownerID, title)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return closedNow
	}
	if !closeOnce() {
		t.Fatal("首次关单 closedNow 应为 true")
	}
	if closeOnce() {
		t.Fatal("重复关单 closedNow 应为 false（否则会重复通知用户）")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM tickets WHERE id = 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "closed" {
		t.Fatalf("状态应为 closed，实际 %s", status)
	}
}
