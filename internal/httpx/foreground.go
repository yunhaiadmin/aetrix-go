package httpx

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// foreground.go 是前台用户活跃打点的**写方**（EA 侧），对齐
// emby_api/asgi_middleware.py 的 ForegroundActivityMiddleware 与
// backend/emby_server/foreground_activity.py 的 note()：
//
//   - 存储：Redis 键 aetrix:foreground:last_api_ts（workers.ForegroundKey，
//     与工人读方 ForegroundActive 同一键），SETEX 刷新，TTL 300 秒；
//   - 值：wall clock 秒（time.time()，与读方的口径一致）；
//   - 语义：Emby API 请求经过即打点，供 episodestill/thumbbackfill/
//     webpbackfill 等后台重活在用户活跃时让路；写失败永不影响主链路。
//
// Python 的 note() 还顺手更新 EA 进程内变量（只供 EA 进程内消费
// 者），Go 侧 proto/readapi 进程内没有该消费者，让路判定全在工人
// 进程走 Redis 读方，故这里只写 Redis（可观察行为一致）。
//
// 触发面：Python EA 的路由全部注册在 /emby/ 前缀下，中间件以
// path.startswith("/emby/") 判定；Go 的 proto/readapi 把同一批
// 路由同时挂了裸路径（both()），故 Go 侧判定放宽为：/emby/ 前缀，
// 或非 /api/ 的裸路径（即裸 Emby 路由）。与 Python 的差异仅在裸
// 路径——那是 Go 新增的挂载形态，其流量与 /emby/ 等价；裸的无关
// 杂路径（如扫描器探测）也会打点，方向是让工人多让路（保守侧），
// 不会漏打真实用户请求。
//
// EM 侧的写方不在这里：它借限流检查顺手打点（note_redis），已随
// 全局限流中间件落在 biz 的 RateLimitOptions.OnCheck 钩子。

// ForegroundTTLSeconds 是打点键 TTL（对齐
// foreground_activity.FOREGROUND_REDIS_TTL_S）。
const ForegroundTTLSeconds = 300

// ForegroundWriter 是打点写方需要的最小 Redis 能力
// （生产实现为 workers.RedisMini）。
type ForegroundWriter interface {
	SetEX(ctx context.Context, key, value string, ttlSeconds int) error
}

// NoteForeground 打一次前台活跃点（对齐 foreground_activity.note）。
// writer 为 nil 或写失败都静默——打点永不抛错给调用方。
func NoteForeground(ctx context.Context, writer ForegroundWriter) {
	if writer == nil {
		return
	}
	ts := strconv.FormatFloat(float64(time.Now().UnixNano())/1e9, 'f', -1, 64)
	_ = writer.SetEX(ctx, workers.ForegroundKey, ts, ForegroundTTLSeconds)
}

// ForegroundActivity 是 EA 侧前台活跃打点中间件（见文件头注释）。
func ForegroundActivity(writer ForegroundWriter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ForegroundPath(r.URL.Path) {
			NoteForeground(r.Context(), writer)
		}
		next.ServeHTTP(w, r)
	})
}

// ForegroundPath 判一个路径是否属于 Emby API 面（打点触发面）。
func ForegroundPath(path string) bool {
	if strings.HasPrefix(path, "/emby/") {
		return true
	}
	// Go 的裸 Emby 路由（both() 挂载）：非 /api/、非根路径即算。
	return path != "/" && path != "" && !strings.HasPrefix(path, "/api/")
}
