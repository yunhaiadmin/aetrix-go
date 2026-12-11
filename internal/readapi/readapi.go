// Package readapi 是定格清单【第 2 步：图片与只读高频接口】的 Go 实现。
//
// 行为规格见 docs/go-migration/readapi-spec.md：与 cedar-stack 现行
// Python 实现（EA 面 Emby 协议只读端点 + 图片下发）逐项对齐，不一致
// 即 bug。本包自身的只读面 handler 不执行任何写 SQL；Python 侧的写
// 副作用（热搜计数、预热、图片落盘/修复入队）一律跳过，偏差清单见
// 规格 §16。第 5 步 S6 起，本包另承载全保真鉴权（auth_full.go：
// get_emby_user 的唯一实现，含 Python 原有的 last_used_at 节流写与
// touch_device 写副作用），经 bridge 供协议面使用——只读面 handler
// 自身仍走 requireUser 的只读口径，两者不混。
package readapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/liuzl/gocc"
	"github.com/yunhaiadmin/aetrix-go/internal/singleflight"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/dedup"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/libsettings"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// identityClauseSQL 是 identity_gate.identity_clause 的物化列口径。
// 单源在 internal/dedup（IdentityClauseSQL），此处只留别名。
const identityClauseSQL = dedup.IdentityClauseSQL

// httpError 对齐 FastAPI HTTPException：{"detail": ...}。
type httpError struct {
	status int
	detail string
}

func (e *httpError) Error() string { return e.detail }

func errNotFound(detail string) *httpError {
	if detail == "" {
		detail = "Not found"
	}
	return &httpError{status: 404, detail: detail}
}

// Server 是只读服务主体。
type Server struct {
	store  *store
	cfg    *config.Config
	secret []byte // play_sign 密钥（面板 SECRET_KEY，与 Python 同源）

	serverID string

	// 结构化日志（审计 4a：缺省 slog.Default()，带 service=readapi，
	// 与 internal/workers 的口径一致）。
	log *slog.Logger

	// 进程级开关（原包级可变全局，见审计 7a：New() 写入、多实例/
	// 并行测试下互相覆盖；收进结构体后各 Server 实例独立）。
	softDelete bool // MEDIA_SOFT_DELETE
	gateShelf  bool // IDENTITY_SHELF_GATE
	gatePhase2 bool // IDENTITY_SHELF_PHASE2_ENABLED（须与总门同开）
	gatePhase3 bool // IDENTITY_SHELF_PHASE3_ENABLED（须与总门同开）
	// 剧集投影读法（items_projection.go）：projLibs 是
	// READAPI_PROJECTION_LIBRARIES 的库 id 白名单（空 = 全关），
	// projMaxStaleSec 是 ITEM_SORT_PROJECTION_MAX_STALE_SEC
	//（与 biz/工人同键同口径）。
	projLibs        map[int64]bool
	projMaxStaleSec int
	// 繁简转换（原包级函数变量，由 New 按 gocc 可用性装配；不可用
	// 时为恒等函数，与 Python 缺 zhconv 时的退化口径一致）。
	toSimplified  func(string) string
	toTraditional func(string) string
	// 缩略图变体生成并发控制（原包级懒初始化全局）。
	thumbSem   chan struct{}
	thumbLocks sync.Map // target path -> *sync.Mutex
	jwtSecret  string   // JWT 验签密钥：JWT_SECRET_KEY，缺省回落 SECRET_KEY（审计 7b）

	anonLimiter *ipLimiter
	thumbCache  *memLRU
	// proxyClient 供 proxyRemoteImage 复用（审计 8a）：不自动跟随重定向，
	// 逐跳 Location 由调用方拿回后经 verifyOutboundURL 再校验。
	proxyClient *http.Client

	// 第 2 步强化进程内缓存（规格 §20.2）：仅 Views 面的「贵且稳」
	// 聚合——每库条目计数、动态/虚拟库派生封面、库最早入库时间。
	libCounts   *ttlMap[int64, int64]
	libCovers   *ttlMap[int64, derivedCover]
	facetCovers *ttlMap[string, facetCover]
	facetLogos  *ttlMap[string, map[string]string]
	libEarliest *ttlMap[int64, *time.Time]

	// facetCoverBatch 合并并发的 facet 封面冷重建（批 2 /Studios
	// 100 倍）：同一 kind 的批量查询只跑一份，其余调用方等同一
	// 份结果；facetCoverBatchRuns 计实际执行次数（观测用）。
	facetCoverBatch     singleflight.Group
	facetCoverBatchRuns atomic.Int64

	// libClass 是媒体库设置的片库主题分类器（internal/libsettings，
	// 零值可用、进程内缓存），Views 的设置应用面使用。
	libClass libsettings.Classifier

	// ---- 第 5 步 S6 全保真鉴权（auth_full.go） ----
	// tokenTouchSeconds 是 EMBY_TOKEN_TOUCH_SECONDS（env_float，
	// 默认 60）：last_used_at 节流写间隔，进程启动时定格（对齐
	// Python 模块导入期读 env）。
	tokenTouchSeconds float64
	// tokenTTLdays 是 EMBY_TOKEN_TTL_DAYS（默认 30，<1 钳 1）：
	// 新签发令牌的默认有效期天数，同样启动定格。
	tokenTTLdays int
	// authCache 是令牌校验 5 秒正结论缓存（强化，DV-33）。
	authCache *authPosCache
	// revokedJTI / revokedFam 是 JWT 吊销肯定结论缓存
	// （security.py 的进程内缓存同口径）。
	revokedJTI *revokedSet
	revokedFam *revokedSet
	// validator 是 JWT 校验的唯一实现（internal/webauth，S2 收敛；
	// 吊销集与上面两字段同体）。
	validator *webauth.Validator
}

