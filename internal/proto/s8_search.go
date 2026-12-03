package proto

// S8 搜索面：GET /Search/Hints 与 GET /UnifiedSearch
// （search_api.py + unified_search.py 的 Go 移植）。
//
// 候选管线（预筛/粗排/精排/折叠）经 readapi 桥 SearchSurface
// 复用第 2 步同一套搜索语义，本文件只做参数口径、归一合并与
// DTO 成形。开关口径逐字对齐 Python：UNIFIED_SEARCH_ENABLED
// env 现读、默认关，关时 404；Hints 无开关。

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// envFlagEnabled 对齐 unified_search.unified_search_enabled 与
// play_preflight.preflight_enabled 的同一 env 解析（两模块在
// Python 侧实现逐字相同）：每次调用现读、默认 "0"、strip+lower
// 后不在 {"0","false","no","off",""} 才算开。
func envFlagEnabled(key string) bool {
	v := os.Getenv(key)
	if v == "" {
		v = "0"
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off", "":
		return false
	}
	return true
}

// unifiedSearchEnabled 对齐 unified_search.unified_search_enabled。
func unifiedSearchEnabled() bool { return envFlagEnabled("UNIFIED_SEARCH_ENABLED") }

// preflightEnabled 对齐 play_preflight.preflight_enabled（实现体
// 在 s8_preflight.go）。
func preflightEnabled() bool { return envFlagEnabled("PLAY_PREFLIGHT_ENABLED") }

func strOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func intOrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---- /Search/Hints ----

// searchHintDTO 对齐 search_api.search_hints 的单条成形。
// seriesGUIDs 是本页集条目的 series 行 guid 表（Python 的
// it.series 关系懒加载，缺行 → None）。
func searchHintDTO(it *readapi.Item, seriesGUIDs map[int64]string) map[string]any {
	var runTime any
	if it.DurationTicks != nil && *it.DurationTicks != 0 {
		runTime = *it.DurationTicks
	}
	var mediaType any
	if it.ItemType == "movie" || it.ItemType == "episode" {
		mediaType = "Video"
	}
	var seriesID any
	if it.SeriesID != nil {
		if guid, ok := seriesGUIDs[*it.SeriesID]; ok {
			seriesID = guid
		}
	}
	var imageTag any
	if strVal(it.PrimaryImageURL) != "" || strVal(it.PosterPath) != "" {
		imageTag = "1"
	}
	return map[string]any{
		"ItemId":            it.GUID,
		"Id":                it.GUID,
		"Name":              strOrNil(it.Name),
		"Type":              s4EmbyType(it.ItemType),
		"MediaType":         mediaType,
		"ProductionYear":    intOrNil(it.ProductionYear),
		"RunTimeTicks":      runTime,
		"IndexNumber":       intOrNil(it.EpisodeNumber),
		"ParentIndexNumber": intOrNil(it.SeasonNumber),
		"SeriesId":          seriesID,
		"PrimaryImageTag":   imageTag,
	}
}

