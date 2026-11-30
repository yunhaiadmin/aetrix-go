package tmdb

import (
	"context"
	"sync"
	"time"
)

// limiter 是请求级令牌桶 + 429 自适应（复刻 Python _RequestLimiter）：
//   - acquire：拿一个 token，不够就等到够（等待加 0~20% 随机抖动）；
//   - noteThrottled：429 时速率乘性下调（×0.5，下限 minRate），
//     返回建议等待秒数；
//   - noteSuccess：连续成功到 recoverAfter 次后速率 +25%，上限是配置值。
type limiter struct {
	mu           sync.Mutex
	ceiling      float64
	minRate      float64
	rate         float64
	tokens       float64
	updated      time.Time
	okStreak     int
	throttled    int
	recoverAfter int
}

func newLimiter(rate, minRate float64, recoverAfter int) *limiter {
	if rate < 1.0 {
		rate = 1.0
	}
	if minRate < 1.0 {
		minRate = 1.0
	}
	if minRate > rate {
		minRate = rate
	}
	if recoverAfter < 5 {
		recoverAfter = 5
	}
	return &limiter{
		ceiling:      rate,
		minRate:      minRate,
		rate:         rate,
		tokens:       rate,
		updated:      time.Now(),
		recoverAfter: recoverAfter,
	}
}

func (l *limiter) acquire(ctx context.Context) {
	for {
		l.mu.Lock()
		now := time.Now()
		l.tokens = min(l.rate, l.tokens+now.Sub(l.updated).Seconds()*l.rate)
		l.updated = now
		if l.tokens >= 1.0 {
			l.tokens -= 1.0
			l.mu.Unlock()
			return
		}
		wait := (1.0 - l.tokens) / l.rate
		l.mu.Unlock()
		// 等待加 0~20% 随机抖动，打破多 worker 齐步的固定节拍。
		jittered := wait * (1.0 + float64(randInt63n(1000))/1000.0*0.2)
		if jittered > 0.6 {
			jittered = 0.6
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(jittered * float64(time.Second))):
		}
	}
}

// noteThrottled 复刻 Python note_throttled：返回建议等待秒数。
func (l *limiter) noteThrottled(retryAfter *float64) float64 {
	l.mu.Lock()
	l.rate = max(l.minRate, l.rate*0.5)
	l.tokens = 0.0
	l.updated = time.Now()
	l.okStreak = 0
	l.throttled++
	rate := l.rate
	l.mu.Unlock()
	wait := retryAfterCap.Seconds()
	if retryAfter != nil {
		wait = *retryAfter
		if wait < 0 {
			wait = 0
		}
	}
	if wait > retryAfterCap.Seconds() {
		wait = retryAfterCap.Seconds()
	}
	if wait <= 0 {
		wait = min(1.0/rate, retryAfterCap.Seconds())
	}
	return wait
}

func (l *limiter) noteSuccess() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rate >= l.ceiling {
		l.okStreak = 0
		return
	}
	l.okStreak++
	if l.okStreak >= l.recoverAfter {
		l.rate = min(l.ceiling, l.rate*1.25)
		l.okStreak = 0
	}
}

func (l *limiter) currentRate() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

func (l *limiter) throttledCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.throttled
}
