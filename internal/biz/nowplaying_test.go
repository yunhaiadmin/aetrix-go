package biz

// #358 深审 P2-6 回归：放映带场数口径。
// 旧口径前端拿 now_playing.length 当场数，后端列表 LIMIT 10
// 截断，>10 场少报。守卫口径：快照列表仍截 10，但 Total/Users
// 是真实计数（聚合查询），已结束会话不计。
// 真库自证：MB_TEST_DATABASE_URL 未设时跳过。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNowPlayingSnapshotCounts(t *testing.T) {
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
		DROP TABLE IF EXISTS emby_playback_sessions;
		DROP TABLE IF EXISTS web_users;
		DROP TABLE IF EXISTS emby_items;
		CREATE TABLE web_users (id bigint PRIMARY KEY, username text);
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY, name text, item_type text,
			series_id bigint, duration_ticks bigint);
		CREATE TABLE emby_playback_sessions (
			id bigserial PRIMARY KEY, user_id bigint, item_id bigint,
			client_name text, device_name text, is_paused boolean,
			position_ticks bigint, start_time timestamp,
			last_update_at timestamp, ended_at timestamp);
		INSERT INTO web_users VALUES (1, 'alice'), (2, 'bob'), (3, 'carol');
		INSERT INTO emby_items VALUES
			(100, '测试剧', 'series', NULL, 0),
			(101, '第 1 集', 'episode', 100, 36000000000),
			(102, '测试电影', 'movie', NULL, 72000000000);
		-- 12 场在播（alice 6 / bob 4 / carol 2）+ 1 场已结束不计
		INSERT INTO emby_playback_sessions
			(user_id, item_id, client_name, device_name, is_paused,
			 position_ticks, start_time, last_update_at, ended_at)
		SELECT CASE WHEN g <= 6 THEN 1 WHEN g <= 10 THEN 2 ELSE 3 END,
		       CASE WHEN g % 2 = 0 THEN 101 ELSE 102 END,
		       'Rex', 'iPhone', false, 1000,
		       now(), now() + (g || ' seconds')::interval, NULL
		FROM generate_series(1, 12) g;
		INSERT INTO emby_playback_sessions
			(user_id, item_id, client_name, device_name, is_paused,
			 position_ticks, start_time, last_update_at, ended_at)
		VALUES (1, 102, 'Rex', 'iPhone', false, 1000, now(), now(), now())`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool}
	snap, err := s.nowPlayingSnapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Total != 12 {
		t.Fatalf("Total 应为真实场数 12，实际 %d", snap.Total)
	}
	if snap.Users != 3 {
		t.Fatalf("Users 应为去重人数 3，实际 %d", snap.Users)
	}
	if len(snap.Items) != 10 {
		t.Fatalf("列表应截断为 10 条，实际 %d", len(snap.Items))
	}
	// 最近更新在前：首条是 g=12（carol / 第 1 集 / 剧名回填）
	first := snap.Items[0].(*PyObj)
	if v, _ := first.Get("username"); v != "carol" {
		t.Fatalf("首条观看人应为 carol，实际 %v", v)
	}
	if v, _ := first.Get("series_name"); v != "测试剧" {
		t.Fatalf("剧集行应回填剧名，实际 %v", v)
	}
}
