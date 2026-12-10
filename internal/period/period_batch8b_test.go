package period

// 批 8b（§4 H6）：三套时钟统一为一处 period.Bounds（上海时区基底）。
//
// 红用例先行：本文件先于 internal/period 实现写出；覆盖
//   - 锚点日=31 在 2 月的月末钳制（含闰年 2 月 29 日）；
//   - 锚点日 28/29/30/15/1 的逐月滚动；
//   - 北京时间 00:00–08:00 窗口（UTC 仍是上一日）：同一瞬间按上海
//     日期算周期，不按 UTC 日期算；
//   - 与进程 time.Local 无关（容器 TZ=UTC 时也不漂移）；
//   - 时区数据缺失的回退路径记 Error 日志（不静默）。

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func mustShanghai(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation Asia/Shanghai: %v", err)
	}
	return loc
}

// TestBoundsClampAndRollover 锚点钳制与逐月滚动。
func TestBoundsClampAndRollover(t *testing.T) {
	cases := []struct {
		name      string
		anchor    int
		ref       time.Time
		wantStart string // 上海日期 2006-01-02
		wantEnd   string
	}{
		{"anchor31 Feb 平年钳 28", 31, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC), "2026-01-31", "2026-02-28"},
		{"anchor31 Feb 闰年钳 29", 31, time.Date(2024, 2, 10, 0, 0, 0, 0, time.UTC), "2024-01-31", "2024-02-29"},
		{"anchor30 Feb 平年", 30, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC), "2026-01-30", "2026-02-28"},
		{"anchor29 Feb 平年", 29, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC), "2026-01-29", "2026-02-28"},
		{"anchor15 当月", 15, time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC), "2026-03-15", "2026-04-15"},
		{"anchor15 锚点日当天", 15, time.Date(2026, 3, 15, 0, 0, 0, 0, mustShanghai(t)), "2026-03-15", "2026-04-15"},
		{"anchor31 锚点日当天", 31, time.Date(2026, 1, 31, 0, 0, 0, 0, mustShanghai(t)), "2026-01-31", "2026-02-28"},
		{"anchor31 跨年回退", 31, time.Date(2026, 1, 30, 10, 0, 0, 0, time.UTC), "2025-12-31", "2026-01-31"},
		{"anchor31 年末", 31, time.Date(2025, 12, 31, 10, 0, 0, 0, time.UTC), "2025-12-31", "2026-01-31"},
		{"anchor1 元旦", 1, time.Date(2026, 1, 1, 0, 30, 0, 0, mustShanghai(t)), "2026-01-01", "2026-02-01"},
		{"anchor28 Feb 月末", 28, time.Date(2026, 2, 28, 16, 30, 0, 0, time.UTC), "2026-02-28", "2026-03-28"},
		{"anchor0 钳到 1", 0, time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC), "2026-03-01", "2026-04-01"},
		{"anchor32 钳到 31", 32, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC), "2026-01-31", "2026-02-28"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end := Bounds(tc.anchor, tc.ref)
			if got := start.Format("2006-01-02"); got != tc.wantStart {
				t.Fatalf("start = %s, want %s (ref %v)", got, tc.wantStart, tc.ref)
			}
			if got := end.Format("2006-01-02"); got != tc.wantEnd {
				t.Fatalf("end = %s, want %s (ref %v)", got, tc.wantEnd, tc.ref)
			}
			if start.Location().String() != "Asia/Shanghai" {
				t.Fatalf("start loc = %s, want Asia/Shanghai", start.Location())
			}
			if end.Location().String() != "Asia/Shanghai" {
				t.Fatalf("end loc = %s, want Asia/Shanghai", end.Location())
			}
		})
	}
}

