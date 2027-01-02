// Package proto 是定格清单第 5 步（Emby 协议面与播放门禁）的 Go
// 实现。S1 落静态兼容面：无状态、无用户数据写的兼容性端点群 +
// A3 用户面只读三件；S2 落未迁只读面（规格 A5）：相似/祖先/主题
// 等条目附属只读端点、分类与分面列表、片段读口、缺集与建议、
// 多版本与剧集组；S3 落用户数据小写面（规格 A7/A3 Policy 写/
// A6 写面）：收藏/已看/评分/隐藏/偏好、Policy 写、片段写、剧集
// 组选择、库刷新、转码空壳；S4 落会话写面（规格 A13 + E1–E5）：
// 播放上报/进度/停止、能力空壳、会话列表与停播、登出吊销。
// S8 补第 5 步对拍漏项：搜索建议/统一搜索（search_api）与播放
// 前体检（play_preflight_api），为第 7 步 nginx 直达删 Python 备齐。
// 响应形状逐字对齐 Python 现行实现（含错误体与状态码）。
//
// 基础实现不另立第二套：令牌校验、SystemConfig 热读、clientBaseURL
// 口径全部经 internal/readapi 的导出桥（bridge.go）复用第 2 步的
// 同一实现；本包只做协议面自身的路由、DTO 与静态载荷。
//
// 路由口径与第 2 步对齐批 E 一致：标准库 ServeMux、/emby 前缀与裸
// 路径双注册、入口统一去尾斜杠（Python 是 307 跳转，Go 现行口径
// 直接命中，保持 Go 口径）、未知路径回 FastAPI 形状 404、方法不
// 允许回 FastAPI 形状 405。
package proto

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
	"github.com/yunhaiadmin/aetrix-go/internal/singleflight"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
	wtmdb "github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// serverVersion 对齐 backend/emby_server/api.py 的 SERVER_VERSION。
const serverVersion = "4.8.0.0"

