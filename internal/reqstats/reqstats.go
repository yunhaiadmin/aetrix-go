// Package reqstats 是请求级往返计数（FYMS 借鉴②）：每请求一个
// 计数器挂在 context 上，DB tracer 与 Redis 客户端在各自出口
// 累加，AccessLog 在请求完成行带出 db_round_trips/db_total_ms/
// redis_ops。独立叶子包：httpx（注入/读出）、dbtrace（DB 累加）、
// workers.RedisMini（Redis 累加）三方共用且互不循环依赖
// （httpx 已依赖 workers，计数器不能放 httpx）。
//
// 口径：
//   - 计数器由 AccessLog 中间件注入；没有注入的请求（biz/readapi
//     无 access 行、后台任务）累加一律空转，零开销除一次 ctx 查；
//   - 全部原子量，长流请求并发累加不溢出（int64）、不加锁、
//     不分配；
//   - db_total_ms 是各查询耗时之和（并发查询会重叠相加，可大于
//     请求总耗时——它量的是 DB 往返总成本，不是墙钟占比）；
//   - redis_ops 只覆盖 workers.RedisMini 面（proto/readapi/biz
//     前台写等走 RedisMini 的调用），biz svcRedis（无 ctx 的
//     do()）与 httpx 限流存储不在覆盖内。
package reqstats

import (
	"context"
	"sync/atomic"
	"time"
)

// Counter 是单请求的往返计数器。零值可用。
type Counter struct {
	dbRoundTrips atomic.Int64
	dbTotalNanos atomic.Int64
	redisOps     atomic.Int64
}

type ctxKey struct{}

// WithCounter 把新计数器挂到 ctx 上并返回两者；ctx 已有计数器
// 时复用既有（嵌套中间件不重置已累加的数）。
func WithCounter(ctx context.Context) (context.Context, *Counter) {
	if c := FromContext(ctx); c != nil {
		return ctx, c
	}
	c := &Counter{}
	return context.WithValue(ctx, ctxKey{}, c), c
}

// FromContext 取 ctx 上的计数器；没有返回 nil。
func FromContext(ctx context.Context) *Counter {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(ctxKey{}).(*Counter)
	return c
}

// AddDB 记一次 DB 查询往返及其耗时。ctx 无计数器时空转。
func AddDB(ctx context.Context, dur time.Duration) {
	if c := FromContext(ctx); c != nil {
		c.dbRoundTrips.Add(1)
		if dur > 0 {
			c.dbTotalNanos.Add(int64(dur))
		}
	}
}

// AddRedisOp 记一次 Redis 命令往返。ctx 无计数器时空转。
func AddRedisOp(ctx context.Context) {
	if c := FromContext(ctx); c != nil {
		c.redisOps.Add(1)
	}
}

// Snapshot 是计数器读出值。
type Snapshot struct {
	DBRoundTrips int64
	DBTotalMs    float64
	RedisOps     int64
}

// Snapshot 读出当前计数；nil 接收者回全零（无计数器请求同口径）。
func (c *Counter) Snapshot() Snapshot {
	if c == nil {
		return Snapshot{}
	}
	return Snapshot{
		DBRoundTrips: c.dbRoundTrips.Load(),
		DBTotalMs:    float64(c.dbTotalNanos.Load()) / float64(time.Millisecond),
		RedisOps:     c.redisOps.Load(),
	}
}