// TestBoundsBeijingEarlyMorning 北京时间 00:00–08:00 窗口：UTC 日期
// 仍是上一日，但周期必须按上海日期算。旧 biz 口径（UTC 基底）在此
// 窗口会把 3 月 1 日 00:30（上海）算成 2 月周期；统一口径算 3 月周期。
func TestBoundsBeijingEarlyMorning(t *testing.T) {
	cases := []struct {
		name      string
		anchor    int
		refUTC    time.Time // 同一瞬间用 UTC 表达
		wantStart string
		wantEnd   string
	}{
		// 2026-03-01 00:30 上海 = 2026-02-28 16:30 UTC。
		{"anchor1 3月1日00:30上海", 1, time.Date(2026, 2, 28, 16, 30, 0, 0, time.UTC), "2026-03-01", "2026-04-01"},
		// 2026-03-01 07:59 上海 = 2026-02-28 23:59 UTC。
		{"anchor1 3月1日07:59上海", 1, time.Date(2026, 2, 28, 23, 59, 0, 0, time.UTC), "2026-03-01", "2026-04-01"},
		// 2026-03-01 00:30 上海，锚点 31 → 上月 2 月 28 日起。
		{"anchor31 3月1日00:30上海", 31, time.Date(2026, 2, 28, 16, 30, 0, 0, time.UTC), "2026-02-28", "2026-03-31"},
		// 2026-01-01 00:30 上海 = 2025-12-31 16:30 UTC。
		{"anchor1 元旦00:30上海", 1, time.Date(2025, 12, 31, 16, 30, 0, 0, time.UTC), "2026-01-01", "2026-02-01"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end := Bounds(tc.anchor, tc.refUTC)
			if got := start.Format("2006-01-02"); got != tc.wantStart {
				t.Fatalf("start = %s, want %s", got, tc.wantStart)
			}
			if got := end.Format("2006-01-02"); got != tc.wantEnd {
				t.Fatalf("end = %s, want %s", got, tc.wantEnd)
			}
		})
	}
}

// TestBoundsIndependentOfLocal 容器 TZ 无论 UTC 还是其他，结果必须
// 一致（旧 proto 口径用 time.Local，容器 TZ 一换就漂移）。
func TestBoundsIndependentOfLocal(t *testing.T) {
	orig := time.Local
	t.Cleanup(func() { time.Local = orig })
	refs := []time.Time{
		time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 2, 28, 16, 30, 0, 0, time.UTC),
		time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC),
	}
	locals := []*time.Location{
		time.UTC,
		time.FixedZone("EST", -5*3600),
		mustShanghai(t),
	}
	for _, anchor := range []int{1, 15, 31} {
		for _, ref := range refs {
			var wantS, wantE string
			for i, loc := range locals {
				time.Local = loc
				s, e := Bounds(anchor, ref)
				if i == 0 {
					wantS, wantE = s.Format("2006-01-02"), e.Format("2006-01-02")
					continue
				}
				if got := s.Format("2006-01-02"); got != wantS {
					t.Fatalf("anchor %d ref %v: Local=%s 时 start=%s, Local=UTC 时为 %s",
						anchor, ref, loc, got, wantS)
				}
				if got := e.Format("2006-01-02"); got != wantE {
					t.Fatalf("anchor %d ref %v: Local=%s 时 end=%s, Local=UTC 时为 %s",
						anchor, ref, loc, got, wantE)
				}
			}
		}
	}
}

// TestLoadLocationFallbackLogs 时区数据缺失时回退 UTC 且记 Error 日志，
// 不许静默回退（H7 同源问题）。
func TestLoadLocationFallbackLogs(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	loc := loadLocation("Asia/NotAZone")
	if loc != time.UTC {
		t.Fatalf("loadLocation(不存在的时区) = %v, want UTC", loc)
	}
	out := buf.String()
	if !strings.Contains(out, "ERROR") {
		t.Fatalf("回退时未记 Error 日志，日志输出：%q", out)
	}
	if !strings.Contains(out, "Asia/NotAZone") {
		t.Fatalf("日志未带时区名，日志输出：%q", out)
	}
}

// TestLocationShanghai 正常路径：Location() 是 Asia/Shanghai。
func TestLocationShanghai(t *testing.T) {
	if got := Location().String(); got != "Asia/Shanghai" {
		t.Fatalf("Location() = %s, want Asia/Shanghai", got)
	}
}
