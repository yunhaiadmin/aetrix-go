// Package httpx 是跨服务共用的 HTTP 横切中间件（横切只许一套）。
//
// cors.go 是 Python backend/cors_origins.py 的 Go 移植：EM 与 EA 在
// Python 侧共用 SiteCorsMiddleware（Starlette CORSMiddleware 的统一
// 装配），Go 侧 readapi / proto / biz 三服务共用本文件这一份实现，
// 不许各服务再各写一份。
package httpx

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"strings"
)

// siteOrigins 是缺省来源清单（对齐 cors_origins.SITE_ORIGINS）：
// www 主站、根域、cdn 对外入口、emby 源站。绝不出现 "*"，白名单制。
var siteOrigins = []string{
	"https://www.aetrix.love",
	"https://aetrix.love",
	"https://cdn.aetrix.love",
	"https://emby.aetrix.love",
}

// 允许的方法 / 请求头 / 暴露头（对齐 cors_origins 的三份清单原文）。
var (
	corsAllowMethods = []string{"GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"}
	corsAllowHeaders = []string{
		"Content-Type", "Authorization", "X-Emby-Authorization", "X-Emby-Token",
		"X-MediaBrowser-Token", "X-Device-Id", "Range", "X-Aetrix-Client",
	}
	corsExposeHeaders = []string{"Content-Range", "Accept-Ranges", "Content-Length"}
)

// corsBypassPaths 是全局 CORS 不覆盖的路径（对齐
// cors_origins.CORS_BYPASS_PATHS）：/speedtest/bin 端点自带
// Access-Control-Allow-Origin: * 与自有 OPTIONS 处理，白名单中间件
// 若吞掉它的预检，测速口径就被改写——装配层面对该路径整体放行。
var corsBypassPaths = map[string]bool{"/speedtest/bin": true}

// corsMaxAge 对齐 Starlette CORSMiddleware 的缺省 max_age=600
// （Python 装配未显式设置）。
const corsMaxAge = "600"

// ResolveOrigins 解析 CORS 来源白名单（对齐
// cors_origins.resolve_cors_origins）：入参是 CORS_ORIGINS 配置的
// 原始字符串，非空时按逗号拆分、逐项去空白并丢弃空项（拆完可为空
// 列表＝谁都不放行，与 Python 同口径）；入参为空（或纯空白）时回落
// 本站自有域清单。缺省清单必须在代码里，不能只靠部署时配 env——
// Python 侧 L-037 事故正是「没配 env 就没中间件」的教训。
func ResolveOrigins(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return append([]string(nil), siteOrigins...)
	}
	out := []string{}
	for _, o := range strings.Split(raw, ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// CORS 是全站统一 CORS 中间件，语义逐项对齐 Starlette
// CORSMiddleware（SiteCorsMiddleware 装配形态）：
//
//   - 绕行路径（/speedtest/bin）整体放行给端点自管，中间件不碰；
//   - 请求无 Origin 头 → 原样透传，响应不加任何 CORS 头；
//   - 预检（OPTIONS + Origin + Access-Control-Request-Method）：
//     来源在白名单、方法与请求头都在放行清单内 → 200 + 回显来源的
//     ACAO + Allow-Methods + Allow-Headers（请求带 ACRH 时） +
//     Max-Age 600 + Allow-Credentials；任一项不合 → 400 纯文本，
//     来源不合时不带 ACAO；
//   - 实际请求带 Origin：响应一律加 Vary: Origin；来源在白名单时
//     再加回显来源的 ACAO + Allow-Credentials + Expose-Headers。
//
// rawOrigins 是 CORS_ORIGINS 配置原值（空 = 缺省清单），在装配时
// 解析一次（对齐 Python 在应用构造时读 env 的口径）。
func CORS(rawOrigins string, next http.Handler) http.Handler {
	origins := ResolveOrigins(rawOrigins)
	allowedOrigins := make(map[string]bool, len(origins))
	for _, o := range origins {
		allowedOrigins[o] = true
	}
	allowedMethods := make(map[string]bool, len(corsAllowMethods))
	for _, m := range corsAllowMethods {
		allowedMethods[m] = true
	}
	allowedHeaders := make(map[string]bool, len(corsAllowHeaders))
	for _, h := range corsAllowHeaders {
		allowedHeaders[strings.ToLower(h)] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if corsBypassPaths[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			serveCORSPreflight(w, r, allowedOrigins, allowedMethods, allowedHeaders)
			return
		}
		next.ServeHTTP(&corsResponseWriter{
			ResponseWriter: w,
			origin:         origin,
			allowed:        allowedOrigins[origin],
		}, r)
	})
}

