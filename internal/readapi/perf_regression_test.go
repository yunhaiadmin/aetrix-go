package readapi

// 性能优化回归钉（2026-12-16）：
//   - Episodes full DTO 整页批量预取（逐集 N+1 根因）；
//   - DateLastContentAdded 排序禁止相关子查询（逐行执行 1.3s+）；
//   - 普通分支去重结果缓存命中/合并/过期/淘汰口径；
//   - 片段选优批量版与逐条版同口径。

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDateLastContentAddedNoSubquery(t *testing.T) {
	raw, err := os.ReadFile("items.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, "SELECT MAX(c.date_added)") {
		t.Fatal("items.go 带回 DateLastContentAdded 相关子查询（逐行执行）")
	}
	if !strings.Contains(s, "COALESCE(i.last_content_added_at, i.date_added)") {
		t.Fatal("DateLastContentAdded 应为 COALESCE(last, date_added)")
	}
}

func TestEpisodesPrefetchFullWired(t *testing.T) {
	raw, err := os.ReadFile("episodes.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "dc.prefetchFull(page)") {
		t.Fatal("Episodes wantSources 未整页批量预取 full DTO 输入")
	}
	raw, err = os.ReadFile("items.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "dc.prefetchFull(pageItems)") {
		t.Fatal("fillListMediaSources 未整页批量预取 full DTO 输入")
	}
}

func TestPickWinningSegments(t *testing.T) {
	manual := "manual"
	fixed := "fixed"
	segs := []*Segment{
		{ID: 1, ItemID: 9, SegmentType: "intro", Source: &fixed},
		{ID: 2, ItemID: 9, SegmentType: "intro", Source: &manual},
		{ID: 3, ItemID: 9, SegmentType: "outro", Source: &manual, IsSuppressed: true},
		{ID: 4, ItemID: 9, SegmentType: "outro", Source: &fixed},
	}
	out := pickWinningSegments(segs)
	if len(out) != 2 || out[0].ID != 2 || out[1].ID != 4 {
		t.Fatalf("pickWinningSegments = %+v, want [2 4]", out)
	}
}

func TestDedupCacheHitMissExpire(t *testing.T) {
	s := &Server{dedupCache: newDedupCache()}
	ctx := context.Background()
	var computes atomic.Int64
	compute := func(ctx context.Context) ([]int64, error) {
		computes.Add(1)
		return []int64{1, 2, 3}, nil
	}
	ids, hit, err := s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || hit || len(ids) != 3 {
		t.Fatalf("首次应 miss：ids=%v hit=%v err=%v", ids, hit, err)
	}
	ids, hit, err = s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || !hit || len(ids) != 3 || computes.Load() != 1 {
		t.Fatalf("二次应 hit 且不重算：ids=%v hit=%v computes=%d err=%v", ids, hit, computes.Load(), err)
	}
	// 过期后重算。
	s.dedupCache.mu.Lock()
	s.dedupCache.entries["k1"].expires = time.Now().Add(-time.Second)
	s.dedupCache.entries["k1"].staleUntil = time.Now().Add(-time.Second)
	s.dedupCache.mu.Unlock()
	_, hit, err = s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || hit || computes.Load() != 2 {
		t.Fatalf("过期应重算：hit=%v computes=%d err=%v", hit, computes.Load(), err)
	}
	// 版本快照变化失效。
	s.dedupCache.mu.Lock()
	s.dedupCache.entries["k1"].versions = "stale"
	s.dedupCache.mu.Unlock()
	_, hit, err = s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || hit || computes.Load() != 3 {
		t.Fatalf("版本变化应失效：hit=%v computes=%d err=%v", hit, computes.Load(), err)
	}
	// compute 失败不入缓存。
	fail := func(ctx context.Context) ([]int64, error) { return nil, errors.New("boom") }
	if _, _, err := s.cachedPrimaryIDs(ctx, "k2", fail); err == nil {
		t.Fatal("compute 失败应透出错误")
	}
	if _, hit, err := s.cachedPrimaryIDs(ctx, "k2", compute); err != nil || hit {
		t.Fatalf("失败后不应命中：hit=%v err=%v", hit, err)
	}
}

