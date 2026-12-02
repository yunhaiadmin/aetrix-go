package biz

// DV-78 回归：accounts.getUserTeam 与 Python teams.get_user_team
// 的两步法团长优先口径有两处分歧——
//   A 团长分支无 status 过滤：已解散的自有团队会短路成员分支，
//     本应落到成员团队的人被判无团队（或拿到解散团队）；
//   B 团长分支 ORDER BY id ASC：多支未解散自有团队时取了最旧
//     的一支，Python 是 id DESC 取最新。
//
// 本文件按 cedar models 的列名建最小表（teams / team_members），
// 逐格对 Python 口径：
//   - 团长：owner_id=uid AND status!='dissolved' ORDER BY id DESC
//     LIMIT 1，命中返回 (team, "owner")；
//   - 成员：team_members 取该 user 首行（user_id 全局唯一至多
//     一行），再查团队，团队不存在或 dissolved → (0, "")，否则
//     (team, role 原样)。
//
// 参照实现：同包 econGetUserTeam 已是 Python 口径，本次回改与
// 它同形。真库门控与 dv22/mb1318 同口径：MB_TEST_DATABASE_URL
// 未设自动 skip。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDV78GetUserTeam(t *testing.T) {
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
	// 列名逐字对 cedar models.py：Team(owner_id / status)、
	// TeamMember(team_id / user_id / role)。
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS team_members;
		DROP TABLE IF EXISTS teams;
		CREATE TABLE teams (
			id bigint PRIMARY KEY,
			owner_id bigint NOT NULL,
			status varchar(20) NOT NULL);
		CREATE TABLE team_members (
			id bigint PRIMARY KEY,
			team_id bigint NOT NULL,
			user_id bigint NOT NULL,
			role varchar(20) NOT NULL DEFAULT 'member');
		INSERT INTO teams (id, owner_id, status) VALUES
			(10, 101, 'dissolved'),
			(11, 102, 'dissolved'),
			(20, 201, 'active'),
			(30, 103, 'active'),
			(31, 103, 'active'),
			(40, 104, 'active'),
			(41, 202, 'active'),
			(50, 203, 'dissolved');
		INSERT INTO team_members (id, team_id, user_id, role) VALUES
			(1, 20, 101, 'member'),
			(2, 41, 104, 'member'),
			(3, 50, 105, 'member'),
			(4, 999, 106, 'member');`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	cases := []struct {
		userID   int64
		wantTeam int64
		wantRole string
		why      string
	}{
		{101, 20, "member", "①自有团队已解散、是别团成员 → 返回成员团队（分歧 A）"},
		{102, 0, "", "②仅解散团队、无成员行 → 无团队"},
		{103, 31, "owner", "③两支未解散自有团队 → 取 id 大者（分歧 B）"},
		{104, 40, "owner", "④团长优先于成员归属"},
		{105, 0, "", "⑤成员团队已解散 → 无团队"},
		{106, 0, "", "⑥孤儿成员行（团队不存在）→ 无团队"},
		{107, 0, "", "⑦无任何归属 → 无团队"},
	}
	for _, c := range cases {
		teamID, role, err := s.getUserTeam(ctx, nil, c.userID)
		if err != nil {
			t.Errorf("getUserTeam(%d) err = %v（%s）", c.userID, err, c.why)
			continue
		}
		if teamID != c.wantTeam || role != c.wantRole {
			t.Errorf("getUserTeam(%d) = (%d, %q), want (%d, %q)（%s）",
				c.userID, teamID, role, c.wantTeam, c.wantRole, c.why)
		}
	}
}
