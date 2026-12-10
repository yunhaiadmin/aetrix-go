package httpx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
)

// RequestIDHeader 是全链路追踪 ID 的请求/响应头名（批 1 观测先行）。
// 入口中间件生成或沿用、写进响应头；下游内部调用用
// SetRequestIDHeader 透传；日志用 RequestIDFromContext 取值。
const RequestIDHeader = "X-Request-Id"

type requestIDKey struct{}

// NewRequestID 生成 16 字节 crypto/rand 的 hex（32 字符）。
func NewRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 实际不可用时的退避：时间戳 + 进程内计数，
		// 前缀 fb 便于日志里一眼认出是退避值，保证唯一性不断链。
		return fallbackRequestID()
	}
	return hex.EncodeToString(b[:])
}

var fallbackRequestIDCounter atomic.Uint64

func fallbackRequestID() string {
	n := fallbackRequestIDCounter.Add(1)
	return fmt.Sprintf("fb%020x%010x", time.Now().UnixNano(), n)
}

// validRequestID 校验上游带来的 id：非空、长度有界、只含可打印
// 安全字符（字母数字与 - _ .）。含空格、控制字符、引号或超长
// 的一律丢弃重生成——请求头值会进日志与响应头，不可原样信任。
func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// RequestID 是 request_id 入口中间件：合法的上游 X-Request-Id
// 沿用，否则生成新的；注入 context、原样写回响应头。挂在各服务
// Handler 链的最外侧（CORS 内侧、RequestTiming 外侧），使全部
// 内层中间件与 handler 都能取到。
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestIDHeader)
		if !validRequestID(id) {
			id = NewRequestID()
		}
		w.Header().Set(RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(WithRequestID(r.Context(), id)))
	})
}

// WithRequestID 把 id 写入 context（供后台任务/测试构造带 id 的
// context，以及出站调用透传）。
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestIDFromContext 取 context 里的 request_id；无中间件的
// 调用（如后台任务）返回 ""，调用方应省略该日志字段。
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id
	}
	return ""
}

// SetRequestIDHeader 把调用方 context 里的 request_id 透传到
// 出站请求头；context 里没有时生成一个新的（下游日志仍可凭此
// id 归因，调用方若需双向关联应在自己的日志里记下该值）。
// 只用于集群内调用——绝不把内部 request_id 发给第三方
// （TMDB、Drive、支付、TG 等）。
func SetRequestIDHeader(req *http.Request) {
	id := RequestIDFromContext(req.Context())
	if id == "" {
		id = NewRequestID()
	}
	req.Header.Set(RequestIDHeader, id)
}
