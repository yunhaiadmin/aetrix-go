package biz

import (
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
	out := srv.renderMetrics()
	for _, want := range []string{
		"# TYPE aetrix_process_uptime_seconds gauge",
		"aetrix_alert_eval_rounds_total",
		"aetrix_go_goroutines",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics 缺 %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "password=") || strings.Contains(out, "token=") ||
		strings.Contains(out, "Bearer ") || strings.Contains(out, "secret=") {
		t.Fatalf("metrics 不应含敏感字段:\n%s", out)
	}
}
