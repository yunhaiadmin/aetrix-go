package proto

// L-062 回归钉：eligibleTeamRow 的成员分支 JOIN 查询曾用裸 id 列，
// id 在 teams 与 team_members 两表都有 → Postgres 报
// `column reference "id" is ambiguous` 100% 报错，错误被调用方吞掉
// 后成员被误判为无团队、走不了团队流量池（生产 PG 日志 6h 13 条）。
// 本测试只走成员路径（用户不是任何团队的团长）钉死该分支：
// 修复前 JOIN 报错 → 函数回 (nil, false) 本测试红；修复后应返回
// 所在团队行。顺带钉团长路径与解散团队过滤不回归。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// audit_null_scan_test 同口径；schema 只建函数实际读到的列。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func l062TeamPool(t *testing.T) *pgxpool.Pool {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS team_members;
		DROP TABLE IF EXISTS teams;
		CREATE TABLE teams (
			id bigint PRIMARY KEY, owner_id bigint NOT NULL,
			status text NOT NULL,
			plan_traffic_bytes bigint, plan_period_anchor_day bigint,
			plan_started_at timestamptz, plan_expires_at timestamptz);
		CREATE TABLE team_members (
			id bigint PRIMARY KEY, team_id bigint NOT NULL,
			user_id bigint NOT NULL, role text NOT NULL DEFAULT 'member');
		INSERT INTO teams
			(id, owner_id, status, plan_traffic_bytes,
			 plan_period_anchor_day, plan_started_at, plan_expires_at)
		VALUES
			(10, 101, 'active', 1099511627776, 1,
			 now() - interval '30 days', now() + interval '30 days'),
			(11, 303, 'dissolved', 1099511627776, 1,
			 now() - interval '30 days', now() + interval '30 days');
		INSERT INTO team_members (id, team_id, user_id, role) VALUES
			(1, 10, 202, 'member'),
			(2, 11, 404, 'member');`)
	if err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func TestEligibleTeamRowMemberJoin(t *testing.T) {
	pool := l062TeamPool(t)
	ctx := context.Background()
	s := &Server{pool: pool}

	// 成员路径（本缺陷本体）：202 不是团长、是团队 10 的成员，
	// 只能经 JOIN 分支命中。修复前该查询报 id 二义、回 (nil,false)。
	row, ok, err := s.eligibleTeamRow(ctx, 202)
	if err != nil {
		t.Fatalf("eligibleTeamRow(202): %v", err)
	}
	if !ok || row == nil {
		t.Fatal("eligibleTeamRow(202): 无团队（旧代码在此复现 JOIN id 二义报错被吞）")
	}
	if row.ID != 10 || row.OwnerID != 101 {
		t.Errorf("row = {ID:%d OwnerID:%d}, want {10 101}", row.ID, row.OwnerID)
	}
	if row.PlanTrafficBytes == nil || *row.PlanTrafficBytes != 1099511627776 {
		t.Errorf("PlanTrafficBytes = %v, want 1099511627776", row.PlanTrafficBytes)
	}

	// 团长路径不回归：101 是团队 10 的团长，第一条单表查询命中。
	row, ok, err = s.eligibleTeamRow(ctx, 101)
	if err != nil {
		t.Fatalf("eligibleTeamRow(101): %v", err)
	}
	if !ok || row == nil || row.ID != 10 {
		t.Fatalf("eligibleTeamRow(101) = %v, %v；want 团队 10", row, ok)
	}

	// 解散团队的成员不算数：404 只在已解散的团队 11 里。
	if _, ok, err := s.eligibleTeamRow(ctx, 404); err != nil {
		t.Fatalf("eligibleTeamRow(404): %v", err)
	} else if ok {
		t.Error("eligibleTeamRow(404): 解散团队成员应判无团队")
	}

	// 无关用户无团队。
	if _, ok, err := s.eligibleTeamRow(ctx, 999); err != nil {
		t.Fatalf("eligibleTeamRow(999): %v", err)
	} else if ok {
		t.Error("eligibleTeamRow(999): 应判无团队")
	}
}