// serveCORSPreflight 应答预检（对齐 Starlette preflight_response）。
func serveCORSPreflight(w http.ResponseWriter, r *http.Request,
	allowedOrigins, allowedMethods, allowedHeaders map[string]bool) {
	origin := r.Header.Get("Origin")
	h := w.Header()
	h.Set("Vary", "Origin")
	var failures []string
	if allowedOrigins[origin] {
		h.Set("Access-Control-Allow-Origin", origin)
	} else {
		failures = append(failures, "origin")
	}
	if !allowedMethods[r.Header.Get("Access-Control-Request-Method")] {
		failures = append(failures, "method")
	}
	reqHeaders := r.Header.Get("Access-Control-Request-Headers")
	if reqHeaders != "" {
		for _, hdr := range strings.Split(reqHeaders, ",") {
			if !allowedHeaders[strings.ToLower(strings.TrimSpace(hdr))] {
				failures = append(failures, "headers")
				break
			}
		}
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	if len(failures) > 0 {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Disallowed CORS " + strings.Join(failures, ", ")))
		return
	}
	h.Set("Access-Control-Allow-Methods", strings.Join(corsAllowMethods, ", "))
	h.Set("Access-Control-Max-Age", corsMaxAge)
	h.Set("Access-Control-Allow-Credentials", "true")
	if reqHeaders != "" {
		h.Set("Access-Control-Allow-Headers", strings.Join(corsAllowHeaders, ", "))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// corsResponseWriter 在实际请求的响应首写前注入 CORS 头（对齐
// Starlette simple response：Vary: Origin 恒加，其余头仅白名单来源）。
type corsResponseWriter struct {
	http.ResponseWriter
	origin  string
	allowed bool
	applied bool
}

func (w *corsResponseWriter) applyHeaders() {
	if w.applied {
		return
	}
	w.applied = true
	h := w.Header()
	addVaryOrigin(h)
	if w.allowed {
		h.Set("Access-Control-Allow-Origin", w.origin)
		h.Set("Access-Control-Allow-Credentials", "true")
		h.Set("Access-Control-Expose-Headers", strings.Join(corsExposeHeaders, ", "))
	}
}

func (w *corsResponseWriter) WriteHeader(code int) {
	w.applyHeaders()
	w.ResponseWriter.WriteHeader(code)
}

func (w *corsResponseWriter) Write(b []byte) (int, error) {
	w.applyHeaders()
	return w.ResponseWriter.Write(b)
}

// Flush 透传（流面 handler 依赖 http.Flusher）：先落 CORS 头再冲刷。
func (w *corsResponseWriter) Flush() {
	w.applyHeaders()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack 透传（WebSocket 等升级路径）。
func (w *corsResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("httpx: underlying ResponseWriter is not a Hijacker")
	}
	return hj.Hijack()
}

// Push 透传 HTTP/2 服务端推送能力。
func (w *corsResponseWriter) Push(target string, opts *http.PushOptions) error {
	p, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return p.Push(target, opts)
}

// Unwrap 供 http.ResponseController 逐层下探底层 writer。
func (w *corsResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// addVaryOrigin 把 Origin 并入 Vary（已有同名标记或 * 时不重复加）。
func addVaryOrigin(h http.Header) {
	for _, v := range h.Values("Vary") {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "*" || strings.EqualFold(tok, "Origin") {
				return
			}
		}
	}
	h.Add("Vary", "Origin")
}
