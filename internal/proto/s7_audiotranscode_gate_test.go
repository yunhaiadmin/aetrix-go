package proto

// 音频转码并发闸回归（工程攻坚批 7）：同时运行的 ffmpeg 任务数
// 有界、超限排队、队列满拒绝、limit 热调大立即放行排队者。
// 不碰 DB、不启 ffmpeg，CI build-test 可直接跑。

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestAudioTranscodeGateBoundsConcurrency 同时起 6 个任务、limit=2：
// 峰值并发必须恰为 2（有界且真并行），且全部能跑完（排队不丢任务）。
func TestAudioTranscodeGateBoundsConcurrency(t *testing.T) {
	gate := newAudioTranscodeGate(2)
	var current, peak, finished atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !gate.acquire(64) {
				t.Error("acquire 在队列未满时被拒")
				return
			}
			defer gate.release()
			cur := current.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			current.Add(-1)
			finished.Add(1)
		}()
	}
	wg.Wait()
	if got := peak.Load(); got != 2 {
		t.Fatalf("峰值并发 = %d，期望恰为 limit 2", got)
	}
	if got := finished.Load(); got != 6 {
		t.Fatalf("完成任务数 = %d，期望 6（排队任务不许丢）", got)
	}
}

// TestAudioTranscodeGateQueueFull 队列满时 acquire 立即返回 false，
// 不无限堆积等待者。
func TestAudioTranscodeGateQueueFull(t *testing.T) {
	gate := newAudioTranscodeGate(1)
	if !gate.acquire(2) {
		t.Fatal("首个 acquire 应成功")
	}
	// 两个等待者把队列填满（maxWaiting=2）。
	releaseWaiters := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if gate.acquire(2) {
				<-releaseWaiters
				gate.release()
			}
		}()
	}
	// 等等待者都入队。
	deadline := time.Now().Add(2 * time.Second)
	for gate.waitingCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("等待者未入队：waiting=%d", gate.waitingCount())
		}
		time.Sleep(time.Millisecond)
	}
	if gate.acquire(2) {
		t.Fatal("队列满时 acquire 应返回 false")
	}
	close(releaseWaiters)
	gate.release()
	wg.Wait()
}

// TestAudioTranscodeGateSetLimitWakes limit 热调大后排队者立即被
// 放行，不必等在跑任务结束（配置现读、改完即生效）。
func TestAudioTranscodeGateSetLimitWakes(t *testing.T) {
	gate := newAudioTranscodeGate(1)
	if !gate.acquire(4) {
		t.Fatal("首个 acquire 应成功")
	}
	acquired := make(chan struct{})
	go func() {
		if gate.acquire(4) {
			close(acquired)
			gate.release()
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for gate.waitingCount() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("等待者未入队")
		}
		time.Sleep(time.Millisecond)
	}
	gate.setLimit(2)
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("setLimit 调大后排队者未被放行")
	}
	gate.release()
}

// TestParseAudioTranscodeMaxConcurrent 配置解析：缺失/非法/非正回
// 缺省，合法值原样，过大夹到上限。
func TestParseAudioTranscodeMaxConcurrent(t *testing.T) {
	def := audioTranscodeDefaultMaxConcurrent()
	if def < 2 || def > 4 {
		t.Fatalf("缺省并发 = %d，期望夹在 2–4", def)
	}
	cases := []struct {
		raw   string
		found bool
		want  int
	}{
		{"", false, def},
		{"", true, def},
		{"3", true, 3},
		{" 2 ", true, 2},
		{"1", true, 1},
		{"0", true, def},
		{"-1", true, def},
		{"abc", true, def},
		{"100", true, audioTranscodeMaxConcurrentCap},
	}
	for _, c := range cases {
		if got := parseAudioTranscodeMaxConcurrent(c.raw, c.found); got != c.want {
			t.Errorf("parse(%q, %v) = %d，期望 %d", c.raw, c.found, got, c.want)
		}
	}
}