// Server 是 proto 进程的服务面。
type Server struct {
	pool *pgxpool.Pool
	cfg  *config.Config
	// shared 是第 2 步 readapi 的同一实现（仅经导出桥取鉴权/配置/
	// 基址口径，不挂它的 Handler）。
	shared *readapi.Server
	log    *slog.Logger

	// logoFile 是 Branding/Logo 的台标文件（启动时解析一次）：
	// BRANDING_LOGO_FILE 显式指定 > 工作目录下
	// user_frontend/public/favicon.ico（全量部署形态）；都没有
	// 则 handler 发内嵌 logo（assets/branding-logo.png），
	// 不再回 1x1 透明图让客户端显示默认绿图标。
	logoFile string

	// tmdb 是 S2 剧集组/缺集用的 TMDB 客户端（第 4 步工人侧
	// 同一实现，含同一磁盘缓存格式与密钥池口径）；仅在缓存未
	// 命中时回源，与 Python episode_groups 本体同行为。
	tmdb *wtmdb.Client

	// facets 是 S2 分面列表的进程内缓存（规格 §8 强化评估：
	// 对齐 Python 自身的进程级缓存 TTL——_filters_payload
	// 300 秒、facets.kind_values 600 秒；载荷无用户维度，
	// 串人风险判定见 s2_facets.go 文件头）。
	facets *facetCache

	// personsTotalCache 是 /Persons 分组总数（SELECT count(*) FROM
	// (SELECT 1 FROM emby_people GROUP BY name) g，生产实测 151ms）的
	// 进程内 5 分钟 TTL 缓存；总数无用户/库维度，key 恒 "all"。
	// 复用 readapi.TTLMap（newTTLMap 导出薄封装）。
	personsTotalCache *readapi.TTLMap[string, int64]
	personsTotalOnce  sync.Once

	// scanBridge 是 S3 Library/Refresh 的扫描入队桥（与第 4 步
	// 工人侧同一 drivechanges.RedisBridge 实现）；REDIS_URL 未
	// 配时 redis 为 nil，入队恒错、handler 回 500 纯文本（与
	// Python 侧 Redis 不可用时 push_scan_request 抛错同口径）。
	scanBridge *drivechanges.RedisBridge

	// s5 是 S5 播放面的进程级状态（门禁缓存/流量缓存/计划去重/
	// 事件节流 + 进程级开关快照），initS5Fields 填充。
	s5 *s5Fields
	// 以下为 s5_gate/s5_transfer/s5_quota 的别名字段（与 s5 内
	// 同一对象）。
	s5GateCache    *gateCache
	s5Redis        *workers.RedisMini
	s5TrafficMu    *sync.Mutex
	s5TrafficCache map[int64]trafficCacheEntry

	// ---- S4 会话写面进程级字段（initS4Fields 在 New 内初始化） ----
	// s4Secret 是会话键 HMAC 派生的密钥（SECRET_KEY 环境变量；
	// 为空时 Python 侧随机生成，Go 侧以空密钥派生——生产恒配值，
	// 见规格 §15 已知未覆盖）。
	s4Secret string
	// s4WriteSeconds 是进度上报节流窗口秒数
	//（EMBY_PROGRESS_WRITE_SECONDS，默认 15.0）。
	s4WriteSeconds float64
	// s4SeekTicks 是拖动判定阈值 ticks
	//（EMBY_PROGRESS_SEEK_TICKS，默认 300000000 = 30 秒）。
	s4SeekTicks int64
	// s4Notify 是防共享告警日志的进程内 10 分钟节流（站内信已退役）。
	s4Notify *guardNotifier
	// notifySvc 是防共享告警发管理员 TG 私聊的通知中枢（与 biz 同一套）。
	notifySvc *notify.Service
	// s4Coalescer 是 Progress in-flight 有界合并器（规格 §8 强化）。
	s4Coalescer *progressCoalescer

	// ---- S6 登录面进程级字段（initS6Fields 在 New 内初始化） ----
	// s6Limiter 是登录滑动窗口限流器（ratelimit.py 的模块级
	// 单例 SlidingWindowLimiter 的进程内对应物）。
	s6Limiter *slidingLimiter
	// s6Lockout 是登录失败锁定守卫（ratelimit.py 的模块级单例
	// LoginLockoutGuard 的进程内对应物）。
	s6Lockout *lockoutGuard

	// s7 是 S7 流面的进程级状态（中继进程内实例/解析缓存/事件
	// 队列/流量计量），initS7Fields 填充。
	s7 *s7Fields

	// 播放面请求合并（singleflight.Group 零值可用，不依赖
	// initS5/S7Fields 装配，极简测试 Server 亦可直接用）：
	// resolveSF 合并 resolvePlayTarget 冷缓存同键解析；
	// existsSF 合并 driveFileExistsSync 同键存在性探测；
	// quotaSF 合并 probeUserCopyQuotaDecision 同用户同 fid 额度
	// 探针。quotaErrCache 是额度探针 error 判定的进程内短负
	// 缓存（key=userID:fid，值=到期时刻，quotaErrMu 保护）。
	resolveSF     singleflight.Group
	existsSF      singleflight.Group
	quotaSF       singleflight.Group
	quotaErrMu    sync.Mutex
	quotaErrCache map[string]time.Time
}

// New 构建 proto 服务。pool 由调用方按 DATABASE_URL 建好。
func New(pool *pgxpool.Pool, cfg *config.Config) *Server {
	log := slog.Default() // service 字段由 logging.Setup 注入默认 logger（批 12a，不重复加）
	redisMini, err := workers.RedisFromURL(cfg.Get("REDIS_URL", ""))
	if err != nil {
		log.Warn("redis url invalid, scan bridge disabled", "error", err)
		redisMini = nil
	}
	srv := &Server{
		pool:              pool,
		cfg:               cfg,
		shared:            readapi.New(pool, cfg),
		log:               log,
		logoFile:          resolveLogoFile(cfg),
		tmdb:              wtmdb.New(cfg, workers.NewSysConfig(pool), nil),
		facets:            newFacetCache(cfg),
		scanBridge:        drivechanges.NewRedisBridge(redisMini),
		personsTotalCache: readapi.NewTTLMap[string, int64](personsTotalCacheTTL),
	}
	srv.notifySvc = notify.NewService(pool, bizcfg.New(pool), log)
	if base := os.Getenv("TG_API_BASE"); base != "" {
		srv.notifySvc.TGBase = base
	}
	srv.initS4Fields()
	srv.initS5Fields()
	srv.initS6Fields()
	srv.initS7Fields()
	return srv
}

