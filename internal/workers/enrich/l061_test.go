package enrich

// L-061 回归：enrich janitor 的 playSignal 在 episode/season 分支查
// 追剧信号时把 emby_series_follows 的列名写错（series_id，实际列
// 是 series_item_id），查询 100% 报错、错误又被 err == nil && followed
// 吞掉，followed 恒为 false——已追剧的剧集/季永远拿不到追剧信号。
// 生产实测：2026-12-04 14:10 前后 6 小时内 Postgres 日志
// `column "series_id" does not exist at character 63` 28,788 条。
// 本测试按生产列名建最小表，钉住：有 active 追剧行时 playSignal 为 true。
// 真库门控与 dv73 同口径：MB_TEST_DATABASE_URL 未设自动 skip。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestL061PlaySignalFollowColumn(t *testing.T) {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_user_media_data;
		DROP TABLE IF EXISTS emby_series_follows;
		DROP TABLE IF EXISTS emby_items;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY,
			item_type varchar(20) NOT NULL,
			series_id bigint);
		CREATE TABLE emby_user_media_data (
			item_id bigint PRIMARY KEY,
			played boolean NOT NULL DEFAULT false,
			playback_position_ticks bigint NOT NULL DEFAULT 0,
			play_count bigint NOT NULL DEFAULT 0);
		CREATE TABLE emby_series_follows (
			id bigint PRIMARY KEY,
			user_id integer NOT NULL,
			series_item_id integer NOT NULL,
			status varchar(20) NOT NULL,
			created_at timestamptz,
			updated_at timestamptz);
		INSERT INTO emby_items (id, item_type, series_id) VALUES
			(100, 'series', NULL),
			(101, 'episode', 100),
			(102, 'season', 100);
		INSERT INTO emby_series_follows (id, user_id, series_item_id, status) VALUES
			(1, 7, 100, 'active');`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	env := &Env{Pool: pool}

	// 追剧信号：episode 与 season 都应因 active 追剧行返回 true。
	for _, tc := range []struct {
		name string
		id   int64
		typ  string
	}{
		{"episode", 101, "episode"},
		{"season", 102, "season"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := NewItemFromRow(map[string]any{
				"id": int64(tc.id), "item_type": tc.typ, "series_id": int64(100),
			})
			if got := env.playSignal(ctx, it); !got {
				t.Fatalf("playSignal(%s id=%d)=false，want true：active 追剧行应给出播放信号", tc.typ, tc.id)
			}
		})
	}

	// 对照：删掉追剧行后信号消失（排除“恒 true”的假绿）。
	if _, err := pool.Exec(ctx, `DELETE FROM emby_series_follows`); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	it := NewItemFromRow(map[string]any{
		"id": int64(101), "item_type": "episode", "series_id": int64(100),
	})
	if got := env.playSignal(ctx, it); got {
		t.Fatalf("playSignal(episode, 无追剧行)=true，want false")
	}
}
