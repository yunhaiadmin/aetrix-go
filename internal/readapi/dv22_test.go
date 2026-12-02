package readapi

// DV-22 回归：readapi 详情面 playEligibleTeam 的 SQL 把 teams 团长列
// 写成 t.owner_user_id——cedar models.Team 的实列是 owner_id
// （backend/models.py Team.owner_id；proto s5 的同口径查询用的就是
// owner_id）。PG 里该列不存在 → 整条 COUNT 查询报错 → 函数恒
// 返回 False，团队团长与成员在详情面一律拿不到团队播放资格。
//
// 本文件按 cedar models 的列名建最小表（teams / team_members），
// 逐格对 Python teams.play_eligible_team 口径：
//   - 团长/成员 + 团队 active + plan_expires_at 非空且未过期 → True
//   - 无团队、团队过期、pending_activation（已付款未开通）、
//     dissolved、plan_expires_at 为 NULL → False
//
// 真库门控与 mb14 同口径：MB_TEST_DATABASE_URL 未设自动 skip。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDV22PlayEligibleTeam(t *testing.T) {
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
	// 列名逐字对 cedar models.py：Team(owner_id / status /
	// plan_expires_at)、TeamMember(team_id / user_id)。
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS team_members;
		DROP TABLE IF EXISTS teams;
		CREATE TABLE teams (
			id bigint PRIMARY KEY,
			owner_id bigint NOT NULL,
			status varchar(20) NOT NULL,
			plan_expires_at timestamp);
		CREATE TABLE team_members (
			id bigint PRIMARY KEY,
			team_id bigint NOT NULL,
			user_id bigint NOT NULL,
			role varchar(20) NOT NULL DEFAULT 'member');
		INSERT INTO teams (id, owner_id, status, plan_expires_at) VALUES
			(1, 101, 'active',             now() + interval '30 days'),
			(2, 201, 'active',             now() - interval '1 day'),
			(3, 301, 'pending_activation', now() + interval '30 days'),
			(4, 401, 'dissolved',          now() + interval '30 days'),
			(5, 501, 'active',             NULL);
		INSERT INTO team_members (id, team_id, user_id, role) VALUES
			(1, 1, 101, 'owner'),
			(2, 1, 102, 'member'),
			(3, 2, 202, 'member'),
			(4, 3, 302, 'member'),
			(5, 4, 402, 'member'),
			(6, 5, 502, 'member');`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{store: &store{pool: pool}, log: slog.Default()}
	cases := []struct {
		userID int64
		want   bool
		why    string
	}{
		{101, true, "团长：active 且未过期"},
		{102, true, "成员：active 且未过期"},
		{999, false, "无任何团队归属"},
		{201, false, "团长：团队已过期"},
		{202, false, "成员：团队已过期"},
		{301, false, "团长：pending_activation 未开通"},
		{302, false, "成员：pending_activation 未开通"},
		{401, false, "团长：团队已解散"},
		{402, false, "成员：团队已解散"},
		{501, false, "团长：plan_expires_at 为 NULL"},
		{502, false, "成员：plan_expires_at 为 NULL"},
	}
	for _, c := range cases {
		if got := s.playEligibleTeam(ctx, c.userID); got != c.want {
			t.Errorf("playEligibleTeam(%d) = %v, want %v（%s）",
				c.userID, got, c.want, c.why)
		}
	}
}
