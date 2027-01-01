package probe

// bounded_probe_test.go —— 探测有界回归（施工单 A）：
//
//   - httpFetchRange 读取有界：206 截到 want；200 丢弃偏移再限量
//     读，长度不够回 nil（旧语义）。用「写够 want 后挂住」的服务
//     端证明客户端不读 want 之外——无界 ReadAll 会等到超时报错。
//   - breaker.RecordRateLimit：429 立即冷却该挂载，复用熔断冷却
//     参数（翻倍封顶），不累加/清零超时失败计数，冷却中不延长。

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// rangeServer 回指定状态码与 body；block=true 时写完 body 后挂住
// 直到客户端断开（证明客户端读够即走、不等整包）。
func rangeServer(t *testing.T, status int, body []byte, block bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		if block {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func TestHTTPFetchRange206Bounded(t *testing.T) {
	cfg := Config{HTTPTimeoutSec: 3}
	full := pattern(1 << 20)

	// 206 回超量 body：只取 want 字节，且不等服务端写完（挂住）。
	srv := rangeServer(t, http.StatusPartialContent, full[:100], true)
	start := time.Now()
	got, err := cfg.httpFetchRange(context.Background(), srv.URL, nil, 1000, 1099)
	if err != nil {
		t.Fatalf("206 bounded: err = %v", err)
	}
	if !bytes.Equal(got, full[:100]) {
		t.Fatalf("206 bounded: got %d bytes, want first 100", len(got))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("206 bounded: took %v, client read past want", elapsed)
	}

	// 206 回短 body：原样返回（旧语义）。
	srv2 := rangeServer(t, http.StatusPartialContent, []byte("abc"), false)
	got, err = cfg.httpFetchRange(context.Background(), srv2.URL, nil, 0, 9)
	if err != nil || string(got) != "abc" {
		t.Fatalf("206 short: got %q err %v, want abc", got, err)
	}
}

func TestHTTPFetchRange200DiscardAndBounded(t *testing.T) {
	cfg := Config{HTTPTimeoutSec: 3}
	full := pattern(1 << 20)

	// 200 无视 Range：丢弃 start 偏移、限量读 want，写够即走。
	srv := rangeServer(t, http.StatusOK, full[:1100], true)
	start := time.Now()
	got, err := cfg.httpFetchRange(context.Background(), srv.URL, nil, 1000, 1099)
	if err != nil {
		t.Fatalf("200 discard: err = %v", err)
	}
	if !bytes.Equal(got, full[1000:1100]) {
		t.Fatalf("200 discard: got %d bytes, want full[1000:1100]", len(got))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("200 discard: took %v, client read past want", elapsed)
	}

	// 200 长度不够 end+1（偏移够、want 不够）：回 nil（旧语义）。
	srv2 := rangeServer(t, http.StatusOK, full[:1050], false)
	got, err = cfg.httpFetchRange(context.Background(), srv2.URL, nil, 1000, 1099)
	if err != nil || got != nil {
		t.Fatalf("200 short want: got %v err %v, want nil", got, err)
	}

	// 200 连偏移都不够：回 nil。
	srv3 := rangeServer(t, http.StatusOK, full[:500], false)
	got, err = cfg.httpFetchRange(context.Background(), srv3.URL, nil, 1000, 1099)
	if err != nil || got != nil {
		t.Fatalf("200 short offset: got %v err %v, want nil", got, err)
	}

	// 200 从 0 起恰好够：原样切。
	srv4 := rangeServer(t, http.StatusOK, full[:100], false)
	got, err = cfg.httpFetchRange(context.Background(), srv4.URL, nil, 0, 99)
	if err != nil || !bytes.Equal(got, full[:100]) {
		t.Fatalf("200 exact: got %d bytes err %v", len(got), err)
	}
}

func TestBreakerRecordRateLimit(t *testing.T) {
	b := NewMountBreaker(3, 100, 250)
	// 先攒 2 次超时失败（未达阈值、不打开）。
	b.RecordTimeout("k")
	b.RecordTimeout("k")
	if !b.Allow("k") {
		t.Fatal("breaker must allow before threshold")
	}
	// 429 立即冷却，不等阈值；不累加也不清零超时失败计数。
	if !b.RecordRateLimit("k") {
		t.Fatal("RecordRateLimit should open cooldown immediately")
	}
	if b.Allow("k") {
		t.Fatal("rate-limited mount must be in cooldown")
	}
	if keys := b.OpenKeys(); len(keys) != 1 || keys[0] != "k" {
		t.Fatalf("OpenKeys = %v, want [k]", keys)
	}
	snap := b.Snapshot()
	if snap["k"].Trips != 1 || snap["k"].ConsecutiveTimeouts != 2 {
		t.Fatalf("snapshot = %+v, want trips=1 timeouts=2", snap["k"])
	}
	st := b.state["k"]
	if st.cooldown != 200 {
		t.Fatalf("cooldown after first rate limit = %v, want 200 (doubled)", st.cooldown)
	}
	// 冷却中再记 429：不延长、不重复计 trips。
	openUntil := st.openUntil
	if b.RecordRateLimit("k") {
		t.Fatal("RecordRateLimit while open must not re-trip")
	}
	if st.openUntil != openUntil || st.trips != 1 {
		t.Fatalf("openUntil/trips changed while open: %v/%d", st.openUntil, st.trips)
	}
	// 冷却过后再 429：以翻倍后的时长再开、封顶 maxCool。
	st.openUntil = 0
	if !b.RecordRateLimit("k") {
		t.Fatal("RecordRateLimit after cooldown should re-open")
	}
	if st.cooldown != 250 {
		t.Fatalf("cooldown must cap at max 250, got %v", st.cooldown)
	}
	// RecordOK 清零失败并复位冷却时长，但不提前关闭已打开的冷却。
	b.RecordOK("k")
	if b.Allow("k") {
		t.Fatal("RecordOK must not close an open cooldown early")
	}
	if st.fails != 0 || st.cooldown != 100 {
		t.Fatalf("after RecordOK fails/cooldown = %d/%v, want 0/100", st.fails, st.cooldown)
	}
}
