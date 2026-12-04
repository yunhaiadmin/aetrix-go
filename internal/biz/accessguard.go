package biz

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// accessguard.go 是访问拦截（backend/access_guard.py）的**执行点**。
// 规则解析与判定（accessGuardLoadRules / accessGuardEvaluateUA /
// accessGuardEvaluateRegion / accessGuardResolveGeo）已随管理面在
// adminops2.go 移植（policy/preview 在用），本文件只补 Python
// AccessGuardMiddleware 的运行时部分：热规则缓存、本地来源放行、
// 归属地按 IP 缓存、命中日志节流与 403 响应——不另立第二套判定。
//
// Python 只在门户 app（backend/main.py:527）装配本中间件，EA 未装；
// Go 侧同样只装 biz。默认全关时零行为变化（rules.active()=false
// 直接透传）；任何判定异常都放行（fail-open，见 Python 模块头）。

const (
	accessGuardHotTTL = 5 * time.Second  // 对齐 access_guard._HOT_TTL
	accessGuardGeoTTL = 60 * time.Second // 对齐 access_guard._GEO_TTL
	accessGuardLogTTL = 60 * time.Second // 对齐 access_guard._LOG_THROTTLE
	accessGuardGeoCap = 4096             // 对齐 _geo_cache 上限（满则整体清空）
	accessGuardLogCap = 64               // 对齐 _last_log 上限
)

type accessGuardGeoEntry struct {
	at       time.Time
	country  string
	region   string
	resolved bool
}

// accessGuardState 是中间件的进程内状态（Python 是模块级变量，
// Go 随 Handler 装配一份，语义等价）。
type accessGuardState struct {
	mu          sync.Mutex
	hot         *accessGuardRules
	hotDeadline time.Time
	geoCache    map[string]accessGuardGeoEntry
	lastLog     map[string]time.Time
}

func newAccessGuardState() *accessGuardState {
	return &accessGuardState{
		geoCache: map[string]accessGuardGeoEntry{},
		lastLog:  map[string]time.Time{},
	}
}

// accessGuardIsLocalClient 对齐 access_guard.is_local_client：
// 回环/私网/链路本地来源。UA 规则对这类来源一律放行（防管理员
// 把自己锁在门外）；分类口径与本包 accessGuardResolveGeo 的
// 公网判定（net.IP 标准库语义）保持一致。
func accessGuardIsLocalClient(ip string) bool {
	text := strings.TrimSpace(ip)
	if text == "" || text == "unknown" {
		return false
	}
	if strings.Count(text, ":") == 1 && strings.Contains(text, ".") {
		text = strings.SplitN(text, ":", 2)[0]
	}
	parsed := net.ParseIP(text)
	if parsed == nil {
		return false
	}
	return parsed.IsLoopback() || parsed.IsPrivate() ||
		parsed.IsLinkLocalUnicast() || parsed.IsLinkLocalMulticast()
}

// rules 取热缓存规则（对齐 hot_rules + _refresh）：5 秒内零 I/O，
// 过期重读（bizcfg 自带热读缓存，读失败回默认＝全关）。cfg 未
// 装配（单元测试的裸 Server）直接按全关处理，不碰 DB。
func (st *accessGuardState) rules(s *Server, ctx context.Context) *accessGuardRules {
	st.mu.Lock()
	if st.hot != nil && time.Now().Before(st.hotDeadline) {
		rules := st.hot
		st.mu.Unlock()
		return rules
	}
	st.mu.Unlock()
	if s.cfg == nil {
		return &accessGuardRules{}
	}
	rules := s.accessGuardLoadRules(ctx)
	st.mu.Lock()
	st.hot = rules
	st.hotDeadline = time.Now().Add(accessGuardHotTTL)
	st.mu.Unlock()
	return rules
}

