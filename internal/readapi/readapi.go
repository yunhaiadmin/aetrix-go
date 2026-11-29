// Package readapi 是定格清单【第 2 步：图片与只读高频接口】的 Go 实现。
//
// 行为规格见 docs/go-migration/readapi-spec.md：与 cedar-stack 现行
// Python 实现（EA 面 Emby 协议只读端点 + 图片下发）逐项对齐，不一致
// 即 bug。本包只读：不执行任何写 SQL、不带任何写路径；Python 侧的写
// 副作用（令牌 touch、热搜计数、预热、图片落盘/修复入队）一律跳过，
// 偏差清单见规格 §16。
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
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/liuzl/gocc"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// identityClauseSQL 是 identity_gate.identity_clause 的物化列口径。
const identityClauseSQL = `((item_type IN ('movie','series','season','episode') AND has_identity IS TRUE) OR item_type NOT IN ('movie','series','season','episode'))`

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
	libEarliest *ttlMap[int64, *time.Time]
}

// phase2On / phase3On 对齐 identity_gate 的组合判定。
func (s *Server) phase2On() bool { return s.gateShelf && s.gatePhase2 }
func (s *Server) phase3On() bool { return s.gateShelf && s.gatePhase3 }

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
	return &Server{
		log:           slog.Default().With("service", "readapi"),
		store:         newStore(pool, softDelete),
		softDelete:    softDelete,
		gateShelf:     envInt(cfg, "IDENTITY_SHELF_GATE", 1, 0, 1) == 1,
		gatePhase2:    envInt(cfg, "IDENTITY_SHELF_PHASE2_ENABLED", 1, 0, 1) == 1,
		gatePhase3:    envInt(cfg, "IDENTITY_SHELF_PHASE3_ENABLED", 1, 0, 1) == 1,
		toSimplified:  toSimplified,
		toTraditional: toTraditional,
		thumbSem:      make(chan struct{}, envInt(cfg, "EMBY_THUMB_CONCURRENCY", 4, 1, 1<<30)),
		jwtSecret:     jwtSecret,
		cfg:           cfg,
		secret:        []byte(cfg.Get("SECRET_KEY", "")),
		serverID:      sid,
		anonLimiter:   newIPLimiter(),
		thumbCache:    newMemLRU(32 << 20),
		proxyClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		libCounts:   newTTLMap[int64, int64](libCountTTL),
		libCovers:   newTTLMap[int64, derivedCover](libCoverTTL),
		libEarliest: newTTLMap[int64, *time.Time](libEarliestTTL),
	}
}

// ---- HTTP 基础设施 ----

// route 是一条路由模板（段内 {name} 为路径参数）。
type route struct {
	segments []string
	handler  func(http.ResponseWriter, *http.Request, map[string]string)
}

type router struct {
	routes []route
}

func (rt *router) add(pattern string, h func(http.ResponseWriter, *http.Request, map[string]string)) {
	rt.routes = append(rt.routes, route{
		segments: strings.Split(strings.Trim(pattern, "/"), "/"),
		handler:  h,
	})
}

func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	segs := splitPath(r.URL.Path)
	pathMatched := false
	for _, ro := range rt.routes {
		if len(ro.segments) != len(segs) {
			continue
		}
		params := map[string]string{}
		ok := true
		for i, seg := range ro.segments {
			if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
				params[seg[1:len(seg)-1]] = segs[i]
				continue
			}
			if seg != segs[i] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		pathMatched = true
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeDetail(w, 405, "Method Not Allowed")
			return
		}
		ro.handler(w, r, params)
		return
	}
	if pathMatched {
		writeDetail(w, 405, "Method Not Allowed")
		return
	}
	writeDetail(w, 404, "Not Found")
}

// Handler 构建全部路由（/emby 前缀与裸路径双注册，与 Python 一致）。
func (s *Server) Handler() http.Handler {
	rt := &router{}
	both := func(pattern string, h func(http.ResponseWriter, *http.Request, map[string]string)) {
		rt.add("/emby"+pattern, h)
		rt.add(pattern, h)
	}
	both("/Users/{uid}/Views", s.handleViews)
	both("/Users/{uid}/Items", s.handleItems)
	both("/Items", s.handleItems)
	// 字面段路由必须先于 /Items/{id} 注册（对齐 Python 的注册序：
	// Counts/Filters/Intros/Resume/Latest/PlayedItems 都会被 {id} 吞）。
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
	return rt
}

// writeJSON 输出 JSON（不转义 HTML，对齐 orjson 的 UTF-8 直出）。
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

// writeDetail 输出 FastAPI 形状的错误。
func writeDetail(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{"detail": detail})
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	var he *httpError
	if errors.As(err, &he) {
		writeDetail(w, he.status, he.detail)
		return
	}
	s.log.Error("internal error", "error", err)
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
