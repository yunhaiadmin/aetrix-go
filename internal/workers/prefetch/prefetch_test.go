package prefetch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/relay"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// 本文件覆盖信号预存工人的纯规划逻辑（续播窗/去重限量/日台账）
// 与草稿 PG 下的三档候选 SQL（MB_TEST_DATABASE_URL 门控）。

func TestResumeWindowMath(t *testing.T) {
	const (
		size = 100 * relay.SegmentSize // 100 段
		dur  = 36000 * 10000000        // 36000 秒（ticks=100ns）
	)
	// 中点续播：中心段 50，窗 [48, 55]（前 2 段回摆 + 共 8 段）。
	first, last, ok := resumeWindow(dur/2, dur, size, 8)
	if !ok || first != 48 || last != 55 {
		t.Errorf("mid window = [%d,%d] ok=%v, want [48,55]", first, last, ok)
	}
	// 靠近开头：first 钳 0。
	first, last, ok = resumeWindow(dur/100, dur, size, 8)
	if !ok || first != 0 || last != 7 {
		t.Errorf("head window = [%d,%d] ok=%v, want [0,7]", first, last, ok)
	}
	// 靠近结尾：last 钳末段 99。
	first, last, ok = resumeWindow(dur*99/100, dur, size, 8)
	if !ok || first != 97 || last != 99 {
		t.Errorf("tail window = [%d,%d] ok=%v, want [97,99]", first, last, ok)
	}
	// 已看完 / 无进度 / 缺数据：不出窗。
	if _, _, ok := resumeWindow(dur, dur, size, 8); ok {
		t.Error("finished position produced a window")
	}
	if _, _, ok := resumeWindow(0, dur, size, 8); ok {
		t.Error("zero position produced a window")
	}
	if _, _, ok := resumeWindow(10, 0, size, 8); ok {
		t.Error("zero duration produced a window")
	}
	if _, _, ok := resumeWindow(10, dur, 0, 8); ok {
		t.Error("zero size produced a window")
	}
}

func TestPlanHeadsDedupAndLimit(t *testing.T) {
	got := planHeads([]int64{5, 5, 7, 9, 7}, 1, 2)
	if len(got) != 2 || got[0].ItemID != 5 || got[1].ItemID != 7 {
		t.Fatalf("planHeads = %+v, want items [5 7]", got)
	}
	for _, c := range got {
		if c.Kind != "head" || c.Tier != 1 {
			t.Errorf("candidate = %+v, want head/tier1", c)
		}
	}
	if got := planHeads([]int64{1}, 3, 0); got != nil {
		t.Errorf("limit 0 = %+v, want nil", got)
	}
}

func TestPlanResumesSkipsFinishedAndUsesFallbackDuration(t *testing.T) {
	const size = 100 * relay.SegmentSize
	rows := []resumeRow{
		{ItemID: 11, PositionTicks: 18000 * 10000000, DurationTicks: 36000 * 10000000, SizeBytes: size},
		{ItemID: 12, PositionTicks: 36000 * 10000000, DurationTicks: 36000 * 10000000, SizeBytes: size},   // 已看完
		{ItemID: 13, PositionTicks: 9000 * 10000000, MaxPositionTicks: 36000 * 10000000, SizeBytes: size}, // 时长走 max 兜底
		{ItemID: 11, PositionTicks: 100, DurationTicks: 36000 * 10000000, SizeBytes: size},                // 重复条目
	}
	got := planResumes(rows, 8, 10)
	if len(got) != 2 {
		t.Fatalf("planResumes len = %d, want 2 (%+v)", len(got), got)
	}
	if got[0].ItemID != 11 || got[0].Kind != "window" || got[0].FirstSeg != 48 || got[0].LastSeg != 55 {
		t.Errorf("resume[0] = %+v, want item 11 window [48,55]", got[0])
	}
	if got[1].ItemID != 13 || got[1].FirstSeg != 23 || got[1].LastSeg != 30 {
		t.Errorf("resume[1] = %+v, want item 13 window [23,30]", got[1])
	}
}

func TestDailyStateParse(t *testing.T) {
	if got := parseDailyState("2026-12-05|12345", "2026-12-05"); got != 12345 {
		t.Errorf("same-day state = %d, want 12345", got)
	}
	if got := parseDailyState("2026-12-04|999", "2026-12-05"); got != 0 {
		t.Errorf("stale-day state = %d, want 0", got)
	}
	if got := parseDailyState("garbage", "2026-12-05"); got != 0 {
		t.Errorf("garbage state = %d, want 0", got)
	}
	if got := parseDailyState("", "2026-12-05"); got != 0 {
		t.Errorf("empty state = %d, want 0", got)
	}
	if s := formatDailyState("2026-12-05", 42); s != "2026-12-05|42" {
		t.Errorf("formatDailyState = %q", s)
	}
}