// phase2On / phase3On 对齐 identity_gate 的组合判定。
func (s *Server) phase2On() bool { return s.gateShelf && s.gatePhase2 }
func (s *Server) phase3On() bool { return s.gateShelf && s.gatePhase3 }

// envFloat 对齐 emby_server/env_util.env_float：去空白后按
// float 解析，空/非法回默认（nan/inf 按 Python float() 原样接受）。
func envFloat(cfg *config.Config, name string, def float64) float64 {
	raw := strings.TrimSpace(cfg.Get(name, ""))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	return v
}

// envIntLoose 对齐 play_sign 的 TOKEN_TTL_DAYS 读法：int(os.getenv)
// 解析失败回默认（Python int() 允许数字间下划线，先剥下划线重试）。
func envIntLoose(cfg *config.Config, name string, def int) int {
	raw := strings.TrimSpace(cfg.Get(name, ""))
	if raw == "" {
		return def
	}
	if v, err := strconv.Atoi(raw); err == nil {
		return v
	}
	if v, err := strconv.Atoi(strings.ReplaceAll(raw, "_", "")); err == nil {
		return v
	}
	return def
}

// envInt 对齐 identity_gate 的 env 钳制读法：解析失败回默认，钳 [lo,hi]。
func envInt(cfg *config.Config, name string, def, lo, hi int) int {
	raw := strings.TrimSpace(cfg.Get(name, ""))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// envFlagDefault 对齐 MEDIA_SOFT_DELETE 等 env 真值读法（缺省由参数给）。
func envFlag(cfg *config.Config, name string, def bool) bool {
	raw := strings.TrimSpace(cfg.Get(name, ""))
	if raw == "" {
		return def
	}
	return truthy(raw)
}

// New 构建只读服务。pool 由调用方按 DATABASE_URL 建好（只读使用）。
func New(pool *pgxpool.Pool, cfg *config.Config) *Server {
	softDelete := envFlag(cfg, "MEDIA_SOFT_DELETE", true)

	// 繁简转换缺省为恒等函数（gocc 装不上时保持该退化口径）。
	toSimplified := func(s string) string { return s }
	toTraditional := func(s string) string { return s }

	jwtSecret := strings.TrimSpace(cfg.Get("JWT_SECRET_KEY", ""))
	if jwtSecret == "" {
		jwtSecret = strings.TrimSpace(cfg.Get("SECRET_KEY", ""))
	}

	// 繁简转换装配（zhconv 的 Go 等价 gocc/OpenCC）：装不上保持恒等
	// 退化（与 Python 缺 zhconv 时同口径）。
	if cc, err := gocc.New("t2s"); err == nil {
		toSimplified = func(s string) string {
			out, err := cc.Convert(s)
			if err != nil {
				return s
			}
			return out
		}
	}
	if cc, err := gocc.New("s2t"); err == nil {
		toTraditional = func(s string) string {
			out, err := cc.Convert(s)
			if err != nil {
				return s
			}
			return out
		}
	}

	sid := strings.TrimSpace(cfg.Get("EMBY_SERVER_ID", ""))
	if sid == "" {
		sid = "aetrix-emby-server"
	}
	tokenTTLdays := envIntLoose(cfg, "EMBY_TOKEN_TTL_DAYS", 30)
	if tokenTTLdays < 1 {
		tokenTTLdays = 1
	}
	srv := &Server{
		log:             slog.Default(),
		store:           newStore(pool, softDelete),
		softDelete:      softDelete,
		gateShelf:       envInt(cfg, "IDENTITY_SHELF_GATE", 1, 0, 1) == 1,
		gatePhase2:      envInt(cfg, "IDENTITY_SHELF_PHASE2_ENABLED", 1, 0, 1) == 1,
		gatePhase3:      envInt(cfg, "IDENTITY_SHELF_PHASE3_ENABLED", 1, 0, 1) == 1,
		projLibs:        parseProjectionLibraries(cfg.Get("READAPI_PROJECTION_LIBRARIES", "")),
		projMaxStaleSec: envInt(cfg, "ITEM_SORT_PROJECTION_MAX_STALE_SEC", 900, 60, 86400),
		toSimplified:    toSimplified,
		toTraditional:   toTraditional,
		thumbSem:        make(chan struct{}, envInt(cfg, "EMBY_THUMB_CONCURRENCY", 4, 1, 1<<30)),
		jwtSecret:       jwtSecret,
		cfg:             cfg,
		secret:          []byte(cfg.Get("SECRET_KEY", "")),
		serverID:        sid,
		anonLimiter:     newIPLimiter(),
		thumbCache:      newMemLRU(32 << 20),
		proxyClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		libCounts:   newTTLMap[int64, int64](libCountTTL),
		libCovers:   newTTLMap[int64, derivedCover](libCoverTTL),
		facetCovers: newTTLMap[string, facetCover](libCoverTTL),
		facetLogos:  newTTLMap[string, map[string]string](libCoverTTL),
		libEarliest: newTTLMap[int64, *time.Time](libEarliestTTL),

		tokenTouchSeconds: envFloat(cfg, "EMBY_TOKEN_TOUCH_SECONDS", 60),
		tokenTTLdays:      tokenTTLdays,
		authCache:         newAuthPosCache(),
		revokedJTI:        newRevokedSet(),
		revokedFam:        newRevokedSet(),
	}
	srv.validator = &webauth.Validator{
		Secret:     srv.secret,
		Pool:       pool,
		Log:        srv.log,
		RevokedJTI: srv.revokedJTI,
		RevokedFam: srv.revokedFam,
	}
	return srv
}

// ---- HTTP 基础设施 ----

// routeHandler 把 ServeMux 的 PathValue 参数还原为旧 handler 的
// params map，并保持 Python 的方法口径：只放行 GET，HEAD 与其余
// 方法一律回 FastAPI 形状的 405（DV-85，对齐 DV-37：FastAPI GET
// 路由对 HEAD 回 405；标准库 ServeMux 默认是纯文本 405，口径不同）。
func (s *Server) routeHandler(pattern string, h func(http.ResponseWriter, *http.Request, map[string]string)) http.HandlerFunc {
	var names []string
	for _, seg := range strings.Split(strings.Trim(pattern, "/"), "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			names = append(names, seg[1:len(seg)-1])
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeDetail(w, 405, "Method Not Allowed")
			return
		}
		// 入口打点：fail() 的 duration_ms 归因用（L-055）。
		r = r.WithContext(context.WithValue(r.Context(), reqStartCtxKey{}, time.Now()))
		params := make(map[string]string, len(names))
		for _, n := range names {
			params[n] = r.PathValue(n)
		}
		h(w, r, params)
	}
}

