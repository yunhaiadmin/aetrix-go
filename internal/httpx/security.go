package httpx

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"strings"
)

// security.go 是 Python 两处安全响应头实现的 Go 移植，口径合并为一份：
//   - 门户 backend/main.py 的 security_headers（@app.middleware）：
//     全响应 setdefault 三个头；/api/、/emby/ 响应再 setdefault
//     Cache-Control: no-store（分片路径除外）；
//   - EA emby_api/asgi_middleware.py 的 SecurityHeadersMiddleware：
//     同样三个头 + /emby/ 的 no-store（分片除外）。
//
// EM 里还有 /assets/ 强缓存与 text/html no-cache 两条分支，那是 SPA
// 静态资源口径——Go 三服务不 serve 前端产物（由 aetrix-web 的 nginx
// 出），不在本中间件职责内，不移植。
//
// IsSegmentPath 是 backend/emby_server/cdn.py is_segment_path 的逐行
// 移植：分片形态（HLS 切片与直接流文件）可缓存、不强制 no-store；
// 播放列表/描述文件（.m3u8/.json/.xml/.vtt/.srt）永远不算分片。
func IsSegmentPath(path string) bool {
	lowered := strings.ToLower(path)
	if i := strings.Index(lowered, "?"); i >= 0 {
		lowered = lowered[:i]
	}
	for _, suf := range []string{".m3u8", ".json", ".xml", ".vtt", ".srt"} {
		if strings.HasSuffix(lowered, suf) {
			return false
		}
	}
	if strings.Contains(lowered, "/videos/") {
		for _, suf := range []string{".ts", ".m4s", ".aac"} {
			if strings.HasSuffix(lowered, suf) {
				return true
			}
		}
	}
	for _, suf := range []string{"/stream", ".mkv", ".mp4", ".strm", ".ts", ".m4s", ".aac"} {
		if strings.HasSuffix(lowered, suf) {
			if strings.Contains(lowered, "/videos/") || strings.HasSuffix(lowered, "/stream") {
				return true
			}
			last := lowered[strings.LastIndex(lowered, "/")+1:]
			if strings.Contains(last, ".stream.") {
				return true
			}
			return false
		}
	}
	return false
}

// SecurityHeaders 是全站统一安全响应头中间件（setdefault 语义：
// 下游已显式设置的头一律不动，与 Python response.headers.setdefault
// 及 EA 的 _ensure_header 同口径）。
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&securityResponseWriter{
			ResponseWriter: w,
			noStore:        securityNoStorePath(r.URL.Path),
		}, r)
	})
}

// securityNoStorePath 对齐两处 Python 的判定：/api/ 或 /emby/ 前缀
// 且非分片路径才强制 no-store。
func securityNoStorePath(path string) bool {
	if !strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/emby/") {
		return false
	}
	return !IsSegmentPath(path)
}

// securityResponseWriter 在响应首写前以 setdefault 语义补安全头。
type securityResponseWriter struct {
	http.ResponseWriter
	noStore bool
	applied bool
}

func (w *securityResponseWriter) applyHeaders() {
	if w.applied {
		return
	}
	w.applied = true
	h := w.Header()
	setDefaultHeader(h, "X-Content-Type-Options", "nosniff")
	setDefaultHeader(h, "X-Frame-Options", "DENY")
	setDefaultHeader(h, "Referrer-Policy", "strict-origin-when-cross-origin")
	if w.noStore {
		setDefaultHeader(h, "Cache-Control", "no-store")
	}
}

// setDefaultHeader 对齐 Starlette headers.setdefault：键不存在才写。
func setDefaultHeader(h http.Header, key, value string) {
	if _, ok := h[http.CanonicalHeaderKey(key)]; !ok {
		h.Set(key, value)
	}
}

func (w *securityResponseWriter) WriteHeader(code int) {
	w.applyHeaders()
	w.ResponseWriter.WriteHeader(code)
}

func (w *securityResponseWriter) Write(b []byte) (int, error) {
	w.applyHeaders()
	return w.ResponseWriter.Write(b)
}

// Flush 透传（流面 handler 依赖 http.Flusher）。
func (w *securityResponseWriter) Flush() {
	w.applyHeaders()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack 透传（WebSocket 等升级路径；劫持后头已不可改，直接下放）。
func (w *securityResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("httpx: underlying ResponseWriter is not a Hijacker")
	}
	return hj.Hijack()
}

// Push 透传 HTTP/2 服务端推送能力。
func (w *securityResponseWriter) Push(target string, opts *http.PushOptions) error {
	p, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return p.Push(target, opts)
}

// Unwrap 供 http.ResponseController 逐层下探底层 writer。
func (w *securityResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
