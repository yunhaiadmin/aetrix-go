package readapi

// ondemand_enrich_test.go：按需补资料回归（2027-01-01 立项）。
// 覆盖：触发谓词（缺海报/未绑定才触发、episode 不触发、
// 仅缺简介不触发）、冷却窗去重、单飞合并、开关关零动作、
// 并发满丢弃不阻塞。

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func strp(s string) *string { return &s }

func TestNeedsOnDemandEnrich(t *testing.T) {
	cases := []struct {
		name string
		it   *Item
		want bool
	}{
		{"movie缺海报", &Item{ID: 1, ItemType: "movie", TmdbID: strp("123")}, true},
		{"series未绑定有海报", &Item{ID: 2, ItemType: "series", PosterPath: strp("/p.jpg")}, true},
		{"movie资料齐", &Item{ID: 3, ItemType: "movie", PosterPath: strp("/p.jpg"), TmdbID: strp("1")}, false},
		{"仅缺简介不触发", &Item{ID: 4, ItemType: "movie", PosterPath: strp("/p.jpg"), ExternalIDs: strp(`{"tmdb":"1"}`)}, false},
		{"episode不触发", &Item{ID: 5, ItemType: "episode"}, false},
		{"season不触发", &Item{ID: 6, ItemType: "season"}, false},
		{"external空对象算未绑定", &Item{ID: 7, ItemType: "movie", PosterPath: strp("/p.jpg"), ExternalIDs: strp("{}")}, true},
		{"imdb绑定有海报", &Item{ID: 8, ItemType: "movie", PosterPath: strp("/p.jpg"), ImdbID: strp("tt1")}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := needsOnDemandEnrich(c.it); got != c.want {
			t.Errorf("%s: needsOnDemandEnrich=%v want %v", c.name, got, c.want)
		}
	}
}

func newOdeTestServer(t *testing.T, exec func(ctx context.Context, id int64, priority int, failedMaxRounds int) (int64, error)) *Server {
	t.Helper()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	st := newOnDemandState(4)
	st.exec = exec
	return &Server{log: slog.Default(), cfg: cfg, ode: st}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("waitFor 超时")
}

func TestOnDemandTriggerCooldownDedup(t *testing.T) {
	var calls atomic.Int64
	s := newOdeTestServer(t, func(ctx context.Context, id int64, priority int, failedMaxRounds int) (int64, error) {
		calls.Add(1)
		if priority != 90 {
			t.Errorf("priority=%d want 90", priority)
		}
		return 1, nil
	})
	it := &Item{ID: 42, ItemType: "movie"}
	// 同一条目连刷 5 次，冷却窗内只触发一次。
	for i := 0; i < 5; i++ {
		s.triggerOnDemandEnrich(context.Background(), []*Item{it})
	}
	waitFor(t, func() bool { return calls.Load() >= 1 })
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("冷却去重失败：exec 调用 %d 次 want 1", n)
	}
}

func TestOnDemandTriggerDisabled(t *testing.T) {
	t.Setenv("ENRICH_ON_DEMAND_ENABLED", "0")
	var calls atomic.Int64
	s := newOdeTestServer(t, func(ctx context.Context, id int64, priority int, failedMaxRounds int) (int64, error) {
		calls.Add(1)
		return 1, nil
	})
	s.triggerOnDemandEnrich(context.Background(), []*Item{{ID: 1, ItemType: "movie"}})
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("开关关时仍触发 %d 次，want 0（行为须与改前一致）", n)
	}
}

func TestOnDemandSingleflightMerge(t *testing.T) {
	// 直接验单飞组：同键并发只执行一次。
	st := newOnDemandState(4)
	var runs atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = st.group.Do("42", func() (any, error) {
				runs.Add(1)
				time.Sleep(30 * time.Millisecond)
				return int64(1), nil
			})
		}()
	}
	wg.Wait()
	if n := runs.Load(); n != 1 {
		t.Fatalf("单飞合并失败：fn 执行 %d 次 want 1", n)
	}
}

