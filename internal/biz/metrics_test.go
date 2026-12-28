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
