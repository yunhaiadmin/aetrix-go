// Command relay 是定格清单第 1 步的独立中继服务（实现验证用，部署
// 灰度是后半段的事）：把 internal/relay 的中继主体暴露成 HTTP 接口，
// 供第 0 步的 parity 对拍工具与 Python 侧 harness 打同一组用例。
//
// 内部契约（本步自定、规格 docs/go-migration/relay-spec.md 第 2 节）：
//
//	GET /api/health                      存活检查
//	GET /relay/mount?u=<上游URL>&identity=<热缓存身份>&media_type=<mt>
//	    挂载腿中继。客户端 Range 头原样生效；上游凭据头以
//	    X-Relay-Fwd-<头名> 传入（值做 URL 转义），X-Pickcode 直接
//	    以同名头传入（中继剔除不转发、只用于失效钩子）。
//	GET /relay/drive?drive_id=&file_id=&media_type=&rotate_on_quota=1&max_attempts=3
//	    Drive 腿中继。SA 令牌来自 AETRIX_GO_DRIVE_TOKEN（静态源，
//	    本步验证用；真实 SA 池是后续步骤的 TokenSource 实现）；
//	    BYOS 令牌以 X-Relay-Byos-Token 头传入。
//	GET /__flush                         等热缓存写队列排空（对拍用）
//	GET /__stats                         热缓存统计快照（对拍/运维用）
//
// 配置：AETRIX_GO_ENV_FILE 指向 .env（可选）；进程环境变量优先；
// 监听地址 RELAY_GO_ADDR（默认 :18081）；DATABASE_URL 在位时
// relay_hot_cache_max_bytes 等 SystemConfig 键走 PG 热读。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/logging"
	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

// staticTokenSource 是本步验证用的单令牌 TokenSource：没有 SA 池，
// 失效/冷却记账为空操作（真实实现随第 6 步核心落地）。
type staticTokenSource struct{ token string }

func (s staticTokenSource) Token(_ string, _ bool) (string, error) { return s.token, nil }
func (s staticTokenSource) EmailForToken(token string) string {
	if token != "" && token == s.token {
		return "static@example.invalid"
	}
	return ""
}
func (s staticTokenSource) NoteUnauthorized(string, string)  {}
func (s staticTokenSource) NoteCooldown(string, string, int) {}

func writeDetail(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"detail": detail})
}

// renderRelayError 把 relay 的错误形状渲染成线形：RelayError 原样
// （{"detail": ...} + 状态码，与 FastAPI HTTPException 一致）；
// QuotaPageError 在 Python 侧不是 HTTP 形状（由 video_stream 调用方
// 处置），独立服务这里映射 502 并在规格里标注为新契约口径。
func renderRelayError(w http.ResponseWriter, err error) {
	var relayErr *relay.RelayError
	var quotaErr *relay.QuotaPageError
	switch {
	case errors.As(err, &relayErr):
		if relayErr.RetryAfter != "" {
			w.Header().Set("Retry-After", relayErr.RetryAfter)
		}
		writeDetail(w, relayErr.Status, relayErr.Detail)
	case errors.As(err, &quotaErr):
		writeDetail(w, 502, "上游响应为 Quota 额度页")
	default:
		writeDetail(w, 500, "internal error")
	}
}

// forwardHeaders 从 X-Relay-Fwd-* 内部头还原上游凭据头（值 URL 转义）。
func forwardHeaders(r *http.Request) http.Header {
	out := http.Header{}
	const prefix = "X-Relay-Fwd-"
	for name, values := range r.Header {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		real := name[len(prefix):]
		for _, v := range values {
			if unescaped, err := url.QueryUnescape(v); err == nil {
				v = unescaped
			}
			out.Add(real, v)
		}
	}
	if pc := r.Header.Get("X-Pickcode"); pc != "" {
		out.Set("X-Pickcode", pc)
	}
	return out
}

func main() {
	log := logging.Setup("relay")

	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		log.Error("load config", "error", err)
		os.Exit(1)
	}
	relayCfg := relay.LoadConfig(cfg)

	var store relay.MaxBytesStore
	if dbURL := cfg.DatabaseURL(); dbURL != "" {
		pgStore, err := relay.NewPgStore(context.Background(), dbURL)
		if err != nil {
			log.Warn("system config store unavailable; falling back to defaults", "error_type", fmt.Sprintf("%T", err))
		} else {
			defer pgStore.Close()
			store = pgStore
		}
	}
	hot := relay.NewHotCache(relayCfg, store)
	rl := relay.NewRelay(relayCfg, hot, staticTokenSource{token: os.Getenv("AETRIX_GO_DRIVE_TOKEN")})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":    "healthy",
			"service":   "relay",
			"timestamp": time.Now().Format("2006-01-02T15:04:05.999999"),
		})
	})
	mux.HandleFunc("/relay/mount", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		upstream := q.Get("u")
		if upstream == "" {
			writeDetail(w, 400, "missing upstream url")
			return
		}
		mediaType := q.Get("media_type")
		if mediaType == "" {
			mediaType = "video/mp4"
		}
		err := rl.ServeMount(r.Context(), w, r, relay.MountArgs{
			UpstreamURL: upstream,
			Headers:     forwardHeaders(r),
			MediaType:   mediaType,
			HotIdentity: q.Get("identity"),
			Remux:       relay.HasRemuxMarker(r),
		})
		if err != nil {
			renderRelayError(w, err)
		}
	})
	mux.HandleFunc("/relay/drive", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mediaType := q.Get("media_type")
		if mediaType == "" {
			mediaType = "video/mp4"
		}
		maxAttempts, _ := strconv.Atoi(q.Get("max_attempts"))
		err := rl.ServeDrive(r.Context(), w, r, relay.DriveArgs{
			DriveID:       q.Get("drive_id"),
			FileID:        q.Get("file_id"),
			MediaType:     mediaType,
			AccessToken:   r.Header.Get("X-Relay-Byos-Token"),
			RotateOnQuota: q.Get("rotate_on_quota") != "0" && q.Get("rotate_on_quota") != "false",
			MaxAttempts:   maxAttempts,
			Remux:         relay.HasRemuxMarker(r),
		})
		if err != nil {
			renderRelayError(w, err)
		}
	})
	mux.HandleFunc("GET /__flush", func(w http.ResponseWriter, r *http.Request) {
		hot.FlushWrites()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"flushed": true})
	})
	mux.HandleFunc("GET /__stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hot.Stats())
	})

	addr := cfg.Get("RELAY_GO_ADDR", ":18081")
	// request_id 入口中间件（批 1）+ access log / 慢请求打点
	// （批 12a）：取流成功行 Debug、失败 Warn/Error，慢取流另有
	// RequestTiming 的慢请求 Warn；query 永不进日志。
	srv := &http.Server{Addr: addr, Handler: httpx.RequestID(httpx.AccessLog(log, httpx.RequestTiming(mux))), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Info("aetrix-go relay listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("serve", "error", err)
		os.Exit(1)
	}
}
