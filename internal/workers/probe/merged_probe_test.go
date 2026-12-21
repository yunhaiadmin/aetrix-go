package probe

// 回归：合并副本（merged_into_id 非空、未软删、有文件路径）同样是
// 版本组里的独立 MediaSource，必须被 probe 工人探测写回分辨率、
// 码率与 emby_media_streams。旧 shapeClause 写死
// `AND merged_into_id IS NULL`，导致线上 53,302 条合并副本被 Triage
// 标为 skipped、永不探测（例如《凡人修仙传》第 188 集 id=6088 的
// HDR10 版本缺 width/height/bitrate 与内部流）。
// 本测试覆盖：Triage 收编 skipped 合并副本（低优先级）、主条目优先
// 排序、ClaimRows 认领、处理前复核放行合并副本。
// 无本地真库时 Skip（口径同 L-080）。

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTriageRequeuesMergedSkippedMissing(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	l080resetSchema(t, pool)

	// id 10：主条目 skipped 缺数据 → pending，PreprobePriority。
	// id 20：合并副本 skipped 缺数据 → pending，MergedPreprobePriority。
	// id 21：合并副本 skipped 但已探过且数据完整 → 不动。
	// id 22：已软删的合并占位行 skipped 缺数据 → 不动。
	// id 23：合并副本 skipped 缺数据 → pending，MergedPreprobePriority。
	// id 24：合并副本 pending 缺数据 → 保持 pending 与既有优先级。
	// id 25：合并副本 skipped、有 codec+duration、从未探过、只有外部流 → pending。
	// id 26：合并副本 skipped、有 codec+duration、从未探过、已有内部流 → 不动。
	// id 27：合并副本 skipped 无路径 → 不动。
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, library_id, item_type, name, file_path, probe_status, probe_priority, video_codec, duration_ticks, last_probed_at, deleted_at, merged_into_id) VALUES
			(10, 1, 'episode', '第 188 集', 'mount://1/凡人修仙传/S01E188-1080p.mkv', 'skipped', NULL, NULL, 0, NULL, NULL, NULL),
			(20, 1, 'episode', '第 188 集 HDR10', 'mount://1/凡人修仙传/S01E188-2160p-HDR10.mkv', 'skipped', NULL, NULL, 0, NULL, NULL, 10),
			(21, 1, 'episode', '第 188 集 已探副本', 'mount://1/凡人修仙传/S01E188-2160p-DV.mkv', 'skipped', NULL, 'hevc', 2520000000, now() - interval '2 days', NULL, 10),
			(22, 1, 'episode', '第 188 集 占位', 'mount://1/凡人修仙传/S01E188-placeholder.mkv', 'skipped', NULL, NULL, 0, NULL, now(), 10),
			(23, 1, 'episode', '第 188 集 4K', 'mount://1/凡人修仙传/S01E188-2160p.mkv', 'skipped', NULL, NULL, 0, NULL, NULL, 10),
			(24, 1, 'episode', '第 188 集 排队副本', 'mount://1/凡人修仙传/S01E188-queue.mkv', 'pending', 100, NULL, 0, NULL, NULL, 10),
			(25, 1, 'episode', '第 188 集 外部流副本', 'mount://1/凡人修仙传/S01E188-ext.mkv', 'skipped', NULL, 'h264', 2520000000, NULL, NULL, 10),
			(26, 1, 'episode', '第 188 集 内部流副本', 'mount://1/凡人修仙传/S01E188-int.mkv', 'skipped', NULL, 'h264', 2520000000, NULL, NULL, 10),
			(27, 1, 'episode', '第 188 集 无路径副本', NULL, 'skipped', NULL, NULL, 0, NULL, NULL, 10)`)
	if err != nil {
		t.Fatalf("seed 失败: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_media_streams (id, item_id, is_external) VALUES
			(1, 25, true),
			(2, 26, false)`); err != nil {
		t.Fatalf("seed 媒体流失败: %v", err)
	}

	st := NewPgStore(pool, Config{ItemTypesSorted: []string{"episode", "movie"}}, nil)
	stats, err := st.Triage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("Triage 失败: %v", err)
	}
	if stats.Queued != 4 {
		t.Errorf("Triage Queued = %d，want 4（id 10/20/23/25）", stats.Queued)
	}
	wantStatus := map[int64]string{
		10: "pending",
		20: "pending",
		21: "skipped",
		22: "skipped",
		23: "pending",
		24: "pending",
		25: "pending",
		26: "skipped",
		27: "skipped",
	}
	for id, w := range wantStatus {
		if got := l080status(t, pool, id); got != w {
			t.Errorf("id=%d Triage 后 probe_status = %q，want %q", id, got, w)
		}
	}
	if got := l080priority(t, pool, 10); got != PreprobePriority {
		t.Errorf("主条目 id=10 priority = %d，want %d", got, PreprobePriority)
	}
	for _, id := range []int64{20, 23, 25} {
		if got := l080priority(t, pool, id); got != MergedPreprobePriority {
			t.Errorf("合并副本 id=%d priority = %d，want %d（低优先级回补）", id, got, MergedPreprobePriority)
		}
	}
	if got := l080priority(t, pool, 24); got != 100 {
		t.Errorf("已排队合并副本 id=24 priority = %d，want 100（Triage 不应改写 pending）", got)
	}

	claimed, err := st.ClaimRows(ctx, 20, nil, time.Now())
	if err != nil {
		t.Fatalf("ClaimRows 失败: %v", err)
	}
	got := map[int64]bool{}
	for _, c := range claimed {
		got[c.ID] = true
	}
	for _, id := range []int64{10, 20, 23, 24, 25} {
		if !got[id] {
			t.Errorf("ClaimRows 未认领 id=%d（合并副本待探测行应可认领），实得 %v", id, claimed)
		}
	}
	for _, id := range []int64{21, 22, 26, 27} {
		if got[id] {
			t.Errorf("ClaimRows 认领了 id=%d（不应认领），实得 %v", id, claimed)
		}
	}
	if got := l080status(t, pool, 20); got != "probing" {
		t.Errorf("合并副本 id=20 认领后 probe_status = %q，want probing", got)
	}
}

