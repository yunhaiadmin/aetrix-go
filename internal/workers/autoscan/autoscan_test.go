package autoscan

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

type fakeSys struct {
	vals map[string]string
	sets []string
}

func (f *fakeSys) Get(_ context.Context, key, def string) (string, error) {
	if v, ok := f.vals[key]; ok {
		return v, nil
	}
	return def, nil
}

func (f *fakeSys) Set(_ context.Context, key, value, _ string) error {
	if f.vals == nil {
		f.vals = map[string]string{}
	}
	f.vals[key] = value
	f.sets = append(f.sets, value)
	return nil
}

func newAutoscanTestRunner(sys *fakeSys, now time.Time) *Runner {
	return &Runner{
		sys:      sys,
		cfg:      Config{CheckInterval: time.Minute},
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		counters: workers.NewCounters(),
		now:      func() time.Time { return now },
	}
}

// TestTickEnqueueFailureDoesNotMarkDay（审计 M-8）：入队瞬时失败不得写
// auto_scan_last_run，下一分钟 tick 必须还能重试并最终入队成功。
func TestTickEnqueueFailureDoesNotMarkDay(t *testing.T) {
	now := time.Date(2026, 12, 21, 3, 5, 0, 0, time.Local)
	sys := &fakeSys{vals: map[string]string{
		ConfigEnabled: "1", ConfigTime: "03:00", ConfigLastRun: "",
	}}
	r := newAutoscanTestRunner(sys, now)

	calls := 0
	fail := true
	r.enqueueAllFn = func(context.Context) (EnqueueSummary, error) {
		calls++
		if fail {
			return EnqueueSummary{}, errors.New("redis timeout")
		}
		return EnqueueSummary{Enqueued: 2}, nil
	}

	if err := r.Tick(context.Background()); err == nil {
		t.Fatal("Tick should return enqueue error")
	}
	if got := sys.vals[ConfigLastRun]; got != "" {
		t.Fatalf("last_run = %q after failed enqueue, want empty（当天不应被永久跳过）", got)
	}

	fail = false
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("retry Tick: %v", err)
	}
	if got := sys.vals[ConfigLastRun]; got != "2026-12-21" {
		t.Fatalf("last_run = %q after successful enqueue, want 2026-12-21", got)
	}
	if calls != 2 {
		t.Fatalf("enqueue calls = %d, want 2", calls)
	}
	// 同一天后续 tick 不再重复入队。
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("same-day Tick: %v", err)
	}
	if calls != 2 {
		t.Fatalf("same-day tick re-enqueued, calls = %d", calls)
	}
}

// TestTickBusyStillMarksDay：忙跳过（EnqueueAll 成功返回 SkippedBusy）
// 仍写 last_run，保持原有不让出占位的口径。
func TestTickBusyStillMarksDay(t *testing.T) {
	now := time.Date(2026, 12, 21, 3, 5, 0, 0, time.Local)
	sys := &fakeSys{vals: map[string]string{
		ConfigEnabled: "1", ConfigTime: "03:00", ConfigLastRun: "",
	}}
	r := newAutoscanTestRunner(sys, now)
	r.enqueueAllFn = func(context.Context) (EnqueueSummary, error) {
		return EnqueueSummary{SkippedBusy: true}, nil
	}
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := sys.vals[ConfigLastRun]; got != "2026-12-21" {
		t.Fatalf("last_run = %q, want 2026-12-21（忙时占位保持）", got)
	}
}

// TestTickPartialEnqueueWritesDay：已至少成功入队一个库（即便后续库
// 报错）也写日期，满足「至少成功入队一个库或 EnqueueAll 成功」口径。
func TestTickPartialEnqueueWritesDay(t *testing.T) {
	now := time.Date(2026, 12, 21, 3, 5, 0, 0, time.Local)
	sys := &fakeSys{vals: map[string]string{
		ConfigEnabled: "1", ConfigTime: "03:00", ConfigLastRun: "",
	}}
	r := newAutoscanTestRunner(sys, now)
	r.enqueueAllFn = func(context.Context) (EnqueueSummary, error) {
		return EnqueueSummary{Enqueued: 1}, errors.New("partial failure")
	}
	if err := r.Tick(context.Background()); err == nil {
		t.Fatal("Tick should surface partial enqueue error")
	}
	if got := sys.vals[ConfigLastRun]; got != "2026-12-21" {
		t.Fatalf("last_run = %q, want 2026-12-21", got)
	}
}
