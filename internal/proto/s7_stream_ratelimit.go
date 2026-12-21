package proto

// s7_stream_ratelimit.go · 取流 302 下发默认风控限流
//
// 背景：/emby/Videos/{id}/stream 命中 Drive / 挂载直链时，服务端只回
// 一个 302（directRedirect）让客户端去 drive.usercontent.google.com
// 拉流，自身不碰 Drive 下载接口；但 directRedirect 带
// Cache-Control: no-cache, no-store，播放器异常重连、死循环重试或有人
// 拿脚本刷 /stream 时，会不断下发新的 302，把 Google Drive 24 小时
// 配额 / 风控打爆（用户 2026-12-21 拍板「以后默认开」）。
//
// 两层分工：
//   - httpx.APIRateLimits 的 /emby/Videos/ 600 次/分钟/IP 是宽裕兜底，
//     覆盖所有取流请求（含网页软解 mount_relay / drive_relay 的 Range
//     分片），只在极端刷量时触发；
//   - 本文件是 302 专用窄桶：仅在 videoStream 真正要下发 302 的唯一
//     出口 vsCtx.redirect302 计数，中继出字节（serveMountRelayProc /
//     serveDriveRelayProc / serveFile）与网页软解 Range 分片永不经过
//     这里，所以阈值可以收紧到 10 秒 / 分钟级而不误伤正常观影。
//
// 默认阈值（滑窗精确计数，可用环境变量覆盖；单桶设 0 即关闭该桶）：
//
//	维度             10 秒滑窗   60 秒滑窗
//	单用户           8          30
//	单用户+单条目    4          10
//	单 IP            30         120
//
// 正常起播、断流重连、切音轨/字幕（同条目重发 302）、连看切集都远低于
// 上述阈值；异常客户端重连死循环或脚本刷 302 会在数秒内被 429 拦住并
// 带 Retry-After 返回，同时记 Warn 日志便于排查。
//
// 计数后端：Redis 可用时用 ZSET + Lua 做多桶原子滑窗（多实例共享同一份
// 限额）；Redis 未配置或调用失败时回落进程内滑窗（仍然生效，不
// fail-open）。整体默认开启。

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

const (
	stream302ShortWindowSec = 10
	stream302LongWindowSec  = 60
	stream302RedisTimeout   = 500 * time.Millisecond
	stream302MemMaxBuckets  = 50000
	stream302ErrorCode      = "stream_302_rate_limited"
)

// 默认阈值（环境变量未设置时生效）。
const (
	stream302DefUserShort = 8
	stream302DefUserLong  = 30
	stream302DefItemShort = 4
	stream302DefItemLong  = 10
	stream302DefIPShort   = 30
	stream302DefIPLong    = 120
)

// 环境变量键（均支持进程环境 / .env 合并后的进程环境）。
const (
	envStream302Enabled   = "STREAM_302_RATELIMIT_ENABLED"
	envStream302UserShort = "STREAM_302_RL_USER_10S"
	envStream302UserLong  = "STREAM_302_RL_USER_MIN"
	envStream302ItemShort = "STREAM_302_RL_ITEM_10S"
	envStream302ItemLong  = "STREAM_302_RL_ITEM_MIN"
	envStream302IPShort   = "STREAM_302_RL_IP_10S"
	envStream302IPLong    = "STREAM_302_RL_IP_MIN"
)

// stream302Config 是 302 风控限流配置。Enabled 缺省 true（默认开）；
// 各维度限额 0 表示关闭该桶，整组为 0 且 Enabled=true 等同不限流。
type stream302Config struct {
	Enabled   bool
	UserShort int
	UserLong  int
	ItemShort int
	ItemLong  int
	IPShort   int
	IPLong    int
}

// stream302EnabledFromEnv 解析开关：缺省 / 空 / 无法识别的值一律默认
// 开启（用户要求「以后默认开」），只有显式 0/false/no/off 才关闭。
func stream302EnabledFromEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// stream302ConfigFrom 从 getenv 读配置（纯函数，便于单测环境变量口径）。
func stream302ConfigFrom(getenv func(string) string) stream302Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	return stream302Config{
		Enabled:   stream302EnabledFromEnv(getenv(envStream302Enabled)),
		UserShort: envx.Int(getenv(envStream302UserShort), stream302DefUserShort, 0, 1000000),
		UserLong:  envx.Int(getenv(envStream302UserLong), stream302DefUserLong, 0, 1000000),
		ItemShort: envx.Int(getenv(envStream302ItemShort), stream302DefItemShort, 0, 1000000),
		ItemLong:  envx.Int(getenv(envStream302ItemLong), stream302DefItemLong, 0, 1000000),
		IPShort:   envx.Int(getenv(envStream302IPShort), stream302DefIPShort, 0, 1000000),
		IPLong:    envx.Int(getenv(envStream302IPLong), stream302DefIPLong, 0, 1000000),
	}
}

