package relay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// relay 取流日志（工程攻坚批 12a）：此前 internal/relay 零日志，
// 用户报「点播转圈/黑屏」时服务端连「这次取流发生过」都证明不
// 了。每请求恰好一条 outcome 行：成功 Debug（range 量级大）、
// 上游/池/额度失败 Warn 或 Error、流中断 Warn、客户端断开 Info。
// 只记腿别、状态、字节、耗时、request_id 与错误分类——永不记
// 上游 URL（可能带签名）、凭据头、令牌与热缓存身份原文。

// SetLogger 注入取流日志 logger（nil 回落默认）。NewRelay 已按
// slog.Default() 装配 component=relay，测试可注入缓冲 logger。
func (rl *Relay) SetLogger(log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	rl.log = log.With("component", "relay")
}

func (rl *Relay) logger() *slog.Logger {
	if rl.log != nil {
		return rl.log
	}
	return slog.Default().With("component", "relay")
}

// relayCountingWriter 捕获出流状态码与字节数（outcome 行用）；
// Flush/Hijack/Push/Unwrap 透传，不吃掉流面能力。
type relayCountingWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wrote       bool
	firstByteAt time.Time
}

func (w *relayCountingWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *relayCountingWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
	}
	n, err := w.ResponseWriter.Write(b)
	if n > 0 && w.firstByteAt.IsZero() {
		w.firstByteAt = time.Now()
	}
	w.bytes += int64(n)
	return n, err
}

func (w *relayCountingWriter) Flush() {
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *relayCountingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("relay: underlying ResponseWriter is not a Hijacker")
	}
	return hj.Hijack()
}

func (w *relayCountingWriter) Push(target string, opts *http.PushOptions) error {
	p, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return p.Push(target, opts)
}

func (w *relayCountingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// relayStreamOutcome 是 pumpBody 的收口（写头后流中断的分类用），
// 并携带首字节分段计时（起播定位用）：热缓存结果、在途等待、
// 上游连接（重定向跟随）耗时与跳数。
type relayStreamOutcome struct {
	readErr    error
	writeErr   error
	hot        string // hit | cold | miss | none
	awaitMS    int64
	upstreamMS int64
	redirects  int
}

// isStartRangeHeader 判起播 Range：无 Range 或 bytes=0- 起。
func isStartRangeHeader(rangeHeader string) bool {
	if rangeHeader == "" {
		return true
	}
	return strings.HasPrefix(rangeHeader, "bytes=0-")
}

// logFirstByte 起播请求一条 Info 分段计时：路径查询（调用方）/
// 在途等待/上游连接/首字节总耗时 + 热缓存结果。只记起播段，
// 量级可控；不记 URL/身份原文。
func (rl *Relay) logFirstByte(ctx context.Context, args MountArgs, rangeHeader string,
	cw *relayCountingWriter, outcome relayStreamOutcome, start time.Time, class prefetchClass) {
	if args.suppressOutcomeLog || cw.firstByteAt.IsZero() || !isStartRangeHeader(rangeHeader) {
		return
	}
	leg := "mount"
	if args.Drive != nil {
		leg = "drive"
	}
	hot := outcome.hot
	if hot == "" {
		hot = "none"
	}
	logArgs := []any{
		"leg", leg,
		"hot", hot,
		"resolve_ms", args.ResolveMS,
		"await_ms", outcome.awaitMS,
		"upstream_ms", outcome.upstreamMS,
		"redirects", outcome.redirects,
		"first_byte_ms", cw.firstByteAt.Sub(start).Milliseconds(),
		"status", cw.status,
		"req_class", class.String(),
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		logArgs = append(logArgs, "request_id", rid)
	}
	rl.logger().Info("relay first byte", logArgs...)
}

// logServeOutcome 打一条取流 outcome 行。suppress 时不打（Drive
// SA failover 的中间尝试由 ServeDrive 记 retry/final，避免双记）。
func (rl *Relay) logServeOutcome(ctx context.Context, args MountArgs, rangeHeader string,
	cw *relayCountingWriter, outcome relayStreamOutcome, err error, start time.Time, class prefetchClass) {
	if args.suppressOutcomeLog {
		return
	}
	leg := "mount"
	if args.Drive != nil {
		leg = "drive"
	}
	status := cw.status
	if status == 0 && err == nil {
		status = http.StatusOK
	}
	logArgs := []any{
		"leg", leg,
		"status", status,
		"bytes", cw.bytes,
		"duration_ms", time.Since(start).Milliseconds(),
		"range", rangeHeader != "",
		"req_class", class.String(),
		"remux", args.Remux,
		"hot_identity", args.HotIdentity != "" || (args.Drive != nil && args.Drive.HotIdentity != ""),
	}
	if n, ok := boundedRangeLen(rangeHeader); ok {
		logArgs = append(logArgs, "bounded_range_bytes", n)
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		logArgs = append(logArgs, "request_id", rid)
	}
	log := rl.logger()
	switch {
	case err != nil:
		kind, level := classifyRelayError(err)
		logArgs = append(logArgs, "outcome", kind, "error_type", fmt.Sprintf("%T", err))
		var relayErr *RelayError
		if errors.As(err, &relayErr) {
			logArgs = append(logArgs, "upstream_status", relayErr.Status)
		}
		log.Log(ctx, level, "relay serve failed", logArgs...)
	case outcome.writeErr != nil || outcome.readErr != nil:
		streamErr := outcome.writeErr
		phase := "write"
		if streamErr == nil {
			streamErr = outcome.readErr
			phase = "read"
		}
		logArgs = append(logArgs, "phase", phase, "error_type", fmt.Sprintf("%T", streamErr))
		if ctx.Err() != nil || errors.Is(streamErr, context.Canceled) {
			logArgs = append(logArgs, "outcome", "client_canceled")
			log.Info("relay stream ended", logArgs...)
		} else {
			logArgs = append(logArgs, "outcome", "stream_interrupted")
			log.Warn("relay stream interrupted", logArgs...)
		}
	default:
		logArgs = append(logArgs, "outcome", "served")
		log.Debug("relay served", logArgs...)
	}
}

// classifyRelayError 把取流错误分 outcome 与级别：额度页/上游 4xx
// 是可预期拒绝（Warn，Drive 腿还会换号）；池超时/源站不可达/
// 未知错误是终局失败（Error）。错误原文不进日志（传输错误可能
// 内嵌带签名的上游 URL），只记类型。
func classifyRelayError(err error) (string, slog.Level) {
	var quotaErr *QuotaPageError
	if errors.As(err, &quotaErr) {
		return "quota_page", slog.LevelWarn
	}
	var relayErr *RelayError
	if errors.As(err, &relayErr) {
		switch {
		case relayErr.Status == http.StatusServiceUnavailable:
			return "pool_busy_or_no_credential", slog.LevelError
		case relayErr.Status >= 500:
			return "upstream_unreachable", slog.LevelError
		default:
			return "upstream_rejected", slog.LevelWarn
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "client_canceled", slog.LevelInfo
	}
	return "internal", slog.LevelError
}
