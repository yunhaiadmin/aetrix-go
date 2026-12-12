package probe

// 回归：探测队列假死——有 codec+duration、从未探过、无内部媒体流的
// pending 行永不被认领。
//
// 生产取证（2026-12-12）：国产剧库 2943 条 episode probe_status=
// 'pending'、probe_priority=100（enrich MaybeQueueProbe 入队：
// NeedsProbe 对「从未探过」恒真）、已有 video_codec 与
// duration_ticks（NFO/扫描带入）、last_probed_at 全 NULL、无内部
// 媒体流。ClaimRows 第一分支 missingClause 不命中（codec 与
// duration 都不缺）；第二分支（有 codec、无内部流、重探补流）
// 要求 last_probed_at IS NOT NULL 且 < since（进程启动时刻），
// 从未探过的行被门外。Triage 第二步把这类行标 done、enrich
// 下一轮又排回 pending，乒乓永不认领；health pending_ready
// 2943、eta 245 小时为假象。
//
// 修法：第二分支允许 last_probed_at IS NULL（从未探过且无内部流
// 同样认领补流）；已探过的仍受 since 新鲜度门约束，探完
// last_probed_at 落当前时刻，不在本进程内反复认领。
// 无本地真库时 Skip（口径同 L-080）。

import (
	"context"
	"testing"
	"time"
)

func TestClaimRowsNeverProbedNoStreams(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	l080resetSchema(t, pool)

	since := time.Now()
	// id 1：目标行——生产形态：有 codec+duration、从未探过、无内部流、pending。
	// id 2：反例 A——已探过且 last_probed_at >= since（本进程已探），无内部流，不重认领。
	// id 3：反例 B——从未探过但已有内部流，不认领。
	// id 4：对照——已探过且 last_probed_at < since、无内部流，现有重探路径照常认领。
	// id 5：反例 C——series 无 file_path（不在探测类型内），不认领。
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, library_id, item_type, name, file_path, probe_status, probe_priority, probe_attempts, video_codec, duration_ticks, last_probed_at) VALUES
			(1, 2, 'episode', '第 1 集', 'mount://2/国产剧/剧A/Season 1/S01E01.mkv', 'pending', 100, 0, 'h264', 2520000000, NULL),
			(2, 2, 'episode', '第 2 集', 'mount://2/国产剧/剧A/Season 1/S01E02.mkv', 'pending', 100, 0, 'h264', 2520000000, $1),
			(3, 2, 'episode', '第 3 集', 'mount://2/国产剧/剧A/Season 1/S01E03.mkv', 'pending', 100, 0, 'h264', 2520000000, NULL),
			(4, 2, 'episode', '第 4 集', 'mount://2/国产剧/剧A/Season 1/S01E04.mkv', 'pending', 100, 0, 'h264', 2520000000, $1 - interval '2 days'),
			(5, 2, 'series', '剧A', NULL, 'pending', 100, 0, NULL, NULL, NULL)`,
		since.Add(time.Hour))
	if err != nil {
		t.Fatalf("seed 失败: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_media_streams (id, item_id, is_external) VALUES (1, 3, false)`); err != nil {
		t.Fatalf("seed 媒体流失败: %v", err)
	}

	st := NewPgStore(pool, Config{ItemTypesSorted: []string{"episode", "movie"}}, nil)
	claimed, err := st.ClaimRows(ctx, 10, nil, since)
	if err != nil {
		t.Fatalf("ClaimRows 失败: %v", err)
	}
	got := map[int64]bool{}
	for _, c := range claimed {
		got[c.ID] = true
	}
	if !got[1] {
		t.Errorf("ClaimRows 未认领目标行 id=1（有 codec+duration、从未探过、无内部流），实得 %v", claimed)
	}
	if !got[4] {
		t.Errorf("ClaimRows 未认领对照 id=4（已探过且早于 since、无内部流），实得 %v", claimed)
	}
	for _, notWant := range []int64{2, 3, 5} {
		if got[notWant] {
			t.Errorf("ClaimRows 认领了反例 id=%d（不应认领），实得 %v", notWant, claimed)
		}
	}
	if got := l080status(t, pool, 1); got != "probing" {
		t.Errorf("目标行 id=1 认领后 probe_status = %q，want probing", got)
	}
}