func resolveLogoFile(cfg *config.Config) string {
	if p := strings.TrimSpace(cfg.Get("BRANDING_LOGO_FILE", "")); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		return ""
	}
	candidate := filepath.Join("user_frontend", "public", "favicon.ico")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

// handlerFunc 是带路径参数的端点处理函数。
type handlerFunc func(w http.ResponseWriter, r *http.Request, params map[string]string)

// route 登记一条路由：methods 是允许的方法集（GET 路由不含
// HEAD——FastAPI 0.162/Starlette 1.10 的 GET 路由对 HEAD 回
// 405，DV-37 对齐）；auth 表示是否先过令牌校验。
type route struct {
	pattern string
	methods map[string]bool
	auth    bool
	h       handlerFunc
}

// bodyParamMethods 是带 FastAPI Body(...) 参数的路由（裸 pattern
// → 方法集）：这些方法的请求体须在鉴权之前做 JSON 语法预解析
// （语法错 422 json_invalid 先于 401，见 pyvalue.go 的
// parseBodyParam）。单独成表，避免给 route 加字段而改动全部既有
// 字面量。
var bodyParamMethods = map[string]map[string]bool{
	"/Items/{item_id}/IntroMarkers":                       {http.MethodPost: true},
	"/Items/{item_id}/IntroMarkers/{segment_id}/suppress": {http.MethodPost: true},
	"/Items/{item_id}/EpisodeGroupSelection":              {http.MethodPut: true},
}

func getOnly() map[string]bool { return map[string]bool{http.MethodGet: true} }

// routeHandler 还原 ServeMux 的 PathValue 参数，并保持 FastAPI 的
// 方法口径：方法不在允许集 → 405 {"detail":"Method Not Allowed"}。
func (s *Server) routeHandler(rt route) http.HandlerFunc {
	var names []string
	for _, seg := range strings.Split(strings.Trim(rt.pattern, "/"), "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			// 多段通配 {name...} 的 PathValue 名不带省略号。
			names = append(names,
				strings.TrimSuffix(seg[1:len(seg)-1], "..."))
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		// 黑名单全请求执法（先于方法/鉴权）：命中规则的客户端一律
		// 403，不进鉴权——已封禁客户端拿失效令牌重试只会刷 401
		// 风暴（ai-player 实证，见 s6.go blacklistGate）。
		if s.blacklistGate(w, r) {
			return
		}
		if !rt.methods[r.Method] {
			writeDetail(w, http.StatusMethodNotAllowed, "Method Not Allowed")
			return
		}
		params := make(map[string]string, len(names))
		for _, n := range names {
			params[n] = r.PathValue(n)
		}
		// Body 预解析（先于鉴权）：只有带 Body(...) 参数的方法才
		// 触发；语法错立即 422，不走到鉴权与 handler。
		if m := bodyParamMethods[rt.pattern]; m != nil && m[r.Method] {
			bp, verr := parseBodyParam(r)
			if verr != nil {
				writeValidation422(w, []validationError{*verr})
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), ctxBodyKey{}, bp))
		}
		if rt.auth {
			user, status, detail := s.shared.Authenticate(r.Context(), r)
			if user == nil {
				writeDetail(w, status, detail)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), ctxUserKey{}, user))
		}
		rt.h(w, r, params)
	}
}

type ctxUserKey struct{}

// authUser 取 routeHandler 已校验通过的调用者（readapi 的 User 视图：
// id/username/is_active/is_staff/parent_user_id）。
func authUser(r *http.Request) *readapi.User {
	u, _ := r.Context().Value(ctxUserKey{}).(*readapi.User)
	return u
}

