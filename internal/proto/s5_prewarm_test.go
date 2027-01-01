package proto

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// 起播预热去重登记：窗口内重复打开 deduped，窗口过后可再预热；
// 不同用户/目标互不影响；release 后可立即重试（busy 不挡窗口）。
func TestPrewarmClaimDedupeAndRelease(t *testing.T) {
	p := newPrewarmState()
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	if p.claim("1:100", t0) {
		t.Fatal("first claim should not be deduped")
	}
	if !p.claim("1:100", t0.Add(30*time.Second)) {
		t.Fatal("claim inside TTL should be deduped")
	}
	if p.claim("2:100", t0.Add(30*time.Second)) {
		t.Fatal("different user should not be deduped")
	}
	if p.claim("1:101", t0.Add(30*time.Second)) {
		t.Fatal("different target should not be deduped")
	}
	if p.claim("1:100", t0.Add(prewarmDedupeTTL+time.Second)) {
		t.Fatal("claim after TTL should run again")
	}
	p.release("1:100")
	if p.claim("1:100", t0.Add(prewarmDedupeTTL+2*time.Second)) {
		t.Fatal("claim after release should run again")
	}
}

// 全局并发闸：打满回 busy（不排队），释放后可再占。
func TestPrewarmConcurrencyGate(t *testing.T) {
	p := newPrewarmState()
	for i := 0; i < prewarmMaxConcurrent; i++ {
		if !p.tryAcquire() {
			t.Fatalf("acquire %d should succeed", i)
		}
	}
	if p.tryAcquire() {
		t.Fatal("acquire beyond cap should fail (busy, no queue)")
	}
	p.done()
	if !p.tryAcquire() {
		t.Fatal("acquire after release should succeed")
	}
}

// 基础体缓存键唯一构造点：同 guid+base 同键，base 不同键不同
// （预热预填与 PlaybackInfo 读取必须同键才有意义）。
func TestPlaybackInfoBaseCacheKeyStable(t *testing.T) {
	a := playbackInfoBaseCacheKey("guid-1", "https://cdn.example")
	b := playbackInfoBaseCacheKey("guid-1", "https://cdn.example")
	c := playbackInfoBaseCacheKey("guid-1", "https://emby.example")
	d := playbackInfoBaseCacheKey("guid-2", "https://cdn.example")
	if a != b {
		t.Fatalf("same inputs must give same key: %q vs %q", a, b)
	}
	if a == c || a == d {
		t.Fatalf("different guid/base must give different keys: %q %q %q", a, c, d)
	}
}

// 302 关时预热不打 Drive 轻探测回归：probeDirect=false（
// mount_direct_play_enabled 关）时 prewarmOne 整步跳过探测，
// 不占探测器并发、不触发 429 冷却；开时照常打一次填缓存。
func TestPrewarmProbeGatedByMountDirect(t *testing.T) {
	clk := newProbeTestClock()
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	})
	s := &Server{s7: &s7Fields{usercontentProbe: p}}
	fid := "prewarmfid"
	it := &readapi.Item{ID: 7, DriveFileID: &fid}
	ctx := context.Background()

	s.prewarmOne(ctx, &readapi.User{ID: 1}, it, "", "", false, false)
	if got := hits.Load(); got != 0 {
		t.Fatalf("probe hits with mount_direct off = %d, want 0", got)
	}
	s.prewarmOne(ctx, &readapi.User{ID: 1}, it, "", "", false, true)
	if got := hits.Load(); got != 1 {
		t.Fatalf("probe hits with mount_direct on = %d, want 1", got)
	}
}