func TestDedupCacheCoalesce(t *testing.T) {
	s := &Server{dedupCache: newDedupCache()}
	ctx := context.Background()
	var computes atomic.Int64
	compute := func(ctx context.Context) ([]int64, error) {
		computes.Add(1)
		time.Sleep(50 * time.Millisecond)
		return []int64{7}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, _, err := s.cachedPrimaryIDs(ctx, "same", compute)
			if err != nil || len(ids) != 1 || ids[0] != 7 {
				t.Errorf("并发结果错：ids=%v err=%v", ids, err)
			}
		}()
	}
	wg.Wait()
	if computes.Load() != 1 {
		t.Fatalf("同键并发应只重算一次，实际 %d", computes.Load())
	}
}

func TestDedupCacheKeyShape(t *testing.T) {
	s := &Server{}
	a := s.dedupCacheKey(" FROM x WHERE y=$1", []string{"i.id ASC"}, []any{int64(10)})
	b := s.dedupCacheKey(" FROM x WHERE y=$1", []string{"i.id ASC"}, []any{int64(11)})
	c := s.dedupCacheKey(" FROM x WHERE y=$1", []string{"i.id ASC"}, []any{int64(10)})
	if a == b {
		t.Fatal("参数不同键不应相同（用户间串缓存）")
	}
	if a != c {
		t.Fatal("同形态同参数键应稳定")
	}
}

// SWR：新鲜期过、陈旧窗口内先回旧值（hit）并后台刷新，
// 刷新后拿新值；版本变化不走陈旧供数（上方用例已钉）。
func TestDedupCacheStaleWhileRevalidate(t *testing.T) {
	s := &Server{dedupCache: newDedupCache()}
	ctx := context.Background()
	var computes atomic.Int64
	compute := func(ctx context.Context) ([]int64, error) {
		n := computes.Add(1)
		return []int64{n}, nil
	}
	ids, hit, err := s.cachedPrimaryIDs(ctx, "swr", compute)
	if err != nil || hit || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("首次应 miss 回 1：ids=%v hit=%v err=%v", ids, hit, err)
	}
	// 推入陈旧窗口（新鲜期已过、陈旧截止未到）。
	s.dedupCache.mu.Lock()
	e := s.dedupCache.entries["swr"]
	e.expires = time.Now().Add(-time.Second)
	e.staleUntil = time.Now().Add(time.Minute)
	s.dedupCache.mu.Unlock()
	ids, hit, err = s.cachedPrimaryIDs(ctx, "swr", compute)
	if err != nil || !hit || ids[0] != 1 {
		t.Fatalf("陈旧窗口应 hit 回旧值 1：ids=%v hit=%v err=%v", ids, hit, err)
	}
	// 后台刷新完成后应拿新值 2 且仍 hit。
	deadline := time.Now().Add(2 * time.Second)
	for {
		ids, hit, err = s.cachedPrimaryIDs(ctx, "swr", compute)
		if err == nil && hit && ids[0] == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台刷新未生效：ids=%v hit=%v computes=%d", ids, hit, computes.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if computes.Load() != 2 {
		t.Fatalf("应只重算一次后台刷新，实际 computes=%d", computes.Load())
	}
}