func TestOnDemandSemaphoreFullDrops(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int64
	s := newOdeTestServer(t, func(ctx context.Context, id int64, priority int, failedMaxRounds int) (int64, error) {
		calls.Add(1)
		<-release
		return 1, nil
	})
	s.ode.sem = make(chan struct{}, 1)
	// 第一次占满信号量（exec 阻塞中）。
	s.triggerOnDemandEnrich(context.Background(), []*Item{{ID: 1, ItemType: "movie"}})
	waitFor(t, func() bool { return calls.Load() >= 1 })
	// 第二次（不同条目）应立即丢弃返回、不阻塞浏览，且释放冷却。
	done := make(chan struct{})
	go func() {
		s.triggerOnDemandEnrich(context.Background(), []*Item{{ID: 2, ItemType: "movie"}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("并发满时触发阻塞了调用方")
	}
	s.ode.mu.Lock()
	_, cooling := s.ode.cooldown[2]
	s.ode.mu.Unlock()
	if cooling {
		t.Fatal("丢弃后冷却未释放，下次刷到将白等冷却窗")
	}
	close(release)
}

func TestOnDemandCooldownExpiry(t *testing.T) {
	st := newOnDemandState(1)
	now := time.Now()
	st.now = func() time.Time { return now }
	if !st.claimCooldown(9, time.Hour) {
		t.Fatal("首次 claim 应成功")
	}
	if st.claimCooldown(9, time.Hour) {
		t.Fatal("冷却窗内 claim 应失败")
	}
	now = now.Add(2 * time.Hour)
	if !st.claimCooldown(9, time.Hour) {
		t.Fatal("冷却窗过后 claim 应成功（退避到期可再触发）")
	}
}

// 冷却缓存硬有界（D 单 P2）：窗内条目填满上限后再来新条目，
// 只清过期清不掉时整表重置，map 不许越过上限继续涨。
func TestOnDemandCooldownHardBound(t *testing.T) {
	st := newOnDemandState(1)
	now := time.Now()
	st.now = func() time.Time { return now }
	for i := int64(0); i < onDemandCooldownMaxEntries; i++ {
		if !st.claimCooldown(i, time.Hour) {
			t.Fatalf("claim %d 应成功", i)
		}
	}
	if len(st.cooldown) != onDemandCooldownMaxEntries {
		t.Fatalf("填满后 len=%d want %d", len(st.cooldown), onDemandCooldownMaxEntries)
	}
	// 窗内新条目：无过期可清，整表重置后只剩新条目。
	if !st.claimCooldown(999999, time.Hour) {
		t.Fatal("满表时新条目 claim 应成功（重置口径）")
	}
	if len(st.cooldown) > onDemandCooldownMaxEntries {
		t.Fatalf("硬上限被突破: len=%d", len(st.cooldown))
	}
	if len(st.cooldown) != 1 {
		t.Fatalf("窗内满表应整表重置，len=%d want 1", len(st.cooldown))
	}
	// 过期项可清时先清过期、不必重置到只剩一条的口径由
	// 下一例覆盖：填满后推进时钟过窗，新条目清掉全部过期项。
	st2 := newOnDemandState(1)
	st2.now = func() time.Time { return now }
	for i := int64(0); i < onDemandCooldownMaxEntries; i++ {
		st2.claimCooldown(i, time.Hour)
	}
	now = now.Add(2 * time.Hour)
	if !st2.claimCooldown(888888, time.Hour) {
		t.Fatal("过期可清时新条目 claim 应成功")
	}
	if len(st2.cooldown) != 1 {
		t.Fatalf("过期项应被清掉，len=%d want 1", len(st2.cooldown))
	}
	// 已在表内条目过期重占不新增、不触发重置。
	st3 := newOnDemandState(1)
	base := time.Now()
	st3.now = func() time.Time { return base }
	for i := int64(0); i < onDemandCooldownMaxEntries; i++ {
		st3.claimCooldown(i, time.Hour)
	}
	base = base.Add(2 * time.Hour)
	if !st3.claimCooldown(7, time.Hour) {
		t.Fatal("表内条目过期重占应成功")
	}
	if len(st3.cooldown) != onDemandCooldownMaxEntries {
		t.Fatalf("重占不应重置整表，len=%d want %d", len(st3.cooldown), onDemandCooldownMaxEntries)
	}
}

// 冷却秒数钳 [60,604800]（D 单 P2）：极大值不再乘 time.Second
// 溢出 Duration 变负。
func TestClampOnDemandCooldownSec(t *testing.T) {
	cases := []struct{ in, want int }{
		{-3600, 60}, {0, 60}, {59, 60}, {60, 60}, {3600, 3600},
		{604800, 604800}, {604801, 604800}, {9999999999, 604800},
	}
	for _, c := range cases {
		if got := clampOnDemandCooldownSec(c.in); got != c.want {
			t.Errorf("clamp(%d)=%d want %d", c.in, got, c.want)
		}
		if d := time.Duration(clampOnDemandCooldownSec(c.in)) * time.Second; d <= 0 {
			t.Errorf("clamp(%d) 转 Duration 应为正，got %v", c.in, d)
		}
	}
}