// Handler 构建全部路由（/emby 前缀与裸路径双注册，与 Python 一致）。
// 最外层套 httpx.CORS 全局中间件（全站共用一份，见 internal/httpx）。
// 标准库 ServeMux（Go 1.22+，审计 5b）：字面段天然优先于 {name}
// 通配段，注册序不再决定优先级；未知路径由 "/" 兜底回 FastAPI
// 形状的 404（标准库默认是纯文本 404，口径不同）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	both := func(pattern string, h func(http.ResponseWriter, *http.Request, map[string]string)) {
		mux.HandleFunc("/emby"+pattern, s.routeHandler(pattern, h))
		mux.HandleFunc(pattern, s.routeHandler(pattern, h))
	}
	both("/Users/{uid}/Views", s.handleViews)
	both("/Users/{uid}/Items", s.handleItems)
	both("/Items", s.handleItems)
	// 字面段（Counts/Filters/Intros/Resume/Latest/PlayedItems）与
	// {id} 同位时字面段优先——旧自研路由靠注册序保证，标准 mux 按
	// 具体度排序天然保证，注册序现已不影响结果。
	both("/Items/Counts", s.handleCounts)
	both("/Items/Filters", s.handleFilters)
	both("/Items/Filters2", s.handleFilters)
	both("/Items/Intros", s.handleIntros)
	both("/Users/{uid}/Items/Resume", s.handleResume)
	both("/Users/{uid}/Items/Latest", s.handleLatest)
	both("/Users/{uid}/PlayedItems", s.handlePlayed)
	both("/Users/{uid}/FavoriteItems", s.handleFavorites)
	both("/Items/{id}", s.handleItemDetail)
	both("/Users/{uid}/Items/{id}", s.handleItemDetail)
	both("/Shows/{id}/Seasons", s.handleSeasons)
	both("/Shows/{id}/Episodes", s.handleEpisodes)
	both("/Shows/NextUp", s.handleNextUp)
	both("/Users/{uid}/Shows/NextUp", s.handleNextUp)
	both("/Items/{id}/Images/{type}", s.handleItemImage)
	both("/Items/{id}/Images/{type}/{index}", s.handleItemImage)
	both("/Persons/{name}/Images/{type}", s.handlePersonImage)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeDetail(w, 404, "Not Found")
	})
	// 全局横切装配（httpx 全站共用一份，三服务同序）：CORS 最外层，
	// 其内依次是 request_id 生成/沿用、全局限流、前台活跃打点、
	// 请求耗时打点、请求体上限、安全响应头。
	return httpx.CORS(corsRawOrigins(s.cfg), httpx.RequestID(httpx.RateLimit(
		rateLimitStore(s.cfg),
		httpx.RateLimitOptions{
			Namespace: "ea",
			ClientIP:  s.clientIPFull,
			IsAuthenticated: func(r *http.Request) bool {
				return httpx.IsAuthenticatedRequest([]byte(s.jwtSecret), r)
			},
		}, httpx.ForegroundActivity(foregroundWriter(s.cfg),
			httpx.RequestTiming(httpx.BodyLimit(bodyLimitRawMB(s.cfg),
				httpx.SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// 旧自研路由 trim 首尾斜杠：尾斜杠不影响匹配（/Items/Counts/
					// 与 /Items/Counts 同路由；Python 侧是 307，Go 现行口径是
					// 直接 200，迁移保持 Go 口径，不跟 Python 的 307）。
					// ServeMux 不做该归一，入口处统一去尾斜杠再分发。
					if len(r.URL.Path) > 1 {
						if p := strings.TrimRight(r.URL.Path, "/"); p != "" {
							r.URL.Path = p
							r.URL.RawPath = ""
						}
					}
					mux.ServeHTTP(w, r)
				}))))))))
}

