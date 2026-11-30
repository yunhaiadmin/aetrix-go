package dynamiclibrary

import (
	"testing"
	"time"
)

func rule(mode, tm string, weekday int) *Rule {
	return &Rule{Refresh: refreshRule{Mode: mode, Time: tm, Weekday: weekday}}
}

func TestComputeNextRefresh(t *testing.T) {
	base := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC) // 周一
	if got := ComputeNextRefresh(rule("manual", "", 0), base); got != nil {
		t.Errorf("manual -> %v, want nil", got)
	}
	if got := ComputeNextRefresh(rule("hourly", "", 0), base); got == nil ||
		!got.Equal(base.Add(time.Hour)) {
		t.Errorf("hourly -> %v", got)
	}
	// daily 04:30 未到 → 当天 04:30
	if got := ComputeNextRefresh(rule("daily", "04:30", 0), base); got == nil ||
		got.Hour() != 4 || got.Minute() != 30 || got.Day() != 30 {
		t.Errorf("daily future -> %v", got)
	}
	// daily 02:00 已过 → 次日 02:00
	if got := ComputeNextRefresh(rule("daily", "02:00", 0), base); got == nil ||
		got.Day() != 1 || got.Month() != time.December {
		t.Errorf("daily past -> %v", got)
	}
	// weekly 周一(0) 04:30 未到 → 当天
	if got := ComputeNextRefresh(rule("weekly", "04:30", 0), base); got == nil ||
		got.Day() != 30 {
		t.Errorf("weekly same day -> %v", got)
	}
	// weekly 周三(2) → +2 天
	if got := ComputeNextRefresh(rule("weekly", "04:30", 2), base); got == nil ||
		got.Day() != 2 || got.Month() != time.December {
		t.Errorf("weekly +2d -> %v", got)
	}
	// weekly 周一但时刻已过 → +7 天
	if got := ComputeNextRefresh(rule("weekly", "02:00", 0), base); got == nil ||
		got.Day() != 7 {
		t.Errorf("weekly past -> %v", got)
	}
}

func TestNormalizeRuleErrors(t *testing.T) {
	if _, err := NormalizeRule(map[string]any{
		"content_types": []any{},
	}, false); err == nil {
		t.Error("empty content_types should fail")
	}
	if _, err := NormalizeRule(map[string]any{
		"chart": map[string]any{"source": "nope"},
	}, false); err == nil {
		t.Error("unknown chart source should fail")
	}
	if _, err := NormalizeRule(map[string]any{
		"chart": map[string]any{"source": "tmdb_trending"},
	}, false); err == nil ||
		err.Error() != "榜单源暂不可用：未配置 TMDB API Key" {
		t.Errorf("unavailable chart source err = %v", err)
	}
	r, err := NormalizeRule(map[string]any{}, true)
	if err != nil {
		t.Fatalf("empty rule: %v", err)
	}
	if r.Sort != "rating" || r.Limit != 50 || r.Refresh.Mode != "daily" {
		t.Errorf("defaults: %+v", r)
	}
}
