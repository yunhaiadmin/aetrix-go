package proto

// 回归：播放合并副本时按需探测入队（probe_worker.maybe_enqueue）。
// 旧 probeNeedsItem 见 merged_into_id 非空即拒绝，合并副本（如
// 《凡人修仙传》S01E188 的 HDR10 版本）播放时不会提权探测；同时
// probeNeedsStreamBackfill 只认 done，被 Triage 标 skipped 的缺流
// 副本播放时也不会补流。合并副本在未软删时与主条目一样是独立
// MediaSource，应按同一口径入队/补流。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestProbeNeedsItemAllowsMergedCopy(t *testing.T) {
	s := &Server{}
	merged := int64(6087)
	it := &s5Item{ID: 6088, Type: "episode", FilePath: "mount://1/凡人修仙传/S01E188-2160p-HDR10.mkv"}

	if !s.probeNeedsItem(it, &probeRow{MergedIntoID: &merged}) {
		t.Errorf("probeNeedsItem(未软删合并副本缺 codec) = false，want true")
	}
	deleted := time.Now()
	if s.probeNeedsItem(it, &probeRow{MergedIntoID: &merged, DeletedAt: &deleted}) {
		t.Errorf("probeNeedsItem(已软删合并副本) = true，want false")
	}
	if s.probeNeedsItem(it, &probeRow{MergedIntoID: &merged, VideoCodec: "hevc", DurationTks: 2520000000}) {
		t.Errorf("probeNeedsItem(合并副本 codec+duration 齐全) = true，want false（交给补流判定）")
	}
}

func TestProbeNeedsStreamBackfillAllowedStatuses(t *testing.T) {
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
		);`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	merged := int64(6087)
	s := &Server{pool: pool, s5: &s5Fields{startedAt: time.Now()}}
	it := &s5Item{ID: 6088, Type: "episode", FilePath: "mount://1/凡人修仙传/S01E188-2160p-HDR10.mkv"}
	for _, st := range []string{"done", "skipped", "pending"} {
		pr := &probeRow{Status: st, VideoCodec: "hevc", DurationTks: 2520000000, MergedIntoID: &merged}
		if !s.probeNeedsStreamBackfill(ctx, it, pr) {
			t.Errorf("probeNeedsStreamBackfill(status=%s、合并副本从未探过、无内部流) = false，want true", st)
		}
	}
	if s.probeNeedsStreamBackfill(ctx, it, &probeRow{Status: "probing", VideoCodec: "hevc", DurationTks: 2520000000, MergedIntoID: &merged}) {
		t.Errorf("probeNeedsStreamBackfill(status=probing) = true，want false")
	}
	deleted := time.Now()
	if s.probeNeedsStreamBackfill(ctx, it, &probeRow{Status: "skipped", VideoCodec: "hevc", DurationTks: 2520000000, MergedIntoID: &merged, DeletedAt: &deleted}) {
		t.Errorf("probeNeedsStreamBackfill(已软删) = true，want false")
	}
}
