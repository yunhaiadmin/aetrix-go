package keylock

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 同 key 并发临界区必须互斥。
func TestStripesSameKeyMutualExclusion(t *testing.T) {
	var s Stripes
	var inFlight, maxInFlight atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := s.Lock("/img/thumb/a.webp")
			defer unlock()
			cur := inFlight.Add(1)
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inFlight.Add(-1)
		}()
	}
	wg.Wait()
	if maxInFlight.Load() != 1 {
		t.Fatalf("同 key 临界区最大并发 = %d, want 1", maxInFlight.Load())
	}
}

// 大量不同 key 不产生无界状态：分条数固定，且同 key 恒同条。
func TestStripesBoundedAndStable(t *testing.T) {
	seen := map[uint32]bool{}
	for i := 0; i < 100000; i++ {
		key := fmt.Sprintf("/img/thumb/%d.webp", i)
		idx := stripeIndex(key)
		if idx >= stripes {
			t.Fatalf("stripeIndex(%q) = %d 越界", key, idx)
		}
		if stripeIndex(key) != idx {
			t.Fatalf("stripeIndex(%q) 不稳定", key)
		}
		seen[idx] = true
	}
	if len(seen) > stripes {
		t.Fatalf("分条数 = %d > %d", len(seen), stripes)
	}
}
