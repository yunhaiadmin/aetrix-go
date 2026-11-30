package drivechanges

import (
	"context"
	"encoding/json"
	"strconv"
)

// wholePayload 是整库入队的桥载荷：与 scan_queue_redis
// .push_scan_request 的 json.dumps 逐字同名同型（只有四个标准键，
// 无定向扩展键）。auto_scan / fs_watcher 的整库增量入队走这个
// 形态；定向入队走 PushScanRequest（带 limit_prefixes/targeted）。
type wholePayload struct {
	LibraryID  int64   `json:"library_id"`
	Trigger    string  `json:"trigger"`
	ForceFull  bool    `json:"force_full"`
	EnqueuedAt float64 `json:"enqueued_at"`
}

// PushScanRequestWhole 把一个库的整库扫描请求推入桥，步骤与
// PushScanRequest 一致（SADD dedup → RPUSH queue → EXPIRE dedup
// 3600）。created=false 表示 dedup 命中（该库已有待扫请求）。
func (b *RedisBridge) PushScanRequestWhole(ctx context.Context, libraryID int64, trigger string, forceFull bool) (bool, error) {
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
	payload := wholePayload{
		LibraryID:  libraryID,
		Trigger:    trigger,
		ForceFull:  forceFull,
		EnqueuedAt: float64(b.now().UnixNano()) / 1e9,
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
