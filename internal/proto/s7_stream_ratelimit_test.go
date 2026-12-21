package proto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func testStream302Defaults() stream302Config {
	return stream302ConfigFrom(func(string) string { return "" })
}

func TestStream302RateLimitConfigDefaultsAndEnv(t *testing.T) {
	cfg := testStream302Defaults()
	if !cfg.Enabled {
		t.Fatal("302 限流必须默认开启（用户拍板「以后默认开」）")
	}
	if cfg.UserShort != 8 || cfg.UserLong != 30 ||
		cfg.ItemShort != 4 || cfg.ItemLong != 10 ||
		cfg.IPShort != 30 || cfg.IPLong != 120 {
		t.Fatalf("默认阈值漂移: %+v", cfg)
	}
	// 显式关闭：0/false/no/off（大小写不敏感）。
	for _, raw := range []string{"0", "false", "FALSE", "no", "Off"} {
		if stream302EnabledFromEnv(raw) {
			t.Fatalf("enabled(%q) = true, want false", raw)
		}
	}
	// 空/缺省/其它值：默认开。
	for _, raw := range []string{"", "1", "true", "yes", "on", "whatever"} {
		if !stream302EnabledFromEnv(raw) {
			t.Fatalf("enabled(%q) = false, want true", raw)
		}
	}
	env := map[string]string{
		envStream302Enabled:   "off",
		envStream302UserShort: "2",
		envStream302UserLong:  "3",
		envStream302ItemShort: "4",
		envStream302ItemLong:  "5",
		envStream302IPShort:   "6",
		envStream302IPLong:    "7",
	}
	got := stream302ConfigFrom(func(k string) string { return env[k] })
	if got.Enabled || got.UserShort != 2 || got.UserLong != 3 || got.ItemShort != 4 ||
		got.ItemLong != 5 || got.IPShort != 6 || got.IPLong != 7 {
		t.Fatalf("环境变量覆盖未生效: %+v", got)
	}
	// 0 表示关闭该桶（不生成对应窗口桶）。
	env[envStream302Enabled] = "1"
	env[envStream302IPShort] = "0"
	got = stream302ConfigFrom(func(k string) string { return env[k] })
	if got.IPShort != 0 || !got.Enabled {
		t.Fatalf("单桶置 0 口径漂移: %+v", got)
	}
}

// New() 装配的 Server 必须默认带上开启态的 302 限流器（不依赖 Redis、
// 不依赖额外开关）；环境变量可关闭。
func TestNewServerWiresStream302LimiterDefaultOn(t *testing.T) {
	for _, k := range []string{
		envStream302Enabled, envStream302UserShort, envStream302UserLong,
		envStream302ItemShort, envStream302ItemLong, envStream302IPShort, envStream302IPLong,
	} {
		t.Setenv(k, "")
	}
	s := newTestServer(t)
	if s.s7 == nil || s.s7.stream302 == nil {
		t.Fatal("New() 未装配 302 风控限流器")
	}
	cfg := s.s7.stream302.cfg
	if !cfg.Enabled {
		t.Fatal("New() 装配的 302 限流器必须默认开启")
	}
	if cfg.UserShort != 8 || cfg.UserLong != 30 || cfg.ItemShort != 4 ||
		cfg.ItemLong != 10 || cfg.IPShort != 30 || cfg.IPLong != 120 {
		t.Fatalf("New() 默认阈值漂移: %+v", cfg)
	}
	// 环境变量显式关闭：New() 装配后 Enabled=false。
	t.Setenv(envStream302Enabled, "0")
	s2 := newTestServer(t)
	if s2.s7 == nil || s2.s7.stream302 == nil {
		t.Fatal("New() 未装配 302 风控限流器（关闭态）")
	}
	if s2.s7.stream302.cfg.Enabled {
		t.Fatal("STREAM_302_RATELIMIT_ENABLED=0 应关闭 302 限流器")
	}
	// 环境变量调参：覆盖默认阈值。
	t.Setenv(envStream302Enabled, "1")
	t.Setenv(envStream302ItemShort, "2")
	s3 := newTestServer(t)
	if s3.s7.stream302.cfg.ItemShort != 2 {
		t.Fatalf("env override ItemShort = %d, want 2", s3.s7.stream302.cfg.ItemShort)
	}
}