// resolveGeoCached 对齐 _resolve_geo_cached（按 IP 缓存 60 秒）。
func (st *accessGuardState) resolveGeoCached(s *Server, ctx context.Context, ip string) (string, string, bool) {
	key := strings.TrimSpace(ip)
	st.mu.Lock()
	if hit, ok := st.geoCache[key]; ok && time.Since(hit.at) < accessGuardGeoTTL {
		st.mu.Unlock()
		return hit.country, hit.region, hit.resolved
	}
	st.mu.Unlock()
	country, region, resolved := s.accessGuardResolveGeo(ctx, ip)
	st.mu.Lock()
	if len(st.geoCache) >= accessGuardGeoCap {
		st.geoCache = map[string]accessGuardGeoEntry{}
	}
	st.geoCache[key] = accessGuardGeoEntry{at: time.Now(), country: country, region: region, resolved: resolved}
	st.mu.Unlock()
	return country, region, resolved
}

// throttledLog 对齐 _throttled_log（按 reason 节流 60 秒）。
func (st *accessGuardState) throttledLog(s *Server, reason, ip, ua string) {
	st.mu.Lock()
	if last, ok := st.lastLog[reason]; ok && time.Since(last) < accessGuardLogTTL {
		st.mu.Unlock()
		return
	}
	st.lastLog[reason] = time.Now()
	if len(st.lastLog) > accessGuardLogCap {
		st.lastLog = map[string]time.Time{}
	}
	st.mu.Unlock()
	if ip == "" {
		ip = "未知"
	}
	s.log.Warn("访问拦截命中", "reason", reason, "ip", ip, "ua", truncateRunesBiz(ua, 120))
}

// accessGuardSiteName 对齐 access_guard._site_name →
// branding.public_info 的 site_name（空回落 DEFAULT_SITE_NAME
// "Aetrix"；配置读不到回空，页面回落「本站」）。
func (s *Server) accessGuardSiteName(ctx context.Context) string {
	if s.cfg == nil {
		return ""
	}
	name := strings.TrimSpace(s.cfg.GetString(ctx, "site_name", ""))
	if name == "" {
		name = "Aetrix"
	}
	return name
}

// accessGuardHandler 是 AccessGuardMiddleware 的 Go 形态，判定
// 顺序与 Python 一致：规则未生效透传 → 本地来源透传 → UA 判定
// → 归属地判定 → 拦截响应。
func (s *Server) accessGuardHandler(next http.Handler) http.Handler {
	return s.accessGuardMiddleware(newAccessGuardState(), next)
}

// accessGuardMiddleware 是带显式状态的装配点（测试注入预置热
// 规则用；生产走 accessGuardHandler）。
func (s *Server) accessGuardMiddleware(st *accessGuardState, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rules := st.rules(s, r.Context())
		if !rules.active() {
			next.ServeHTTP(w, r)
			return
		}
		ua := r.Header.Get("User-Agent")
		ip := webauth.ClientIP(r, s.trustedProxiesEnv())
		if accessGuardIsLocalClient(ip) {
			next.ServeHTTP(w, r)
			return
		}
		verdict := accessGuardEvaluateUA(rules, ua)
		if !verdict.blocked && rules.regionEnabled {
			country, region, resolved := st.resolveGeoCached(s, r.Context(), ip)
			verdict = accessGuardEvaluateRegion(rules, country, region, resolved, ip)
		}
		if !verdict.blocked {
			next.ServeHTTP(w, r)
			return
		}
		st.throttledLog(s, verdict.reason, ip, ua)
		s.accessGuardRespondBlock(w, r, verdict)
	})
}

// accessGuardRespondBlock 对齐 AccessGuardMiddleware._respond：
// Accept 含 text/html 回提示页，否则回 JSON {"detail": ...}，
// 固定 403（对齐 BLOCK_STATUS）。
func (s *Server) accessGuardRespondBlock(w http.ResponseWriter, r *http.Request, verdict *accessVerdict) {
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") {
		page := renderAccessGuardBlockPage(s.accessGuardSiteName(r.Context()), verdict.reason, verdict.message)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(page))
		return
	}
	message := verdict.message
	if message == "" {
		message = "访问受限"
	}
	body, _ := json.Marshal(map[string]string{"detail": message})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(body)
}
