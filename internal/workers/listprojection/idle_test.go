package listprojection

// idle_test.go — 投影工人去空转（B2）：无变更跳过逻辑的单元测试。
//
// 覆盖：首轮/重启必重建、指纹不变且窗口内跳过（只 touch 不重建）、
// 指纹变化触发重建、兜底窗口到期强制重建、探针失败回落重建并清基线、
// touch 失败回落重建、重建失败不推进基线（下轮重试）、空转轮重置连续
// 失败计数。

import (
	"context"
	"errors"
	"testing"
	"time"
)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time          { return c.t }
func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newIdleRunner(s Store, start time.Time) (*Runner, *testClock) {
	clk := &testClock{t: start}
	r := New(Config{Enabled: true, RefreshSec: 120}, s, nil)
	r.now = clk.now
	return r, clk
}

func TestRunnerFirstRoundRebuildsThenSkipsIdle(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{fingerprint: "r:10:20", stats: Stats{Libraries: 15, Updated: 15}}
	r, clk := newIdleRunner(s, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))

	// 首轮：无基线 → 必重建，不 touch。
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 1 || s.touchCalls != 0 || s.fpCalls != 1 {
		t.Fatalf("首轮应重建一次且不 touch: calls=%d touch=%d fp=%d", s.calls, s.touchCalls, s.fpCalls)
	}
	if got := r.Counters().Snapshot()["rounds_skipped"]; got != 0 {
		t.Fatalf("首轮 rounds_skipped = %d, want 0", got)
	}

	// 第二、三轮：指纹未变、窗口内 → 跳过整库重建，只 touch。
	for i := 2; i <= 3; i++ {
		clk.advance(2 * time.Minute)
		res, err := r.RunBatch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if res.Libraries != 0 {
			t.Fatalf("第 %d 轮空转应返回零统计: %+v", i, res)
		}
		if s.calls != 1 {
			t.Fatalf("第 %d 轮不应重建: calls=%d", i, s.calls)
		}
		if s.touchCalls != i-1 {
			t.Fatalf("第 %d 轮应 touch 一次: touchCalls=%d", i, s.touchCalls)
		}
	}
	if got := r.Counters().Snapshot()["rounds_skipped"]; got != 2 {
		t.Fatalf("rounds_skipped = %d, want 2", got)
	}
}