// corsRawOrigins 取 CORS_ORIGINS 配置原值（config 已合并 .env 文件
// 与进程环境、进程环境优先；cfg 缺失时回空＝httpx 缺省清单）。
func corsRawOrigins(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Get("CORS_ORIGINS", "")
}

// bodyLimitRawMB 取 MAX_REQUEST_BODY_MB 配置原值（口径同
// corsRawOrigins；空＝httpx 缺省 10MB）。
func bodyLimitRawMB(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Get("MAX_REQUEST_BODY_MB", "")
}

// rateLimitStore 按配置装配全局限流计数存储（httpx 一份实现；
// cfg 缺失时回未启用＝不限流）。
func rateLimitStore(cfg *config.Config) *httpx.RateLimitStore {
	if cfg == nil {
		return httpx.NewRateLimitStore(false, nil)
	}
	return httpx.NewRateLimitStoreFromConfig(cfg.Get("REDIS_ENABLED", ""), cfg.Get("REDIS_URL", ""))
}

// foregroundWriter 装配前台活跃打点的 Redis 写方（对齐 EA 的
// database.redis_client 存在条件：REDIS_ENABLED=true 才构造；
// REDIS_URL 缺省 redis://localhost:6379/0）。不可用时回 nil＝
// 中间件静默不打点。
func foregroundWriter(cfg *config.Config) httpx.ForegroundWriter {
	if cfg == nil || !strings.EqualFold(strings.TrimSpace(cfg.Get("REDIS_ENABLED", "")), "true") {
		return nil
	}
	raw := strings.TrimSpace(cfg.Get("REDIS_URL", ""))
	if raw == "" {
		raw = "redis://localhost:6379/0"
	}
	rm, err := workers.RedisFromURL(raw)
	if err != nil {
		return nil
	}
	return rm
}

