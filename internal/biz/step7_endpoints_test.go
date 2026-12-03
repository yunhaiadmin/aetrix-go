package biz

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"testing"
)

// 第 7 步第 0 批补缺口的两个端点：/speedtest/bin 与
// /api/health/detailed（main.py 独占、Go 此前无实现）。

func TestSpeedtestMBParse(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		present bool
		want    int
	}{
		{"", false, 32},   // 缺失 → 32
		{"", true, 32},    // 空串非法 → 32
		{"abc", true, 32}, // 非数字 → 32
		{"32.5", true, 32},
		{"0", true, 1}, // 钳制下限
		{"-5", true, 1},
		{"1", true, 1},
		{"32", true, 32},
		{"100", true, 100},
		{"101", true, 100}, // 钳制上限
		{"999999999999999999999999", true, 100},
		{"-999999999999999999999999", true, 1},
		{" 42 ", true, 42}, // Python int() 容忍首尾空白
		{"+7", true, 7},
	} {
		if got := speedtestMB(tc.raw, tc.present); got != tc.want {
			t.Errorf("speedtestMB(%q, %v) = %d, want %d", tc.raw, tc.present, got, tc.want)
		}
	}
}

func TestSpeedtestBinHandler(t *testing.T) {
	s := &Server{log: slog.Default()}
	h := s.Handler()

	// mb=1：恰好 1 MiB，响应头逐项对齐 Python。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/speedtest/bin?mb=1", nil))
	if rec.Code != 200 {
		t.Fatalf("mb=1 status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Length"); got != "1048576" {
		t.Errorf("Content-Length = %q, want 1048576", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("ACAO = %q", got)
	}
	if got := rec.Header().Get("X-Speedtest-Bytes"); got != "1048576" {
		t.Errorf("X-Speedtest-Bytes = %q", got)
	}
	body := rec.Body.Bytes()
	if len(body) != 1048576 {
		t.Fatalf("body len = %d, want 1048576", len(body))
	}
	allZero := true
	for _, b := range body {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		t.Errorf("body is all zeros; Python emits an incompressible random block")
	}

	// mb=2：第二 MiB 与第一 MiB 逐字相同（单块循环发出口径）。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/speedtest/bin?mb=2", nil))
	b2 := rec.Body.Bytes()
	if len(b2) != 2*1048576 {
		t.Fatalf("mb=2 body len = %d", len(b2))
	}
	if string(b2[:1048576]) != string(b2[1048576:]) {
		t.Errorf("second MiB differs from first; want single-block loop")
	}

	// 缺省 mb → 32 MiB；mb=0 钳到 1 MiB；mb=200 钳到 100 MiB。
	for path, wantLen := range map[string]string{
		"/speedtest/bin":        "33554432",
		"/speedtest/bin?mb=0":   "1048576",
		"/speedtest/bin?mb=200": "104857600",
		"/speedtest/bin?mb=abc": "33554432",
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := rec.Header().Get("Content-Length"); got != wantLen {
			t.Errorf("%s Content-Length = %q, want %q", path, got, wantLen)
		}
		if got := strconv.Itoa(rec.Body.Len()); got != wantLen {
			t.Errorf("%s body len = %d, want %s", path, rec.Body.Len(), wantLen)
		}
	}

	// 预检：204 + 四个 CORS 头。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("OPTIONS", "/speedtest/bin", nil))
	if rec.Code != 204 {
		t.Fatalf("OPTIONS status = %d, want 204", rec.Code)
	}
	for k, want := range map[string]string{
		"Access-Control-Allow-Origin":  "*",
		"Access-Control-Allow-Methods": "GET, OPTIONS",
		"Access-Control-Allow-Headers": "*",
		"Access-Control-Max-Age":       "86400",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("OPTIONS %s = %q, want %q", k, got, want)
		}
	}
	if rec.Body.Len() != 0 {
		t.Errorf("OPTIONS body not empty: %d bytes", rec.Body.Len())
	}

	// POST 不许 → 405。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/speedtest/bin", nil))
	if rec.Code != 405 {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}

func healthBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("health body not JSON: %v (%q)", err, rec.Body.String())
	}
	return m
}