func TestSysOnAndInt(t *testing.T) {
	for raw, want := range map[string]bool{
		"": true, "1": true, "on": true, "yes": true,
		"0": false, "off": false, "false": false, "no": false,
	} {
		if got := sysOn(raw); got != want {
			t.Errorf("sysOn(%q) = %v, want %v", raw, got, want)
		}
	}
	if got := sysInt("16", 8, 1, 256); got != 16 {
		t.Errorf("sysInt(16) = %d", got)
	}
	if got := sysInt("bad", 8, 1, 256); got != 8 {
		t.Errorf("sysInt(bad) = %d, want default 8", got)
	}
	if got := sysInt("99999", 8, 1, 256); got != 256 {
		t.Errorf("sysInt clamp = %d, want 256", got)
	}
}

// TestCandidateQueriesOnScratchPG 在草稿 PG 上摆三档夹具各一例，
// 断言候选 SQL 的口径（追剧下一集/续播行/热门新片）。
func TestCandidateQueriesOnScratchPG(t *testing.T) {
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
		DROP TABLE IF EXISTS emby_series_follows;
		DROP TABLE IF EXISTS emby_user_media_data;
		DROP TABLE IF EXISTS emby_items;
		DROP TABLE IF EXISTS emby_play_start_events;
		DROP TABLE IF EXISTS system_configs;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY, item_type text, series_id bigint,
			season_number int, episode_number int,
			file_path text, drive_file_id text, size bigint,
			duration_ticks bigint, community_rating double precision,
			date_added timestamptz, deleted_at timestamptz,
			merged_into_id bigint);
		CREATE TABLE emby_series_follows (
			id bigint PRIMARY KEY, user_id bigint, series_item_id bigint,
			status text);
		CREATE TABLE emby_user_media_data (
			id bigint PRIMARY KEY, user_id bigint, item_id bigint,
			playback_position_ticks bigint, max_position_ticks bigint,
			played boolean, last_played_at timestamp);
		CREATE TABLE emby_play_start_events (
			id bigserial PRIMARY KEY, created_at timestamptz);
		CREATE TABLE system_configs (
			key text PRIMARY KEY, value text, description text);
		-- 剧 100：第 1 集已看完、第 2 集是下一集、第 3 集更后。
		INSERT INTO emby_items VALUES
			(100, 'series', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, now(), NULL, NULL),
			(101, 'episode', 100, 1, 1, 'mount://1/a.mkv', 'fid101', 104857600, 360000000000, NULL, now() - interval '30 days', NULL, NULL),
			(102, 'episode', 100, 1, 2, 'mount://1/b.mkv', 'fid102', 104857600, 360000000000, NULL, now() - interval '30 days', NULL, NULL),
			(103, 'episode', 100, 1, 3, 'mount://1/c.mkv', 'fid103', 104857600, 360000000000, NULL, now() - interval '30 days', NULL, NULL),
			-- 热门新片 200（评分高）与普通新片 201。
			(200, 'movie', NULL, NULL, NULL, 'mount://1/m.mkv', 'fid200', 104857600, 360000000000, 9.1, now() - interval '1 day', NULL, NULL),
			(201, 'movie', NULL, NULL, NULL, 'mount://1/n.mkv', 'fid201', 104857600, 360000000000, 5.0, now() - interval '1 day', NULL, NULL),
			-- 老片 202：入库超过 14 天，不进热门档。
			(202, 'movie', NULL, NULL, NULL, 'mount://1/o.mkv', 'fid202', 104857600, 360000000000, 9.9, now() - interval '30 days', NULL, NULL),
			-- 僵尸续播 203：8 天前看过一次，再未回来。
			(203, 'movie', NULL, NULL, NULL, 'mount://1/p.mkv', 'fid203', 104857600, 360000000000, 4.0, now() - interval '30 days', NULL, NULL);
		INSERT INTO emby_series_follows VALUES (1, 7, 100, 'active');
		INSERT INTO emby_user_media_data VALUES
			(1, 7, 101, 360000000000, 360000000000, true, now()),
			-- 200 看了一半：续播档（同时也是热门档，靠 collect 去重分档）。
			(2, 7, 200, 180000000000, 360000000000, false, now()),
			-- 203 看了一半但 8 天未动：近期活跃门控应把它挡掉。
			(3, 7, 203, 180000000000, 360000000000, false, now() - interval '8 days');
		INSERT INTO emby_play_start_events (created_at) VALUES (now()), (now() - interval '2 hours');`)
	if err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	store := NewPgStore(pool, workers.NewSysConfig(pool))

	follow, err := store.FollowNext(ctx, 10)
	if err != nil {
		t.Fatalf("FollowNext: %v", err)
	}
	if len(follow) != 1 || follow[0] != 102 {
		t.Errorf("FollowNext = %v, want [102] (next unwatched episode)", follow)
	}

	resumes, err := store.ResumeRows(ctx, 10, time.Time{})
	if err != nil {
		t.Fatalf("ResumeRows: %v", err)
	}
	if len(resumes) != 2 || resumes[0].ItemID != 200 || resumes[1].ItemID != 203 {
		t.Fatalf("ResumeRows（不限活跃）= %+v, want items [200 203] (recent first)", resumes)
	}
	// 近期活跃门控：24 小时内真播过的只剩 200，8 天前的 203 被挡。
	recentOnly, err := store.ResumeRows(ctx, 10, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("ResumeRows(since): %v", err)
	}
	if len(recentOnly) != 1 || recentOnly[0].ItemID != 200 {
		t.Fatalf("ResumeRows(since 24h) = %+v, want only item 200", recentOnly)
	}
	// 无活跃起播窗口内计数 0，2 小时前那次计入。
	if n, _ := store.RecentPlayStarts(ctx, 5); n != 1 {
		t.Errorf("RecentPlayStarts(5m) = %d, want 1", n)
	}
	if n, _ := store.RecentPlayStarts(ctx, 180); n != 2 {
		t.Errorf("RecentPlayStarts(180m) = %d, want 2", n)
	}
	planned := planResumes(resumes, 8, 10)
	if len(planned) != 2 || planned[0].ItemID != 200 || planned[0].FirstSeg != 48 || planned[0].LastSeg != 55 {
		t.Errorf("planned resume = %+v, want item 200 window [48,55] (then 203)", planned)
	}

	hot, err := store.HotItems(ctx, 10)
	if err != nil {
		t.Fatalf("HotItems: %v", err)
	}
	if len(hot) != 2 || hot[0] != 200 || hot[1] != 201 {
		t.Errorf("HotItems = %v, want [200 201] (rating order, old item excluded)", hot)
	}
}

// ---- 稳态预热门控（冷却/近期活跃/热门活跃闸）单测 ----

type fakePrefetchStore struct {
	plays       int
	resumes     []resumeRow
	hot         []int64
	hotLimits   []int
	resumeSince time.Time
	resumeCalls int
}

func (f *fakePrefetchStore) RecentPlayStarts(context.Context, int) (int, error) { return f.plays, nil }
func (f *fakePrefetchStore) FollowNext(context.Context, int) ([]int64, error)   { return nil, nil }
func (f *fakePrefetchStore) ResumeRows(_ context.Context, _ int, since time.Time) ([]resumeRow, error) {
	f.resumeCalls++
	f.resumeSince = since
	return f.resumes, nil
}
func (f *fakePrefetchStore) HotItems(_ context.Context, limit int) ([]int64, error) {
	f.hotLimits = append(f.hotLimits, limit)
	return f.hot, nil
}
func (f *fakePrefetchStore) SysGet(_ context.Context, _ string, def string) string { return def }
func (f *fakePrefetchStore) SysSet(context.Context, string, string, string) error  { return nil }

func newPrefetchTestServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"fetched_segs": 8, "fetched_bytes": 8 << 20, "reason": "ok",
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestPrefetchCooldownStopsRepeatedWarmup(t *testing.T) {
	const size = 100 * relay.SegmentSize
	const dur = 36000 * 10000000
	srv, calls := newPrefetchTestServer(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store := &fakePrefetchStore{
		resumes: []resumeRow{{ItemID: 42, PositionTicks: 18000 * 10000000, DurationTicks: dur, SizeBytes: size}},
		hot:     []int64{500, 501},
	}
	r := New(Config{
		ProtoURL: srv.URL, IntervalSec: 900, Batch: 40, BusyPlays5Min: 5, LoadRatio: 10,
		ItemCooldown: 6 * time.Hour, ResumeActive: 24 * time.Hour, HotActive: 6 * time.Hour, HotBatch: 3,
	}, store, nil)
	r.nowFn = func() time.Time { return now }
	// 第一轮：1 条续播候选被预热（无真实起播 → 热门档被门控跳过）。
	st := r.round(context.Background())
	if st.candidates != 1 || calls.Load() != 1 {
		t.Fatalf("round1 candidates=%d protoCalls=%d, want 1/1", st.candidates, calls.Load())
	}
	if len(store.hotLimits) != 0 {
		t.Fatalf("无起播时热门档不应被查询，hotLimits=%v", store.hotLimits)
	}
	if store.resumeSince.IsZero() || !store.resumeSince.Equal(now.Add(-24*time.Hour)) {
		t.Fatalf("resume since = %v, want %v", store.resumeSince, now.Add(-24*time.Hour))
	}
	// 第二轮（15 分钟后）：同一条目仍在冷却窗口，不再送 proto。
	now = now.Add(15 * time.Minute)
	st = r.round(context.Background())
	if st.candidates != 0 || st.cooldownSkipped != 1 || calls.Load() != 1 {
		t.Fatalf("round2 candidates=%d cooled=%d protoCalls=%d, want 0/1/1", st.candidates, st.cooldownSkipped, calls.Load())
	}
	// 冷却过期（>6h）后允许重新预热一次。
	now = now.Add(6*time.Hour + time.Minute)
	st = r.round(context.Background())
	if st.candidates != 1 || calls.Load() != 2 {
		t.Fatalf("round3 candidates=%d protoCalls=%d, want 1/2", st.candidates, calls.Load())
	}
}

func TestPrefetchHotTierNeedsRecentActivityAndCap(t *testing.T) {
	const size = 100 * relay.SegmentSize
	const dur = 36000 * 10000000
	srv, calls := newPrefetchTestServer(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store := &fakePrefetchStore{
		plays:   1, // 近期有起播 → 热门档放行
		resumes: []resumeRow{{ItemID: 42, PositionTicks: 18000 * 10000000, DurationTicks: dur, SizeBytes: size}},
		hot:     []int64{500, 501, 502, 503, 504},
	}
	r := New(Config{
		ProtoURL: srv.URL, Batch: 40, BusyPlays5Min: 5, LoadRatio: 10,
		ItemCooldown: 6 * time.Hour, ResumeActive: 24 * time.Hour, HotActive: 6 * time.Hour, HotBatch: 3,
	}, store, nil)
	r.nowFn = func() time.Time { return now }
	st := r.round(context.Background())
	if len(store.hotLimits) != 1 || store.hotLimits[0] != 3 {
		t.Fatalf("hot limit = %v, want [3]（热门档每轮上限 HotBatch）", store.hotLimits)
	}
	// 1 续播 + 3 热门 = 4 条均被预热（batch 远未满）。
	if st.candidates != 4 || calls.Load() != 4 {
		t.Fatalf("candidates=%d protoCalls=%d, want 4/4", st.candidates, calls.Load())
	}
	// 下一轮：全部在冷却内，0 调用。
	now = now.Add(15 * time.Minute)
	st = r.round(context.Background())
	if st.candidates != 0 || calls.Load() != 4 {
		t.Fatalf("round2 candidates=%d protoCalls=%d, want 0/4", st.candidates, calls.Load())
	}
	if st.cooldownSkipped != 4 {
		t.Fatalf("round2 cooldownSkipped=%d, want 4", st.cooldownSkipped)
	}
}

func TestPrefetchConfigGatingDefaults(t *testing.T) {
	c := Config{ItemCooldown: 6 * time.Hour}
	r := New(c, &fakePrefetchStore{}, nil)
	r.nowFn = func() time.Time { return time.Unix(1000, 0) }
	if r.inCooldown(1) {
		t.Fatal("未预热条目不应在冷却窗口")
	}
	r.notePrefetched(1)
	if !r.inCooldown(1) {
		t.Fatal("预热后应进入冷却窗口")
	}
	if r.inCooldown(2) {
		t.Fatal("其它条目不应受冷却影响")
	}
	// 冷却关闭（0）时永不冷却。
	r2 := New(Config{ItemCooldown: 0}, &fakePrefetchStore{}, nil)
	r2.notePrefetched(1)
	if r2.inCooldown(1) {
		t.Fatal("ItemCooldown=0 应关闭冷却")
	}
	// 热门活跃窗关闭（0）时直接放行。
	r3 := New(Config{HotActive: 0}, &fakePrefetchStore{plays: 0}, nil)
	if !r3.hotWindowActive(context.Background()) {
		t.Fatal("HotActive=0 应放行热门档")
	}
	r4 := New(Config{HotActive: 6 * time.Hour}, &fakePrefetchStore{plays: 0}, nil)
	if r4.hotWindowActive(context.Background()) {
		t.Fatal("HotActive>0 且无起播时应跳过热门档")
	}
}