// stream302Eval 是 Redis 计数后端的最小接口（生产实现为
// workers.RedisMini.Eval；单测注入假实现）。
type stream302Eval interface {
	Eval(ctx context.Context, script string, keys []string, args ...string) (any, error)
}

var _ stream302Eval = (*workers.RedisMini)(nil)

// stream302Bucket 是一次 302 判定涉及的一个滑窗桶。
type stream302Bucket struct {
	Key       string // 计数键（含窗口秒数，不同窗口互不串桶）
	Scope     string // user / user_item / ip
	WindowSec int
	Limit     int
}

// stream302Decision 是一次判定结果；Allowed=false 时带最长等待秒数
// 与触发桶信息（用于 Retry-After、错误文案与日志）。
type stream302Decision struct {
	Allowed    bool
	RetryAfter int
	Scope      string
	WindowSec  int
	Limit      int
}

// stream302Limiter 是 302 下发风控限流器：精确滑窗（每个命中记时间戳，
// 滑出窗口即释放额度）。Redis 可用时多实例共享，失败/缺配回落内存。
type stream302Limiter struct {
	cfg   stream302Config
	redis stream302Eval

	mu      sync.Mutex
	buckets map[string][]float64 // 内存滑窗：key -> 升序命中时间戳（秒）

	// now 是时钟注入口（单测用；nil = time.Now）。
	now func() time.Time
}

func newStream302Limiter(cfg stream302Config, redis stream302Eval) *stream302Limiter {
	return &stream302Limiter{
		cfg:     cfg,
		redis:   redis,
		buckets: map[string][]float64{},
		now:     time.Now,
	}
}

func (l *stream302Limiter) clock() time.Time {
	if l != nil && l.now != nil {
		return l.now()
	}
	return time.Now()
}

// stream302BucketsFor 按维度组装本次请求要判定的滑窗桶（上限 0 的桶
// 跳过）。键带维度前缀与哈希，避免把原始 IP / 条目 GUID 直接写进
// Redis 键；user_item 与 ip 两个维度只在标识非空时生效。
func stream302BucketsFor(cfg stream302Config, userID int64, itemKey, ip string) []stream302Bucket {
	if !cfg.Enabled {
		return nil
	}
	uid := strconv.FormatInt(userID, 10)
	out := make([]stream302Bucket, 0, 6)
	add := func(kind, ident, scope string, short, long int) {
		if short > 0 {
			out = append(out, stream302Bucket{
				Key:       "aetrix:s302rl:" + kind + ":" + ident + ":" + strconv.Itoa(stream302ShortWindowSec),
				Scope:     scope,
				WindowSec: stream302ShortWindowSec,
				Limit:     short,
			})
		}
		if long > 0 {
			out = append(out, stream302Bucket{
				Key:       "aetrix:s302rl:" + kind + ":" + ident + ":" + strconv.Itoa(stream302LongWindowSec),
				Scope:     scope,
				WindowSec: stream302LongWindowSec,
				Limit:     long,
			})
		}
	}
	add("u", uid, "user", cfg.UserShort, cfg.UserLong)
	if itemKey = strings.TrimSpace(itemKey); itemKey != "" {
		add("ui", uid+":"+paceDigest(itemKey, 16), "user_item", cfg.ItemShort, cfg.ItemLong)
	}
	if ip = strings.TrimSpace(ip); ip != "" && ip != "unknown" {
		add("ip", paceDigest(ip, 16), "ip", cfg.IPShort, cfg.IPLong)
	}
	return out
}

// admit 判定一次 302 下发是否放行；放行时落一条命中记录（各桶同时记）。
func (l *stream302Limiter) admit(ctx context.Context, userID int64, itemKey, ip string) stream302Decision {
	if l == nil {
		return stream302Decision{Allowed: true}
	}
	specs := stream302BucketsFor(l.cfg, userID, itemKey, ip)
	if len(specs) == 0 {
		return stream302Decision{Allowed: true}
	}
	now := l.clock()
	nowSec := float64(now.UnixNano()) / 1e9
	if l.redis != nil {
		if d, decided := l.admitRedis(ctx, specs, nowSec); decided {
			return d
		}
	}
	return l.admitMemory(specs, nowSec)
}