func TestStream302RateLimitDisabledAndNilSafe(t *testing.T) {
	cfg := testStream302Defaults()
	cfg.Enabled = false
	l := newStream302Limiter(cfg, nil)
	for i := 0; i < 100; i++ {
		if d := l.admit(context.Background(), 7, "item-a", "1.2.3.4"); !d.Allowed {
			t.Fatalf("disabled limiter denied req %d", i+1)
		}
	}
	if len(l.buckets) != 0 {
		t.Fatalf("disabled limiter recorded %d buckets", len(l.buckets))
	}
	var nilLim *stream302Limiter
	if d := nilLim.admit(context.Background(), 7, "item-a", "1.2.3.4"); !d.Allowed {
		t.Fatal("nil limiter must allow")
	}
	// Server 未装配 stream302（极简测试 Server）：fail-open 放行。
	s := &Server{}
	if herr := s.checkStream302RateLimit(context.Background(), httptest.NewRequest(http.MethodGet, "/emby/Videos/x/stream", nil), nil, nil); herr != nil {
		t.Fatalf("nil stream302 limiter must allow, got %+v", herr)
	}
}

func TestStream302RateLimitPerItemBurstAndRecovery(t *testing.T) {
	cur := time.Unix(1_700_000_000, 0)
	l := newStream302Limiter(testStream302Defaults(), nil)
	l.now = func() time.Time { return cur }
	ctx := context.Background()

	// 同一用户同一内容 10 秒内最多 4 次 302。
	for i := 0; i < 4; i++ {
		if d := l.admit(ctx, 7, "item-a", "1.2.3.4"); !d.Allowed {
			t.Fatalf("req %d denied: %+v", i+1, d)
		}
	}
	d := l.admit(ctx, 7, "item-a", "1.2.3.4")
	if d.Allowed {
		t.Fatal("5th in 10s within same item must be denied")
	}
	if d.Scope != "user_item" || d.WindowSec != 10 || d.Limit != 4 {
		t.Fatalf("decision = %+v, want user_item 4/10s", d)
	}
	if d.RetryAfter != 10 {
		t.Fatalf("RetryAfter = %d, want 10", d.RetryAfter)
	}
	// 被拒请求不计数、不续期：9 秒后仍被拒（按最早命中计时），
	// 10 秒整滑窗滑出后恢复放行。
	cur = cur.Add(9 * time.Second)
	if d := l.admit(ctx, 7, "item-a", "1.2.3.4"); d.Allowed || d.RetryAfter != 1 {
		t.Fatalf("at +9s: got %+v, want denied RetryAfter=1", d)
	}
	cur = cur.Add(1 * time.Second)
	if d := l.admit(ctx, 7, "item-a", "1.2.3.4"); !d.Allowed {
		t.Fatalf("after window slid: got %+v, want allowed", d)
	}
}

func TestStream302RateLimitPerUserAcrossItems(t *testing.T) {
	cur := time.Unix(1_700_000_000, 0)
	l := newStream302Limiter(testStream302Defaults(), nil)
	l.now = func() time.Time { return cur }
	ctx := context.Background()

	// 同一用户换着内容起播：10 秒内 8 次放行，第 9 次落 user 桶。
	for i := 0; i < 8; i++ {
		if d := l.admit(ctx, 7, "item-"+strconvItoa(i), "1.2.3.4"); !d.Allowed {
			t.Fatalf("req %d denied: %+v", i+1, d)
		}
	}
	d := l.admit(ctx, 7, "item-8", "1.2.3.4")
	if d.Allowed || d.Scope != "user" || d.WindowSec != 10 || d.Limit != 8 {
		t.Fatalf("9th: %+v, want denied by user 8/10s", d)
	}
	// 另一用户同 IP 不受该用户桶影响（IP 桶 30/10s 仍宽裕）。
	if d := l.admit(ctx, 8, "item-8", "1.2.3.4"); !d.Allowed {
		t.Fatalf("other user denied: %+v", d)
	}
}

