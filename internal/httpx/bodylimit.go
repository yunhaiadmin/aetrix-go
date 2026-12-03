package httpx

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// bodylimit.go 是 Python 请求体上限的 Go 移植。Python 有两处实现：
//   - 门户 backend/main.py 的 request_body_limit_middleware：先看
//     Content-Length 头超限即 413，再包装 receive 累计计数，分块
//     传输超限同样 413；
//   - EA emby_api/asgi_middleware.py 的 EaBodyLimitMiddleware：只做
//     Content-Length 头的廉价拒绝。
//
// Go 侧横切只许一套，取门户的完整口径：头检查（超限即 413，响应体
// 与 Python 逐字一致）＋ http.MaxBytesReader 累计截断（超限后下游
// 读 body 得到 MaxBytesError，内存保护与 Python 等效；net/http 在
// 响应未写出时会自动回 413）。上限由 MAX_REQUEST_BODY_MB 配置
// （Python 两处均为 env_float("MAX_REQUEST_BODY_MB", 10.0)，逐请求
// 读取；Go 按本仓装配口径在 Handler() 构造时解析一次）。
//
// 绕行口径与 CORS 一致：/speedtest/bin 由端点自管，整体放行。
const defaultMaxRequestBodyMB = 10.0

// ParseMaxRequestBodyMB 解析 MAX_REQUEST_BODY_MB 原始配置值：
// 空/非法一律回落缺省 10（对齐 env_float 的缺省语义）。
func ParseMaxRequestBodyMB(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultMaxRequestBodyMB
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return defaultMaxRequestBodyMB
	}
	return v
}

// BodyLimit 是全站统一请求体上限中间件。rawMaxMB 是
// MAX_REQUEST_BODY_MB 配置原值（空 = 缺省 10MB）。
func BodyLimit(rawMaxMB string, next http.Handler) http.Handler {
	mb := ParseMaxRequestBodyMB(rawMaxMB)
	maxBytes := int64(mb * 1024 * 1024)
	label := strconv.FormatFloat(mb, 'g', -1, 64)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if corsBypassPaths[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > maxBytes {
			writeBodyTooLarge(w, label)
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// writeBodyTooLarge 回 Python 同形 413：{"error": "请求体过大，上限 XMB"}
// （Starlette JSONResponse 的紧凑分隔口径，与 json.Marshal 一致）。
func writeBodyTooLarge(w http.ResponseWriter, label string) {
	body, _ := json.Marshal(map[string]string{
		"error": "请求体过大，上限 " + label + "MB",
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_, _ = w.Write(body)
}
