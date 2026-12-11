// Package tokenbucket 是标准库手写令牌桶（工程攻坚批 14 剥离
// golang.org/x/time/rate）。语义对齐原用法的子集：桶初始满、
// 持续速率 perSec 个/秒、容量 burst；Wait 阻塞取 1 个令牌
// （ctx 取消即返回错误且不消费令牌），Allow 非阻塞取 1 个。
package tokenbucket

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

// Limiter 是并发安全的令牌桶。tokens 可为负（已预订的债务），
// 后到者按债务深度排队等待，保证速率上限不被并发突破。
type Limiter struct {
	mu     sync.Mutex
	perSec float64
	burst  float64
	tokens float64
	last   time.Time
}

// New 建令牌桶：perSec 为持续速率（个/秒），burst 为桶容量。
// perSec<=0 时只有初始 burst 个令牌、之后不再补充；
// perSec=+Inf 时不限流。
func New(perSec float64, burst int) *Limiter {
	if burst < 0 {
		burst = 0
	}
	return &Limiter{
		perSec: perSec,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   time.Now(),
	}
}

func (l *Limiter) refillLocked(now time.Time) {
	if l.perSec > 0 && !math.IsInf(l.perSec, 1) {
		l.tokens += now.Sub(l.last).Seconds() * l.perSec
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
	}
	l.last = now
}

// Allow 非阻塞取 1 个令牌，取到返回 true。
func (l *Limiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if math.IsInf(l.perSec, 1) {
		return true
	}
	l.refillLocked(time.Now())
	if l.tokens >= 1 {
		l.tokens--
		return true
	}
	return false
}

// Wait 阻塞直到取到 1 个令牌或 ctx 取消。ctx 已取消时立即
// 返回 ctx.Err() 且不消费令牌（对齐 x/time/rate 的口径）。
func (l *Limiter) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if math.IsInf(l.perSec, 1) {
		return nil
	}
	l.mu.Lock()
	if l.burst < 1 {
		l.mu.Unlock()
		return errors.New("tokenbucket: burst < 1, Wait can never succeed")
	}
	l.refillLocked(time.Now())
	l.tokens--
	deficit := -l.tokens // >0 时需要等 deficit/perSec 秒
	l.mu.Unlock()
	if deficit <= 0 {
		return nil
	}
	if l.perSec <= 0 {
		// 无补充：等到 ctx 取消为止，取消时退回预订。
		<-ctx.Done()
		l.refund()
		return ctx.Err()
	}
	wait := time.Duration(deficit / l.perSec * float64(time.Second))
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		l.refund()
		return ctx.Err()
	}
}

// refund 退回一个已预订但未消费的令牌（Wait 被取消时）。
// 后到者的定时器不重算，只会保守地多等，不会突破速率。
func (l *Limiter) refund() {
	l.mu.Lock()
	l.refillLocked(time.Now())
	l.tokens++
	if l.tokens > l.burst {
		l.tokens = l.burst
	}
	l.mu.Unlock()
}