func TestStream302RateLimitPerIPAcrossUsers(t *testing.T) {
	cur := time.Unix(1_700_000_000, 0)
	l := newStream302Limiter(testStream302Defaults(), nil)
	l.now = func() time.Time { return cur }
	ctx := context.Background()

	// 同一 IP 轮换 30 个用户/条目：30 次放行（各用户/条目均只 1 次），
	// 第 31 次落 ip 桶（单 IP 10 秒 30 次）。
	for i := 0; i < 30; i++ {
		uid := int64(100 + i)
		if d := l.admit(ctx, uid, "item-x", "9.9.9.9"); !d.Allowed {
			t.Fatalf("req %d denied: %+v", i+1, d)
		}
	}
	d := l.admit(ctx, 999, "item-x", "9.9.9.9")
	if d.Allowed || d.Scope != "ip" || d.WindowSec != 10 || d.Limit != 30 {
		t.Fatalf("31st: %+v, want denied by ip 30/10s", d)
	}
	// 换 IP 仍可放行。
	if d := l.admit(ctx, 999, "item-x", "8.8.8.8"); !d.Allowed {
		t.Fatalf("other ip denied: %+v", d)
	}
}

func TestStream302RateLimitPerMinuteWindow(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	cur := base
	l := newStream302Limiter(testStream302Defaults(), nil)
	l.now = func() time.Time { return cur }
	ctx := context.Background()

	// 每 10.1 秒一波、每波 8 次（短窗每次都已滑空），4 波共 30 次：
	// 短窗（8/10s）始终放行，60 秒长窗（30/60s）在第 31 次拦下。
	n := 0
	for wave := 0; wave < 3; wave++ {
		for j := 0; j < 8; j++ {
			cur = base.Add(time.Duration(wave)*10100*time.Millisecond + time.Duration(j)*100*time.Millisecond)
			if d := l.admit(ctx, 7, "item-"+strconvItoa(n), "1.2.3.4"); !d.Allowed {
				t.Fatalf("hit %d denied early: %+v", n+1, d)
			}
			n++
		}
	}
	for j := 0; j < 6; j++ {
		cur = base.Add(30300*time.Millisecond + time.Duration(j)*100*time.Millisecond)
		if d := l.admit(ctx, 7, "item-"+strconvItoa(n), "1.2.3.4"); !d.Allowed {
			t.Fatalf("hit %d denied early: %+v", n+1, d)
		}
		n++
	}
	// 第 31 次：落在同一 60 秒长窗内，被 user 长窗拒绝。
	cur = base.Add(31 * time.Second)
	d := l.admit(ctx, 7, "item-last", "1.2.3.4")
	if d.Allowed || d.Scope != "user" || d.WindowSec != 60 || d.Limit != 30 {
		t.Fatalf("31st hit: %+v, want denied by user 30/60s", d)
	}
	// 最早命中在 base，31s 时应等 29s。
	if d.RetryAfter != 29 {
		t.Fatalf("RetryAfter = %d, want 29", d.RetryAfter)
	}
}

// fakeStream302Eval 记录 Lua 调用参数并按预设返回。
type fakeStream302Eval struct {
	calls int
	res   any
	err   error
	keys  []string
	args  []string
}

func (f *fakeStream302Eval) Eval(_ context.Context, _ string, keys []string, args ...string) (any, error) {
	f.calls++
	f.keys = append([]string(nil), keys...)
	f.args = append([]string(nil), args...)
	return f.res, f.err
}