// writeJSON 输出 JSON（不转义 HTML，对齐 orjson 的 UTF-8 直出）。
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

// writeDetail 输出 FastAPI 形状的错误；5xx 走批 11a 错误信封
// （detail 原文案保留 + code/message/request_id），非 5xx 不变。
func writeDetail(w http.ResponseWriter, status int, detail string) {
	if code := httpx.DefaultCodeFor(status, detail); code != "" {
		httpx.WriteError(w, status, code, detail)
		return
	}
	writeJSON(w, status, map[string]any{"detail": detail})
}

// reqStartCtxKey 是 routeHandler 入口打点的 context 键（L-055）：
// fail() 据此给错误日志补 duration_ms。未经 routeHandler 的调用
// （如 bridge 直调 handler）无此值，fail() 自动省略该字段。
type reqStartCtxKey struct{}

// fail 是只读面的中心错误出口（L-055）：httpError 按其状态回；其余
// 错误记日志后回 500（回客户端行为不变）。客户端中途断开
// （context.Canceled）不是服务端故障，降级为 Info，避免 ERROR 噪音
// 淹没真故障；两档日志都带 method/path，入口打点在场时另带
// duration_ms，request_id 中间件在场时另带 request_id——慢响应
// 触发的客户端超时与用户正常切走可据此区分。
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var he *httpError
	if errors.As(err, &he) {
		writeDetail(w, he.status, he.detail)
		return
	}
	args := []any{"error", err}
	if r != nil {
		args = append(args, "method", r.Method, "path", r.URL.Path)
		if st, ok := r.Context().Value(reqStartCtxKey{}).(time.Time); ok {
			args = append(args, "duration_ms", time.Since(st).Milliseconds())
		}
		if rid := httpx.RequestIDFromContext(r.Context()); rid != "" {
			args = append(args, "request_id", rid)
		}
	}
	if errors.Is(err, context.Canceled) {
		s.log.Info("request canceled", args...)
	} else {
		s.log.Error("internal error", args...)
	}
	writeDetail(w, 500, "Internal Server Error")
}

