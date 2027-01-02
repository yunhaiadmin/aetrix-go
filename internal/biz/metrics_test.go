package biz

import (
	"context"
	"strings"
	"testing"
)

func TestSplitTimingKey(t *testing.T) {
	m, p, s := splitTimingKey("GET /api/admin/alerts 200")
	if m != "GET" || p != "/api/admin/alerts" || s != "200" {
		t.Fatalf("got %q %q %q", m, p, s)
	}
}

func TestRenderMetricsShape(t *testing.T) {
	srv := &Server{}
	out := srv.renderMetrics(context.Background())
	for _, want := range []string{
		"# TYPE aetrix_process_uptime_seconds gauge",
		"aetrix_alert_eval_rounds_total",
		"aetrix_go_goroutines",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics 缺 %q:\n%s", want, out)
		}
	}
	// 敏感键值形态一律不许出现；路由标签里的 change-password 等
	// 字面词不是泄漏，故只查 key=value / Bearer 形态，不查裸词。
	for _, leak := range []string{
		"password=", "token=", "access_token=", "api_key=", "apikey=",
		"secret=", "cookie=", "private_key=", "Bearer ", "authorization",
	} {
		if strings.Contains(strings.ToLower(out), leak) {
			t.Fatalf("metrics 不应含敏感字段 %q:\n%s", leak, out)
		}
	}
}

func TestQueueDepthMetricsShape(t *testing.T) {
	out := queueDepthMetrics(
		map[string]int64{"pending": 10, "enriching": 3, "done": 999, "failed": 2},
		map[string]int64{"pending": 7, "probing": 1, "done": 555},
		2, true)
	for _, want := range []string{
		"# TYPE aetrix_queue_depth gauge",
		`aetrix_queue_depth{queue="enrich_pending"} 10`,
		`aetrix_queue_depth{queue="enrich_running"} 3`,
		`aetrix_queue_depth{queue="probe_pending"} 7`,
		`aetrix_queue_depth{queue="probe_running"} 1`,
		`aetrix_queue_depth{queue="scan_running"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("queue 指标缺 %q:\n%s", want, out)
		}
	}
	// scan 查询失败（haveScan=false）不输出 scan 行，不伪造 0。
	out = queueDepthMetrics(nil, nil, 0, false)
	if strings.Contains(out, "aetrix_queue_depth{") {
		t.Fatalf("全无数据不应输出任何队列行:\n%s", out)
	}
	out = queueDepthMetrics(map[string]int64{}, map[string]int64{}, 0, true)
	if !strings.Contains(out, `aetrix_queue_depth{queue="enrich_pending"} 0`) {
		t.Fatalf("enrich 空分布应记 0:\n%s", out)
	}
}

func TestDedupCacheMetricsShape(t *testing.T) {
	out := dedupCacheMetrics(80, 20, 20, 15)
	for _, want := range []string{
		"aetrix_readapi_dedup_cache_hits_total 80",
		"aetrix_readapi_dedup_cache_misses_total 20",
		"aetrix_readapi_dedup_cache_coalesced_total 20",
		"aetrix_readapi_dedup_cache_recomputes_total 15",
		// hit_ratio 口径与 admindash items_cache 探针一致：
		// (hit+coalesced)/(hit+coalesced+miss) = 100/120。
		"aetrix_readapi_dedup_cache_hit_ratio 0.8333333333333334",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("dedup 指标缺 %q:\n%s", want, out)
		}
	}
	if out := dedupCacheMetrics(0, 0, 0, 0); !strings.Contains(out, "aetrix_readapi_dedup_cache_hit_ratio 0") {
		t.Fatalf("无样本 hit_ratio 应为 0:\n%s", out)
	}
}
