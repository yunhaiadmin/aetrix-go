// ratelimit.go 对齐 backend/ratelimit.py 的 SlidingWindowLimiter
// 与模块级 check_rate_limit：进程内滑动窗口（单调时钟）。
package tgbot

import (
	"sync"
	"time"
)

// SlidingLimiter 对齐 ratelimit.SlidingWindowLimiter。
type SlidingLimiter struct {
	mu        sync.Mutex
	hits      map[string][]float64
	maxWindow float64
}

const purgeThreshold = 5000

// NewSlidingLimiter 构造限流器。
func NewSlidingLimiter() *SlidingLimiter {
	return &SlidingLimiter{hits: map[string][]float64{}}
}

// monoNow 是单调时钟读数（秒）；测试可替换。
var monoNow = func() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// Check 对齐 check：放行回 (true, 0)；拒绝回 (false, retryAfter)。
func (l *SlidingLimiter) Check(key string, maxEvents int, windowSeconds float64) (bool, int) {
	now := monoNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	if windowSeconds > l.maxWindow {
		l.maxWindow = windowSeconds
	}
	q := l.hits[key]
	cutoff := now - windowSeconds
	i := 0
	for i < len(q) && q[i] < cutoff {
		i++
	}
	q = q[i:]
	if len(q) >= maxEvents {
		retry := int(windowSeconds-(now-q[0])) + 1
		if retry < 1 {
			retry = 1
		}
		l.hits[key] = q
		return false, retry
	}
	q = append(q, now)
	l.hits[key] = q
	if len(l.hits) > purgeThreshold {
		l.purgeLocked(now)
	}
	return true, 0
}

// Peek 对齐 peek：只查不记。
func (l *SlidingLimiter) Peek(key string, maxEvents int, windowSeconds float64) (bool, int) {
	now := monoNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	if windowSeconds > l.maxWindow {
		l.maxWindow = windowSeconds
	}
	q, ok := l.hits[key]
	if !ok || len(q) == 0 {
		return true, 0
	}
	cutoff := now - windowSeconds
	i := 0
	for i < len(q) && q[i] < cutoff {
		i++
	}
	q = q[i:]
	l.hits[key] = q
	if len(q) >= maxEvents {
		retry := int(windowSeconds-(now-q[0])) + 1
		if retry < 1 {
			retry = 1
		}
		return false, retry
	}
	return true, 0
}

func (l *SlidingLimiter) purgeLocked(now float64) {
	span := l.maxWindow
	if span == 0 {
		span = 60.0
	}
	cutoff := now - span
	for k, q := range l.hits {
		i := 0
		for i < len(q) && q[i] < cutoff {
			i++
		}
		if i >= len(q) {
			delete(l.hits, k)
		} else if i > 0 {
			l.hits[k] = q[i:]
		}
	}
}

// defaultLimiter 对齐 ratelimit 模块级单例（_default_limiter）。
var defaultLimiter = NewSlidingLimiter()

// CheckRateLimit 对齐 ratelimit.check_rate_limit。
func CheckRateLimit(key string, maxEvents int, windowSeconds float64) (bool, int) {
	return defaultLimiter.Check(key, maxEvents, windowSeconds)
}