// Handler 构建 S1–S3 全部路由（/emby 前缀与裸路径双注册，与
// Python 一致；小写别名单独登记，与有效路由表逐条对齐）。
// 最外层套 httpx.CORS 全局中间件（全站共用一份，见 internal/httpx）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// patterns 收集全部已注册 pattern，供入口固定段大小写折叠
	// （httpx.CanonicalRoutePath，官方客户端小写路径兼容）。
	var patterns []string
	both := func(rt route) {
		patterns = append(patterns, "/emby"+rt.pattern, rt.pattern)
		mux.HandleFunc("/emby"+rt.pattern, s.routeHandler(rt))
		mux.HandleFunc(rt.pattern, s.routeHandler(rt))
	}
	embyOnly := func(rt route) {
		patterns = append(patterns, "/emby"+rt.pattern)
		mux.HandleFunc("/emby"+rt.pattern, s.routeHandler(rt))
	}

	// ---- A1 静态兼容面（无鉴权） ----
	both(route{"/System/Info", getOnly(), false, s.handleSystemInfo})
	both(route{"/System/Info/Public", getOnly(), false, s.handleSystemInfo})
	embyOnly(route{"/system/info", getOnly(), false, s.handleSystemInfo})
	embyOnly(route{"/system/info/public", getOnly(), false, s.handleSystemInfo})
	both(route{"/System/Ping", map[string]bool{http.MethodGet: true, http.MethodPost: true}, false, s.handlePing})
	embyOnly(route{"/system/ping", map[string]bool{http.MethodGet: true, http.MethodPost: true}, false, s.handlePing})
	both(route{"/System/Ext/ServerDomains", getOnly(), false, s.handleServerDomains})
	both(route{"/Branding/Configuration", getOnly(), false, s.handleBrandingConfig})
	embyOnly(route{"/branding/config", getOnly(), false, s.handleBrandingConfig})
	// Branding/Css（免鉴权）：CustomCss 恒空，回空 text/css，
	// 补此前缺失的路由（无条件探它的客户端不再吃 404）。
	both(route{"/Branding/Css", getOnly(), false, s.handleBrandingCss})
	// Branding/Splashscreen（Jellyfin 口径，免鉴权）：发内嵌
	// logo，补此前缺失的路由（无条件探它的客户端不再吃 404）。
	both(route{"/Branding/Splashscreen", getOnly(), false, s.handleBrandingSplashscreen})
	both(route{"/LiveTV/Channels", getOnly(), false, s.handleLiveTVChannels})
	both(route{"/Localization/Culture", getOnly(), false, s.handleCultures})
	both(route{"/Localization/countries", getOnly(), false, s.handleCountries})
	both(route{"/Web/DefaultRoutingMap", getOnly(), false, s.handleRoutingMap})
	both(route{"/MediaBackup/Status", getOnly(), false, s.handleMediaBackupStatus})
	both(route{"/swagger.json", getOnly(), false, s.handleSwagger})
	both(route{"/quickconnect/info", getOnly(), false, s.handleQuickConnect})
	both(route{"/Users/Public", getOnly(), false, s.handleUsersPublic})
	// GET /emby 本体（api.emby_root）：只有 /emby 一条，无裸路径。
	patterns = append(patterns, "/emby")
	mux.HandleFunc("/emby", s.routeHandler(route{"/emby", getOnly(), false, s.handleEmbyRoot}))

	// ---- A1 静态兼容面（需鉴权） ----
	both(route{"/System/Endpoint", getOnly(), true, s.handleSystemEndpoint})
	both(route{"/Localization/ParentalRatings", getOnly(), true, s.handleEmptyList})
	both(route{"/Plugins", getOnly(), true, s.handleEmptyList})
	both(route{"/ScheduledTasks", getOnly(), true, s.handleEmptyList})
	both(route{"/Activity/Log/Entries", getOnly(), true, s.handleEmptyItems})
	both(route{"/Branding/Logo", getOnly(), true, s.handleBrandingLogo})

	// ---- A14 弹幕空兼容（需鉴权） ----
	both(route{"/api/danmu/{item_id}", getOnly(), true, s.handleDanmu})
	both(route{"/api/danmu/{item_id}/raw", getOnly(), true, s.handleDanmu})

	// ---- S6 登录面（无鉴权；GET 在 handler 内自鉴权后
	// 委托 get_user——Python 侧登录路径只注册 POST，GET 按路径
	// 匹配落到 /Users/{user_id}；HEAD 在 Python 侧落到该
	// GET-only 路由同回 405，故方法集不含 HEAD，路由层先拦） ----
	both(route{"/Users/AuthenticateByName", map[string]bool{http.MethodPost: true, http.MethodGet: true}, false, s.handleAuthenticateByName})
	both(route{"/Users/authenticatebyname", map[string]bool{http.MethodPost: true, http.MethodGet: true}, false, s.handleAuthenticateByName})

	// ---- A3 用户面只读（需鉴权） ----
	both(route{"/Users/Me", getOnly(), true, s.handleUsersMe})
	both(route{"/Users", getOnly(), true, s.handleUsersList})
	both(route{"/Users/{user_id}", getOnly(), true, s.handleGetUser})
	// Policy：GET 走 S1 读口，POST 走 S3 写口（消除 DV-6），
	// 同 pattern 按方法分发（ServeMux 同 pattern 注册两次会 panic）。
	both(route{"/Users/{user_id}/Policy", map[string]bool{http.MethodGet: true, http.MethodPost: true}, true, s.handleUserPolicy})

	// ---- A5 未迁只读面（S2，需鉴权） ----
	// 条目附属：相似（四前缀同 handler）、祖先、恒空集族、缩略图集。
	both(route{"/Items/{item_id}/Similar", getOnly(), true, s.handleSimilar})
	both(route{"/Movies/{item_id}/Similar", getOnly(), true, s.handleSimilar})
	both(route{"/Shows/{item_id}/Similar", getOnly(), true, s.handleSimilar})
	both(route{"/Trailers/{item_id}/Similar", getOnly(), true, s.handleSimilar})
	both(route{"/Items/{item_id}/Ancestors", getOnly(), true, s.handleAncestors})
	both(route{"/Items/{item_id}/LocalTrailers", getOnly(), true, s.handleEmptyItems})
	both(route{"/Items/{item_id}/AdditionalParts", getOnly(), true, s.handleAdditionalParts})
	both(route{"/Users/{user_id}/Items/{item_id}/AdditionalParts", getOnly(), true, s.handleAdditionalParts})
	both(route{"/Items/{item_id}/SpecialFeatures", getOnly(), true, s.handleEmptyItems})
	both(route{"/Users/{user_id}/Items/{item_id}/SpecialFeatures", getOnly(), true, s.handleEmptyItems})
	both(route{"/Items/{item_id}/ThemeVideos", getOnly(), true, s.handleEmptyItems})
	both(route{"/Items/{item_id}/ThemeSongs", getOnly(), true, s.handleEmptyItems})
	both(route{"/Items/{item_id}/ThemeMedia", getOnly(), true, s.handleThemeMedia})
	both(route{"/Items/{item_id}/Intros", getOnly(), true, s.handleEmptyItems})
	both(route{"/Users/{user_id}/Items/{item_id}/Intros", getOnly(), true, s.handleEmptyItems})
	both(route{"/Items/{item_id}/CriticReviews", getOnly(), true, s.handleCriticReviews})
	both(route{"/Items/{item_id}/ThumbnailSet", getOnly(), true, s.handleThumbnailSet})
	// 多版本与剧集组。
	both(route{"/Items/{item_id}/AlternateVersions", getOnly(), true, s.handleAlternateVersions})
	both(route{"/Items/{item_id}/EpisodeGroups", getOnly(), true, s.handleEpisodeGroups})
	both(route{"/EpisodeGroups/{group_id}", getOnly(), true, s.handleEpisodeGroupDetail})
	// 片段读口（S2）与写口（S3：POST 创建，按方法分发；DELETE /
	// suppress 是独立 pattern，见下方 S3 区；DV-9 由此消除）。
	both(route{"/MediaSegments/{item_id}", getOnly(), true, s.handleMediaSegments})
	both(route{"/Items/{item_id}/IntroMarkers", map[string]bool{http.MethodGet: true, http.MethodPost: true}, true, s.handleIntroMarkers})
	// 分类与分面列表、人物。
	both(route{"/Genres", getOnly(), true, s.handleGenres})
	both(route{"/Genres/{name}", getOnly(), true, s.handleGenreByName})
	both(route{"/Studios", getOnly(), true, s.handleStudios})
	both(route{"/Years", getOnly(), true, s.handleYears})
	both(route{"/Tags", getOnly(), true, s.handleTags})
	both(route{"/OfficialRatings", getOnly(), true, s.handleOfficialRatings})
	both(route{"/Persons", getOnly(), true, s.handlePersons})
	// 媒体库视图别名（委托 readapi 的 Views 同一实现）。
	both(route{"/Library/MediaFolders", getOnly(), true, s.handleViewsDelegated})
	both(route{"/UserViews", getOnly(), true, s.handleViewsDelegated})
	// 缺集与建议。
	both(route{"/Shows/{item_id}/MissingEpisodes", getOnly(), true, s.handleMissingEpisodes})
	both(route{"/Users/{user_id}/Suggestions", getOnly(), true, s.handleSuggestions})

	// ---- S8 搜索面与播放前体检（需鉴权；第 7 步删 Python 前置
	// 补迁：search_api.py 与 play_preflight_api.py 此前漏在第 5 步
	// 对拍清单外，nginx 直达后须由本面承接） ----
	both(route{"/Search/Hints", getOnly(), true, s.handleSearchHints})
	both(route{"/UnifiedSearch", getOnly(), true, s.handleUnifiedSearch})
	both(route{"/PlayPreflight", getOnly(), true, s.handlePlayPreflight})

	// ---- A7/A3/A6 用户数据小写面（S3，需鉴权） ----
	// 收藏与已看：POST 与 DELETE 同 pattern，按方法分发。
	both(route{"/Users/{user_id}/FavoriteItems/{item_id}", map[string]bool{http.MethodPost: true, http.MethodDelete: true}, true, s.handleFavoriteItems})
	both(route{"/Users/{user_id}/PlayedItems/{item_id}", map[string]bool{http.MethodPost: true, http.MethodDelete: true}, true, s.handlePlayedItems})
	both(route{"/Users/{user_id}/Items/{item_id}/Rating", map[string]bool{http.MethodPost: true}, true, s.handleRating})
	both(route{"/Users/{user_id}/Items/{item_id}/HideFromResume", map[string]bool{http.MethodPost: true}, true, s.handleHideFromResume})
	// 偏好：不持久化，GET 与 POST 同形状分发。
	both(route{"/DisplayPreferences/users", map[string]bool{http.MethodGet: true, http.MethodPost: true}, true, s.handleDisplayPrefsUsers})
	both(route{"/DisplayPreferences/{pref_id}", map[string]bool{http.MethodGet: true, http.MethodPost: true}, true, s.handleDisplayPrefsByID})
	// 片段写口：删除与禁用。
	both(route{"/Items/{item_id}/IntroMarkers/{segment_id}", map[string]bool{http.MethodDelete: true}, true, s.handleIntroMarkerDelete})
	both(route{"/Items/{item_id}/IntroMarkers/{segment_id}/suppress", map[string]bool{http.MethodPost: true}, true, s.handleIntroMarkerSuppress})
	// 剧集组选择。
	both(route{"/Items/{item_id}/EpisodeGroupSelection", map[string]bool{http.MethodPut: true}, true, s.handleEpisodeGroupSelection})
	// 库刷新与转码空壳。
	both(route{"/Library/Refresh", map[string]bool{http.MethodPost: true}, true, s.handleLibraryRefresh})
	both(route{"/Videos/ActiveEncodings", map[string]bool{http.MethodDelete: true}, true, s.handleDeleteActiveEncodings})
	both(route{"/Videos/ActiveEncodings/Delete", map[string]bool{http.MethodPost: true}, true, s.handleDeleteActiveEncodings})

	// ---- A13/E1–E5 会话写面（S4，需鉴权） ----
	// 上报三件：Playing / Progress / Stopped（POST；坏 JSON 与非 dict
	// 体在 handler 内回 500 纯文本，不用 bodyParamMethods 预解析）。
	both(route{"/Sessions/Playing", map[string]bool{http.MethodPost: true}, true, s.handleSessionReport(reportPlaying)})
	both(route{"/Sessions/Playing/Progress", map[string]bool{http.MethodPost: true}, true, s.handleSessionReport(reportProgress)})
	both(route{"/Sessions/Playing/Stopped", map[string]bool{http.MethodPost: true}, true, s.handleSessionReport(reportStopped)})
	// 能力空壳与登出。
	both(route{"/Sessions/Capabilities", map[string]bool{http.MethodPost: true}, true, s.handleSessionCapabilities})
	both(route{"/Sessions/Capabilities/Full", map[string]bool{http.MethodPost: true}, true, s.handleSessionCapabilities})
	both(route{"/Sessions/Logout", map[string]bool{http.MethodPost: true}, true, s.handleSessionLogout})
	// 列表与停播（DELETE /Sessions/{key}：POST /Sessions/Playing 等
	// 字面路由优先于 {session_key} 通配，ServeMux 按字面优先匹配）。
	both(route{"/Sessions", getOnly(), true, s.handleSessionsList})
	both(route{"/Sessions/{session_key}", map[string]bool{http.MethodDelete: true}, true, s.handleSessionDelete})

	// ---- A8 播放面（S5，需鉴权） ----
	// PlaybackInfo：GET/POST 双方法；body 不走 bodyParamMethods
	// 预解析（Python 侧 body 宽容解析、坏 JSON 按 {}）。
	both(route{"/Items/{item_id}/PlaybackInfo", map[string]bool{http.MethodGet: true, http.MethodPost: true}, true, s.handlePlaybackInfo})
	both(route{"/Users/{user_id}/Items/{item_id}/PlaybackInfo", map[string]bool{http.MethodGet: true, http.MethodPost: true}, true, s.handlePlaybackInfo})
	// 起播预热（详情打开时异步预解析，s5_prewarm.go）：与
	// PlaybackInfo 同鉴权同门禁，只预备不下发流地址。
	both(route{"/Items/{item_id}/PlaybackPrewarm", map[string]bool{http.MethodPost: true}, true, s.handlePlaybackPrewarm})

	// ---- A9–A12 流面（S7，handler 内 get_play_user 自鉴权） ----
	s.registerS7Routes(both, embyOnly)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeDetail(w, http.StatusNotFound, "Not Found")
	})
	// 全局横切装配（httpx 全站共用一份，三服务同序）：CORS 最外层，
	// 其内依次是 request_id 生成/沿用、全局限流、前台活跃打点、
	// 请求耗时打点、请求体上限、安全响应头，最内层是 S7 乱码包装
	// （wrapS7Mangled）。
	return httpx.CORS(corsRawOrigins(s.cfg), httpx.RequestID(httpx.RateLimit(
		rateLimitStore(s.cfg),
		httpx.RateLimitOptions{
			Namespace: "ea",
			ClientIP:  s.realClientIP,
			IsAuthenticated: func(r *http.Request) bool {
				return httpx.IsAuthenticatedRequest([]byte(jwtSecretRaw(s.cfg)), r)
			},
		}, httpx.ForegroundActivity(foregroundWriter(s.cfg),
			httpx.RequestTiming(httpx.AccessLog(s.log, httpx.BodyLimit(bodyLimitRawMB(s.cfg),
				httpx.SecurityHeaders(s.wrapS7Mangled(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// 去尾斜杠口径与 readapi 一致（见包注释）。
					if len(r.URL.Path) > 1 {
						if p := strings.TrimRight(r.URL.Path, "/"); p != "" {
							r.URL.Path = p
							r.URL.RawPath = ""
						}
					}
					// 固定段大小写折叠（官方客户端小写路径兼容，
					// 参数段原样；精确命中零改动）。
					if p := httpx.CanonicalRoutePath(patterns, r.URL.Path); p != r.URL.Path {
						r.URL.Path = p
						r.URL.RawPath = ""
					}
					mux.ServeHTTP(w, r)
				}))))))))))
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