// seriesGUIDMap 批量取本页条目 series 行的 guid（一条 ANY 查询，
// 不逐条懒加载）。
func (s *Server) seriesGUIDMap(ctx context.Context, page []*readapi.Item) (map[int64]string, error) {
	out := map[int64]string{}
	var ids []int64
	seen := map[int64]bool{}
	for _, it := range page {
		if it.SeriesID != nil && !seen[*it.SeriesID] {
			seen[*it.SeriesID] = true
			ids = append(ids, *it.SeriesID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id, guid FROM emby_items WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var guid string
		if err := rows.Scan(&id, &guid); err != nil {
			return nil, err
		}
		out[id] = guid
	}
	return out, rows.Err()
}

// handleSearchHints 对齐 search_api.search_hints。
func (s *Server) handleSearchHints(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	q := r.URL.Query()
	term := strings.TrimSpace(q.Get("SearchTerm"))
	limit := qlimit(r, 20)

	total, ranked, err := s.shared.SearchSurface(ctx, authUser(r), term, q.Get("IncludeItemTypes"), true)
	if err != nil {
		fail500(w)
		return
	}
	folded := s.shared.DeduplicateSearchItems(ranked)
	total -= int64(len(ranked) - len(folded))
	page := folded
	if len(page) > limit {
		page = page[:limit]
	}
	seriesGUIDs, err := s.seriesGUIDMap(ctx, page)
	if err != nil {
		fail500(w)
		return
	}
	hints := make([]any, 0, len(page))
	for _, it := range page {
		hints = append(hints, searchHintDTO(it, seriesGUIDs))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"SearchHints":      hints,
		"TotalRecordCount": total,
	})
}

// ---- /UnifiedSearch（unified_search.py 纯逻辑） ----

// unifiedEntry 是一行本站已精排结果（LocalSearchEntry 对应物）。
type unifiedEntry struct {
	Key      string
	Name     *string
	ItemType string
	Year     *int64
}

// unifiedResult 对齐 UnifiedSearchResult（origin/source 恒 local）。
type unifiedResult struct {
	Key      string
	Name     *string
	ItemType string
	Year     *int64
}

// unifiedSource 对齐 SourceStatus。
type unifiedSource struct {
	SourceID string
	Status   string
	Count    int
	Error    any
}

// unifiedMerged 对齐 UnifiedSearchResponse。
type unifiedMerged struct {
	Query   string
	Results []unifiedResult
	Sources []unifiedSource
}

// normalizeUnifiedTitle 对齐 unified_search._normalize_title：
// NFKC → 小写 → 整段删去空白与指定标点。
func normalizeUnifiedTitle(title string) string {
	t := strings.ToLower(norm.NFKC.String(title))
	var sb strings.Builder
	for _, r := range t {
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '-', '_', '.', ',', ':', ';', '!', '?', '(', ')', '[', ']', '{', '}', '\'', '"':
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// pyStrInt 对齐 Python f-string 对 Optional[int] 的渲染：
// None → "None"，其余十进制。
func pyStrInt(p *int64) string {
	if p == nil {
		return "None"
	}
	return strconv.FormatInt(*p, 10)
}

// aggregateKey 对齐 unified_search._aggregate_key：
// tmdb > imdb > 标题+年份；单集追加季集号（类型判定是大小写
// 敏感的 "Episode"，或集号非空）。
func aggregateKey(name, seriesName, itemType string, year *int64, tmdbID, imdbID string, seasonNumber, episodeNumber *int64) string {
	var base string
	switch {
	case tmdbID != "":
		base = "tmdb:" + tmdbID
	case imdbID != "":
		base = "imdb:" + imdbID
	default:
		title := seriesName
		if title == "" {
			title = name
		}
		y := ""
		if year != nil && *year != 0 {
			y = strconv.FormatInt(*year, 10)
		}
		base = "title:" + normalizeUnifiedTitle(title) + ":" + y
	}
	if itemType == "Episode" || episodeNumber != nil {
		base += ":s" + pyStrInt(seasonNumber) + ":e" + pyStrInt(episodeNumber)
	}
	return base
}

// localAggregateKey 对齐 unified_search.local_aggregate_key：
// 年份口径 production_year 优先、scan_year 回落。
func localAggregateKey(name, itemType string, productionYear, scanYear *int64, tmdbID, imdbID *string, seasonNumber, episodeNumber *int64) string {
	year := productionYear
	if year == nil {
		year = scanYear
	}
	return aggregateKey(name, "", itemType, year, strVal(tmdbID), strVal(imdbID), seasonNumber, episodeNumber)
}

// mergeUnifiedResults 对齐 unified_search.merge_search_results：
// 按精排序同键只留首现；空词全空（不 dump 全库）。
func mergeUnifiedResults(entries []unifiedEntry, term string) unifiedMerged {
	query := strings.TrimSpace(term)
	if query == "" {
		return unifiedMerged{Query: query}
	}
	seen := map[string]bool{}
	var results []unifiedResult
	for _, e := range entries {
		if e.Key == "" || seen[e.Key] {
			continue
		}
		seen[e.Key] = true
		results = append(results, unifiedResult{
			Key:      e.Key,
			Name:     e.Name,
			ItemType: strings.ToLower(e.ItemType),
			Year:     e.Year,
		})
	}
	return unifiedMerged{
		Query:   query,
		Results: results,
		Sources: []unifiedSource{{SourceID: "local", Status: "ok", Count: len(results)}},
	}
}

// unifiedResponseBody 对齐 unified_search.to_response_body：
// 截断只截尾；total 是截断后行数（sources 的 count 是截断前）。
func unifiedResponseBody(m unifiedMerged, limit int) map[string]any {
	rows := m.Results
	if len(rows) > limit {
		rows = rows[:limit]
	}
	results := make([]any, 0, len(rows))
	for _, row := range rows {
		results = append(results, map[string]any{
			"aggregate_key":   row.Key,
			"name":            strOrNil(row.Name),
			"item_type":       row.ItemType,
			"production_year": intOrNil(row.Year),
			"origin":          "local",
			"source":          "local",
			"also_on_sources": []any{},
		})
	}
	sources := make([]any, 0, len(m.Sources))
	for _, st := range m.Sources {
		sources = append(sources, map[string]any{
			"source_id": st.SourceID,
			"status":    st.Status,
			"count":     st.Count,
			"error":     st.Error,
		})
	}
	return map[string]any{
		"query":   m.Query,
		"results": results,
		"sources": sources,
		"total":   len(rows),
	}
}

type scanFields struct {
	title *string
	year  *int64
}

// scanFieldsMap 批量取候选行的 scan_title/scan_year（readapi 的
// Item 模型不带这两列，统一搜索的归一键需要；一条 ANY 查询）。
func (s *Server) scanFieldsMap(ctx context.Context, items []*readapi.Item) (map[int64]scanFields, error) {
	out := map[int64]scanFields{}
	if len(items) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, scan_title, scan_year FROM emby_items WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var sf scanFields
		if err := rows.Scan(&id, &sf.title, &sf.year); err != nil {
			return nil, err
		}
		out[id] = sf
	}
	return out, rows.Err()
}

// handleUnifiedSearch 对齐 search_api.unified_search。
func (s *Server) handleUnifiedSearch(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if !unifiedSearchEnabled() {
		writeDetail(w, http.StatusNotFound, "统一搜索未启用")
		return
	}
	q := r.URL.Query()
	raw := q.Get("SearchTerm")
	if raw == "" {
		raw = q.Get("q")
	}
	term := strings.TrimSpace(raw)
	if term == "" {
		writeDetail(w, http.StatusBadRequest, "SearchTerm 不能为空")
		return
	}
	limit := qint(r, "Limit", 20, 1, 100)
	ctx := r.Context()
	_, ranked, err := s.shared.SearchSurface(ctx, authUser(r), term, q.Get("IncludeItemTypes"), false)
	if err != nil {
		fail500(w)
		return
	}
	scan, err := s.scanFieldsMap(ctx, ranked)
	if err != nil {
		fail500(w)
		return
	}
	entries := make([]unifiedEntry, 0, len(ranked))
	for _, it := range ranked {
		sf := scan[it.ID]
		keyName := strVal(sf.title)
		if keyName == "" {
			keyName = strVal(it.Name)
		}
		entries = append(entries, unifiedEntry{
			Key: localAggregateKey(keyName, it.ItemType, it.ProductionYear, sf.year,
				it.TmdbID, it.ImdbID, it.SeasonNumber, it.EpisodeNumber),
			Name:     it.Name,
			ItemType: it.ItemType,
			Year:     it.ProductionYear,
		})
	}
	writeJSON(w, http.StatusOK, unifiedResponseBody(mergeUnifiedResults(entries, term), limit))
}