func TestStream302RateLimitRedisPath(t *testing.T) {
	cur := time.Unix(1_700_000_000, 0)
	// 拒绝：Lua 返回 {0, retry, 最坏桶序号(1-based)}，映射回维度信息。
	fake := &fakeStream302Eval{res: []any{int64(0), int64(7), int64(3)}}
	l := newStream302Limiter(testStream302Defaults(), fake)
	l.now = func() time.Time { return cur }
	d := l.admit(context.Background(), 7, "item-a", "1.2.3.4")
	if d.Allowed || d.RetryAfter != 7 || d.Scope != "user_item" || d.WindowSec != 10 || d.Limit != 4 {
		t.Fatalf("redis deny decision = %+v", d)
	}
	if fake.calls != 1 {
		t.Fatalf("calls = %d, want 1", fake.calls)
	}
	// 6 个桶：user×2、user_item×2、ip×2。
	if len(fake.keys) != 6 {
		t.Fatalf("keys = %v, want 6 buckets", fake.keys)
	}
	if fake.keys[0] != "aetrix:s302rl:u:7:10" || fake.keys[1] != "aetrix:s302rl:u:7:60" {
		t.Fatalf("user keys = %v", fake.keys[:2])
	}
	if !strings.HasPrefix(fake.keys[2], "aetrix:s302rl:ui:7:") || !strings.HasSuffix(fake.keys[2], ":10") {
		t.Fatalf("user_item key = %q", fake.keys[2])
	}
	if !strings.HasPrefix(fake.keys[4], "aetrix:s302rl:ip:") || !strings.HasSuffix(fake.keys[4], ":10") {
		t.Fatalf("ip key = %q", fake.keys[4])
	}
	// ARGV: now, member, 然后每桶 window/limit。
	if len(fake.args) != 2+2*6 {
		t.Fatalf("args len = %d, want %d", len(fake.args), 2+2*6)
	}
	if fake.args[0] != "1700000000.000000" || !strings.HasPrefix(fake.args[1], "1700000000.000000:") {
		t.Fatalf("now/member args = %q", fake.args[:2])
	}
	if fake.args[2] != "10" || fake.args[3] != "8" || fake.args[4] != "60" || fake.args[5] != "30" {
		t.Fatalf("window/limit args = %v", fake.args[2:6])
	}
	// Redis 命中结论时不写内存桶。
	if len(l.buckets) != 0 {
		t.Fatalf("redis path touched memory buckets: %d", len(l.buckets))
	}

	// 放行：{1,0,0}。
	fake2 := &fakeStream302Eval{res: []any{int64(1), int64(0), int64(0)}}
	l2 := newStream302Limiter(testStream302Defaults(), fake2)
	l2.now = func() time.Time { return cur }
	if d := l2.admit(context.Background(), 7, "item-a", "1.2.3.4"); !d.Allowed {
		t.Fatalf("redis allow = %+v", d)
	}
	if len(l2.buckets) != 0 {
		t.Fatalf("redis allow touched memory buckets")
	}

	// Redis 故障：回落内存滑窗，仍然生效（不 fail-open）。
	fake3 := &fakeStream302Eval{err: errors.New("redis down")}
	l3 := newStream302Limiter(testStream302Defaults(), fake3)
	l3.now = func() time.Time { return cur }
	for i := 0; i < 4; i++ {
		if d := l3.admit(context.Background(), 7, "item-a", "1.2.3.4"); !d.Allowed {
			t.Fatalf("fallback req %d denied: %+v", i+1, d)
		}
	}
	d = l3.admit(context.Background(), 7, "item-a", "1.2.3.4")
	if d.Allowed || d.Scope != "user_item" || d.RetryAfter != 10 {
		t.Fatalf("fallback 5th = %+v, want denied user_item RetryAfter=10", d)
	}
	if fake3.calls < 5 {
		t.Fatalf("redis fallback calls = %d, want >=5", fake3.calls)
	}
}

