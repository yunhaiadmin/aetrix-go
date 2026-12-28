package webauth

import (
	"testing"
	"time"
)

// 吊销同步失败必须退避，不能 200ms 定频刷 Warn/锤 DB。
func TestRevocationSyncDelayBackoff(t *testing.T) {
	cases := []struct {
		failures int
		want     time.Duration
	}{
		{0, 200 * time.Millisecond},
		{1, 400 * time.Millisecond},
		{2, 800 * time.Millisecond},
		{10, 5 * time.Second},
		{100, 5 * time.Second},
	}
	for _, c := range cases {
		if got := revocationSyncDelay(c.failures); got != c.want {
			t.Errorf("revocationSyncDelay(%d) = %v, want %v", c.failures, got, c.want)
		}
	}
}
