package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func relayLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("relay 日志行不是合法 JSON：%v，行：%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func TestServeMountOutcomeLogSuccessDebugNoURLLeak(t *testing.T) {
	stub := newRangeStub(t)
	rl := testRelay(t, stub, nil)
	var buf bytes.Buffer
	rl.SetLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	req := httptest.NewRequest(http.MethodGet, "/relay/mount", nil)
	req.Header.Set("Range", "bytes=0-99")
	rec := httptest.NewRecorder()
	err := rl.ServeMount(context.Background(), rec, req, MountArgs{
		UpstreamURL: stub.srv.URL + "/file?sig=should-not-appear",
		Headers:     http.Header{"Authorization": []string{"Bearer should-not-appear"}},
		MediaType:   "video/mp4",
	})
	if err != nil {
		t.Fatalf("ServeMount err = %v", err)
	}
	lines := relayLogLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("日志行数 = %d, want 2（首字节+outcome），输出：%s", len(lines), buf.String())
	}
	fb := lines[0]
	if fb["msg"] != "relay first byte" || fb["level"] != "INFO" || fb["hot"] != "none" ||
		fb["status"] != float64(206) {
		t.Fatalf("首字节行字段不符：%v", fb)
	}
	for _, k := range []string{"resolve_ms", "await_ms", "upstream_ms", "redirects", "first_byte_ms"} {
		if _, ok := fb[k]; !ok {
			t.Fatalf("首字节行缺字段 %s：%v", k, fb)
		}
	}
	m := lines[1]
	if m["level"] != "DEBUG" || m["outcome"] != "served" || m["leg"] != "mount" ||
		m["status"] != float64(206) || m["bytes"] != float64(100) || m["component"] != "relay" {
		t.Fatalf("outcome 行字段不符：%v", m)
	}
	if strings.Contains(buf.String(), "should-not-appear") {
		t.Fatalf("relay 日志泄漏 URL 签名或凭据：%s", buf.String())
	}
}

func TestServeMountOutcomeLogUpstreamRejectedWarn(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()
	rl := testRelay(t, newRangeStub(t), nil)
	var buf bytes.Buffer
	rl.SetLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	req := httptest.NewRequest(http.MethodGet, "/relay/mount", nil)
	err := rl.ServeMount(context.Background(), httptest.NewRecorder(), req, MountArgs{
		UpstreamURL: up.URL + "/missing?sig=should-not-appear",
		MediaType:   "video/mp4",
	})
	if err == nil {
		t.Fatal("上游 404 应回错误")
	}
	lines := relayLogLines(t, &buf)
	if len(lines) != 1 || lines[0]["level"] != "WARN" ||
		lines[0]["outcome"] != "upstream_rejected" || lines[0]["upstream_status"] != float64(404) {
		t.Fatalf("上游拒绝 outcome 行不符：%v", lines)
	}
	if strings.Contains(buf.String(), "should-not-appear") {
		t.Fatalf("relay 日志泄漏 URL 签名：%s", buf.String())
	}
}

func TestClassifyRelayErrorLevels(t *testing.T) {
	cases := []struct {
		err   error
		kind  string
		level slog.Level
	}{
		{&QuotaPageError{}, "quota_page", slog.LevelWarn},
		{&RelayError{Status: 403}, "upstream_rejected", slog.LevelWarn},
		{&RelayError{Status: 502}, "upstream_unreachable", slog.LevelError},
		{&RelayError{Status: 503}, "pool_busy_or_no_credential", slog.LevelError},
		{context.Canceled, "client_canceled", slog.LevelInfo},
	}
	for _, c := range cases {
		kind, level := classifyRelayError(c.err)
		if kind != c.kind || level != c.level {
			t.Errorf("classifyRelayError(%v) = %s,%v want %s,%v", c.err, kind, level, c.kind, c.level)
		}
	}
}