func TestHealthDetailedMinimalForPublic(t *testing.T) {
	s := &Server{log: slog.Default()}
	h := s.Handler()
	req := httptest.NewRequest("GET", "/api/health/detailed", nil)
	req.RemoteAddr = "8.8.8.8:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	m := healthBody(t, rec)
	if len(m) != 3 || m["service"] != "em" {
		t.Fatalf("minimal body = %v, want exactly {status, service:em, timestamp}", m)
	}
	if _, ok := m["status"].(string); !ok {
		t.Errorf("status missing/not string: %v", m)
	}
	if _, ok := m["timestamp"].(string); !ok {
		t.Errorf("timestamp missing/not string: %v", m)
	}

	// 坏令牌不许放行详情（staff 通道 fail-closed）。
	req = httptest.NewRequest("GET", "/api/health/detailed", nil)
	req.RemoteAddr = "8.8.8.8:1234"
	req.Header.Set("Authorization", "Bearer not-a-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	m = healthBody(t, rec)
	if len(m) != 3 {
		t.Fatalf("bad-token body = %v, want minimal", m)
	}

	// 直连对端是本机但 XFF 首项是公网：按 get_client_ip 口径取
	// XFF 首项 → 不算可信来源 → 最小体。
	req = httptest.NewRequest("GET", "/api/health/detailed", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "8.8.8.8, 127.0.0.1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	m = healthBody(t, rec)
	if len(m) != 3 {
		t.Fatalf("xff-public body = %v, want minimal", m)
	}
}

func TestHealthDetailedFullShapeForLocal(t *testing.T) {
	s := &Server{log: slog.Default()}
	h := s.Handler()
	req := httptest.NewRequest("GET", "/api/health/detailed", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200 (health 端点恒 200)", rec.Code)
	}
	m := healthBody(t, rec)
	for _, k := range []string{"status", "timestamp", "services", "level", "issues", "metrics"} {
		if _, ok := m[k]; !ok {
			t.Errorf("full body missing key %q: %v", k, m)
		}
	}
	svcs, _ := m["services"].(map[string]any)
	for _, k := range []string{"database", "redis", "websocket"} {
		if _, ok := svcs[k]; !ok {
			t.Errorf("services missing %q: %v", k, svcs)
		}
	}
	ws, _ := svcs["websocket"].(map[string]any)
	if ws["status"] != "healthy" {
		t.Errorf("websocket status = %v", ws["status"])
	}
	if ws["online_users"] == nil {
		t.Errorf("websocket online_users missing: %v", ws)
	}
	// 无 DB 的裸 Server：database 必 unhealthy，整体状态随之 unhealthy。
	db, _ := svcs["database"].(map[string]any)
	if db["status"] != "unhealthy" {
		t.Errorf("database status = %v, want unhealthy (no pool)", db["status"])
	}
	if m["status"] != "unhealthy" {
		t.Errorf("overall status = %v, want unhealthy", m["status"])
	}
	if _, ok := m["issues"].([]any); !ok {
		t.Errorf("issues not an array: %T", m["issues"])
	}
	if _, ok := m["metrics"].(map[string]any); !ok {
		t.Errorf("metrics not an object: %T", m["metrics"])
	}
}

func TestIsLocalHost(t *testing.T) {
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"10.0.0.5", true},
		{"172.16.0.9", true},
		{"172.31.255.255", true},
		{"192.168.1.1", true},
		{"169.254.1.1", true},
		{"localhost", true},
		{"testclient", true},
		{"::1", true},
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"172.32.0.1", false},
		{"", false},
		{"not-an-ip", false},
	} {
		if got := isLocalHost(tc.host); got != tc.want {
			t.Errorf("isLocalHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}
