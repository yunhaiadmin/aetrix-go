package httpx

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/reqstats"
)

// AccessLog 是请求完成日志中间件（工程攻坚批 12a）：每请求恰好
// 一条结构化行——method、归一 path、status、duration_ms、bytes
// （即 response_bytes，沿用旧名不重复加字段）、db_round_trips、
// db_total_ms、redis_ops、request_id。往返计数由本中间件注入
// reqstats 计数器、dbtrace/RedisMini 出口累加；无 DB/Redis 的
// 请求三字段恒记 0（稳定 schema）。只记归一路径，永不记 query（播放签名、令牌可能在
// query 里）、不记请求头与 body。
//
// 定级（与 internal/logging 的级别口径一致）：
//   - 5xx → Error（proto 等服务的中心错误出口：fail500 等散落写
//     500 的 handler 不必逐个改，状态码在此统一留痕）；
//   - 4xx → Warn，但 401/403 采样（首条 + 每 100 条一条 Warn，
//     其余 Debug）：已封禁客户端的令牌重试风暴曾 72h 打出
//     3749 条 401 Warn 淹没 proto 信号；计数仍可由 Debug 行
//     与 status 维度聚合还原；
//   - 成功 → Info，但播放流面（stream 路由与 /relay/ 取流）成功
//     行降 Debug——range 请求量级大，Info 全记会淹没信号；故障
//     时 LOG_LEVEL=debug 即可看到成功行。
//
// 健康探针（/api/health、/__stats、/__flush）不记：conductor 每
// 数秒探一次，记了纯噪音。WebSocket 劫持连接不记完成行（长连接
// 口径与 RequestTiming 一致）。logger 为 nil 时用 slog.Default()。
func AccessLog(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAccessLogSkippedPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		ctx, counter := reqstats.WithCounter(r.Context())
		r = r.WithContext(ctx)
		aw := &accessResponseWriter{ResponseWriter: w, status: http.StatusInternalServerError, ctx: ctx}
		next.ServeHTTP(aw, r)
		if aw.hijacked {
			return
		}
		// 与 RequestTiming 同口径（L-078/L-089）：未写头已断开、
		// 或断开后才写出的 5xx 记 499 Warn，不把幻影 500 记成
		// 服务端 Error；先写 5xx 后断开保持 5xx。
		status := effectiveLogStatus(aw.status, aw.wrote, aw.canceledAtWrite, r.Context().Err())
		path := NormalizeTimingPath(r.URL.Path)
		snap := counter.Snapshot()
		args := []any{
			"method", strings.ToUpper(r.Method),
			"path", path,
			"status", status,
			"duration_ms", time.Since(start).Milliseconds(),
			"bytes", aw.bytes,
			"db_round_trips", snap.DBRoundTrips,
			"db_total_ms", snap.DBTotalMs,
			"redis_ops", snap.RedisOps,
		}
		if rid := RequestIDFromContext(r.Context()); rid != "" {
			args = append(args, "request_id", rid)
		}
		switch {
		case status >= 500:
			logger.Error("access", args...)
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			if accessAuthFailCounter.Add(1)%100 == 1 {
				logger.Warn("access", args...)
			} else {
				logger.Debug("access", args...)
			}
		case status >= 400:
			logger.Warn("access", args...)
		case isStreamTimingRoute(path) || strings.HasPrefix(path, "/relay/"):
			logger.Debug("access", args...)
		default:
			logger.Info("access", args...)
		}
	})
}

// accessAuthFailCounter 是 401/403 Warn 采样计数（进程级）。
var accessAuthFailCounter atomic.Int64

func isAccessLogSkippedPath(path string) bool {
	switch path {
	case "/api/health", "/__stats", "/__flush":
		return true
	}
	return false
}

// accessResponseWriter 捕获状态码与写出字节数；Flush/Hijack/Push/
// Unwrap 透传，流面 handler 的能力面不被中间件吃掉。
type accessResponseWriter struct {
	http.ResponseWriter
	status          int
	bytes           int64
	wrote           bool
	hijacked        bool
	ctx             context.Context
	canceledAtWrite bool
}

func (w *accessResponseWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
		w.canceledAtWrite = canceledBeforeWrite(w.ctx)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *accessResponseWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
		w.canceledAtWrite = canceledBeforeWrite(w.ctx)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *accessResponseWriter) Flush() {
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
		w.canceledAtWrite = canceledBeforeWrite(w.ctx)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *accessResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("httpx: underlying ResponseWriter is not a Hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

func (w *accessResponseWriter) Push(target string, opts *http.PushOptions) error {
	p, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return p.Push(target, opts)
}

func (w *accessResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
