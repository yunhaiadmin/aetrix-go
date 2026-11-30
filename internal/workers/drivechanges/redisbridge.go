package drivechanges

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// Redis 扫描桥的键名与 scan_queue_redis 逐字一致（跨进程契约）：
// queue 是 list（RPUSH 入队 / 消费者 BLMOVE 到 processing），dedup
// 是 set（成员为 library_id，防止重复入队），processing 由消费者
// 管理，生产方不碰。
const (
	ScanQueueKey      = "aetrix:scan:queue"
	ScanDedupKey      = "aetrix:scan:dedup"
	ScanProcessingKey = "aetrix:scan:processing"
	DedupTTLSeconds   = 3600 // DEDUP_TTL_SECONDS
)

// Enqueuer 是入队桥的最小接口（Runner 只依赖它，便于单测打桩）。
// PushScanRequest 返回 created：true = 新推入队列；false = dedup
// 命中（该库已有待扫请求）。error 表示桥本身失败（Redis 不可达等）。
type Enqueuer interface {
	PushScanRequest(ctx context.Context, libraryID int64, trigger string, limitPrefixes []string) (bool, error)
}

// scanPayload 是桥载荷。四个标准键与 push_scan_request 的 json.dumps
// 逐字同名同型；limit_prefixes / targeted 是 S1 的扩展键（D-S1-1）：
// 现行消费者 pop_scan_request 只读 library_id/trigger/force_full，
// 未知键忽略 → 执行整库增量扫；S4 消费者接线后按这两键恢复定向
// 扫描（limit_prefixes 只扫这些前缀、targeted 跳过删除清理）。
type scanPayload struct {
	LibraryID     int64    `json:"library_id"`
	Trigger       string   `json:"trigger"`
	ForceFull     bool     `json:"force_full"`
	EnqueuedAt    float64  `json:"enqueued_at"`
	LimitPrefixes []string `json:"limit_prefixes"`
	Targeted      bool     `json:"targeted"`
}

// RedisBridge 用框架 RedisMini 复刻 push_scan_request 的三步：
// SADD dedup（已在集内 → created=false 不再推）→ RPUSH queue →
// EXPIRE dedup 3600。Python 是三个独立命令（非事务），这里同形态。
type RedisBridge struct {
	redis *workers.RedisMini
	now   func() time.Time
}

// NewRedisBridge 建桥。redis 为 nil 时 PushScanRequest 恒回 error。
func NewRedisBridge(redis *workers.RedisMini) *RedisBridge {
	return &RedisBridge{redis: redis, now: time.Now}
}

// PushScanRequest 把一个库的定向扫描请求推入桥。
func (b *RedisBridge) PushScanRequest(ctx context.Context, libraryID int64, trigger string, limitPrefixes []string) (bool, error) {
	if b == nil || b.redis == nil {
		return false, errRedisUnavailable
	}
	added, err := b.redis.SAdd(ctx, ScanDedupKey, strconv.FormatInt(libraryID, 10))
	if err != nil {
		return false, err
	}
	if added == 0 {
		return false, nil
	}
	if limitPrefixes == nil {
		limitPrefixes = []string{}
	}
	payload := scanPayload{
		LibraryID:     libraryID,
		Trigger:       trigger,
		ForceFull:     false,
		EnqueuedAt:    float64(b.now().UnixNano()) / 1e9,
		LimitPrefixes: limitPrefixes,
		Targeted:      true,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	if _, err := b.redis.RPush(ctx, ScanQueueKey, string(raw)); err != nil {
		return false, err
	}
	if _, err := b.redis.Expire(ctx, ScanDedupKey, DedupTTLSeconds); err != nil {
		return false, err
	}
	return true, nil
}

type bridgeError string

func (e bridgeError) Error() string { return string(e) }

const errRedisUnavailable = bridgeError("redis not configured")
