package httpx

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// ratelimit.go 是 Python 网关限流的 Go 移植，规则与判定收敛一份：
//   - 规则表 backend/ratelimit.py 的 API_RATE_LIMITS（EM 与 EA 共用，
//     改限额只改一处——本文件即 Go 侧的那一处）；
//   - 检查逻辑 backend/main.py 的 rate_limit_middleware +
//     _check_rate_limit 与 emby_api/asgi_middleware.py 的
//     EaRateLimitMiddleware + _ea_check_limit（两者除计数键的 ea
//     命名空间外完全一致）；
//   - 计数 backend/database.py 的 rate_limit_incr：Redis 固定窗口
//     （分钟窗、INCR、首次 EXPIRE 70 秒），Redis 故障回落进程内
//     计数（memory_rate_incr），Redis 未启用回 None＝不限流；
//   - 客户端 IP 与认证档判定分别收敛 webauth.ClientIP 与
//     webauth.ResolveUserID（与 Python 收敛 ratelimit.get_client_ip /
//     is_authenticated_request 同构），由装配层注入。
//
// 与登录失败锁定（webauth/limit.go）的分工：本中间件数的是**请求
// 总数**（固定窗口频率闸，防刷接口/爬数据/批量撞库）；失败锁定数的
// 是**登录失败次数**（账号＋IP 双维度，达阈临时锁定）。两套机制
// 独立运行、互不替代——限流放行的请求仍可能被失败锁定拦下，
// 被限流拦下的请求不进失败计数。
//
// 适用面（两 app 一致）：路径以 /api/、/emby/、/Users/、/Videos/ 开头才进
// 检查（起播预热的裸 /Items/ 形态经归一后同样进专用桶，见
// CanonicalRateLimitPath）；命中规则表第一条匹配前缀定档，限额 0
// ＝不限流直接放行。

// RateLimitRule 是一条限流规则（路径前缀, 未认证/分钟, 认证/分钟）。
type RateLimitRule struct {
	Prefix     string
	AnonPerMin int64
	AuthPerMin int64
}

// APIRateLimits 对齐 ratelimit.API_RATE_LIMITS 原表（含其注释要点），并
// 额外加入一条 Go 侧默认兜底 /emby/Videos/（用户 2026-12-21 拍板「以后
// 默认开」，Python 原表尚未列，见该行注释）：
// 登录专档必须是真实路由；公开/认证前置路径拆独立桶，避免注册链路
// 被通用桶连坐；Emby 登录四条路径先经 CanonicalRateLimitPath 归一
// 共用同一桶，不为小写别名单开条目（另开＝另建桶、限额翻倍）。
var APIRateLimits = []RateLimitRule{
	{"/api/health", 0, 0},                      // 健康检查：不限流
	{"/emby/Users/AuthenticateByName", 15, 15}, // Emby 客户端登录：15 次/IP/分钟
	// Go 侧取流默认兜底（用户 2026-12-21 拍板「以后默认开」，Python 原表
	// 尚未列此项）：/emby/Videos/ 下全部请求按 IP 600 次/分钟兜底。取
	// 宽裕值不误伤网页软解中继的 4MiB Range 分片（约 30 次/分钟，多路
	// 并发与拖拽也远低于 600）；302 下发的严格窄桶（只数 302、不数中继
	// 分片）在 proto 的 s7_stream_ratelimit.go。Emby 客户端带
	// X-Emby-Token/api_key 不是 Bearer JWT，会落本表 anon 档，故两档同值。
	{"/emby/Videos/", 600, 600},
	// 起播预热专用桶（2027-01-01 D 单 P2）：预热路由
	// /Items/{item_id}/PlaybackPrewarm 此前不匹配任一规则、完全
	// 不限流，登录用户换不同条目即可无限打同步段（可见性/门禁/
	// 目标集与下一集定位的 SQL，去重只挡同条目）。归一到固定
	// 前缀后按 IP 封顶：未认证档 30 次/分钟、认证档 60 次/分钟。
	// 前端带 X-Emby-Token（不计认证档）实际走 30 档——详情打开
	// 一次一发，30 次/分钟留足正常翻详情；超限回 429 前端静默
	// 失败、点播走原冷路径，不挡详情。数值可调：只改本行两档，
	// 若正常用户翻详情误伤先抬未认证档。
	{PlaybackPrewarmRateLimitPrefix, 30, 60},
	{"/api/user/auth/login", 10, 10},  // 用户登录：10 次/IP/分钟
	{"/api/admin/auth/login", 10, 10}, // 管理员登录：10 次/IP/分钟
	{"/api/user/auth/", 60, 300},      // 认证前置：注册配置/注册/刷新令牌
	{"/api/site/", 120, 600},          // 站点公开信息
	{"/api/admin/", 60, 300},          // 管理接口
	{"/api/", 120, 600},               // 普通 API
}

