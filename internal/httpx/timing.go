package httpx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// timing.go 是 backend/request_timing.py 的 Go 移植（请求耗时打点，
// C-08 可观测性）：纯透传中间件，只在请求结束时按（方法、归一路径、
// 状态码）聚合耗时直方图，慢请求另打一条 warning；不改任何业务
// 行为，打点异常绝不影响主链路。
//
// 与 Python 的口径逐项对齐：
//   - 直方图桶上界毫秒 10/50/100/250/500/1000/2500/5000，末桶溢出；
//   - 聚合键硬上限 8192（request_timing.py 的 MAX_KEYS；模块 docstring
//     写的 512 是旧值，以代码为准），超出归 __other__；
//   - 慢请求阈值 1000ms，warning 文案「慢请求 <方法> <归一路径> ->
//     <状态> <毫秒>ms」与 Python 同形；
//   - 归一路径把纯数字 / 32 位 hex / UUID / ≥24 位 hex 段替换为 {id}；
//   - snapshot 另给 stream 聚合组（播放流路由的合并直方图，路由表
//     原样保留流路由），分位由 ApproxPercentileMs 按桶近似；
//   - env REQUEST_TIMING_DISABLED=1 时中间件零开销透传（Python 在
//     模块导入时读一次，Go 在包初始化时读一次，同口径）。
//
// Python 的 WS（websocket scope）不经 @app.middleware("http")、从不
// 打点；Go 的 WebSocket 走 HTTP 升级＋Hijack，劫持后中间件直接跳过
// 记录，保持同一口径。
var timingDisabled = os.Getenv("REQUEST_TIMING_DISABLED") == "1"

// timingBucketBoundsMs 是直方图桶上界（毫秒），末桶为 >5000 溢出。
var timingBucketBoundsMs = []float64{10, 50, 100, 250, 500, 1000, 2500, 5000}

const (
	timingMaxKeys   = 8192
	timingSlowLogMs = 1000.0
)

// inflightSlowThreshold 是在途慢请求的上报阈值：请求进行中超过
// 该时长即打一条结构化日志，不等 handler 返回（批 1 观测先行）。
// 由 REQUEST_SLOW_INFLIGHT_SECONDS 配置（1–300 秒，缺省 10 秒，
// 非法值回落缺省）。口径：不采样——每条越阈请求恰好打一条（慢
// 请求稀少，每条都是 P0 信号）；WebSocket 升级请求是长连接，
// 跳过上报。
var inflightSlowThreshold = inflightSlowThresholdFromEnv()

func inflightSlowThresholdFromEnv() time.Duration {
	if v := strings.TrimSpace(os.Getenv("REQUEST_SLOW_INFLIGHT_SECONDS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 300 {
			return time.Duration(n) * time.Second
		}
	}
	return 10 * time.Second
}

// TimingEntry 是一个聚合键的累计（对齐 request_timing 的 entry dict）。
type TimingEntry struct {
	Count   int64   `json:"count"`
	TotalMs float64 `json:"total_ms"`
	MaxMs   float64 `json:"max_ms"`
	Buckets []int64 `json:"buckets"`
}

// TimingSnapshot 对齐 request_timing.snapshot() 的返回形状。
type TimingSnapshot struct {
	StartedAt      float64                `json:"started_at"`
	BucketBoundsMs []float64              `json:"bucket_bounds_ms"`
	Routes         map[string]TimingEntry `json:"routes"`
	Stream         TimingEntry            `json:"stream"`
}

type timingKey struct {
	method string
	path   string
	status int
}

var timingStore = struct {
	sync.Mutex
	stats     map[timingKey]*TimingEntry
	startedAt time.Time
}{stats: make(map[timingKey]*TimingEntry), startedAt: time.Now()}

var timingIDSegmentRe = regexp.MustCompile(`^(?:\d+|[0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[0-9a-fA-F]{24,}|ak_[A-Za-z0-9_-]{9,})$`)

// NormalizeTimingPath 是 request_timing.normalize_path 的移植：
// id 形态的路径段替换为 {id}，压低聚合基数。
// Go 侧额外归一：管理端 API Key 路由的 key_id（如
// /api/admin/api-keys/ak_AbCdEfGh1）是 ak_ + 9 位 base64url，不是数字/hex，
// 不归一时每个 Key 各占一条 timing 路由与 access 日志路径；
// 按「ak_ 后至少 9 位」归一为 {id}，不误伤字面量 verify 等短段。
func NormalizeTimingPath(path string) string {
	if path == "" {
		path = "/"
	}
	parts := []string{}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" {
			continue
		}
		if timingIDSegmentRe.MatchString(seg) {
			seg = "{id}"
		}
		parts = append(parts, seg)
	}
	return "/" + strings.Join(parts, "/")
}

func timingBucketIndex(ms float64) int {
	for i, bound := range timingBucketBoundsMs {
		if ms <= bound {
			return i
		}
	}
	return len(timingBucketBoundsMs)
}

