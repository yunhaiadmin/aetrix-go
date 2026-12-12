package probe

// 回归：Triage 第二步抢先标 done，架空 #317 的认领修复。
//
// 生产取证（2026-12-12，step90 部署后数分钟）：pending 2945→0、
// done +2943，样本集 probe_status=done 而 last_probed_at 全 NULL
// （从未探过），即被 Triage 标 done 而非探测完成。Triage 第二步
// 只看 shape + NOT missing，不看 last_probed_at、不看内部流；
// triageLoop 启动即跑，抢在 ClaimRows 认领前把「有 codec+
// duration、从未探过、无内部流」的行全标 done，与 ClaimRows
// 第二分支（从未探过且无内部流也认领补流）直接冲突。enrich
// NeedsProbe 对从未探过恒真会再排回 pending，每 6 小时 Triage
// 又标 done，乒乓下补流不可靠。
//
// 同类冲突第二处：认领后 processItem 的 streamBackfillCandidate
// 同样要求 last_probed_at 非空，从未探过的行 needsProbeItem 与
// streamBackfillCandidate 双假，被 FinishSkipFilled 直接标 done，
// 认领了也不探。
//
// 修法口径：Triage 第二步仅当 shape + NOT missing 且（已有内部流
// 或 last_probed_at IS NOT NULL）才标 done；从未探过且无内部流
// 的留给 ClaimRows 第二分支。NULL/skipped 形态的同类行由第三步
// 收编入队（与 L-080 missing 收编同理，否则永困 NULL/skipped）。
// streamBackfillCandidate 允许 last_probed_at 为空（与 ClaimRows
// 第二分支同口径）。内部流判定与 ClaimRows 一致：
// emby_media_streams.is_external IS NOT TRUE。
// 无本地真库时 Skip（口径同 L-080）。

import (
	"context"
	"testing"
	"time"
)

func TestTriageDoesNotDoneNeverProbedNoStreams(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	l080resetSchema(t, pool)

	// id 1：目标行——pending、有 codec+duration、从未探过、无内部流（生产形态）。
	// id 2：对照 A——pending、从未探过、已有内部流 → done。
	// id 3：对照 B——pending、已探过、无内部流 → done（既有口径）。
	// id 4：NULL 状态同目标形态 → 第三步收编 pending。
	// id 5：skipped 同目标形态 → 第三步收编 pending。
	// id 6：skipped、已探过、数据完整（L-080 反例 A）→ 不动。
	// id 7：pending、missing（无 codec）→ 不动，照常认领。
	// id 8：series 无路径 pending → 第一步 skipped。
	// id 9：pending、从未探过、只有外部流 → 仍 pending（外部流不算内部流）。
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, library_id, item_type, name, file_path, probe_status, probe_priority, probe_attempts, video_codec, duration_ticks, last_probed_at) VALUES
			(1, 2, 'episode', '第 1 集', 'mount://2/国产剧/剧A/Season 1/S01E01.mkv', 'pending', 100, 0, 'h264', 2520000000, NULL),
			(2, 2, 'episode', '第 2 集', 'mount://2/国产剧/剧A/Season 1/S01E02.mkv', 'pending', 100, 0, 'h264', 2520000000, NULL),
			(3, 2, 'episode', '第 3 集', 'mount://2/国产剧/剧A/Season 1/S01E03.mkv', 'pending', 100, 0, 'h264', 2520000000, now() - interval '2 days'),
			(4, 2, 'episode', '第 4 集', 'mount://2/国产剧/剧A/Season 1/S01E04.mkv', NULL, NULL, 0, 'h264', 2520000000, NULL),
			(5, 2, 'episode', '第 5 集', 'mount://2/国产剧/剧A/Season 1/S01E05.mkv', 'skipped', NULL, 0, 'h264', 2520000000, NULL),
			(6, 2, 'episode', '第 6 集', 'mount://2/国产剧/剧A/Season 1/S01E06.mkv', 'skipped', NULL, 0, 'h264', 2520000000, now() - interval '2 days'),
			(7, 2, 'episode', '第 7 集', 'mount://2/国产剧/剧A/Season 1/S01E07.mkv', 'pending', 100, 0, NULL, 0, NULL),
			(8, 2, 'series', '剧A', NULL, 'pending', 100, 0, NULL, NULL, NULL),
			(9, 2, 'episode', '第 9 集', 'mount://2/国产剧/剧A/Season 1/S01E09.mkv', 'pending', 100, 0, 'h264', 2520000000, NULL)`)
	if err != nil {
		t.Fatalf("seed 失败: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_media_streams (id, item_id, is_external) VALUES
			(1, 2, false),
			(2, 9, true)`); err != nil {
		t.Fatalf("seed 媒体流失败: %v", err)
	}

	st := NewPgStore(pool, Config{ItemTypesSorted: []string{"episode", "movie"}}, nil)
	stats, err := st.Triage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("Triage 失败: %v", err)
	}
	if stats.Done != 2 {
		t.Errorf("Triage Done = %d，want 2（仅对照 A/B）", stats.Done)
	}
	want := map[int64]string{
		1: "pending", // 目标行不得被标 done
		2: "done",
		3: "done",
		4: "pending", // NULL 收编
		5: "pending", // skipped 收编
		6: "skipped",
		7: "pending",
		8: "skipped",
		9: "pending", // 只有外部流
	}
	for id, w := range want {
		if got := l080status(t, pool, id); got != w {
			t.Errorf("id=%d Triage 后 probe_status = %q，want %q", id, got, w)
		}
	}

	// Triage 后目标行与收编行必须能被 ClaimRows 认领；done/skipped 不得认领。
	claimed, err := st.ClaimRows(ctx, 20, nil, time.Now())
	if err != nil {
		t.Fatalf("ClaimRows 失败: %v", err)
	}
	got := map[int64]bool{}
	for _, c := range claimed {
		got[c.ID] = true
	}
	for _, id := range []int64{1, 4, 5, 7, 9} {
		if !got[id] {
			t.Errorf("ClaimRows 未认领 id=%d（Triage 后应可认领），实得 %v", id, claimed)
		}
	}
	for _, id := range []int64{2, 3, 6, 8} {
		if got[id] {
			t.Errorf("ClaimRows 认领了 id=%d（不应认领），实得 %v", id, claimed)
		}
	}

	// 再跑一轮 Triage（模拟 6 小时周期）：已认领的 probing 行不动，
	// 不得把补流中的行标 done。
	if _, err := st.Triage(ctx, 5000, 0); err != nil {
		t.Fatalf("第二轮 Triage 失败: %v", err)
	}
	if got := l080status(t, pool, 1); got != "probing" {
		t.Errorf("第二轮 Triage 后目标行 id=1 probe_status = %q，want probing", got)
	}
}

