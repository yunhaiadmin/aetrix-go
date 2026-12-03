package biz

// GET /api/health 与 Python main.health_check 的对拍测试。
//
// Python 契约（cedar-stack backend/main.py）：
//   - 未授权（非本机/内网且无有效管理员凭证）只回最小体
//     {"status": <healthy|degraded|unhealthy 真实判定>, "service": "em",
//      "timestamp": <ISO>}；部署自检与漂移守卫按 "status":"healthy" 字面判读。
//   - 可信来源回全量体：status/health_level/health_issues/health_metrics/
//     observability/timestamp/database/online_users/emby_server/service/
//     version/emby_gateway/runtime/redis。
// 管理端 SystemHealth.vue:260 按 status === 'healthy' || 'degraded'
// 判定 EM 面板是否正常——Go 旧实现硬编码 {"status": "ok"} 会让面板
// 显示"无法确认状态"，是第 7 步第 3 批（cedar #622）的前置缺口。

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mustParseHealthBody(t *testing.T, b []byte) *PyObj {
	t.Helper()
	v, err := ParsePyJSON(b)
	if err != nil {
		t.Fatalf("ParsePyJSON: %v (body=%s)", err, b)
	}
	obj, ok := v.(*PyObj)
	if !ok {
		t.Fatalf("body is %T, want *PyObj", v)
	}
	return obj
}

func healthBodyKeys(t *testing.T, obj *PyObj) []string {
	t.Helper()
	return append([]string(nil), obj.Keys...)
}

func equalStrSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// 最小体：三种状态值 × service "em" × timestamp 为 ISO。
func TestHealthMinimalBodyShapes(t *testing.T) {
	for _, status := range []string{"healthy", "degraded", "unhealthy"} {
		agg := &healthAgg{Level: "ok", Status: status, Issues: []*PyObj{}, Metrics: newPyObj()}
		body := healthMinimalBody(agg)
		got := healthBodyKeys(t, body)
		want := []string{"status", "service", "timestamp"}
		if !equalStrSlice(got, want) {
			t.Fatalf("status=%s: keys=%v, want %v", status, got, want)
		}
		if body.Vals["status"] != status {
			t.Fatalf("status=%s: body status=%v", status, body.Vals["status"])
		}
		if body.Vals["service"] != "em" {
			t.Fatalf("status=%s: service=%v, want em", status, body.Vals["service"])
		}
		ts, _ := body.Vals["timestamp"].(string)
		if ts == "" {
			t.Fatalf("status=%s: timestamp missing", status)
		}
		if _, err := time.Parse("2006-01-02T15:04:05", ts[:19]); err != nil {
			t.Fatalf("status=%s: timestamp %q not ISO: %v", status, ts, err)
		}
	}
}

// 未授权 handler：公网来源只回最小体，状态取真实判定（nil 池 →
// 数据库不可用 → unhealthy），绝不回 "ok"。
func TestHandleHealthUntrustedMinimal(t *testing.T) {
	s := &Server{log: slog.Default()}
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "8.8.8.8:1234"
	rec := httptest.NewRecorder()
	s.handleHealth(rec, req, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200", rec.Code)
	}
	obj := mustParseHealthBody(t, rec.Body.Bytes())
	got := healthBodyKeys(t, obj)
	want := []string{"status", "service", "timestamp"}
	if !equalStrSlice(got, want) {
		t.Fatalf("keys=%v, want %v (body=%s)", got, want, rec.Body.String())
	}
	if obj.Vals["status"] != "unhealthy" {
		t.Fatalf("status=%v, want unhealthy (nil pool → database down)", obj.Vals["status"])
	}
	if obj.Vals["service"] != "em" {
		t.Fatalf("service=%v, want em", obj.Vals["service"])
	}
}

