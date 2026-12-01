package relay

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// 起播序列对拍 harness（RELAY_STARTUP_HARNESS=1 才跑，默认 skip）。
//
// 假上游模拟生产口径（2026-12-01 实测的 1/10 缩放）：每次开流固定
// 延迟 170ms（生产约 1.7s）、传输约 64MB/s（生产约 6.5MB/s），
// 文件 48MB。播放器模型为顺序起播序列：1 字节探测 → seg0 → seg1
// → seg2-3 → seg4-7，每步等上一步完成（顺序加载型客户端）。
// 对比口径：上游开流次数、每步耗时、序列总时长（3 跑取中位）。
// 常规预读在两组都关（PrefetchBytes=0），只比起播大窗＋合并等待。

const harnessTotal = 48 << 20

type harnessStub struct {
	srv  *httptest.Server
	hits atomic.Int64
	data []byte
}

func newHarnessStub(t *testing.T) *harnessStub {
	t.Helper()
	hs := &harnessStub{data: stubBytes(harnessTotal)}
	hs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hs.hits.Add(1)
		time.Sleep(170 * time.Millisecond) // 开流延迟（冷开）
		rg := r.Header.Get("Range")
		start, end := int64(0), int64(len(hs.data))-1
		if rg != "" {
			s, e, ok := ParseRange(rg, int64(len(hs.data)))
			if !ok {
				w.WriteHeader(416)
				return
			}
			start, end = s, e
		}
		w.Header().Set("ETag", `"harness-v1"`)
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if rg != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(hs.data)))
			w.WriteHeader(206)
		} else {
			w.WriteHeader(200)
		}
		// 约 64MB/s：64KB 一块、每块停 1ms。
		body := hs.data[start : end+1]
		for len(body) > 0 {
			n := 65536
			if len(body) < n {
				n = len(body)
			}
			if _, err := w.Write(body[:n]); err != nil {
				return
			}
			body = body[n:]
			time.Sleep(time.Millisecond)
		}
	}))
	t.Cleanup(hs.srv.Close)
	return hs
}

func harnessRelay(t *testing.T, startup bool) (*Relay, *harnessStub) {
	t.Helper()
	stub := newHarnessStub(t)
	cfg := Config{
		HotCacheEnabled:        true,
		HotCacheDir:            t.TempDir(),
		HotCacheMinFreeBytes:   0,
		HotCachePartialEnabled: true,
		PrefetchBytes:          0,
		PrefetchFetchBytes:     SegmentSize,
		PrefetchConcurrency:    4,
		WarmupBytes:            0,
		MountMaxConns:          8,
		MountKeepalive:         4,
		DriveMaxConns:          8,
		DriveKeepalive:         4,
		KeepaliveExpiry:        30 * time.Second,
		ConnectTimeout:         5 * time.Second,
		ReadTimeout:            30 * time.Second,
		PoolTimeout:            10 * time.Second,
		StreamPrefetchChunks:   0,
		FinalURLCacheTTL:       120 * time.Second,
		BreakerThreshold:       3,
		BreakerCooldown:        15 * time.Second,
		SAFailoverMaxAttempts:  3,
		DefaultUA:              "harness-ua",
		DriveUsercontentBase:   "https://drive.usercontent.google.com",
		DriveAPIBase:           "https://www.googleapis.com",
	}
	if startup {
		cfg.StartupBytes = 16 << 20
		cfg.StartupWait = 5 * time.Second
	}
	hot := NewHotCache(cfg, MapStore{hotCacheMaxBytesConfigKey: "1073741824"})
	return NewRelay(cfg, hot, nil), stub
}

var harnessSeq = []string{
	"bytes=0-0",
	"bytes=0-1048575",
	"bytes=1048576-2097151",
	"bytes=2097152-4194303",
	"bytes=4194304-8388607",
}

func runHarnessSeq(t *testing.T, rl *Relay, stub *harnessStub, id string) (time.Duration, []time.Duration) {
	t.Helper()
	url := stub.srv.URL + "/file"
	t0 := time.Now()
	var steps []time.Duration
	for _, rg := range harnessSeq {
		s0 := time.Now()
		rec, err := doMount(t, rl, url, id, rg)
		if err != nil {
			t.Fatalf("seq %s: %v", rg, err)
		}
		if rec.Code != 206 && rec.Code != 200 {
			t.Fatalf("seq %s: code %d", rg, rec.Code)
		}
		steps = append(steps, time.Since(s0))
	}
	return time.Since(t0), steps
}

func TestStartupSequenceHarness(t *testing.T) {
	if os.Getenv("RELAY_STARTUP_HARNESS") != "1" {
		t.Skip("set RELAY_STARTUP_HARNESS=1")
	}
	median := func(ds []time.Duration) time.Duration {
		s := append([]time.Duration{}, ds...)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[len(s)/2]
	}
	for _, mode := range []struct {
		name    string
		startup bool
	}{
		{"features-off", false},
		{"startup-on", true},
	} {
		var totals []time.Duration
		var opens []int64
		var lastSteps []time.Duration
		for run := 0; run < 3; run++ {
			rl, stub := harnessRelay(t, mode.startup)
			tot, steps := runHarnessSeq(t, rl, stub, fmt.Sprintf("mount:harness-%s-%d", mode.name, run))
			totals = append(totals, tot)
			opens = append(opens, stub.hits.Load())
			lastSteps = steps
		}
		t.Logf("[harness] %-12s total(median)=%v opens(per-run)=%v steps(last)=%v",
			mode.name, median(totals), opens, lastSteps)
	}
}
