package biz

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// reqStartCtxKey 是 Router 分发入口打点的 context 键（L-055）：
// logReqError 据此给错误日志补 duration_ms。未经 Router 分发的
// 调用无此值，自动省略该字段。
type reqStartCtxKey struct{}

// logReqError 是 biz 请求处理错误的统一记录口（L-055）：客户端
// 中途断开（context.Canceled）不是服务端故障，降级为 Info 并带
// canceled=true，避免 ERROR 噪音淹没真故障；其余错误仍记 Error。
// 两档都带 method/path，入口打点在场时另带 duration_ms，
// request_id 中间件在场时另带 request_id——慢响应触发的客户端
// 超时与用户正常切走可据此区分。本函数只管记日志，回客户端的
// 行为仍由调用方按原口径处理（如 writeDetail 500）。
func (s *Server) logReqError(r *http.Request, msg string, err error) {
	args := []any{"error", err}
	if r != nil {
		args = append(args, "method", r.Method, "path", r.URL.Path)
		if st, ok := r.Context().Value(reqStartCtxKey{}).(time.Time); ok {
			args = append(args, "duration_ms", time.Since(st).Milliseconds())
		}
		if rid := httpx.RequestIDFromContext(r.Context()); rid != "" {
			args = append(args, "request_id", rid)
		}
	}
	if errors.Is(err, context.Canceled) {
		args = append(args, "canceled", true)
		s.log.Info(msg, args...)
		return
	}
	s.log.Error(msg, args...)
}