// 可信 handler：本机来源回全量体，键顺序与 Python health_check 一致。
func TestHandleHealthTrustedFull(t *testing.T) {
	t.Setenv("OBSERVABILITY_ENABLED", "0")
	// DATABASE_TYPE 缺省才回 postgresql：必须 unset 而不是置空
	// （置空时 Python 的 os.getenv 也回空串，Go 与之同口径）。
	if old, ok := os.LookupEnv("DATABASE_TYPE"); ok {
		t.Cleanup(func() { os.Setenv("DATABASE_TYPE", old) })
	}
	os.Unsetenv("DATABASE_TYPE")
	t.Setenv("EMBY_SERVER_NAME", "")
	t.Setenv("ENABLE_EMBY_GATEWAY", "")
	t.Setenv("AETRIX_APP_VERSION", "")
	s := &Server{log: slog.Default()}
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	s.handleHealth(rec, req, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200", rec.Code)
	}
	obj := mustParseHealthBody(t, rec.Body.Bytes())
	wantKeys := []string{"status", "health_level", "health_issues", "health_metrics",
		"observability", "timestamp", "database", "online_users", "emby_server",
		"service", "version", "emby_gateway", "runtime", "redis"}
	if got := healthBodyKeys(t, obj); !equalStrSlice(got, wantKeys) {
		t.Fatalf("keys=%v, want %v", got, wantKeys)
	}
	if obj.Vals["status"] != "unhealthy" {
		t.Fatalf("status=%v, want unhealthy (nil pool → database down)", obj.Vals["status"])
	}
	if obj.Vals["health_level"] != "down" {
		t.Fatalf("health_level=%v, want down", obj.Vals["health_level"])
	}
	if _, ok := obj.Vals["health_issues"].([]any); !ok {
		t.Fatalf("health_issues type=%T, want []any", obj.Vals["health_issues"])
	}
	if _, ok := obj.Vals["health_metrics"].(*PyObj); !ok {
		t.Fatalf("health_metrics type=%T, want *PyObj", obj.Vals["health_metrics"])
	}
	obs, ok := obj.Vals["observability"].(*PyObj)
	if !ok {
		t.Fatalf("observability type=%T, want *PyObj", obj.Vals["observability"])
	}
	if obs.Vals["enabled"] != false {
		t.Fatalf("observability.enabled=%v, want false (switch off)", obs.Vals["enabled"])
	}
	if obj.Vals["database"] != "postgresql" {
		t.Fatalf("database=%v, want postgresql", obj.Vals["database"])
	}
	if obj.Vals["online_users"] != (PyNum{Raw: "0"}) {
		t.Fatalf("online_users=%v, want 0", obj.Vals["online_users"])
	}
	if obj.Vals["emby_server"] != "Aetrix Media Server" {
		t.Fatalf("emby_server=%v, want Aetrix Media Server", obj.Vals["emby_server"])
	}
	if obj.Vals["service"] != "em" {
		t.Fatalf("service=%v, want em", obj.Vals["service"])
	}
	if v, _ := obj.Vals["version"].(string); v == "" {
		t.Fatalf("version empty")
	}
	if obj.Vals["emby_gateway"] != true {
		t.Fatalf("emby_gateway=%v, want true (default)", obj.Vals["emby_gateway"])
	}
	rt, ok := obj.Vals["runtime"].(*PyObj)
	if !ok {
		t.Fatalf("runtime type=%T, want *PyObj", obj.Vals["runtime"])
	}
	for _, k := range []string{"subtitle_cache_files", "disk_free_bytes", "disk_free_percent", "active_scans"} {
		if _, ok := rt.Vals[k]; !ok {
			t.Fatalf("runtime missing key %s (keys=%v)", k, rt.Keys)
		}
	}
	if rt.Vals["active_scans"] != (PyNum{Raw: "0"}) {
		t.Fatalf("runtime.active_scans=%v, want 0", rt.Vals["active_scans"])
	}
	rd, ok := obj.Vals["redis"].(*PyObj)
	if !ok {
		t.Fatalf("redis type=%T, want *PyObj", obj.Vals["redis"])
	}
	if _, ok := rd.Vals["ok"].(bool); !ok {
		t.Fatalf("redis.ok type=%T, want bool", rd.Vals["ok"])
	}
}

