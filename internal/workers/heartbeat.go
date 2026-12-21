package workers

// 工人进程心跳（2026-12-17 线上巡检修复）。
//
// 事故：管理端顶栏一直报「aetrix-worker 无心跳」「1 / 2 服务正常」，而系统健康页的
// 「后台线程」灯却恒绿写「0 个 worker 存活」。查证结论：
//   - 顶栏读 GET /services/status，其 worker 段读 Redis 键 aetrix:worker:heartbeat
//     （Python worker_registry 的旧契约）。Go 工人从来没有写过这个键
//     （2026-12-17 生产机实测 EXISTS=0，worker:* 一个键都没有），所以「无心跳」是真的：
//     不是前端取错字段，是心跳上报这一头没接上。
//   - 健康页的 workers 探针此前是硬编码 ok（admindash.obsProbes），与心跳无关，
//     所以它只能报「正常 · 0 个 worker 存活」。
//
// 修法：工人进程自己每 20 秒写一次心跳（TTL 60 秒，进程没了键自然过期），
// 值与 Python 契约同构（updated_at / pid / started_at），另带 runners 名单，
// 让管理端能说清「工人活着、几个任务在跑」。API 侧读同一个键（admindash.obsProbes），
// 顶栏与健康灯从此同一个真源。

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// HeartbeatKey 是管理端读的工人心跳键（沿用 Python worker_registry 契约）。
const HeartbeatKey = "aetrix:worker:heartbeat"

// HeartbeatTTLSeconds 比发布间隔长三倍：偶发一次写失败不会立刻变成「无心跳」，
// 进程真的没了则最多一分钟后过期（顶栏 60 秒判滞后）。
const HeartbeatTTLSeconds = 60

// HeartbeatInterval 是心跳发布间隔。
const HeartbeatInterval = 20 * time.Second

// StartHeartbeat 起一个后台 goroutine 周期发布心跳；先立刻发一次，部署完马上可见。
// redis 未配置（RedisFromURL("") 返回 nil）时不启动：API 侧会读到「Redis 未配置」，
// 与 /services/status 的 redis_unavailable 口径一致，不装作有心跳。
func StartHeartbeat(ctx context.Context, redis *RedisMini, runners []string, startedAt time.Time, log *slog.Logger) {
	if redis == nil {
		if log != nil {
			log.Warn("REDIS_URL 未配置，工人心跳不发布（管理端会报无心跳）")
		}
		return
	}
	names := append([]string{}, runners...)
	if names == nil {
		names = []string{}
	}
	publish := func() {
		payload, err := json.Marshal(map[string]any{
			"updated_at": time.Now().Unix(),
			"started_at": startedAt.Unix(),
			"pid":        os.Getpid(),
			"runners":    names,
		})
		if err != nil {
			if log != nil {
				log.Warn("工人心跳序列化失败", "error", err)
			}
			return
		}
		if err := redis.SetEX(ctx, HeartbeatKey, string(payload), HeartbeatTTLSeconds); err != nil && log != nil {
			log.Warn("工人心跳写入失败", "error", err)
		}
	}
	publish()
	safego.Go(log, "worker-heartbeat", func() {
		t := time.NewTicker(HeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				safego.Run(log, "worker-heartbeat-publish", publish)
			}
		}
	})
	if log != nil {
		log.Info("工人心跳已开始发布", "key", HeartbeatKey,
			"interval_sec", int(HeartbeatInterval.Seconds()), "runners", len(names))
	}
}