// PlaybackInfo 桥面禁止列表预取：MediaSourceBase/SignedStreamURL/
// VersionGroupItemsOf 各做一遍五分支预取是 p50 28ms 主因，
// 单条组装只许单查（streams/segments/relation 懒加载）。
func TestBridgeS5NoListPrefetch(t *testing.T) {
	raw, err := os.ReadFile("bridge_s5.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "dc.prefetch(") {
		t.Fatal("bridge_s5.go 带回列表预取（PlaybackInfo 往返浪费）")
	}
}

// 大剧 Episodes 深翻页尾巴（2026-12-17 高峰：1436 集 Limit=200
// p50 567ms、与 StartIndex 无关、空页 71ms）：逐集 itemDTO 调
// s.downloadOK，每集 2 条未缓存 realm 查询（is_active +
// allow_download），200 集 = 400 次串行往返；且整剧宽行
// （itemCols 含 overview/chapters_json）全量回取后才分页。
// 修复口径：downloadOK 在 dtoCtx 内只算一次（同 signAllowed）；
// Episodes 先窄列去重选页、再按页回取宽行。
func TestItemDTODownloadOKMemoized(t *testing.T) {
	raw, err := os.ReadFile("dto_item.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "s.downloadOK(") {
		t.Fatal("itemDTO 逐条调 s.downloadOK（每条 2 次未缓存 realm 查询）")
	}
	if !strings.Contains(string(raw), "dc.downloadOK()") {
		t.Fatal("itemDTO 应走 dtoCtx 记忆版 dc.downloadOK()")
	}
}

func TestEpisodesNarrowCandScan(t *testing.T) {
	raw, err := os.ReadFile("episodes.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "id, season_number, episode_number, bitrate, size, duration_ticks") {
		t.Fatal("Episodes 全集扫描应为窄列（去重输入），宽行只回取整页")
	}
	if !strings.Contains(s, "dedupEpisodeWinnerIDs(") {
		t.Fatal("Episodes 应先窄列去重选页再回取宽行")
	}
}

// 窄列去重与旧算法（整行分组 + sortVersionsByBitrate 取首）
// 逐字等价：含空季/集号归 0 组、码率空走 size/duration 回退、
// 全空码率取首现、同码率取首现。
func TestDedupEpisodeWinnerIDsEquivalence(t *testing.T) {
	mk := func(id int64, season, episode, bitrate, size, ticks *int64) epCandRow {
		return epCandRow{ID: id, SeasonNumber: season, EpisodeNumber: episode,
			Bitrate: bitrate, Size: size, DurationTicks: ticks}
	}
	cands := []epCandRow{
		mk(1, intptr(1), intptr(1), intptr(100), nil, nil),
		mk(2, intptr(1), intptr(1), intptr(300), nil, nil), // 同集高码率胜
		mk(3, intptr(1), intptr(1), intptr(300), nil, nil), // 同码率不换
		mk(4, nil, nil, nil, nil, nil),                     // 空号归 (0,0)
		mk(5, intptr(0), intptr(0), nil, intptr(8000), intptr(10000000)),
		mk(6, intptr(1), intptr(2), nil, nil, nil), // 全空码率取首现
		mk(7, intptr(1), intptr(2), nil, nil, nil),
		mk(8, intptr(2), intptr(1), intptr(0), intptr(16000), intptr(10000000)),
	}
	// 旧算法对照。
	type epKey struct{ season, episode int64 }
	groups := map[epKey][]*Item{}
	var order []epKey
	for _, c := range cands {
		k := epKey{intVal(c.SeasonNumber), intVal(c.EpisodeNumber)}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], &Item{ID: c.ID, Bitrate: c.Bitrate,
			Size: c.Size, DurationTicks: c.DurationTicks})
	}
	var want []int64
	for _, k := range order {
		want = append(want, sortVersionsByBitrate(groups[k])[0].ID)
	}
	got := dedupEpisodeWinnerIDs(cands)
	if len(got) != len(want) {
		t.Fatalf("dedupEpisodeWinnerIDs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dedupEpisodeWinnerIDs = %v, want %v", got, want)
		}
	}
	if len(dedupEpisodeWinnerIDs(nil)) != 0 {
		t.Fatal("空输入应回空")
	}
}

// TestVersionGroupEpisodeQueryScansSeriesOnce 钉住 versionGroup
// 批量查询形态：series_id 只进 ANY、(season, episode) 元组集
// semi join，整剧扫一遍。三列元组 IN 会让规划器对每个元组
// 各扫一遍整剧（1436 集剧 200 集页单查询约 300ms，2026-12-19
// 周六高峰 Episodes 435–566ms 根因）。
func TestVersionGroupEpisodeQueryScansSeriesOnce(t *testing.T) {
	raw, err := os.ReadFile("prefetch_full.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, "(series_id, season_number, episode_number) IN") {
		t.Fatal("prefetch_full.go 带回三列元组 IN（逐元组扫整剧）")
	}
	if !strings.Contains(s, "series_id = ANY($1)") ||
		!strings.Contains(s, "(season_number, episode_number) IN") {
		t.Fatal("versionGroup episode 查询应为 series_id ANY + (season, episode) 元组集")
	}
}