// 可观测快照：开关关 → {"enabled": false}。
func TestObsSnapshotDisabled(t *testing.T) {
	t.Setenv("OBSERVABILITY_ENABLED", "0")
	s := &Server{log: slog.Default()}
	snap := s.healthObservability(t.Context())
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"enabled":false}` {
		t.Fatalf("disabled snapshot=%s, want {\"enabled\":false}", b)
	}
}

// 可观测快照：开关开 → 10 个子系统 + level + thresholds。
func TestObsSnapshotEnabledStructure(t *testing.T) {
	t.Setenv("OBSERVABILITY_ENABLED", "1")
	s := &Server{log: slog.Default()}
	snap := s.healthObservability(t.Context())
	if snap.Vals["enabled"] != true {
		t.Fatalf("enabled=%v, want true", snap.Vals["enabled"])
	}
	lvl, _ := snap.Vals["level"].(string)
	if lvl != "ok" && lvl != "warn" && lvl != "down" {
		t.Fatalf("level=%q, want ok/warn/down", lvl)
	}
	subs, ok := snap.Vals["subsystems"].(*PyObj)
	if !ok {
		t.Fatalf("subsystems type=%T, want *PyObj", snap.Vals["subsystems"])
	}
	wantSubs := []string{"database", "redis", "disk", "workers", "probe",
		"enrich", "scan", "sa_quota", "api", "items_cache"}
	if got := healthBodyKeys(t, subs); !equalStrSlice(got, wantSubs) {
		t.Fatalf("subsystems keys=%v, want %v", got, wantSubs)
	}
	for _, k := range wantSubs {
		sub, ok := subs.Vals[k].(*PyObj)
		if !ok {
			t.Fatalf("subsystem %s type=%T, want *PyObj", k, subs.Vals[k])
		}
		for _, fk := range []string{"key", "status", "message", "metrics"} {
			if _, ok := sub.Vals[fk]; !ok {
				t.Fatalf("subsystem %s missing field %s", k, fk)
			}
		}
		if sub.Vals["key"] != k {
			t.Fatalf("subsystem %s key=%v", k, sub.Vals["key"])
		}
		if st, _ := sub.Vals["status"].(string); st != "ok" && st != "warn" && st != "down" {
			t.Fatalf("subsystem %s status=%q", k, st)
		}
	}
	th, ok := snap.Vals["thresholds"].(*PyObj)
	if !ok {
		t.Fatalf("thresholds type=%T, want *PyObj", snap.Vals["thresholds"])
	}
	for _, k := range []string{"probe_queue_warn", "enrich_backlog_warn",
		"api_p99_ms_warn", "api_error_ratio_warn", "disk_free_warn"} {
		if _, ok := th.Vals[k]; !ok {
			t.Fatalf("thresholds missing key %s", k)
		}
	}
	// nil 池：数据库探针必须报 down（与 Python _probe_database 同口径）。
	if db, _ := subs.Vals["database"].(*PyObj); db.Vals["status"] != "down" {
		t.Fatalf("database probe status=%v, want down (nil pool)", db.Vals["status"])
	}
}

// 运行期快照：字幕缓存计数按目录实数（上限 5000），active_scans 恒 0。
func TestHealthRuntimeReport(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(dir, "sub"+string(rune('a'+i))+".srt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("EMBY_SUBTITLE_DIR", dir)
	s := &Server{log: slog.Default()}
	rt := s.healthRuntimeReport(t.Context())
	if rt.Vals["subtitle_cache_files"] != (PyNum{Raw: "3"}) {
		t.Fatalf("subtitle_cache_files=%v, want 3", rt.Vals["subtitle_cache_files"])
	}
	if rt.Vals["active_scans"] != (PyNum{Raw: "0"}) {
		t.Fatalf("active_scans=%v, want 0", rt.Vals["active_scans"])
	}
	if _, ok := rt.Vals["disk_free_bytes"]; !ok {
		t.Fatalf("disk_free_bytes missing")
	}
	if _, ok := rt.Vals["disk_free_percent"]; !ok {
		t.Fatalf("disk_free_percent missing")
	}
}

// Redis 状态：未配/连不上 → {"ok": false, "reason": ...}，绝不抛错。
func TestHealthRedisStatus(t *testing.T) {
	t.Setenv("REDIS_URL", "redis://127.0.0.1:6399/0")
	s := &Server{log: slog.Default()}
	rd := s.healthRedisStatus(t.Context())
	if rd.Vals["ok"] != false {
		t.Fatalf("redis ok=%v, want false (port 6399 closed)", rd.Vals["ok"])
	}
	if r, _ := rd.Vals["reason"].(string); r == "" {
		t.Fatalf("redis reason empty, want error text")
	}
}
