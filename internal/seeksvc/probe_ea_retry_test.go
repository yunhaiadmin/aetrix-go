package seeksvc

// probe_ea_retry_test.go EA 节点体检的连续失败阈值（2026-12
// 单服收口连带）：改前单次探活失败即判不通——2026-12-05 12:17
// 一次体检正撞服务重启窗口，EA 节点被落红牌（last_check_ok=false）
// 而同期播放正常。改后一次体检内连续 3 次探活都失败才判不通，
// 任一次通过即通过。本文件两例在基线上都应红（基线只探 1 次）。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// 前两次回 502、第三次回健康应答：整体应判通过，且确实探满 3 次。
func TestProbeEARecoversWithinRetry(t *testing.T) {
	var hits atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"service":"ea","status":"healthy","paired_with_em":true,"emby_server_name":"EA"}`)
	}))
	defer ts.Close()
	s := &Service{}
	res := s.probeEA(context.Background(), ts.URL)
	okVal, _ := res.Get("ok")
	if !pyTruthy(okVal) {
		t.Fatalf("probeEA should recover within retries, got ok=%v", okVal)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

// 持续 502：仍判不通，但必须探满 3 次才许下结论。
func TestProbeEAStaysDownAfterRetries(t *testing.T) {
	var hits atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer ts.Close()
	s := &Service{}
	res := s.probeEA(context.Background(), ts.URL)
	okVal, _ := res.Get("ok")
	if pyTruthy(okVal) {
		t.Fatalf("probeEA should stay failed, got ok=%v", okVal)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}
