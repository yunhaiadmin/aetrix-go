package proto

import (
	"fmt"
	"testing"
	"time"
)

// TestAudioTranscodeNotedPrunesAndBounds 钉住 M-2：60 秒打点窗口内
// 去重，过期键被清理，条目数封顶并淘汰最旧键。
func TestAudioTranscodeNotedPrunesAndBounds(t *testing.T) {
	audioTranscodeNotedMu.Lock()
	old := audioTranscodeNoted
	audioTranscodeNoted = map[string]time.Time{}
	audioTranscodeNotedMu.Unlock()
	defer func() {
		audioTranscodeNotedMu.Lock()
		audioTranscodeNoted = old
		audioTranscodeNotedMu.Unlock()
	}()

	now := time.Now()
	if !audioTranscodeNotedShouldRecord("k1", now) {
		t.Fatal("first record should pass")
	}
	if audioTranscodeNotedShouldRecord("k1", now.Add(30*time.Second)) {
		t.Fatal("duplicate within 60s window must be suppressed")
	}
	if !audioTranscodeNotedShouldRecord("k1", now.Add(61*time.Second)) {
		t.Fatal("record after window must pass")
	}

	// 过期键清理。
	audioTranscodeNotedMu.Lock()
	for i := 0; i < 5; i++ {
		audioTranscodeNoted[fmt.Sprintf("stale-%d", i)] = now.Add(-2 * time.Minute)
	}
	audioTranscodeNotedMu.Unlock()
	if !audioTranscodeNotedShouldRecord("fresh", now) {
		t.Fatal("fresh key should record")
	}
	audioTranscodeNotedMu.Lock()
	_, staleStill := audioTranscodeNoted["stale-0"]
	n := len(audioTranscodeNoted)
	audioTranscodeNotedMu.Unlock()
	if staleStill {
		t.Error("stale entry should be pruned")
	}
	if n != 2 {
		t.Errorf("entries after prune = %d, want 2", n)
	}

	// 容量上限：塞满后写新键，总条目不越界且最旧键被淘汰。
	audioTranscodeNotedMu.Lock()
	audioTranscodeNoted = map[string]time.Time{}
	for i := 0; i < audioTranscodeNotedMaxEntries; i++ {
		audioTranscodeNoted[fmt.Sprintf("old-%d", i)] = now.Add(time.Duration(i) * time.Millisecond)
	}
	audioTranscodeNotedMu.Unlock()
	if !audioTranscodeNotedShouldRecord("newest", now.Add(time.Second)) {
		t.Fatal("new key should record")
	}
	audioTranscodeNotedMu.Lock()
	sz := len(audioTranscodeNoted)
	_, oldestStill := audioTranscodeNoted["old-0"]
	_, newest := audioTranscodeNoted["newest"]
	audioTranscodeNotedMu.Unlock()
	if sz > audioTranscodeNotedMaxEntries {
		t.Errorf("entries = %d, want <= %d", sz, audioTranscodeNotedMaxEntries)
	}
	if oldestStill {
		t.Error("oldest entry should be evicted")
	}
	if !newest {
		t.Error("newest entry should be present")
	}
}
