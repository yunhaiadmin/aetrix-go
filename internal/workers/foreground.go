package workers

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// ForegroundKey 是前台用户活跃打点的 Redis 键（与 Python
// foreground_activity.FOREGROUND_REDIS_KEY 逐字一致）。
const ForegroundKey = "aetrix:foreground:last_api_ts"

// ForegroundActive 判「最近 within 内是否有前台用户请求」：
//   - within<=0：检查关闭，恒 false；
//   - redis 为 nil / 键不存在 / 值非法 / 读失败：false
//     （Python 在 Redis 不可用时降级到进程内打点，工人进程内该值
//     恒为未打点，等价于不活跃——两边口径一致）。
//
// 值是 wall clock 秒（Python time.time()），与本机 time.Now 同源比较。
func ForegroundActive(ctx context.Context, redis *RedisMini, within time.Duration) bool {
	if within <= 0 || redis == nil {
		return false
	}
	v, ok, err := redis.Get(ctx, ForegroundKey)
	if err != nil || !ok {
		return false
	}
	ts, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return false
	}
	return time.Since(time.Unix(int64(ts), 0)) <= within
}
