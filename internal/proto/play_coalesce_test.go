package proto

// 播放面请求合并（施工单 B）并发计数测试：resolvePlayTarget 冷
// 缓存 / driveFileExistsSync / probeUserCopyQuotaDecision 三处
// singleflight 同键只打一次上游，负缓存期内零额外探测，
// Headers 逐调用方拷贝互不串扰。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// runConcurrent 同时放行 n 个 goroutine 跑 fn，全部结束后返回。
func runConcurrent(n int, fn func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			fn(i)
		}(i)
	}
	close(start)
	wg.Wait()
}

// ---- resolve 冷缓存合并 ----------------------------------------------------

type coalesceFakeProvider struct{}

func (coalesceFakeProvider) capabilities() map[string]bool { return nil }
func (coalesceFakeProvider) resolveFinal(ctx context.Context, rel string) (playTarget, error) {
	return playTarget{}, errors.New("unused")
}
func (coalesceFakeProvider) cacheablePlayTarget(t playTarget) *playTarget {
	cp := copyPlayTargetHeaders(t)
	return &cp
}
func (coalesceFakeProvider) reattachPlayTarget(ctx context.Context, stored playTarget) playTarget {
	return copyPlayTargetHeaders(stored)
}
func (coalesceFakeProvider) readText(ctx context.Context, rel string) (string, error) {
	return "", errors.New("unused")
}
func (coalesceFakeProvider) configFingerprint() string { return "fp" }

func newCoalesceServer() *Server {
	return &Server{s7: &s7Fields{
		exists:       newS7ExistsState(),
		resolveCache: &s7ResolveCache{entries: map[resolveCacheKey]resolveCacheEntry{}},
	}}
}