// EmbyLoginRateLimitPrefix 是 Emby 登录的规范限流键前缀（四条路由
// 有无 /emby 前缀 × 大小写共用它）。
const EmbyLoginRateLimitPrefix = "/emby/Users/AuthenticateByName"

// PlaybackPrewarmRateLimitPrefix 是起播预热的规范限流键前缀：
// 路由带条目 id 段，前缀规则匹配不上，须先把
// /emby/Items/{id}/PlaybackPrewarm 与裸 /Items/{id}/PlaybackPrewarm
// （含固定段小写形态、尾斜杠）归一到这个固定前缀，不同条目
// 共用同一专用桶，不许靠换条目/换前缀/换大小写绕开封顶。
const PlaybackPrewarmRateLimitPrefix = "/emby/Items/PlaybackPrewarm"

// CanonicalRateLimitPath 对齐 ratelimit.canonical_rate_limit_path：
// 只认登录路径本身的全等（大小写不敏感），其它路径原样返回；
// 尾巴带额外段的路径不归一（路由上本就 404，不进登录桶）。
// Go 侧另加两条：裸 /Videos/ 取流路由（proto both 注册）归一到
// /emby/Videos/，与带前缀形态共用同一 600 次/分钟兜底桶，不许靠
// 换前缀把限额翻倍；起播预热两形态归一到专用桶前缀（见
// PlaybackPrewarmRateLimitPrefix），条目 id 段不进计数键。
func CanonicalRateLimitPath(path string) string {
	switch strings.ToLower(path) {
	case "/emby/users/authenticatebyname", "/users/authenticatebyname":
		return EmbyLoginRateLimitPrefix
	}
	if strings.HasPrefix(path, "/Videos/") {
		return "/emby" + path
	}
	if isPlaybackPrewarmPath(path) {
		return PlaybackPrewarmRateLimitPrefix
	}
	return path
}

// isPlaybackPrewarmPath 判定路径是否为起播预热路由形态：
// [/emby]/Items/{非空 id}/PlaybackPrewarm，固定段大小写不敏感
// （入口固定段折叠在限流之后，小写形态同样能路由到 handler，
// 限流不能漏），尾斜杠容忍（handler 入口去尾斜杠）；多段/空 id
// 不认（路由上本就 404，不进预热桶）。
func isPlaybackPrewarmPath(path string) bool {
	seg := strings.Split(strings.ToLower(strings.TrimRight(path, "/")), "/")
	// seg[0] 恒为空串（路径以 / 开头）。
	switch len(seg) {
	case 4: // /Items/{id}/PlaybackPrewarm
		return seg[1] == "items" && seg[2] != "" && seg[3] == "playbackprewarm"
	case 5: // /emby/Items/{id}/PlaybackPrewarm
		return seg[1] == "emby" && seg[2] == "items" && seg[3] != "" &&
			seg[4] == "playbackprewarm"
	}
	return false
}

// IsAuthenticatedRequest 对齐 ratelimit.is_authenticated_request：
// 只认合法的 access JWT（验签），不只看头在不在——验签失败一律
// false（fail-closed 降档）。无 scheme 时把整个 Authorization 头
// 当 token；X-Emby-Token 等 Emby 凭据不计入认证档（与 Python 一致）。
func IsAuthenticatedRequest(secret []byte, r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth == "" {
		return false
	}
	token := auth
	if i := strings.IndexAny(auth, " \t"); i >= 0 && strings.EqualFold(auth[:i], "bearer") {
		token = strings.TrimSpace(auth[i+1:])
	}
	if token == "" {
		return false
	}
	_, ok := webauth.ResolveUserID(secret, token)
	return ok
}