func TestStream302RedirectEmits429WithRetryAfterAndLog(t *testing.T) {
	var logBuf bytes.Buffer
	s := &Server{
		log: slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		s7:  &s7Fields{},
	}
	cur := time.Unix(1_700_000_000, 0)
	lim := newStream302Limiter(testStream302Defaults(), nil)
	lim.now = func() time.Time { return cur }
	s.s7.stream302 = lim

	const target = "https://drive.usercontent.google.com/download?id=abc&export=download"
	mkVS := func(uid int64, remote string) *vsCtx {
		req := httptest.NewRequest(http.MethodGet, "/emby/Videos/g1/stream", nil)
		req.RemoteAddr = remote
		return &vsCtx{
			s: s, w: httptest.NewRecorder(), r: req, ctx: context.Background(),
			user: &readapi.User{ID: uid}, it: &readapi.Item{ID: 1, GUID: "g1"},
			tc: &s7TrafficCtx{},
		}
	}

	// 前 4 次：正常 302 下发（Location + no-cache 头保持不变）。
	for i := 0; i < 4; i++ {
		vs := mkVS(42, "1.2.3.4:5555")
		if !vs.redirect302(target) {
			t.Fatalf("req %d should be allowed", i+1)
		}
		rec := vs.w.(*httptest.ResponseRecorder)
		if rec.Code != http.StatusFound {
			t.Fatalf("req %d status = %d, want 302", i+1, rec.Code)
		}
		if got := rec.Header().Get("Location"); got != target {
			t.Fatalf("req %d Location = %q", i+1, got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache, no-store" {
			t.Fatalf("req %d Cache-Control = %q", i+1, got)
		}
	}
	// 第 5 次：429 + Retry-After + X-Error-Code + 清晰 detail，不发 Location。
	vs := mkVS(42, "1.2.3.4:5555")
	if vs.redirect302(target) {
		t.Fatal("5th should be rate limited")
	}
	rec := vs.w.(*httptest.ResponseRecorder)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("5th status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "10" {
		t.Fatalf("Retry-After = %q, want 10", got)
	}
	if got := rec.Header().Get("X-Error-Code"); got != stream302ErrorCode {
		t.Fatalf("X-Error-Code = %q, want %s", got, stream302ErrorCode)
	}
	if got := rec.Header().Get("Location"); got != "" {
		t.Fatalf("rate-limited response must not carry Location, got %q", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var body struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not JSON: %v (%s)", err, rec.Body.String())
	}
	for _, want := range []string{stream302ErrorCode, "每 10 秒最多 4 次", "请 10 秒后再试"} {
		if !strings.Contains(body.Detail, want) {
			t.Fatalf("detail = %q, missing %q", body.Detail, want)
		}
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "stream 302 rate limited") ||
		!strings.Contains(logs, "scope=user_item") ||
		!strings.Contains(logs, "user_id=42") ||
		!strings.Contains(logs, "retry_after=10") {
		t.Fatalf("rate limit log missing fields: %s", logs)
	}
	// 其他用户/其他 IP 不连坐（防误伤）。
	other := mkVS(43, "5.6.7.8:5555")
	if !other.redirect302(target) {
		t.Fatal("other user/ip should still be allowed")
	}
	// 窗口滑出后同用户同条目恢复放行。
	cur = cur.Add(10 * time.Second)
	again := mkVS(42, "1.2.3.4:5555")
	if !again.redirect302(target) {
		t.Fatal("after window slid, same user/item should be allowed again")
	}
	rec = again.w.(*httptest.ResponseRecorder)
	if rec.Code != http.StatusFound {
		t.Fatalf("recovered status = %d, want 302", rec.Code)
	}
}

// 源码钉死：video_stream 的所有 302 出口都必须收口到 vsCtx.redirect302
// （先过 302 风控限流），不得绕过直接调 directRedirect；中继 Range 分片
// （serveMountRelayProc / serveDriveRelayProc / serveFile）不经过该出口，
// 因此不会被 302 窄桶 4/10s 之类的阈值误伤。
func TestVideoStreamAll302GoThroughRateLimitGate(t *testing.T) {
	src, err := os.ReadFile("s7_stream.go")
	if err != nil {
		t.Fatalf("read s7_stream.go: %v", err)
	}
	text := string(src)
	if strings.Contains(text, "directRedirect(") {
		t.Fatal("s7_stream.go 不得绕过 vs.redirect302 直接调用 directRedirect(")
	}
	if n := strings.Count(text, "vs.redirect302("); n != 4 {
		t.Fatalf("vs.redirect302( call sites = %d, want 4（drive fast302 / target url / mount_direct / byos_drive_direct）", n)
	}
	if strings.Count(text, "noteDirectPlay302(") != 0 {
		t.Fatal("s7_stream.go 不得绕过 vs.redirect302 单独记 noteDirectPlay302（须由 redirect302 统一收口）")
	}
	// 中继出字节函数不引用 302 限流器。
	serve, err := os.ReadFile("s7_serve.go")
	if err != nil {
		t.Fatalf("read s7_serve.go: %v", err)
	}
	serveText := string(serve)
	if strings.Contains(serveText, "checkStream302RateLimit(") || strings.Contains(serveText, "stream302") {
		t.Fatal("s7_serve.go 中继/出口层不得耦合 302 风控限流器（仅 302 出口计数）")
	}
}

func strconvItoa(v int) string {
	// 小工具：避免测试文件再引 strconv 只为一处调用（与包内 itoa 同口径）。
	return itoa(v)
}
