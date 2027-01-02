package proto

import (
	"context"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// 本文件对齐 gate-shell-repo/backend/emby_server 的 facets.py
// （菜单名/分面取值）与 api.py 的 Genres/Studios/Years/Tags/
// OfficialRatings/Persons 端点。进程内缓存（规格 §8 强化）：
// Python 侧本身就有进程级缓存——_filters_payload 的结果缓存
// TTL = EMBY_FILTERS_CACHE_TTL（默认 300 秒）、facets 模块的
// kind_values/kind_values_visible 结果缓存 TTL = 600 秒。两类
// 载荷都不含用户维度：_filters_payload 明文不叠 library_scope
// （api.py 原注释：「全站聚合不按用户收窄」），kind_values 无
// 库范围概念，kind_values_visible 仅叠进程级 env 决定的身份
// 门——同一进程内对所有用户同值。故进程内缓存不串人，TTL 与
// Python 对齐（_filters_payload 的 TTL 随同名 env 热读）。

const facetKindTTL = 600 * time.Second

// facetMenuStaleBound 是名单缓存的陈旧供数上界（SWR，
// 2026-12-17 /Studios 尖峰治本，与 readapi facetStaleBound
// 同口径 24 小时）：新鲜期仍为 facetKindTTL 600 秒，过期
// 先供陈旧名单、后台单飞刷新；从未算过或陈旧超界才同步
// 回源。端点稀有（/Studios 三晚高峰只出现 1 次）时纯 TTL
// 必冷，名单回源实测约 100ms 也不许同步压在用户请求上。
const facetMenuStaleBound = 24 * time.Hour

// facetRefreshBackoff 是名单 SWR 后台刷新的退避（与
// readapi 侧同口径 10 秒）。
const facetRefreshBackoff = 10 * time.Second

// studiosSegments 是 H1 /Studios 的四段计时（批 1 观测先行）：
// 名单段（menuNames）与命名项段（namedItems）各分 Studio /
// Network，记耗时（毫秒）、条目数与缓存状态。
type studiosSegments struct {
	StudioMenuMs      int64
	StudioMenuCache   string
	StudioMenuCount   int
	NetworkMenuMs     int64
	NetworkMenuCache  string
	NetworkMenuCount  int
	StudioItemsMs     int64
	StudioItemsCache  string
	StudioItemsCount  int
	NetworkItemsMs    int64
	NetworkItemsCache string
	NetworkItemsCount int
	TotalMs           int64
	TotalCount        int
}

// logStudiosSegments 打一行 H1 分段日志（合法 JSON，带
// request_id）。只记观测字段，不改响应行为。log 未设时静默跳过——
// 日志绝不许打断一次请求（回归：无 log 的测试 Server 调
// handleStudios 曾在此空指针 panic）。
func (s *Server) logStudiosSegments(ctx context.Context, seg studiosSegments) {
	if s.log == nil {
		return
	}
	args := []any{
		"studio_menu_ms", seg.StudioMenuMs, "studio_menu_cache", seg.StudioMenuCache,
		"studio_menu_count", seg.StudioMenuCount,
		"network_menu_ms", seg.NetworkMenuMs, "network_menu_cache", seg.NetworkMenuCache,
		"network_menu_count", seg.NetworkMenuCount,
		"studio_items_ms", seg.StudioItemsMs, "studio_items_cache", seg.StudioItemsCache,
		"studio_items_count", seg.StudioItemsCount,
		"network_items_ms", seg.NetworkItemsMs, "network_items_cache", seg.NetworkItemsCache,
		"network_items_count", seg.NetworkItemsCount,
		"total_ms", seg.TotalMs, "total_count", seg.TotalCount,
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		args = append(args, "request_id", rid)
	}
	s.log.Info("studios segments", args...)
}

// personsSegments 是 H4 /Persons 的两段计时（批 1 观测先行）：
// 全量分组查询段与内存切片＋DTO 拼装段，记耗时（毫秒）与行数。
type personsSegments struct {
	QueryMs  int64
	Rows     int
	DTOMs    int64
	PageRows int
	Total    int64
	TotalMs  int64
}

// logPersonsSegments 打一行 H4 分段日志（合法 JSON，带
// request_id）。只记观测字段，不改响应行为。log 未设时静默跳过——
// 日志绝不许打断一次请求（与 logStudiosSegments 同款守卫）。
func (s *Server) logPersonsSegments(ctx context.Context, seg personsSegments) {
	if s.log == nil {
		return
	}
	args := []any{
		"query_ms", seg.QueryMs, "rows", seg.Rows,
		"dto_ms", seg.DTOMs, "page_rows", seg.PageRows,
		"total", seg.Total, "total_ms", seg.TotalMs,
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		args = append(args, "request_id", rid)
	}
	s.log.Info("persons segments", args...)
}

type facetCache struct {
	mu      sync.Mutex
	kinds   map[string]facetEntry[[]string]
	visible map[string]facetEntry[[]string]
	filters *facetEntry[readapi.M]
	cfg     *config.Config
	// SWR 后台刷新单飞 + 退避（key 为 kinds:/visible: 前缀
	// + kind），零值懒初始化。
	refreshing map[string]bool
	refreshAt  map[string]time.Time
}

type facetEntry[T any] struct {
	at  time.Time
	val T
}

func newFacetCache(cfg *config.Config) *facetCache {
	return &facetCache{
		kinds:   map[string]facetEntry[[]string]{},
		visible: map[string]facetEntry[[]string]{},
		cfg:     cfg,
	}
}

// kindValues 缓存版 facets.kind_values（新鲜期 600 秒 +
// SWR 陈旧供数）。第二返回值报告供数状态（批 1 观测先行，
// 供 /Studios 分段计时）：hit＝新鲜命中，stale＝陈旧供数
// （后台刷新已触发），miss＝同步回源 readapi.KindValues
// （readapi 侧自身的缓存/回源不由本标志表达）。
func (s *Server) kindValues(ctx context.Context, kind string) ([]string, string) {
	return s.kindValuesSWR(ctx, kind, false)
}

// kindValuesVisible 缓存版 facets.kind_values_visible（新鲜
// 期 600 秒 + SWR；门关时与 kind_values 同源同缓存键空间，
// Python 侧两者共用同一 _cache，这里分开存、行为等价）。
func (s *Server) kindValuesVisible(ctx context.Context, kind string) []string {
	vals, _ := s.kindValuesSWR(ctx, kind, true)
	return vals
}

// kindValuesSWR 名单缓存三档供数：新鲜直供；陈旧窗口内
// 先供陈旧名单、后台单飞刷新；从未算过或陈旧超界同步
// 回源。回源结果为 nil（查询失败，readapi 口径）时不写
// 缓存——旧实现把 nil 也缓存 600 秒，失败会被放大成
// 10 分钟空名单，SWR 后还会冲掉陈旧好值，故改。
func (s *Server) kindValuesSWR(ctx context.Context, kind string, visible bool) ([]string, string) {
	c := s.facets
	cache := c.kinds
	prefix := "kinds:"
	if visible {
		cache = c.visible
		prefix = "visible:"
	}
	c.mu.Lock()
	if e, ok := cache[kind]; ok {
		age := time.Since(e.at)
		if age < facetKindTTL {
			v := e.val
			c.mu.Unlock()
			return v, "hit"
		}
		if age < facetKindTTL+facetMenuStaleBound {
			v := e.val
			c.mu.Unlock()
			s.refreshKindValuesAsync(kind, visible, prefix)
			return v, "stale"
		}
	}
	c.mu.Unlock()
	if s.shared == nil {
		return nil, "miss"
	}
	vals := s.shared.KindValues(ctx, kind, visible)
	if vals != nil {
		c.mu.Lock()
		cache[kind] = facetEntry[[]string]{at: time.Now(), val: vals}
		c.mu.Unlock()
	}
	return vals, "miss"
}

// refreshKindValuesAsync 后台刷新名单缓存（SWR）：单飞 +
// 退避闸门，脱钩 ctx 60 秒上限；失败（nil）保留陈旧名单。
func (s *Server) refreshKindValuesAsync(kind string, visible bool, prefix string) {
	if s.shared == nil {
		return
	}
	c := s.facets
	key := prefix + kind
	c.mu.Lock()
	if c.refreshing == nil {
		c.refreshing = map[string]bool{}
		c.refreshAt = map[string]time.Time{}
	}
	if c.refreshing[key] || time.Since(c.refreshAt[key]) < facetRefreshBackoff {
		c.mu.Unlock()
		return
	}
	c.refreshing[key] = true
	c.refreshAt[key] = time.Now()
	c.mu.Unlock()
	safego.Go(s.log, "proto-facet-kind-refresh", func() {
		defer func() {
			c.mu.Lock()
			delete(c.refreshing, key)
			c.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		vals := s.shared.KindValues(ctx, kind, visible)
		if vals == nil {
			return
		}
		c.mu.Lock()
		if visible {
			c.visible[kind] = facetEntry[[]string]{at: time.Now(), val: vals}
		} else {
			c.kinds[kind] = facetEntry[[]string]{at: time.Now(), val: vals}
		}
		c.mu.Unlock()
	})
}

// filtersPayload 缓存版 _filters_payload（TTL 随
// EMBY_FILTERS_CACHE_TTL，默认 300 秒，对齐 api.py 的
// _filters_cache 口径：命中直接回缓存对象）。构建失败回
// error（Python 侧 DB 异常上抛 500），不写缓存。
func (s *Server) filtersPayload(ctx context.Context) (readapi.M, error) {
	c := s.facets
	ttl := filtersCacheTTL()
	c.mu.Lock()
	if c.filters != nil && time.Since(c.filters.at) < ttl {
		v := c.filters.val
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()
	payload, err := s.shared.FiltersPayload(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.filters = &facetEntry[readapi.M]{at: time.Now(), val: payload}
	c.mu.Unlock()
	return payload, nil
}

func filtersCacheTTL() time.Duration {
	if v := strings.TrimSpace(os.Getenv("EMBY_FILTERS_CACHE_TTL")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return time.Duration(n) * time.Second
		}
	}
	return 300 * time.Second
}

// ---- 命名项（_named_items） ----

// namedUserData 对齐 api.py _named_items 的 UserData（字段序与
// Python dict 插入序一致；PlayedPercentage 在 Python 是 float
// 0.0，用 pyFloat 保持 "0.0" 形态）。
type namedUserData struct {
	PlaybackPositionTicks int64   `json:"PlaybackPositionTicks"`
	PlayCount             int     `json:"PlayCount"`
	Played                bool    `json:"Played"`
	IsFavorite            bool    `json:"IsFavorite"`
	PlayedPercentage      pyFloat `json:"PlayedPercentage"`
	ItemID                string  `json:"ItemId"`
	Key                   string  `json:"Key"`
}

// namedItem 对齐 _named_items 的单项 DTO（Type 为 kind 原样、
// Id 为 md5("kind:name")、MediaType 恒 "Unknown"）。
type namedItem struct {
	Name              string         `json:"Name"`
	ServerID          string         `json:"ServerId"`
	ID                string         `json:"Id"`
	Type              string         `json:"Type"`
	MediaType         string         `json:"MediaType"`
	ImageTags         map[string]any `json:"ImageTags"`
	BackdropImageTags []any          `json:"BackdropImageTags"`
	ImageBlurHashes   map[string]any `json:"ImageBlurHashes"`
	UserData          namedUserData  `json:"UserData"`
}

type namedItemsResult struct {
	Items            []namedItem `json:"Items"`
	TotalRecordCount int         `json:"TotalRecordCount"`
	StartIndex       int         `json:"StartIndex"`
}

func (s *Server) namedItems(ctx context.Context, kind string, names []string) namedItemsResult {
	serverID := s.shared.ServerID()
	items := make([]namedItem, 0, len(names))
	for _, name := range names {
		gid := guidOf(kind, name)
		// Genre/Studio 带派生封面时发 Primary tag（借有海报的
		// 成员条目，见 readapi.FacetCoverTag）；其余 kind 与无
		// 可用封面时维持空表，与 Python _named_items 同形。
		imageTags := map[string]any{}
		if tag, ok := s.shared.FacetCoverTag(ctx, kind, name); ok {
			imageTags["Primary"] = tag
		}
		// Backdrop 同口径宣告（2026-12-07 治本补）：派生得出
		// 横图时发 BackdropImageTags，宽卡客户端据此向图片
		// 端点取服务端借图（facetCoverItem 对 Backdrop 按
		// backdropID 出图）；此前恒发空数组，宽卡只能拿分区
		// 条目自行拼贴。无可用横图时维持空数组。
		backdropTags := []any{}
		if tag, ok := s.shared.FacetCoverBackdropTag(ctx, kind, name); ok {
			backdropTags = []any{tag}
		}
		// 厂牌 logo（2026-12-09 播出平台 PR-3）：Studio/Network
		// 有 TMDB logo_path 时发 Logo tag，客户端凭此向图片
		// 端点取 logo；无 logo 时不发、不回落借图封面（Logo
		// 与 Primary/Backdrop 各自独立宣告，借图不冒充 logo）。
		if tag, ok := s.shared.FacetLogoTag(ctx, kind, name); ok {
			imageTags["Logo"] = tag
		}
		items = append(items, namedItem{
			Name:              name,
			ServerID:          serverID,
			ID:                gid,
			Type:              kind,
			MediaType:         "Unknown",
			ImageTags:         imageTags,
			BackdropImageTags: backdropTags,
			ImageBlurHashes:   map[string]any{},
			UserData: namedUserData{
				PlaybackPositionTicks: 0,
				PlayCount:             0,
				Played:                false,
				IsFavorite:            false,
				PlayedPercentage:      0,
				ItemID:                gid,
				Key:                   gid,
			},
		})
	}
	return namedItemsResult{Items: items, TotalRecordCount: len(items), StartIndex: 0}
}

// menuNames 对齐 facets._menu_names：分面就绪 → kind_values
// 排序；未就绪 → 文本列整列切分去重排序（列直查同样带软删
// 过滤，S2 对拍阶段 B 实证）。第二返回值是名单来源（批 1 观测
// 先行）：hit＝新鲜命中 proto 名单缓存，stale＝陈旧供数
// （SWR，后台刷新），miss＝同步回源 readapi，fallback＝
// 分面未就绪走整表回退扫描。
func (s *Server) menuNames(ctx context.Context, kind, column string) ([]string, string) {
	if s.shared.FacetsReady(ctx) {
		vals, state := s.kindValues(ctx, kind)
		out := append([]string(nil), vals...)
		sort.Strings(out)
		return out, state
	}
	where := column + " IS NOT NULL AND " + column + " <> ''"
	if s.shared.SoftDeleteOn() {
		// 列直查同样吃 ORM 软删钩子（S2 对拍阶段 B 实证：软删
		// 条目独有的流派/厂牌不进回退菜单），与 Python 一致。
		where += " AND deleted_at IS NULL"
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+column+` FROM emby_items WHERE `+where)
	if err != nil {
		return []string{}, "fallback"
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var cell string
		if err := rows.Scan(&cell); err != nil {
			continue
		}
		// Python 原口径：split(",") 后只滤空串，不 strip
		// （"动作, 科幻" 会留下带前导空格的 " 科幻"）。
		for _, part := range strings.Split(cell, ",") {
			if part != "" {
				set[part] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out, "fallback"
}

// handleGenres 对齐 compat_routes.genres_list
// （_menu_names(KIND_GENRE, MediaItem.genres)）。
func (s *Server) handleGenres(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	names, _ := s.menuNames(r.Context(), "genre", "genres")
	// 批 2：先一次批量算出全部流派的派生封面回填缓存，
	// 再逐名拼 DTO（逐名取只命中缓存，不再每名两次回源）。
	s.shared.FacetCoversFor(r.Context(), "Genre", names)
	writeJSON(w, http.StatusOK, s.namedItems(r.Context(), "Genre", names))
}

// handleGenreByName 对齐 api.get_genre：单项同形 DTO，不查
// 存在性。
func (s *Server) handleGenreByName(w http.ResponseWriter, r *http.Request, params map[string]string) {
	name := params["name"]
	writeJSON(w, http.StatusOK, s.namedItems(r.Context(), "Genre", []string{name}).Items[0])
}

// handleStudios 对齐 compat_routes.studios_list
// （_menu_names(KIND_STUDIO, MediaItem.studios)）。
// 2026-12-09 播出平台 PR-2：networks 同端吐出，但与 studios
// 分开——分开的 kind：studios 仍是 Type "Studio"，networks 是
// Type "Network"（GUID 按 kind 区分，md5("Network:name")）。
// 播放器按 Name 认平台，分开的 kind 让平台行能读到网络名，
// 而 studios 列表本身不混进网络名（出品公司语义不被污染）。
// 顺序：studios（已排序）在前、networks（已排序）在后，旧前缀
// 保持稳定。Network 项无派生封面（facetKindOf 不认 Network
// kind，Primary/Backdrop 维持空）；logo 是 PR-3 的事：有
// TMDB logo_path 的 Studio/Network 项在 ImageTags 里发 Logo
// tag（见 namedItems 的 FacetLogoTag），无 logo 的不发。
func (s *Server) handleStudios(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	start := time.Now()
	// 分段计时（批 1 观测先行）：名单段（menuNames）与命名项段
	// （namedItems）各两段，分别记耗时、条目数与缓存状态。
	// 名单段：hit＝新鲜命中，stale＝SWR 陈旧供数，miss＝同步
	// 回源 readapi，fallback＝分面未就绪走整表回退扫描。
	// 命名项段状态由 readapi.FacetCoversState 在逐名解析前
	// 只读 peek 判定（hot/stale/cold）：Studio 看派生封面
	// （逐名）＋logo 映射（整 kind），Network 只看 logo
	// 映射（无派生封面）。cold 段同步冷重建为秒级（封面
	// 批量窗口查询＋logo 全表扫，2026-12-17 实测尖峰
	// 2.9 秒），hot/stale 段为毫秒级——SWR 后 cold 只应
	// 出现在部署后首调预热未完或陈旧超界时。
	t0 := time.Now()
	studioNames, studioMenuCache := s.menuNames(ctx, "studio", "studios")
	studioMenuMs := time.Since(t0).Milliseconds()
	t0 = time.Now()
	networkNames, networkMenuCache := s.menuNames(ctx, "network", "networks")
	networkMenuMs := time.Since(t0).Milliseconds()
	// 批 2：先一次批量算出全部厂牌的派生封面回填缓存，再逐名
	// 拼 DTO（逐名取只命中缓存，不再每名跑 DISTINCT + 成员查询）。
	// Network 无派生封面（facetKindOf 不认），不预热。
	// 状态判定必须在预热前 peek（预热后恒为 hot），预热计入
	// Studio 命名项段（分段日志仍能闭合 total）。
	t0 = time.Now()
	studioItemsCache := s.shared.FacetCoversState("Studio", studioNames)
	s.shared.FacetCoversFor(ctx, "Studio", studioNames)
	studios := s.namedItems(ctx, "Studio", studioNames)
	studioItemsMs := time.Since(t0).Milliseconds()
	t0 = time.Now()
	networkItemsCache := s.shared.FacetCoversState("Network", networkNames)
	networks := s.namedItems(ctx, "Network", networkNames)
	networkItemsMs := time.Since(t0).Milliseconds()
	items := append(studios.Items, networks.Items...)
	s.logStudiosSegments(ctx, studiosSegments{
		StudioMenuMs: studioMenuMs, StudioMenuCache: studioMenuCache,
		StudioMenuCount: len(studioNames),
		NetworkMenuMs:   networkMenuMs, NetworkMenuCache: networkMenuCache,
		NetworkMenuCount: len(networkNames),
		StudioItemsMs:    studioItemsMs, StudioItemsCache: studioItemsCache,
		StudioItemsCount: len(studios.Items),
		NetworkItemsMs:   networkItemsMs, NetworkItemsCache: networkItemsCache,
		NetworkItemsCount: len(networks.Items),
		TotalMs:           time.Since(start).Milliseconds(), TotalCount: len(items),
	})
	writeJSON(w, http.StatusOK, namedItemsResult{Items: items, TotalRecordCount: len(items), StartIndex: 0})
}

// PrewarmFacets 启动预热 facet 名单/封面/logo 缓存
// （2026-12-17 /Studios 尖峰治本）：SWR 陈旧供数兜长间隔
// 复访，但部署后首调无陈旧可供、仍会同步冷重建（实测
// 2.9 秒）——进程启动后后台先算一遍，首调即 hot；预热
// 未完时用户冷调与预热经 singleflight 合并、不重复算。
// 同步执行，调用方放后台 goroutine；顺序串行（名单 →
// 封面 → logo）对 DB 温和，不与启动期其他负载抢。
// facets 未就绪时跳过（名单走文本列回退、无缓存可预热，
// 强算只会白扫整表）。失败只记日志，绝不阻断启动。
func (s *Server) PrewarmFacets(ctx context.Context) {
	if s.shared == nil || s.facets == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	start := time.Now()
	if !s.shared.FacetsReady(ctx) {
		if s.log != nil {
			s.log.Info("facet prewarm skipped: facets not ready")
		}
		return
	}
	studioNames, _ := s.menuNames(ctx, "studio", "studios")
	networkNames, _ := s.menuNames(ctx, "network", "networks")
	genreNames, _ := s.menuNames(ctx, "genre", "genres")
	s.shared.FacetCoversFor(ctx, "Studio", studioNames)
	s.shared.FacetCoversFor(ctx, "Genre", genreNames)
	s.shared.PrewarmFacetLogos(ctx)
	if s.log != nil {
		s.log.Info("facet prewarm done",
			"studio_count", len(studioNames),
			"network_count", len(networkNames),
			"genre_count", len(genreNames),
			"ms", time.Since(start).Milliseconds())
	}
}

// payloadKind 取 _filters_payload 的一段并包成命名项（kind：
// Years→"Year"、Tags→"Tag"、OfficialRatings→
// "ParentalRating"）。
func (s *Server) payloadKind(w http.ResponseWriter, r *http.Request, kind string, pick func(readapi.M) []string) {
	payload, err := s.filtersPayload(r.Context())
	if err != nil {
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, s.namedItems(r.Context(), kind, pick(payload)))
}

// handleYears 对齐 api.list_years（_filters_payload 的 Years
// 段转字符串）。
func (s *Server) handleYears(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.payloadKind(w, r, "Year", func(p readapi.M) []string {
		years, _ := p["Years"].([]any)
		out := make([]string, 0, len(years))
		for _, y := range years {
			if n, ok := y.(int64); ok {
				out = append(out, strconv.FormatInt(n, 10))
			}
		}
		return out
	})
}

// handleTags 对齐 api.list_tags。
func (s *Server) handleTags(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.payloadKind(w, r, "Tag", func(p readapi.M) []string { return anyStrList(p["Tags"]) })
}

// handleOfficialRatings 对齐 api.list_official_ratings。
func (s *Server) handleOfficialRatings(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.payloadKind(w, r, "OfficialRating", func(p readapi.M) []string { return anyStrList(p["OfficialRatings"]) })
}

// ---- 人物（api.list_persons） ----

// personEntry 对齐 list_persons 的条目 DTO（字段序同 Python
// dict；ImageTags 在人物有图时为 {"Primary": str(id)}，无图
// 为 {}）。
type personEntry struct {
	Name              string         `json:"Name"`
	ID                string         `json:"Id"`
	Type              string         `json:"Type"`
	ImageTags         map[string]any `json:"ImageTags"`
	BackdropImageTags []any          `json:"BackdropImageTags"`
}

type personsResult struct {
	Items            []personEntry `json:"Items"`
	TotalRecordCount int64         `json:"TotalRecordCount"`
	StartIndex       int           `json:"StartIndex"`
}

// handlePersons 对齐 api.list_persons：emby_people 按姓名分组
// （MIN(id) 为代表行、MAX(image) 判有图），姓名升序，
// StartIndex/Limit 分页（Limit 经 qint 默认 5000 钳 [0,5000]、
// StartIndex 默认 0 钳 [0,100000]——注意 Python 这里收的是
// str 原样参数、不是标准 qlimit）。
//
// 工程攻坚批 5：分页下推 SQL（GROUP BY … LIMIT/OFFSET），
// 总数另查分组计数，不再全量分组拉回内存切片。排序、总数、
// 分页边界与旧口径逐字段一致（persons_pagination_test 对拍）。
func (s *Server) handlePersons(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	segStart := time.Now()
	limit := qint(r, "Limit", 5000, 0, 5000)
	start := qstart(r)
	// 分段计时（批 1 观测先行）：下推查询段（页＋总数两查）
	// 与 DTO 拼装段，分别记耗时与行数。Rows 记本页拉回行数
	// （批 5 前为全量组数，下推后不再全量拉回）。
	queryT0 := time.Now()
	page, total, err := s.personsPageRows(ctx, limit, start)
	if err != nil {
		fail500(w)
		return
	}
	queryMs := time.Since(queryT0).Milliseconds()
	dtoT0 := time.Now()
	items := personEntries(page)
	s.logPersonsSegments(ctx, personsSegments{
		QueryMs: queryMs, Rows: len(page),
		DTOMs: time.Since(dtoT0).Milliseconds(), PageRows: len(items),
		Total: total, TotalMs: time.Since(segStart).Milliseconds(),
	})
	writeJSON(w, http.StatusOK, personsResult{Items: items, TotalRecordCount: total, StartIndex: start})
}

// personRow 是 /Persons 分组行（姓名、代表 id、组内最大 image）。
type personRow struct {
	name string
	pid  int64
	img  *string
}

const (
	// personsTotalCacheTTL 是 /Persons 分组总数缓存的 TTL：名字集合
	// 随扫描/刮削缓慢变化，翻页不必每次都做 151ms 的 Seq Scan +
	// HashAggregate；5 分钟内总数最多滞后一轮新增/删名字。
	personsTotalCacheTTL = 5 * time.Minute
	// personsTotalCacheKey：总数查询无用户/库/分页维度，恒单键。
	personsTotalCacheKey = "all"
)

// personsTotalCacheMap 返回分组总数 TTL 缓存（New 已初始化；极简
// 测试 Server 直接 &Server{pool: pool} 时懒初始化一次，并发安全）。
func (s *Server) personsTotalCacheMap() *readapi.TTLMap[string, int64] {
	s.personsTotalOnce.Do(func() {
		if s.personsTotalCache == nil {
			s.personsTotalCache = readapi.NewTTLMap[string, int64](personsTotalCacheTTL)
		}
	})
	return s.personsTotalCache
}

// personsPageRows 下推取一页分组行＋分组总数。总数用分组子查询
// 计数（COUNT(DISTINCT name) 会漏掉 name 为 NULL 的组，与旧
// 口径 len(全量组) 不一致，故不用）；总数结果经进程内 TTL 缓存
// （5 分钟），页查询仍每次现查。
func (s *Server) personsPageRows(ctx context.Context, limit, start int) ([]personRow, int64, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT name, MIN(id), MAX(image) FROM emby_people
		  GROUP BY name ORDER BY name LIMIT $1 OFFSET $2`, limit, start)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	page := []personRow{}
	for rows.Next() {
		var pr personRow
		if err := rows.Scan(&pr.name, &pr.pid, &pr.img); err != nil {
			return nil, 0, err
		}
		page = append(page, pr)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	total, err := s.personsTotalCacheMap().Get(personsTotalCacheKey, func() (int64, error) {
		var n int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM (SELECT 1 FROM emby_people GROUP BY name) g`,
		).Scan(&n); err != nil {
			return 0, err
		}
		return n, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return page, total, nil
}

// personsPage 取一页人物 DTO＋总数（handlePersons 的取数面，
// 供对拍测试直调）。
func (s *Server) personsPage(ctx context.Context, limit, start int) ([]personEntry, int64, error) {
	page, total, err := s.personsPageRows(ctx, limit, start)
	if err != nil {
		return nil, 0, err
	}
	return personEntries(page), total, nil
}

// personEntries 把分组行拼成人物 DTO（有图才挂 Primary tag，
// tag 值＝代表行 id，与旧口径一致）。
func personEntries(page []personRow) []personEntry {
	items := make([]personEntry, 0, len(page))
	for _, pr := range page {
		tags := map[string]any{}
		if pr.img != nil && *pr.img != "" {
			tags["Primary"] = strconv.FormatInt(pr.pid, 10)
		}
		items = append(items, personEntry{
			Name:              pr.name,
			ID:                strconv.FormatInt(pr.pid, 10),
			Type:              "Person",
			ImageTags:         tags,
			BackdropImageTags: []any{},
		})
	}
	return items
}

// anyStrList 把 FiltersPayload（readapi.M）里的 []any 字符串
// 列表取回 []string。
func anyStrList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
