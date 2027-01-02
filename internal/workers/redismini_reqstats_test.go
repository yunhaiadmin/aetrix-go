package workers

import (
	"context"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/reqstats"
)

// redis_ops 计数：每次命令（一次 dial）记 1，连接失败也算尝试；
// nil 客户端（未配置）不记；无计数器 ctx 空转不 panic。
func TestRedisMiniCountsReqStats(t *testing.T) {
	// 127.0.0.1:1 无监听，dial 立即失败——计数口径与成功一致。
	r := &RedisMini{addr: "127.0.0.1:1"}
	ctx, counter := reqstats.WithCounter(context.Background())
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _, _ = r.Get(ctx, "k")
	_ = r.SetEX(ctx, "k", "v", 60)
	if got := counter.Snapshot().RedisOps; got != 2 {
		t.Fatalf("redis_ops = %d, want 2", got)
	}

	var nilR *RedisMini
	_, _, _ = nilR.Get(ctx, "k")
	if got := counter.Snapshot().RedisOps; got != 2 {
		t.Fatalf("nil 客户端不应计数：%d", got)
	}

	_, _, _ = r.Get(context.Background(), "k") // 无计数器，不 panic
}