// streamBackfillCandidate 与 ClaimRows 第二分支同口径：从未探过且
// 无内部流也是补流候选，否则认领后被 FinishSkipFilled 标 done。
func TestStreamBackfillCandidateNeverProbed(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	l080resetSchema(t, pool)

	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, library_id, item_type, name, file_path, probe_status, video_codec, duration_ticks, last_probed_at) VALUES
			(1, 2, 'episode', '第 1 集', 'mount://2/剧A/S01E01.mkv', 'probing', 'h264', 2520000000, NULL),
			(2, 2, 'episode', '第 2 集', 'mount://2/剧A/S01E02.mkv', 'probing', 'h264', 2520000000, NULL)`)
	if err != nil {
		t.Fatalf("seed 失败: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_media_streams (id, item_id, is_external) VALUES (1, 2, false)`); err != nil {
		t.Fatalf("seed 媒体流失败: %v", err)
	}

	r := &Runner{
		cfg:       Config{ItemTypes: map[string]bool{"episode": true, "movie": true}},
		store:     NewPgStore(pool, Config{ItemTypesSorted: []string{"episode", "movie"}}, nil),
		startedAt: time.Now(),
	}
	never := &ItemRow{ID: 1, ItemType: "episode", FilePath: "mount://2/剧A/S01E01.mkv", VideoCodec: "h264", DurationTicks: 2520000000}
	if r.needsProbeItem(never) {
		t.Fatalf("前置条件不成立：needsProbeItem(从未探过 codec+duration) 应为 false")
	}
	if !r.streamBackfillCandidate(ctx, never) {
		t.Errorf("streamBackfillCandidate(从未探过、无内部流) = false，want true（否则认领后被 skip-filled 标 done）")
	}
	withStreams := &ItemRow{ID: 2, ItemType: "episode", FilePath: "mount://2/剧A/S01E02.mkv", VideoCodec: "h264", DurationTicks: 2520000000}
	if r.streamBackfillCandidate(ctx, withStreams) {
		t.Errorf("streamBackfillCandidate(从未探过、已有内部流) = true，want false")
	}
	probedAfterStart := &ItemRow{ID: 1, ItemType: "episode", FilePath: "mount://2/剧A/S01E01.mkv", VideoCodec: "h264", DurationTicks: 2520000000}
	now := time.Now().Add(time.Hour)
	probedAfterStart.LastProbedAt = &now
	if r.streamBackfillCandidate(ctx, probedAfterStart) {
		t.Errorf("streamBackfillCandidate(本进程已探、无内部流) = true，want false（新鲜度门）")
	}
}
