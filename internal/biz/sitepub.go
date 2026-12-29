package biz

// S5b · G3 站点公开面（api/site.py + api/guide.py）：全部公开
// 无鉴权（guide 除外，需登录）；多数端点异常吞掉回落兜底值，
// 绝不 500——逐条对齐 Python 的 try/except 形态。

import (
	"context"
	"net/http"
	neturl "net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
)

func (s *Server) hSiteBranding(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, s.brandingPublicInfo(r.Context()))
}

func (s *Server) hSitePlugins(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	out := newPyObj()
	pluginsObj := newPyObj()
	// 对齐 site.get_plugins：只读 plugin_registry 表行（Python
	// registry.list_rows 不合并内存内置项；内置项靠启动 sync
	// 落行后才出现）。
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, status FROM plugin_registry ORDER BY id`)
	if err == nil {
		for rows.Next() {
			var id, status string
			if err := rows.Scan(&id, &status); err != nil {
				continue
			}
			item := newPyObj()
			item.Set("enabled", status == plugins.StatusEnabled)
			item.Set("status", status)
			pluginsObj.Set(id, item)
		}
		rows.Close()
		out.Set("plugins", pluginsObj)
	} else {
		out.Set("plugins", newPyObj())
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hSiteWebSoftdecode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	out := newPyObj()
	out.Set("enabled", s.softdecodeEnabled(r.Context()))
	writeJSON(w, http.StatusOK, out)
}

// hSiteWebRemux 是网页 remux 播放器灰度开关的公开只读端点（Phase 0）：
// 结构对齐 /api/site/web-softdecode（{"enabled": bool}），默认 false。
func (s *Server) hSiteWebRemux(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	out := newPyObj()
	out.Set("enabled", s.webRemuxEnabled(r.Context()))
	writeJSON(w, http.StatusOK, out)
}

func drawerFallback() *PyObj {
	out := newPyObj()
	nav := []any{}
	for _, item := range []struct{ icon, label, url string }{
		{"home", "首页", "/"}, {"tag", "定价", "/pricing"},
	} {
		entry := newPyObj()
		entry.Set("icon", item.icon)
		entry.Set("label", item.label)
		entry.Set("url", item.url)
		entry.Set("external", false)
		nav = append(nav, entry)
	}
	out.Set("nav_items", nav)
	out.Set("channels_title", "社区渠道")
	out.Set("channels", []any{})
	cta := newPyObj()
	cta.Set("label", "进入后台")
	cta.Set("url", "")
	out.Set("cta", cta)
	return out
}

func (s *Server) hSiteDrawer(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, s.drawerPublicInfo(r.Context()))
}

func (s *Server) hSitePrivacyPolicy(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, s.privacyPublicInfo(r.Context()))
}

func (s *Server) hSiteLanding(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, s.landingReadConfig(r.Context()))
}

func (s *Server) hSiteCommunity(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, s.communityPublicInfo(r.Context()))
}

func (s *Server) hSiteTGLoginEntry(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	username := ""
	if s.bot != nil {
		username = s.bot.GetBotUsername(r.Context())
	}
	out := newPyObj()
	out.Set("bot_username", username)
	writeJSON(w, http.StatusOK, out)
}

// ---- library-stats（进程缓存 600s / 失败负缓存 30s /
// single-flight 非阻塞） ----

type libStatsEntry struct {
	at     time.Time
	values map[string]int64
}

var (
	libStatsMu    sync.Mutex
	libStatsCache *libStatsEntry
	libStatsBusy  bool
)

func (s *Server) countLibraryStats(ctx context.Context) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT item_type, COUNT(*) FROM emby_items
		WHERE deleted_at IS NULL AND merged_into_id IS NULL
		GROUP BY item_type`)
	if err != nil {
		return nil, err
	}
	counts := map[string]int64{}
	for rows.Next() {
		var itemType string
		var n int64
		if err := rows.Scan(&itemType, &n); err != nil {
			rows.Close()
			return nil, err
		}
		counts[itemType] += n
	}
	rows.Close()
	var libraries int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM emby_libraries WHERE is_enabled IS TRUE`).Scan(&libraries); err != nil {
		return nil, err
	}
	works := counts["movie"] + counts["series"]
	var total int64
	for _, n := range counts {
		total += n
	}
	return map[string]int64{
		"works": works, "episodes": counts["episode"],
		"total_items": total, "libraries": libraries,
	}, nil
}

func (s *Server) hSiteLibraryStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	now := time.Now()
	libStatsMu.Lock()
	cached := libStatsCache
	if cached != nil {
		ttl := 600 * time.Second
		if len(cached.values) == 0 {
			ttl = 30 * time.Second
		}
		if now.Sub(cached.at) < ttl {
			libStatsMu.Unlock()
			writeLibStats(w, cached.values)
			return
		}
	}
	if libStatsBusy {
		libStatsMu.Unlock()
		if cached != nil {
			writeLibStats(w, cached.values)
		} else {
			writeLibStats(w, map[string]int64{})
		}
		return
	}
	libStatsBusy = true
	libStatsMu.Unlock()
	values, err := s.countLibraryStats(r.Context())
	libStatsMu.Lock()
	libStatsBusy = false
	if err == nil {
		libStatsCache = &libStatsEntry{at: now, values: values}
	} else if libStatsCache == nil {
		values = map[string]int64{}
	} else {
		values = libStatsCache.values
	}
	libStatsMu.Unlock()
	writeLibStats(w, values)
}

func writeLibStats(w http.ResponseWriter, values map[string]int64) {
	out := newPyObj()
	out.Set("works", values["works"])
	out.Set("episodes", values["episodes"])
	out.Set("total_items", values["total_items"])
	out.Set("libraries", values["libraries"])
	writeJSON(w, http.StatusOK, out)
}

// ---- 公开地址口径（emby_server/public_url.py） ----

func withoutDefaultPort(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		host := u.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		u.Host = host
		return u.String()
	}
	return raw
}

func configuredPublicURL() string {
	v := strings.TrimRight(strings.TrimSpace(os.Getenv("EMBY_PUBLIC_URL")), "/")
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		return ""
	}
	return withoutDefaultPort(v)
}

// clientBaseURL 对齐 public_url.client_base_url：env 优先；
// 否则请求 base（harness/生产同形态：无可信转发头时走 raw
// base；转发头信任名单在 domain_guard，biz 侧请求未携带该
// 标记时按 raw 处理）。
func clientBaseURL(r *http.Request) string {
	if v := configuredPublicURL(); v != "" {
		return v
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	base := scheme + "://" + r.Host
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return ""
	}
	return withoutDefaultPort(strings.TrimRight(base, "/"))
}

// resolveEmbyBaseURL 对齐 portal.resolve_emby_base_url。
func (s *Server) resolveEmbyBaseURL(ctx context.Context, realmID *int64, r *http.Request) string {
	if realmID != nil {
		if realm, err := s.realmFullByID(ctx, nil, *realmID); err == nil && realm != nil {
			if strings.TrimSpace(realm.URL) != "" {
				return strings.TrimRight(strings.TrimSpace(realm.URL), "/")
			}
		}
		mode := "managed_ea"
		if v := s.realmConfigGet(ctx, nil, "emby_active_mode", realmID, ""); v != "" {
			mode = strings.ToLower(v)
		}
		key := "emby_managed_url"
		if mode == "external" {
			key = "emby_external_url"
		}
		if v := strings.TrimRight(s.realmConfigGet(ctx, nil, key, realmID, ""), "/"); v != "" {
			return v
		}
		legacyID, lerr := s.legacyRealmID(ctx, nil)
		if lerr == nil && *realmID != legacyID {
			return ""
		}
	}
	if v := configuredPublicURL(); v != "" {
		return v
	}
	base := clientBaseURL(r)
	if strings.HasPrefix(base, "http://") || strings.HasPrefix(base, "https://") {
		return base
	}
	return ""
}

// ---- login-posters（进程缓存按桶、随机 36 条） ----

type posterEntry struct {
	at    time.Time
	items []any
	base  string
}

var (
	postersMu    sync.Mutex
	postersCache = map[string]*posterEntry{}
	postersBusy  bool
)

func (s *Server) hSiteLoginPosters(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	bucket := ""
	if configuredPublicURL() == "" {
		bucket = clientBaseURL(r)
	}
	now := time.Now()
	postersMu.Lock()
	entry := postersCache[bucket]
	if entry != nil {
		ttl := 30 * time.Second
		if len(entry.items) > 0 {
			ttl = 600 * time.Second
		}
		if now.Sub(entry.at) < ttl {
			items, base := entry.items, entry.base
			postersMu.Unlock()
			writePosters(w, items, base)
			return
		}
	}
	if postersBusy {
		postersMu.Unlock()
		if entry != nil {
			writePosters(w, entry.items, entry.base)
		} else {
			writePosters(w, []any{}, "")
		}
		return
	}
	postersBusy = true
	postersMu.Unlock()

	items := []any{}
	base := ""
	qerr := func() error {
		rows, err := s.pool.Query(ctx, `
			SELECT guid, name FROM emby_items
			WHERE deleted_at IS NULL AND is_hidden IS FALSE
			  AND item_type IN ('movie', 'series')
			  AND (COALESCE(poster_path, '') != ''
			    OR COALESCE(primary_image_url, '') != '')
			ORDER BY random() LIMIT 36`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var guid, name *string
			if err := rows.Scan(&guid, &name); err != nil {
				return err
			}
			item := newPyObj()
			item.Set("id", guid)
			item.Set("name", name)
			items = append(items, item)
		}
		realmID, aerr := s.activeRealmID(ctx, nil)
		if aerr == nil {
			base = s.resolveEmbyBaseURL(ctx, &realmID, r)
		}
		return nil
	}()
	postersMu.Lock()
	postersBusy = false
	if qerr == nil {
		if len(postersCache) >= 32 {
			// 溢出淘汰最旧桶（刚写入桶不参与）。
			var oldestKey string
			var oldestAt time.Time
			for k, e := range postersCache {
				if oldestKey == "" || e.at.Before(oldestAt) {
					oldestKey, oldestAt = k, e.at
				}
			}
			if oldestKey != "" {
				delete(postersCache, oldestKey)
			}
		}
		postersCache[bucket] = &posterEntry{at: now, items: items, base: base}
	} else if entry != nil {
		entry.at = now
		items, base = entry.items, entry.base
	}
	postersMu.Unlock()
	writePosters(w, items, base)
}

func writePosters(w http.ResponseWriter, items []any, base string) {
	out := newPyObj()
	out.Set("items", items)
	out.Set("emby_base_url", base)
	writeJSON(w, http.StatusOK, out)
}

// ---- guide 服务器地址 ----

func (s *Server) guideServerAddress(ctx context.Context) string {
	if v := configuredPublicURL(); v != "" {
		return v
	}
	v := strings.TrimRight(strings.TrimSpace(
		s.cfg.GetString(ctx, "client_server_address", "https://cdn.aetrix.love")), "/")
	if v == "" {
		return "https://cdn.aetrix.love"
	}
	return v
}

func (s *Server) hUserGuideServerAddress(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	out := newPyObj()
	grant, gerr := s.viewGrant(ctx, s.pool, user.ID, 0)
	if gerr != nil || !grant {
		out.Set("visible", false)
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Set("visible", true)
	out.Set("server_address", s.guideServerAddress(ctx))
	writeJSON(w, http.StatusOK, out)
}