// jwtSecretRaw 取门户 JWT 验签密钥原文（与 readapi 的 jwtSecret
// 推导同口径：JWT_SECRET_KEY，缺省回落 SECRET_KEY）。限流的认证档
// 判定用（对齐 EA 的 _ea_is_auth → resolve_jwt_user_id）。
func jwtSecretRaw(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	secret := strings.TrimSpace(cfg.Get("JWT_SECRET_KEY", ""))
	if secret == "" {
		secret = strings.TrimSpace(cfg.Get("SECRET_KEY", ""))
	}
	return secret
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

// ---- 响应写入（FastAPI 形状） ----

// writeJSON/writeDetail 委托 httpx 唯一实现（批 13a 合一）。
func writeJSON(w http.ResponseWriter, status int, payload any) { httpx.WriteJSON(w, status, payload) }
func writeDetail(w http.ResponseWriter, status int, detail string) {
	httpx.WriteDetail(w, status, detail)
}

// writeInternalError 写带专属稳定码的 500（批 11d 逐失败点换码）：
// 信封形状与 writeDetail 的 5xx 出口一致（批 11a 起协议面 500 已是
// detail/code/message/request_id），只把 code 从兜底 internal_error
// 细化到失败点，detail 文案与状态码不变。
func writeInternalError(w http.ResponseWriter, code string) {
	httpx.WriteError(w, http.StatusInternalServerError, code, "Internal Server Error")
}

// writeText 写 PlainTextResponse 形状（text/plain; charset=utf-8）。
func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