func TestRunnerFingerprintChangeTriggersRebuild(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{fingerprint: "r:10:20", stats: Stats{Libraries: 15, Updated: 15}}
	r, clk := newIdleRunner(s, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 1 || s.touchCalls != 1 {
		t.Fatalf("窗口内同指纹应跳过: calls=%d touch=%d", s.calls, s.touchCalls)
	}

	// 源表写计数变了 → 下一轮重建；基线推进到重建前读到的该指纹。
	s.fingerprint = "r:11:20"
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 2 || s.touchCalls != 1 {
		t.Fatalf("指纹变化应触发重建: calls=%d touch=%d", s.calls, s.touchCalls)
	}
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 2 || s.touchCalls != 2 {
		t.Fatalf("重建后同指纹应再次跳过: calls=%d touch=%d", s.calls, s.touchCalls)
	}
}

func TestRunnerForceRefreshWindowRebuildsWithoutChanges(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{fingerprint: "r:1:1", stats: Stats{Libraries: 15, Updated: 15}}
	r, clk := newIdleRunner(s, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	clk.advance(idleForceRefreshWindow - time.Second)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 1 || s.touchCalls != 1 {
		t.Fatalf("窗口内应跳过: calls=%d touch=%d", s.calls, s.touchCalls)
	}
	clk.advance(time.Second)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 2 || s.touchCalls != 1 {
		t.Fatalf("满兜底窗口应强制重建: calls=%d touch=%d", s.calls, s.touchCalls)
	}
	clk.advance(time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 2 || s.touchCalls != 2 {
		t.Fatalf("强制重建后窗口内应跳过: calls=%d touch=%d", s.calls, s.touchCalls)
	}
}

func TestRunnerProbeErrorFallsBackToRebuildAndResetsBaseline(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{fingerprint: "r:1:1", stats: Stats{Libraries: 15, Updated: 15}}
	r, clk := newIdleRunner(s, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	s.fingerprintErr = errors.New("pg_stat unavailable")
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 2 || s.touchCalls != 0 {
		t.Fatalf("探针失败应回落重建且不 touch: calls=%d touch=%d", s.calls, s.touchCalls)
	}
	s.fingerprintErr = nil
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 3 || s.touchCalls != 0 {
		t.Fatalf("探针恢复后应补一轮重建: calls=%d touch=%d", s.calls, s.touchCalls)
	}
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 3 || s.touchCalls != 1 {
		t.Fatalf("补建后同指纹应跳过: calls=%d touch=%d", s.calls, s.touchCalls)
	}
}

func TestRunnerTouchFailureFallsBackToRebuild(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{fingerprint: "r:1:1", stats: Stats{Libraries: 15, Updated: 15}}
	r, clk := newIdleRunner(s, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	s.touchErr = errors.New("state table missing")
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.touchCalls != 1 || s.calls != 2 {
		t.Fatalf("touch 失败应回落重建: touch=%d calls=%d", s.touchCalls, s.calls)
	}
	s.touchErr = nil
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.touchCalls != 2 || s.calls != 2 {
		t.Fatalf("touch 恢复后应跳过: touch=%d calls=%d", s.touchCalls, s.calls)
	}
}

func TestRunnerRebuildFailureKeepsBaselineForRetry(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{fingerprint: "r:1:1", stats: Stats{Libraries: 15, Updated: 15}}
	r, clk := newIdleRunner(s, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	s.fingerprint = "r:9:1"
	s.err = errors.New("boom")
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatalf("RunBatch should swallow error: %v", err)
	}
	if s.calls != 2 || s.touchCalls != 0 {
		t.Fatalf("第 2 轮应尝试重建: calls=%d touch=%d", s.calls, s.touchCalls)
	}
	if snap := r.FailureSnapshot(); snap.ConsecutiveFailures != 1 {
		t.Fatalf("consecutive failures = %d, want 1", snap.ConsecutiveFailures)
	}
	s.err = nil
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 3 || s.touchCalls != 0 {
		t.Fatalf("重建失败后不应误跳过: calls=%d touch=%d", s.calls, s.touchCalls)
	}
	if snap := r.FailureSnapshot(); snap.ConsecutiveFailures != 0 {
		t.Fatalf("成功重建后连续失败应归零: %+v", snap)
	}
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.calls != 3 || s.touchCalls != 1 {
		t.Fatalf("重建成功后同指纹应跳过: calls=%d touch=%d", s.calls, s.touchCalls)
	}
}

func TestRunnerIdleSkipResetsFailureCount(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{fingerprint: "r:1:1", stats: Stats{Libraries: 15, Updated: 15}}
	r, clk := newIdleRunner(s, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC))
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	// 空转轮 touch 失败 + 回落重建失败 → 连续失败 1，基线仍是旧指纹。
	s.touchErr = errors.New("tx conflict")
	s.err = errors.New("boom")
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if snap := r.FailureSnapshot(); snap.ConsecutiveFailures != 1 {
		t.Fatalf("consecutive failures = %d, want 1", snap.ConsecutiveFailures)
	}
	// 下一轮故障恢复：同指纹窗口内 → touch 成功跳过，失败计数归零。
	s.touchErr = nil
	s.err = nil
	clk.advance(2 * time.Minute)
	if _, err := r.RunBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if s.touchCalls != 2 || s.calls != 2 {
		t.Fatalf("恢复后应跳过: touch=%d calls=%d", s.touchCalls, s.calls)
	}
	snap := r.FailureSnapshot()
	if snap.ConsecutiveFailures != 0 || snap.LastError != "" {
		t.Fatalf("空转跳过成功后失败态应清零: %+v", snap)
	}
}