func recordTiming(method, path string, status int, ms float64) {
	key := timingKey{method: method, path: path, status: status}
	timingStore.Lock()
	defer timingStore.Unlock()
	entry := timingStore.stats[key]
	if entry == nil {
		if len(timingStore.stats) >= timingMaxKeys {
			key = timingKey{method: method, path: "__other__", status: status}
			entry = timingStore.stats[key]
		}
		if entry == nil {
			entry = &TimingEntry{Buckets: make([]int64, len(timingBucketBoundsMs)+1)}
			timingStore.stats[key] = entry
		}
	}
	entry.Count++
	entry.TotalMs += ms
	if ms > entry.MaxMs {
		entry.MaxMs = ms
	}
	entry.Buckets[timingBucketIndex(ms)]++
}

// isStreamTimingRoute 对齐 request_timing._is_stream_route：归一路径
// 是否播放流（Videos 家族下以 stream 为文件名的叶子；管理 API 不算）。
func isStreamTimingRoute(path string) bool {
	raw := []string{}
	for _, p := range strings.Split(path, "/") {
		if p != "" {
			raw = append(raw, strings.ToLower(p))
		}
	}
	parts := raw
	if len(parts) > 0 && parts[0] == "emby" {
		parts = parts[1:]
	}
	if len(parts) < 3 || parts[0] != "videos" {
		return false
	}
	leaf := parts[len(parts)-1]
	return leaf == "stream" || strings.HasPrefix(leaf, "stream.")
}

// TimingSnapshotNow 对齐 request_timing.snapshot()：进程启动以来累计。
func TimingSnapshotNow() TimingSnapshot {
	timingStore.Lock()
	items := make(map[timingKey]TimingEntry, len(timingStore.stats))
	for k, e := range timingStore.stats {
		cp := *e
		cp.Buckets = append([]int64(nil), e.Buckets...)
		items[k] = cp
	}
	started := timingStore.startedAt
	timingStore.Unlock()

	out := make(map[string]TimingEntry, len(items))
	stream := TimingEntry{Buckets: make([]int64, len(timingBucketBoundsMs)+1)}
	for k, e := range items {
		raw := e
		e.TotalMs = roundTiming1(e.TotalMs)
		e.MaxMs = roundTiming1(e.MaxMs)
		out[fmt.Sprintf("%s %s %d", k.method, k.path, k.status)] = e
		if isStreamTimingRoute(k.path) {
			// stream 聚合按未舍入原值累计、最后统一舍入（与 Python 一致）。
			stream.Count += raw.Count
			stream.TotalMs += raw.TotalMs
			if raw.MaxMs > stream.MaxMs {
				stream.MaxMs = raw.MaxMs
			}
			for i, n := range raw.Buckets {
				stream.Buckets[i] += n
			}
		}
	}
	stream.TotalMs = roundTiming1(stream.TotalMs)
	stream.MaxMs = roundTiming1(stream.MaxMs)
	return TimingSnapshot{
		StartedAt:      float64(started.UnixNano()) / 1e9,
		BucketBoundsMs: append([]float64(nil), timingBucketBoundsMs...),
		Routes:         out,
		Stream:         stream,
	}
}

func roundTiming1(v float64) float64 {
	return float64(int64(v*10+0.5)) / 10
}

// ApproxPercentileMs 对齐 request_timing.approx_percentile_ms：
// 由直方图桶近似算分位（返回命中桶的上界，溢出桶返回 max_ms）。
func ApproxPercentileMs(e TimingEntry, q float64) float64 {
	if e.Count <= 0 {
		return 0
	}
	target := float64(e.Count) * q
	var seen int64
	for i, n := range e.Buckets {
		seen += n
		if float64(seen) >= target {
			if i < len(timingBucketBoundsMs) {
				return timingBucketBoundsMs[i]
			}
			return e.MaxMs
		}
	}
	return e.MaxMs
}

// resetTimingForTests 对齐 request_timing._reset_for_tests。
func resetTimingForTests() {
	timingStore.Lock()
	defer timingStore.Unlock()
	timingStore.stats = make(map[timingKey]*TimingEntry)
}

// statusClientClosedRequest 是 nginx 499（客户端断开）：Go 的
// net/http 无此常量。timingResponseWriter 从未写头且请求上下文
// 已取消时记它——上游从未响应，记 500 是误标（L-078 幻影 500）。
const statusClientClosedRequest = 499

// effectiveLogStatus 定日志/直方图记的状态码（L-078/L-089）：
//   - 未写头且上下文已取消 → 499（响应根本没发出）；
//   - 已写 5xx、但写头那一刻客户端已经断开（canceledAtWrite）
//     → 499：handler 的下游调用多半正是被 ctx 取消打断才报错
//     写 500，这行 500 送不到客户端（nginx 记 499），记 ERROR
//     500 只污染真故障信号（登录/列表两口生产实证，bytes=21）；
//   - 先写出 5xx、之后才断开 → 保持原状态，真故障不洗白；
//   - 其余（2xx/4xx 已写）保持原状态。
func effectiveLogStatus(status int, wrote, canceledAtWrite bool, ctxErr error) int {
	if !wrote && ctxErr != nil {
		return statusClientClosedRequest
	}
	if wrote && status >= 500 && canceledAtWrite {
		return statusClientClosedRequest
	}
	return status
}

