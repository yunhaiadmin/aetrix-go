package proto

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

// TestRelayStatsHandler 覆盖 GET /__stats：读的是 proto 进程内嵌
// relay HotCache 的实时统计（不是独立 relay 进程），JSON 形状与
// cmd/relay 的 /__stats（relay.Stats）逐键一致，含 Phase 0 两桶
// 预读统计键；不依赖数据库。
func TestRelayStatsHandler(t *testing.T) {
	s := newTestServer(t)
	if s.s7 == nil || s.s7.relayInst == nil || s.s7.relayInst.HotCache() == nil {
		t.Fatal("precondition: embedded relay HotCache not initialized")
	}
	hot := s.s7.relayInst.HotCache()
	hot.NoteHit(12345)
	hot.NoteMiss()

	req := httptest.NewRequest(http.MethodGet, "/__stats", nil)
	rec := httptest.NewRecorder()
	s.RelayStatsHandler()(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var got relay.Stats
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode stats: %v (body=%s)", err, rec.Body.String())
	}
	if got.HitRequests != 1 || got.HitBytes != 12345 || got.MissRequests != 1 {
		t.Fatalf("stats = hit %d/%d miss %d, want 1/12345/1 (must read embedded HotCache)",
			got.HitRequests, got.HitBytes, got.MissRequests)
	}
	// 口径一致：JSON 键集与 relay.Stats 的序列化逐键相同（含
	// prefetch_regular_* 与 prefetch_small_range_* 两桶）。
	wantRaw, err := json.Marshal(hot.Stats())
	if err != nil {
		t.Fatal(err)
	}
	var wantMap, gotMap map[string]any
	if err := json.Unmarshal(wantRaw, &wantMap); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gotMap); err != nil {
		t.Fatal(err)
	}
	if len(gotMap) != len(wantMap) {
		t.Fatalf("stats keys = %d, want %d", len(gotMap), len(wantMap))
	}
	for k := range wantMap {
		if _, ok := gotMap[k]; !ok {
			t.Fatalf("stats missing key %q (same shape as cmd/relay /__stats)", k)
		}
	}
	for _, k := range []string{
		"prefetch_regular_fetched", "prefetch_regular_bytes",
		"prefetch_small_range_fetched", "prefetch_small_range_bytes",
		"prefetch_small_range_hit_segments", "prefetch_regular_hit_requests",
	} {
		if _, ok := gotMap[k]; !ok {
			t.Fatalf("stats missing Phase 0 key %q", k)
		}
	}
}

// TestRelayStatsHandlerZeroServer：未初始化 s7 时回零值快照（不 panic）。
func TestRelayStatsHandlerZeroServer(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.RelayStatsHandler()(rec, httptest.NewRequest(http.MethodGet, "/__stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got relay.Stats
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got != (relay.Stats{}) {
		t.Fatalf("stats = %+v, want zero", got)
	}
}