// stream302SlidingWindowLua 是 Redis 多桶滑窗原子判定：
//   - KEYS[i] 是第 i 个桶的 ZSET；
//   - ARGV[1]=now(秒), ARGV[2]=本次请求唯一成员, 之后每桶两参：
//     window 秒、limit 次；
//   - 先全部桶剪枝 + 判限额（任一桶已满即拒，返回最长等待与桶序号
//     供上层报出维度），全部通过才把所有桶一起记入本次命中，避免
//     被拒请求反过来续期封锁（拒绝不计数）。
const stream302SlidingWindowLua = `
local now = tonumber(ARGV[1])
local member = ARGV[2]
local retry = 0
local worst = 0
for i = 1, #KEYS do
  local window = tonumber(ARGV[3 + (i - 1) * 2])
  local limit = tonumber(ARGV[4 + (i - 1) * 2])
  redis.call('ZREMRANGEBYSCORE', KEYS[i], '-inf', now - window)
  if redis.call('ZCARD', KEYS[i]) >= limit then
    local wait = window
    local oldest = redis.call('ZRANGE', KEYS[i], 0, 0, 'WITHSCORES')
    if oldest[2] ~= nil then
      wait = tonumber(oldest[2]) + window - now
    end
    if wait > window then wait = window end
    wait = math.ceil(wait)
    if wait < 1 then wait = 1 end
    if wait > retry then
      retry = wait
      worst = i
    end
  end
end
if retry > 0 then
  return {0, retry, worst}
end
for i = 1, #KEYS do
  local window = tonumber(ARGV[3 + (i - 1) * 2])
  redis.call('ZADD', KEYS[i], now, member)
  redis.call('EXPIRE', KEYS[i], math.ceil(window) + 5)
end
return {1, 0, 0}
`

// admitRedis 走 Redis 多桶原子滑窗。decided=false 表示 Redis 异常/回复
// 不合法，交由内存滑窗继续判定（仍生效）。
func (l *stream302Limiter) admitRedis(ctx context.Context, specs []stream302Bucket, nowSec float64) (stream302Decision, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, stream302RedisTimeout)
	defer cancel()
	keys := make([]string, len(specs))
	args := make([]string, 0, 2+2*len(specs))
	nowStr := strconv.FormatFloat(nowSec, 'f', 6, 64)
	// 成员必须唯一：同一微秒的并发请求不能互相覆盖 ZSET 排行。
	args = append(args, nowStr, nowStr+":"+tokenHex(4))
	for i, b := range specs {
		keys[i] = b.Key
		args = append(args, strconv.Itoa(b.WindowSec), strconv.Itoa(b.Limit))
	}
	res, err := l.redis.Eval(cctx, stream302SlidingWindowLua, keys, args...)
	if err != nil {
		return stream302Decision{}, false
	}
	arr, ok := res.([]any)
	if !ok || len(arr) < 3 {
		return stream302Decision{}, false
	}
	allowedN, _ := arr[0].(int64)
	if allowedN == 1 {
		return stream302Decision{Allowed: true}, true
	}
	retryN, _ := arr[1].(int64)
	worstN, _ := arr[2].(int64)
	if retryN < 1 {
		retryN = 1
	}
	idx := int(worstN) - 1
	if idx < 0 || idx >= len(specs) {
		idx = 0
	}
	b := specs[idx]
	return stream302Decision{
		Allowed:    false,
		RetryAfter: int(retryN),
		Scope:      b.Scope,
		WindowSec:  b.WindowSec,
		Limit:      b.Limit,
	}, true
}

// admitMemory 是进程内精确滑窗（Redis 缺配/故障时的回落，语义与 Lua
// 一致：多桶全过才一起记入，被拒不计数）。条目上限由 gcLocked 兜底。
func (l *stream302Limiter) admitMemory(specs []stream302Bucket, now float64) stream302Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string][]float64{}
	}
	var worst *stream302Bucket
	retry := 0
	for i := range specs {
		b := specs[i]
		hits := l.buckets[b.Key]
		cutoff := now - float64(b.WindowSec)
		k := 0
		for k < len(hits) && hits[k] <= cutoff {
			k++
		}
		if k > 0 {
			hits = hits[k:]
		}
		if len(hits) == 0 {
			delete(l.buckets, b.Key)
		} else {
			l.buckets[b.Key] = hits
		}
		if len(hits) >= b.Limit {
			wait := int(math.Ceil(hits[0] + float64(b.WindowSec) - now))
			if wait < 1 {
				wait = 1
			}
			if worst == nil || wait > retry {
				retry = wait
				bc := b
				worst = &bc
			}
		}
	}
	if worst != nil {
		return stream302Decision{
			Allowed:    false,
			RetryAfter: retry,
			Scope:      worst.Scope,
			WindowSec:  worst.WindowSec,
			Limit:      worst.Limit,
		}
	}
	for _, b := range specs {
		l.buckets[b.Key] = append(l.buckets[b.Key], now)
	}
	l.gcLocked(now)
	return stream302Decision{Allowed: true}
}