// RateLimitIncr 是计数后端（生产实现为 workers.RedisMini.Incr）。
type RateLimitIncr interface {
	Incr(ctx context.Context, key string, ttlSeconds int) (int64, error)
}

const rateLimitMemMaxKeys = 20000 // 对齐 database._MEM_COUNTER_MAX

type rateLimitMemEntry struct {
	count     int64
	expiresAt time.Time
}

// RateLimitStore 对齐 database.rate_limit_incr 的三态语义：
//   - Redis 未启用（enabled=false）→ 恒 (0, false)＝不限流；
//   - Redis 计数成功 → (count, true)；
//   - Redis 计数出错 → 回落进程内计数（memory_rate_incr 的移植：
//     INCR + TTL 窗口、条目上限 20000、满时先清过期再 FIFO 淘汰）。
type RateLimitStore struct {
	enabled bool
	incr    RateLimitIncr

	mu  sync.Mutex
	mem map[string]*rateLimitMemEntry
	now func() time.Time
}

// NewRateLimitStore 构造计数存储。enabled 对齐 REDIS_ENABLED：
// 未启用时 incr 可为 nil。incr 为 nil 且 enabled 时恒走进程内回落
// （等价于 Python Redis 客户端不可用但 REDIS_ENABLED 开的形态）。
func NewRateLimitStore(enabled bool, incr RateLimitIncr) *RateLimitStore {
	return &RateLimitStore{
		enabled: enabled,
		incr:    incr,
		mem:     make(map[string]*rateLimitMemEntry),
		now:     time.Now,
	}
}

// Count 计数一次并返回当前窗口计数；ok=false 表示不限流（不计数）。
func (s *RateLimitStore) Count(ctx context.Context, key string) (int64, bool) {
	if s == nil || !s.enabled {
		return 0, false
	}
	if s.incr != nil {
		if n, err := s.incr.Incr(ctx, key, 70); err == nil {
			return n, true
		}
	}
	return s.memIncr(key, 70), true
}

// NewRateLimitStoreFromConfig 按 Python 的启用口径装配计数存储
// （三服务共用一份装配）：enabledRaw 是 REDIS_ENABLED 原文，只有
// "true"（大小写不敏感）才启用；redisURL 是 REDIS_URL 原文，空时
// 回落 redis://localhost:6379/0（database.redis_client 的缺省）。
// URL 非法时 incr 为 nil（启用态下恒走进程内回落）。
func NewRateLimitStoreFromConfig(enabledRaw, redisURL string) *RateLimitStore {
	enabled := strings.EqualFold(strings.TrimSpace(enabledRaw), "true")
	var incr RateLimitIncr
	if enabled {
		raw := strings.TrimSpace(redisURL)
		if raw == "" {
			raw = "redis://localhost:6379/0"
		}
		if rm, err := workers.RedisFromURL(raw); err == nil && rm != nil {
			incr = rm
		}
	}
	return NewRateLimitStore(enabled, incr)
}

// memIncr 是 database.memory_rate_incr 的移植（进程内 INCR+EXPIRE）。
func (s *RateLimitStore) memIncr(key string, ttlSeconds int) int64 {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.mem[key]
	if !ok || !entry.expiresAt.After(now) {
		if len(s.mem) >= rateLimitMemMaxKeys {
			for k, e := range s.mem {
				if !e.expiresAt.After(now) {
					delete(s.mem, k)
				}
			}
			for k := range s.mem {
				if len(s.mem) < rateLimitMemMaxKeys {
					break
				}
				delete(s.mem, k)
			}
		}
		entry = &rateLimitMemEntry{expiresAt: now.Add(time.Duration(ttlSeconds) * time.Second)}
		s.mem[key] = entry
	}
	entry.count++
	return entry.count
}

