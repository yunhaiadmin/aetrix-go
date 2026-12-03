package proto

// 迁移后审计 R1 第一轮（2026-12-04）读侧 NULL 扫描硬化回归：
//   - R1：loginUserByName 把 web_users.is_active/is_staff 扫进
//     普通 bool——#97 硬化了 biz 侧同名读点，proto 的 Emby
//     客户端登录主路径漏网，NULL 行用户登录直接失败（401）。
//   - R3：scanUMDRow 把 emby_user_media_data.played /
//     is_favorite / hide_from_resume 扫进普通 bool，NULL 行
//     整条目用户态读取报错。
//
// 修法统一按 #99 模式：指针中转扫，NULL 按 Python falsy
// 语义落 false。不改查询列单、不动写侧。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）；测试
// schema 的目标列照生产设为可空、无默认。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func auditNullScanPool(t *testing.T, schema string) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, schema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func TestLoginUserByNameNullFlags(t *testing.T) {
	pool := auditNullScanPool(t, `
		DROP TABLE IF EXISTS web_users;
		CREATE TABLE web_users (
			id bigint PRIMARY KEY, username text, emby_username text,
			password_hash text, is_active boolean, is_staff boolean);
		INSERT INTO web_users
			(id, username, emby_username, password_hash, is_active, is_staff)
		VALUES (1, 'nulluser', NULL, 'hash-1', NULL, NULL);`)
	ctx := context.Background()
	s := &Server{pool: pool}
	u := s.loginUserByName(ctx, "nulluser")
	if u == nil {
		t.Fatal("loginUserByName: nil（旧代码在此复现 NULL 扫描失败→登录 401）")
	}
	if u.isActive || u.isStaff {
		t.Errorf("isActive=%v isStaff=%v, want both false（NULL falsy）",
			u.isActive, u.isStaff)
	}
	if u.passwordHash != "hash-1" {
		t.Errorf("passwordHash = %q, want hash-1", u.passwordHash)
	}
}

func TestLoadUMDNullFlags(t *testing.T) {
	pool := auditNullScanPool(t, `
		DROP TABLE IF EXISTS emby_user_media_data;
		CREATE TABLE emby_user_media_data (
			id bigint PRIMARY KEY, user_id bigint NOT NULL,
			item_id bigint NOT NULL, playback_position_ticks bigint,
			max_position_ticks bigint, play_count bigint,
			played boolean, is_favorite boolean, hide_from_resume boolean,
			last_played_at timestamp, updated_at timestamp);
		INSERT INTO emby_user_media_data
			(id, user_id, item_id, playback_position_ticks,
			 max_position_ticks, play_count, played, is_favorite,
			 hide_from_resume, last_played_at, updated_at)
		VALUES (1, 1, 2, 100, NULL, 3, NULL, NULL, NULL, NULL, NULL);`)
	ctx := context.Background()
	s := &Server{pool: pool}
	u, err := s.loadUMD(ctx, 1, 2)
	if err != nil {
		t.Fatalf("loadUMD: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if u == nil {
		t.Fatal("loadUMD: nil row")
	}
	if u.Played || u.IsFavorite || u.HideFromResume {
		t.Errorf("Played=%v IsFavorite=%v HideFromResume=%v, want all false（NULL falsy）",
			u.Played, u.IsFavorite, u.HideFromResume)
	}
	if u.PlayCount != 3 {
		t.Errorf("PlayCount = %d, want 3", u.PlayCount)
	}
}