// ---- 参数钳制（query_params.py） ----

// qget 取查询参数首个值（Starlette QueryParams.get 口径）。
func qget(r *http.Request, name string) string {
	vals, ok := r.URL.Query()[name]
	if !ok || len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func qgetAll(r *http.Request, name string) []string {
	return r.URL.Query()[name]
}

// qint 对齐 query_params.qint：缺失/空/非法 → default，钳 [lo, hi]
// （lo<0 表示不钳下界、hi<0 表示不钳上界；Python 的 None 口径由调用方换算）。
func qint(r *http.Request, name string, def, lo, hi int) int {
	raw := qget(r, name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	if lo >= 0 && v < lo {
		return lo
	}
	if hi >= 0 && v > hi {
		return hi
	}
	return v
}

// qlimit 对齐 query_params.qlimit（hi 缺省 200）。
func qlimit(r *http.Request, def, hi int) int {
	if hi <= 0 {
		hi = 200
	}
	return qint(r, "Limit", def, 1, hi)
}

// qstart 对齐 query_params.qstart。
func qstart(r *http.Request) int {
	return qint(r, "StartIndex", 0, 0, 100000)
}

// truthyParam 对齐 get_items 里 EnableTotalRecordCount 的真值解析。
func falsyParam(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "false", "0", "no", "off":
		return true
	}
	return false
}

// ---- JWT 判定（_api_key_for 用：能解出用户 id 的凭据视为 JWT） ----

// jwtUserID 是 subscriptions.resolve_jwt_user_id 的等价判定：HS256
// 验签（面板 SECRET_KEY）+ exp + token_version 与库内一致才算数。
// 本步只读面只用它判断「该凭据是不是 JWT」（_api_key_for 回显规则），
// 不用它做鉴权（鉴权只认 Emby 令牌，见 auth.go）。
func (s *Server) jwtUserID(ctx context.Context, token string) *int64 {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	if s.jwtSecret == "" {
		return nil
	}
	secret := s.jwtSecret
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var payload struct {
		Sub          string `json:"sub"`
		Exp          int64  `json:"exp"`
		TokenVersion *int64 `json:"token_version"`
	}
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		return nil
	}
	if payload.Exp > 0 && time.Now().Unix() > payload.Exp {
		return nil
	}
	uid, err := strconv.ParseInt(payload.Sub, 10, 64)
	if err != nil {
		return nil
	}
	if payload.TokenVersion != nil {
		var tv *int64
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := s.store.pool.QueryRow(qctx,
			`SELECT token_version FROM web_users WHERE id = $1`, uid).Scan(&tv)
		if err != nil || tv == nil || *tv != *payload.TokenVersion {
			return nil
		}
	}
	return &uid
}

// qgetOK 返回参数是否存在（ParentId 分支判定用：传空字符串也算传）。
func qgetOK(r *http.Request, name string) (string, bool) {
	vals, ok := r.URL.Query()[name]
	if !ok || len(vals) == 0 {
		return "", false
	}
	return vals[0], true
}

// qgetDefault 对齐 (q.get(name) or default)：缺失或空串都回 default。
func qgetDefault(r *http.Request, name, def string) string {
	if v := qget(r, name); v != "" {
		return v
	}
	return def
}