func TestResolveColdCoalescedCountsOnce(t *testing.T) {
	s := newCoalesceServer()
	provider := coalesceFakeProvider{}
	key := resolveCacheKey{mountID: 7, mountType: "drive", fingerprint: "fp", rel: "/a.mkv"}
	var calls atomic.Int64
	resolve := func(ctx context.Context) (playTarget, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return playTarget{Kind: "url", Value: "https://example.com/a.mkv",
			Headers: map[string]string{"Authorization": "Bearer x"}}, nil
	}
	const n = 16
	targets := make([]playTarget, n)
	errs := make([]error, n)
	runConcurrent(n, func(i int) {
		targets[i], errs[i] = s.resolveColdCoalesced(
			context.Background(), key, provider, key.rel, resolve)
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("同键并发冷解析应只打一次上游，实际 %d 次", got)
	}
	for i := range targets {
		if errs[i] != nil || targets[i].Value != "https://example.com/a.mkv" {
			t.Fatalf("等待者 %d 结果异常: %+v err=%v", i, targets[i], errs[i])
		}
	}
	// Headers 逐调用方拷贝：改一份不串扰其他等待者与缓存行。
	targets[0].Headers["Authorization"] = "Bearer mutated"
	targets[0].Headers["X-Extra"] = "1"
	for i := 1; i < n; i++ {
		if targets[i].Headers["Authorization"] != "Bearer x" || targets[i].Headers["X-Extra"] != "" {
			t.Fatalf("等待者 %d 的 Headers 被串扰: %v", i, targets[i].Headers)
		}
	}
	// 结果已进解析缓存：再调走双重检查命中，零额外上游，
	// 且缓存行 Headers 未被上面的改动污染。
	again, err := s.resolveColdCoalesced(context.Background(), key, provider, key.rel, resolve)
	if err != nil || calls.Load() != 1 {
		t.Fatalf("缓存命中不应再打上游: calls=%d err=%v", calls.Load(), err)
	}
	if again.Headers["Authorization"] != "Bearer x" {
		t.Fatalf("缓存行 Headers 被污染: %v", again.Headers)
	}
	// 不同 rel 是不同键，各打一次。
	other := key
	other.rel = "/b.mkv"
	if _, err := s.resolveColdCoalesced(context.Background(), other, provider, other.rel, resolve); err != nil {
		t.Fatalf("不同键解析失败: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("不同键应各打一次，实际共 %d 次", got)
	}
}

func TestResolveColdCoalescedErrorSharedNotCached(t *testing.T) {
	s := newCoalesceServer()
	provider := coalesceFakeProvider{}
	key := resolveCacheKey{mountID: 7, mountType: "drive", fingerprint: "fp", rel: "/err.mkv"}
	var calls atomic.Int64
	boom := &mountError{Msg: "boom"}
	resolve := func(ctx context.Context) (playTarget, error) {
		calls.Add(1)
		time.Sleep(30 * time.Millisecond)
		return playTarget{}, boom
	}
	const n = 8
	errs := make([]error, n)
	runConcurrent(n, func(i int) {
		_, errs[i] = s.resolveColdCoalesced(
			context.Background(), key, provider, key.rel, resolve)
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("同键并发冷解析失败应只打一次上游，实际 %d 次", got)
	}
	for i, err := range errs {
		if !errors.Is(err, boom) {
			t.Fatalf("等待者 %d 应共享同一错误，实际 %v", i, err)
		}
	}
	// 错误不进缓存：下一请求重新解析。
	if _, err := s.resolveColdCoalesced(context.Background(), key, provider, key.rel, resolve); !errors.Is(err, boom) {
		t.Fatalf("重试应回同一错误，实际 %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("错误不应被缓存，实际共 %d 次", got)
	}
}

// ---- drive 存在性合并 + 负缓存 ----------------------------------------------

func TestDriveExistsCoalescedAndNegativeCache(t *testing.T) {
	s := newCoalesceServer()
	ctx := context.Background()

	// 成功：同键并发只打一次；remote 成功写正缓存（与生产
	// driveFileExistsRemote 同口径）后顺序调用零额外探测。
	var okCalls atomic.Int64
	okRemote := func(ctx context.Context) error {
		okCalls.Add(1)
		time.Sleep(50 * time.Millisecond)
		s.existsCachePut("d1", "fid-ok")
		return nil
	}
	errs := make([]error, 16)
	runConcurrent(16, func(i int) {
		errs[i] = s.driveFileExistsSyncWith(ctx, "d1", "fid-ok", false, okRemote)
	})
	for i, err := range errs {
		if err != nil {
			t.Fatalf("等待者 %d 异常: %v", i, err)
		}
	}
	if got := okCalls.Load(); got != 1 {
		t.Fatalf("同键并发存在性探测应只打一次，实际 %d 次", got)
	}
	if err := s.driveFileExistsSyncWith(ctx, "d1", "fid-ok", false, okRemote); err != nil || okCalls.Load() != 1 {
		t.Fatalf("正缓存命中不应再探测: calls=%d err=%v", okCalls.Load(), err)
	}

	// gone：并发只打一次，负缓存期内顺序调用零额外探测且回
	// 同一 gone 错误；forceRecheck 绕过负缓存真复验。
	var goneCalls atomic.Int64
	goneRemote := func(ctx context.Context) error {
		goneCalls.Add(1)
		time.Sleep(30 * time.Millisecond)
		return &driveFileGone{msg: "gone"}
	}
	runConcurrent(16, func(i int) {
		errs[i] = s.driveFileExistsSyncWith(ctx, "d1", "fid-gone", false, goneRemote)
	})
	for i, err := range errs {
		var gone *driveFileGone
		if !errors.As(err, &gone) {
			t.Fatalf("等待者 %d 应共享 gone 错误，实际 %v", i, err)
		}
	}
	if got := goneCalls.Load(); got != 1 {
		t.Fatalf("gone 同键并发应只打一次，实际 %d 次", got)
	}
	if err := s.driveFileExistsSyncWith(ctx, "d1", "fid-gone", false, goneRemote); err == nil || goneCalls.Load() != 1 {
		t.Fatalf("负缓存期内不应再探测: calls=%d err=%v", goneCalls.Load(), err)
	}
	if err := s.driveFileExistsSyncWith(ctx, "d1", "fid-gone", true, goneRemote); err == nil || goneCalls.Load() != 2 {
		t.Fatalf("forceRecheck 应绕过负缓存真复验: calls=%d err=%v", goneCalls.Load(), err)
	}

	// unavailable：同样进短负缓存。
	var unCalls atomic.Int64
	unRemote := func(ctx context.Context) error {
		unCalls.Add(1)
		return &driveFileUnavailable{msg: "down"}
	}
	for i := 0; i < 3; i++ {
		err := s.driveFileExistsSyncWith(ctx, "d1", "fid-down", false, unRemote)
		var un *driveFileUnavailable
		if !errors.As(err, &un) {
			t.Fatalf("第 %d 次应回 unavailable，实际 %v", i, err)
		}
	}
	if got := unCalls.Load(); got != 1 {
		t.Fatalf("unavailable 负缓存期内应只打一次，实际 %d 次", got)
	}

	// 不同 fileID 不合并。
	if err := s.driveFileExistsSyncWith(ctx, "d1", "fid-other", false, unRemote); err == nil || unCalls.Load() != 2 {
		t.Fatalf("不同 fileID 应各打一次: calls=%d err=%v", unCalls.Load(), err)
	}
}

// ---- 额度探针合并 + error 短负缓存 ------------------------------------------

func TestQuotaDecisionCoalescedAndErrorNegativeCache(t *testing.T) {
	s := &Server{}
	ctx := context.Background()

	var okCalls atomic.Int64
	okProbe := func(ctx context.Context) string {
		okCalls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return "ok"
	}
	verdicts := make([]string, 16)
	runConcurrent(16, func(i int) {
		verdicts[i] = s.quotaDecisionCoalesced(ctx, 42, "fid-q", okProbe)
	})
	for i, v := range verdicts {
		if v != "ok" {
			t.Fatalf("等待者 %d 判定异常: %q", i, v)
		}
	}
	if got := okCalls.Load(); got != 1 {
		t.Fatalf("同用户同 fid 并发额度探针应只打一次，实际 %d 次", got)
	}
	// ok 不进 error 负缓存（burst/复用层在上层挡重复）：顺序
	// 再调会重探。
	if v := s.quotaDecisionCoalesced(ctx, 42, "fid-q", okProbe); v != "ok" || okCalls.Load() != 2 {
		t.Fatalf("ok 判定不应进负缓存: calls=%d verdict=%q", okCalls.Load(), v)
	}

	// error：并发只打一次，短负缓存期内顺序调用零额外探针。
	var errCalls atomic.Int64
	errProbe := func(ctx context.Context) string {
		errCalls.Add(1)
		time.Sleep(30 * time.Millisecond)
		return "error"
	}
	runConcurrent(16, func(i int) {
		verdicts[i] = s.quotaDecisionCoalesced(ctx, 42, "fid-err", errProbe)
	})
	for i, v := range verdicts {
		if v != "error" {
			t.Fatalf("等待者 %d 判定异常: %q", i, v)
		}
	}
	if got := errCalls.Load(); got != 1 {
		t.Fatalf("error 同键并发应只打一次，实际 %d 次", got)
	}
	for i := 0; i < 3; i++ {
		if v := s.quotaDecisionCoalesced(ctx, 42, "fid-err", errProbe); v != "error" {
			t.Fatalf("负缓存期判定异常: %q", v)
		}
	}
	if got := errCalls.Load(); got != 1 {
		t.Fatalf("error 负缓存期内不应再探，实际 %d 次", got)
	}
	// 不同用户不合并、不吃别人的负缓存。
	if v := s.quotaDecisionCoalesced(ctx, 43, "fid-err", errProbe); v != "error" || errCalls.Load() != 2 {
		t.Fatalf("不同用户应各打一次: calls=%d verdict=%q", errCalls.Load(), v)
	}
}

// ---- Range 腿有界 -----------------------------------------------------------

func TestProbeLegRangeBounded(t *testing.T) {
	var gotRanges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRanges = append(gotRanges, r.Header.Get("Range"))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()
	if _, _, _, err := probeLeg(context.Background(), srv.URL, true); err != nil {
		t.Fatalf("Range 腿探测失败: %v", err)
	}
	if _, _, _, err := probeLeg(context.Background(), srv.URL, false); err != nil {
		t.Fatalf("GET 腿探测失败: %v", err)
	}
	if len(gotRanges) != 2 || gotRanges[0] != "bytes=0-4095" || gotRanges[1] != "" {
		t.Fatalf("Range 口径漂移: %q（Range 腿应 bytes=0-4095，GET 腿不带）", gotRanges)
	}
}
