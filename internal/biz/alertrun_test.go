package biz

import (
	"testing"
	"time"
)

func TestAlertBreached(t *testing.T) {
	cases := []struct {
		event     string
		value     float64
		threshold float64
		want      bool
	}{
		{"probe_queue_high", 5000, 5000, true},
		{"probe_queue_high", 4999, 5000, false},
		{"disk_full", 9.9, 10, true}, // 剩余百分比低于阈值才触发
		{"disk_full", 10, 10, false}, // 等于阈值不触发
		{"disk_full", 50, 10, false},
		{"api_error_high", 0.06, 0.05, true},
		{"api_error_high", 0.05, 0.05, true},
		{"enrich_stalled", 7200, 7200, true},
		{"scan_failed", 1, 0, true},
		{"scan_failed", 0, 0, false},
		{"sa_quota_low", 1, 0, true},
		{"sa_quota_low", 0, 0, false},
	}
	for _, c := range cases {
		if got := alertBreached(c.event, c.value, c.threshold); got != c.want {
			t.Errorf("%s value=%v threshold=%v: got %v want %v",
				c.event, c.value, c.threshold, got, c.want)
		}
	}
}

func TestAlertCooldownElapsed(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	if !alertCooldownElapsed(nil, 3600, now) {
		t.Fatal("从未触发应可发")
	}
	recent := now.Add(-30 * time.Minute)
	if alertCooldownElapsed(&recent, 3600, now) {
		t.Fatal("冷却期内不应发")
	}
	old := now.Add(-2 * time.Hour)
	if !alertCooldownElapsed(&old, 3600, now) {
		t.Fatal("冷却期外应可发")
	}
}

func TestAPIErrorRatioDelta(t *testing.T) {
	// 累计计数差分：本窗 100 请求 10 个 5xx → 0.1
	ratio, total := apiErrorRatioDelta(1000, 50, 1100, 60)
	if total != 100 || ratio != 0.1 {
		t.Fatalf("got ratio=%v total=%d", ratio, total)
	}
	// 无新请求：total=0，调用方据此跳过判定
	ratio, total = apiErrorRatioDelta(1000, 50, 1000, 50)
	if total != 0 || ratio != 0 {
		t.Fatalf("got ratio=%v total=%d", ratio, total)
	}
	// 进程重启计数回退：按当前累计算，不出负数
	ratio, total = apiErrorRatioDelta(1000, 50, 10, 1)
	if total != 10 || ratio != 0.1 {
		t.Fatalf("got ratio=%v total=%d", ratio, total)
	}
}