// gcLocked 在桶数超上限时清理过期桶（最长时间窗外无命中），仍超则
// 随机淘汰到上限一半，保证内存有界（调用方已持锁）。
func (l *stream302Limiter) gcLocked(now float64) {
	if len(l.buckets) <= stream302MemMaxBuckets {
		return
	}
	maxAge := float64(stream302LongWindowSec)
	for k, hits := range l.buckets {
		if len(hits) == 0 || hits[len(hits)-1] <= now-maxAge {
			delete(l.buckets, k)
		}
	}
	for k := range l.buckets {
		if len(l.buckets) <= stream302MemMaxBuckets/2 {
			break
		}
		delete(l.buckets, k)
	}
}

func stream302ScopeLabel(scope string) string {
	switch scope {
	case "user":
		return "单用户"
	case "user_item":
		return "单用户单条目"
	case "ip":
		return "单 IP"
	default:
		return "取流"
	}
}

// stream302ClientIP 取限流用客户端 IP：cfg 正常时沿用 realClientIP 口径
// （信任代理后取 XFF/X-Real-IP）；极简测试 Server（cfg 为空）回落直连地址。
func (s *Server) stream302ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if s.cfg != nil {
		return s.realClientIP(r)
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

// checkStream302RateLimit 在 302 下发前做风控判定：放行回 nil；超限回
// 规范 429（Retry-After / X-Error-Code + 清晰 detail）并记 Warn 日志。
func (s *Server) checkStream302RateLimit(ctx context.Context, r *http.Request, user *readapi.User, it *readapi.Item) *s7HTTPError {
	if s == nil || s.s7 == nil || s.s7.stream302 == nil {
		return nil
	}
	var uid int64
	if user != nil {
		uid = user.ID
	}
	itemKey := ""
	if it != nil {
		itemKey = strings.TrimSpace(it.GUID)
		if itemKey == "" {
			itemKey = strconv.FormatInt(it.ID, 10)
		}
	}
	ip := s.stream302ClientIP(r)
	d := s.s7.stream302.admit(ctx, uid, itemKey, ip)
	if d.Allowed {
		return nil
	}
	retry := d.RetryAfter
	if retry < 1 {
		retry = 1
	}
	detail := fmt.Sprintf("%s: 取流 302 下发过于频繁（%s每 %d 秒最多 %d 次），请 %d 秒后再试",
		stream302ErrorCode, stream302ScopeLabel(d.Scope), d.WindowSec, d.Limit, retry)
	log := s.log
	if log == nil {
		log = slog.Default()
	}
	log.Warn("stream 302 rate limited",
		"scope", d.Scope, "user_id", uid, "item", itemKey, "ip", ip,
		"limit", d.Limit, "window_sec", d.WindowSec, "retry_after", retry)
	return &s7HTTPError{
		Status: http.StatusTooManyRequests,
		Detail: detail,
		Headers: map[string]string{
			"Retry-After":  strconv.Itoa(retry),
			"X-Error-Code": stream302ErrorCode,
		},
	}
}

// redirect302 是 video_stream 所有 302 出口（drive_direct / mount_direct /
// byos_drive_direct）的唯一收口：先过 302 风控限流，放行才记 302 指标并
// 写响应；被限流时写 429 并返回 false。只有真正要下发 302 的请求才会
// 调到这里——中继出字节（serveMountRelayProc / serveDriveRelayProc /
// serveFile）与网页软解 Range 分片不经过本函数，不占 302 窄桶额度。
func (vs *vsCtx) redirect302(targetURL string) bool {
	if herr := vs.s.checkStream302RateLimit(vs.ctx, vs.r, vs.user, vs.it); herr != nil {
		vs.fail(herr)
		return false
	}
	vs.s.noteDirectPlay302(vs.tc)
	directRedirect(vs.w, targetURL)
	return true
}
