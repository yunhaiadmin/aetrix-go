package biz

import (
	"fmt"
	"testing"
	"time"
)

// TestPruneMemCachesBounded 钉住 M-2：过期 token 与陈旧限流键被清理，
// memTokens / memRate 均有条目上限。
func TestPruneMemCachesBounded(t *testing.T) {
	memTokensMu.Lock()
	oldTokens, oldRate := memTokens, memRate
	memTokens = map[string]memTokenEntry{}
	memRate = map[int64][]time.Time{}
	memTokensMu.Unlock()
	defer func() {
		memTokensMu.Lock()
		memTokens, memRate = oldTokens, oldRate
		memTokensMu.Unlock()
	}()

	now := time.Now()
	memTokensMu.Lock()
	memTokens["expired"] = memTokenEntry{expires: now.Add(-time.Minute)}
	for i := 0; i < memTokensMaxEntries+5; i++ {
		memTokens[fmt.Sprintf("t-%d", i)] = memTokenEntry{expires: now.Add(time.Duration(i+1) * time.Second)}
	}
	pruneMemTokensLocked(now)
	tokLen := len(memTokens)
	_, expiredStill := memTokens["expired"]
	_, oldestStill := memTokens["t-0"]
	memTokensMu.Unlock()
	if expiredStill {
		t.Error("expired token should be pruned")
	}
	if tokLen >= memTokensMaxEntries {
		t.Errorf("memTokens len = %d, want < %d", tokLen, memTokensMaxEntries)
	}
	if oldestStill {
		t.Error("earliest-expiring token should be evicted")
	}

	memTokensMu.Lock()
	memRate[999999] = []time.Time{now.Add(-2 * time.Hour)}
	for i := 0; i < memRateMaxKeys+5; i++ {
		uid := int64(i + 1)
		memRate[uid] = []time.Time{now.Add(time.Duration(i) * time.Millisecond)}
	}
	pruneMemRateLocked(now)
	rateLen := len(memRate)
	_, staleUID := memRate[999999]
	_, oldestUID := memRate[1]
	memTokensMu.Unlock()
	if staleUID {
		t.Error("stale rate key (>1h) should be pruned")
	}
	if rateLen >= memRateMaxKeys {
		t.Errorf("memRate len = %d, want < %d", rateLen, memRateMaxKeys)
	}
	if oldestUID {
		t.Error("least-recently-used rate key should be evicted")
	}
}