// canceledBeforeWrite 在首次写头/写体时快照：此刻请求上下文
// 是否已因客户端断开取消（只认 context.Canceled；服务端超时
// 的 DeadlineExceeded 是真故障，不在此列）。
func canceledBeforeWrite(ctx context.Context) bool {
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled)
}

// RequestTiming 是全站统一请求耗时打点中间件。
func RequestTiming(next http.Handler) http.Handler {
	if timingDisabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.ToUpper(r.Method)
		path := NormalizeTimingPath(r.URL.Path)
		start := time.Now()
		rid := RequestIDFromContext(r.Context())
		tw := &timingResponseWriter{ResponseWriter: w, status: 500, ctx: r.Context()}

		// 在途慢请求上报（批 1 观测先行）：请求进行中超过
		// inflightSlowThreshold 即打一条结构化日志，不等 handler
		// 返回——慢到超时的请求往往根本等不到返回日志（如
		// /Studios 冷重建 125 秒、Cloudflare 524）。done 通道 +
		// finished 标志保证：返回后不再误报、goroutine 不泄漏；
		// 每请求最多一条；WebSocket 升级请求是长连接，跳过。
		var inflightDone chan struct{}
		var inflightFinished atomic.Bool
		if !isWebSocketUpgrade(r) {
			inflightDone = make(chan struct{})
			safego.Go(nil, "httpx-inflight-slow", func() {
				t := time.NewTimer(inflightSlowThreshold)
				defer t.Stop()
				select {
				case <-t.C:
					if inflightFinished.Load() {
						return
					}
					args := []any{"method", method, "path", path,
						"elapsed_ms", inflightSlowThreshold.Milliseconds()}
					if rid != "" {
						args = append(args, "request_id", rid)
					}
					slog.Warn("在途慢请求", args...)
				case <-inflightDone:
					return
				}
			})
		}

		defer func() {
			inflightFinished.Store(true)
			if inflightDone != nil {
				close(inflightDone)
			}
			if tw.hijacked {
				return
			}
			ms := float64(time.Since(start).Microseconds()) / 1000.0
			func() {
				defer func() { _ = recover() }() // 打点异常绝不影响业务
				// L-078/L-089：未写头已断开、或断开后才写出的 5xx
				// 记 499 不污染 500 统计；上下文未取消而未写头
				// （真抛错）仍走默认 500，先写 5xx 后断开保持 5xx。
				status := effectiveLogStatus(tw.status, tw.wrote, tw.canceledAtWrite, r.Context().Err())
				recordTiming(method, path, status, ms)
				if ms >= timingSlowLogMs {
					args := []any{"method", method, "path", path,
						"status", status, "duration_ms", int64(ms)}
					if rid != "" {
						args = append(args, "request_id", rid)
					}
					slog.Warn("慢请求", args...)
				}
			}()
		}()
		next.ServeHTTP(tw, r)
	})
}

// isWebSocketUpgrade 判 WebSocket 升级请求（长连接）：Upgrade 头
// 为 websocket 且 Connection 含 upgrade。Go 的 Hijack 只认这种
// 组合；只带 Upgrade 不带 Connection 的不算升级。
func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, v := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(v), "upgrade") {
			return true
		}
	}
	return false
}

// timingResponseWriter 捕获响应状态码（对齐 ASGI 在 response.start
// 取状态；未写头先写体时 net/http 隐含 200，与 response.start 的
// 实际状态一致）。默认 500 对齐 Python 的初始值（应用抛错且未发
// response.start 时记 500）；RequestTiming 在记录时把“未写头且
// 上下文已取消”（客户端断开）改记 499，见 L-078。
type timingResponseWriter struct {
	http.ResponseWriter
	status          int
	wrote           bool
	hijacked        bool
	ctx             context.Context
	canceledAtWrite bool
}

func (w *timingResponseWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
		w.canceledAtWrite = canceledBeforeWrite(w.ctx)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *timingResponseWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
		w.canceledAtWrite = canceledBeforeWrite(w.ctx)
	}
	return w.ResponseWriter.Write(b)
}

// Flush 透传（流面 handler 依赖 http.Flusher）。
func (w *timingResponseWriter) Flush() {
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
		w.canceledAtWrite = canceledBeforeWrite(w.ctx)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack 透传并标记劫持（WebSocket 会话不打点，对齐 Python 的
// 非 http scope 口径）。
func (w *timingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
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

// Push 透传 HTTP/2 服务端推送能力。
func (w *timingResponseWriter) Push(target string, opts *http.PushOptions) error {
	p, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return p.Push(target, opts)
}

// Unwrap 供 http.ResponseController 逐层下探底层 writer。
func (w *timingResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