// RateLimitOptions 是限流中间件的装配参数（由各服务注入既有口径）。
type RateLimitOptions struct {
	// Namespace 是计数键命名空间：门户（biz）为空（键形
	// ratelimit:<ip>:...），EA 面（proto/readapi）为 "ea"
	// （ratelimit:ea:<ip>:...），对齐两处 Python 的键形差异。
	Namespace string
	// ClientIP 取真实客户端 IP（各服务既有实现，与
	// ratelimit.get_client_ip 同口径）。
	ClientIP func(*http.Request) string
	// IsAuthenticated 判认证档（IsAuthenticatedRequest 的装配闭包）。
	IsAuthenticated func(*http.Request) bool
	// OnCheck 是命中非零限额规则后、计数前调用的钩子（可空）。
	// EM 的 _check_rate_limit 在此处顺手打前台活跃点
	// （foreground_activity.note_redis），biz 装配时注入；
	// EA 的 _ea_check_limit 无此打点，proto/readapi 不注入。
	OnCheck func(ctx context.Context)
	// Now 是时钟注入口（测试用；nil = time.Now）。
	Now func() time.Time
}

// RateLimit 是全站统一网关限流中间件。
func RateLimit(store *RateLimitStore, opts RateLimitOptions, next http.Handler) http.Handler {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/emby/") &&
			!strings.HasPrefix(path, "/Users/") && !strings.HasPrefix(path, "/Videos/") &&
			CanonicalRateLimitPath(path) != PlaybackPrewarmRateLimitPrefix {
			// 起播预热裸 /Items/ 形态不在前缀适用面内，靠归一
			// 判定放进检查；其余裸路径仍不计数直接放行。
			next.ServeHTTP(w, r)
			return
		}
		if allowed, reason := checkRateLimit(store, opts, nowFn, r); !allowed {
			writeRateLimited(w, reason)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// checkRateLimit 对齐 _check_rate_limit / _ea_check_limit：
// 归一路径 → 第一条匹配规则定档 → 计数 → 超限回 (false, 原因)。
// 计数层未启用一律放行（Python rate_limit_incr 回 None 的口径）；
// 计数本身抛错在 Store 内已降级，不会到这里。
func checkRateLimit(store *RateLimitStore, opts RateLimitOptions, nowFn func() time.Time, r *http.Request) (bool, string) {
	path := CanonicalRateLimitPath(r.URL.Path)
	for _, rule := range APIRateLimits {
		if !strings.HasPrefix(path, rule.Prefix) {
			continue
		}
		authenticated := opts.IsAuthenticated != nil && opts.IsAuthenticated(r)
		limit := rule.AnonPerMin
		authTag := "anon"
		if authenticated {
			limit = rule.AuthPerMin
			authTag = "auth"
		}
		if limit == 0 {
			return true, ""
		}
		// EM 口径：命中非零规则后、计数前顺手打前台活跃点
		// （_check_rate_limit 内的 _fg.note_redis 调用点）；健康检查
		// （limit==0）已在上面提前返回，不打点。
		if opts.OnCheck != nil {
			opts.OnCheck(r.Context())
		}
		ip := ""
		if opts.ClientIP != nil {
			ip = opts.ClientIP(r)
		}
		window := nowFn().Unix() / 60
		key := "ratelimit:"
		if opts.Namespace != "" {
			key += opts.Namespace + ":"
		}
		key += ip + ":" + rule.Prefix + ":" + authTag + ":" + strconv.FormatInt(window, 10)
		count, ok := store.Count(r.Context(), key)
		if !ok {
			return true, ""
		}
		if count > limit {
			return false, rateLimitReason(limit)
		}
		return true, ""
	}
	return true, ""
}

// rateLimitReason 对齐 Python 的超限原因文案。
func rateLimitReason(limit int64) string {
	return "每分钟最多 " + strconv.FormatInt(limit, 10) + " 次"
}

// writeRateLimited 回 Python 同形 429（两 app 一致）：
// {"error": "请求太频繁，请稍后再试", "reason": ...} + Retry-After: 60。
func writeRateLimited(w http.ResponseWriter, reason string) {
	body, _ := json.Marshal(map[string]string{
		"error":  "请求太频繁，请稍后再试",
		"reason": reason,
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "60")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(body)
}
