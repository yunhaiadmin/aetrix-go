package proto

// 回归：播放侧补流判定与 ClaimRows 第二分支口径不一致。
// done+有 codec+duration+从未探过+无内部流的行（2026-12-12
// step90 前被 Triage 误标 done 的 2943 条生产形态），播放时
// probeNeedsItem 为假、probeNeedsStreamBackfill 因 last_probed_at
// 为空也为假，永不排队补流。修法：从未探过同样算补流候选，
// 已探过的仍受进程启动时刻新鲜度门约束。
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestProbeNeedsStreamBackfillNeverProbed(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("建连接池失败: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("无本地真 Postgres: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_media_streams;
		CREATE TABLE emby_media_streams (
			id bigint PRIMARY KEY,
			item_id bigint NOT NULL,
			is_external boolean
		);
		INSERT INTO emby_media_streams (id, item_id, is_external) VALUES (1, 2, false)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	s := &Server{pool: pool, s5: &s5Fields{startedAt: time.Now()}}
	it := &s5Item{ID: 1, Type: "episode", FilePath: "mount://2/剧A/S01E01.mkv"}
	never := &probeRow{Status: "done", VideoCodec: "h264", DurationTks: 2520000000}
	if s.probeNeedsItem(it, never) {
		t.Fatalf("前置条件不成立：probeNeedsItem(done codec+duration) 应为 false")
	}
	if !s.probeNeedsStreamBackfill(ctx, it, never) {
		t.Errorf("probeNeedsStreamBackfill(done、从未探过、无内部流) = false，want true")
	}
	it2 := &s5Item{ID: 2, Type: "episode", FilePath: "mount://2/剧A/S01E02.mkv"}
	if s.probeNeedsStreamBackfill(ctx, it2, never) {
		t.Errorf("probeNeedsStreamBackfill(done、从未探过、已有内部流) = true，want false")
	}
	now := time.Now().Add(time.Hour)
	probedAfterStart := &probeRow{Status: "done", VideoCodec: "h264", DurationTks: 2520000000, LastProbedAt: &now}
	if s.probeNeedsStreamBackfill(ctx, it, probedAfterStart) {
		t.Errorf("probeNeedsStreamBackfill(done、本进程已探、无内部流) = true，want false（新鲜度门）")
	}
}