func TestClaimRowsPriorityPrimaryBeforeMergedBacklog(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	l080resetSchema(t, pool)

	// 优先级顺序应为：
	// 104 合并副本按需播放 1000 >
	// 103 主条目预探 500 >
	// 105 合并副本 100（与 101 同优先级，按 id DESC；主条目优先靠
	// 优先级分层——回补 50 低于入队 100/预探 500——不靠 tiebreak，
	// tiebreak 会让认领全组排序 5 万级回补行）>
	// 101 主条目新入库 100 >
	// 102 合并副本存量回补 50。
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, library_id, item_type, name, file_path, probe_status, probe_priority, merged_into_id) VALUES
			(101, 1, 'episode', '新入库主条目', 'mount://1/新剧/S01E01.mkv', 'pending', 100, NULL),
			(102, 1, 'episode', '存量合并副本', 'mount://1/旧剧/S01E01-4k.mkv', 'pending', 50, 999),
			(103, 1, 'episode', '主条目预探', 'mount://1/剧B/S01E01.mkv', 'pending', 500, NULL),
			(104, 1, 'episode', '按需播放合并副本', 'mount://1/旧剧/S01E02-4k.mkv', 'pending', 1000, 999),
			(105, 1, 'episode', '同优先级合并副本', 'mount://1/新剧/S01E01-hdr.mkv', 'pending', 100, 101)`)
	if err != nil {
		t.Fatalf("seed 失败: %v", err)
	}

	st := NewPgStore(pool, Config{ItemTypesSorted: []string{"episode", "movie"}}, nil)
	want := []int64{104, 103, 105, 101, 102}
	for i, w := range want {
		claimed, err := st.ClaimRows(ctx, 1, nil, time.Now())
		if err != nil {
			t.Fatalf("第 %d 次 ClaimRows 失败: %v", i+1, err)
		}
		if len(claimed) != 1 || claimed[0].ID != w {
			t.Fatalf("第 %d 次认领 = %+v，want id=%d（顺序 %v）", i+1, claimed, w, want)
		}
	}
}

func TestMergedNeedsProbeAndBackfillCandidate(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	l080resetSchema(t, pool)

	merged := int64(999)
	deleted := time.Now()
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, library_id, item_type, name, file_path, probe_status, video_codec, duration_ticks, last_probed_at, merged_into_id) VALUES
			(1, 1, 'episode', '合并副本缺数据', 'mount://1/剧A/S01E01-4k.mkv', 'probing', 'h264', 2520000000, NULL, $1),
			(2, 1, 'episode', '合并副本有流', 'mount://1/剧A/S01E02-4k.mkv', 'probing', 'h264', 2520000000, NULL, $1)`,
		merged)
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
	mergedEmpty := &ItemRow{ID: 3, ItemType: "episode", FilePath: "mount://1/剧A/S01E03-4k.mkv", MergedIntoID: &merged}
	if !r.needsProbeItem(mergedEmpty) {
		t.Errorf("needsProbeItem(未软删合并副本缺 codec) = false，want true")
	}
	mergedDeleted := &ItemRow{ID: 4, ItemType: "episode", FilePath: "mount://1/剧A/S01E04-4k.mkv", MergedIntoID: &merged, DeletedAt: &deleted}
	if r.needsProbeItem(mergedDeleted) {
		t.Errorf("needsProbeItem(已软删合并副本) = true，want false")
	}
	mergedWithCodec := &ItemRow{ID: 1, ItemType: "episode", FilePath: "mount://1/剧A/S01E01-4k.mkv", VideoCodec: "h264", DurationTicks: 2520000000, MergedIntoID: &merged}
	if r.needsProbeItem(mergedWithCodec) {
		t.Fatalf("前置条件不成立：needsProbeItem(合并副本 codec+duration) 应为 false")
	}
	if !r.streamBackfillCandidate(ctx, mergedWithCodec) {
		t.Errorf("streamBackfillCandidate(合并副本从未探过、无内部流) = false，want true")
	}
	mergedWithStreams := &ItemRow{ID: 2, ItemType: "episode", FilePath: "mount://1/剧A/S01E02-4k.mkv", VideoCodec: "h264", DurationTicks: 2520000000, MergedIntoID: &merged}
	if r.streamBackfillCandidate(ctx, mergedWithStreams) {
		t.Errorf("streamBackfillCandidate(合并副本已有内部流) = true，want false")
	}
}

// 回归守卫（2026-12-21 step136 生产实证）：Triage 第三步
// probe_priority = CASE ... THEN $4 ELSE $5 END 无显式类型时，PG 把
// 参数推成 text，赋值 integer 列报 42804，整轮 Triage 失败、存量
// 合并副本一条都收编不了。真库测试在 CI 无 PG 时 Skip，靠源码守卫
// 钉住 ::int 转型不许删。
func TestTriagePriorityCaseCastGuard(t *testing.T) {
	src, err := os.ReadFile("pgstore.go")
	if err != nil {
		t.Fatalf("读 pgstore.go 失败: %v", err)
	}
	if !strings.Contains(string(src), "CASE WHEN merged_into_id IS NULL THEN $4::int ELSE $5::int END") {
		t.Errorf("Triage 第三步 CASE 优先级参数缺 ::int 转型，PG 会推成 text 报 42804")
	}
}
