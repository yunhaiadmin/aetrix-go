package workers

import (
	"math/rand/v2"
	"time"
)

// Backoff 是指数退避＋全抖动：第 n 次等待在
// [0, min(max, base*2^n)) 内均匀随机。全抖动避免多实例/多 runner
// 在同一节拍上同步重试（Python 侧固定间隔重试的教训，规格 §3.5）。
type Backoff struct {
	Base time.Duration
	Max  time.Duration

	attempt int
}

// NewBackoff 建一个退避器（base<=0 用 1s，max<base 时取 base）。
func NewBackoff(base, max time.Duration) *Backoff {
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}
	return &Backoff{Base: base, Max: max}
}

// Next 返回下一次等待时长并推进计数。
func (b *Backoff) Next() time.Duration {
	capDur := b.Base
	for i := 0; i < b.attempt && capDur < b.Max; i++ {
		capDur *= 2
		if capDur > b.Max {
			capDur = b.Max
		}
	}
	b.attempt++
	if capDur <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(capDur)))
}

// Reset 清零计数（一次成功后调用）。
func (b *Backoff) Reset() { b.attempt = 0 }
