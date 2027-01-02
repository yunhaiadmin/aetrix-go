package readapi

import (
	"context"
	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/cases"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 本文件对齐 api.py 的 get_items / _query_items（含搜索/随机/普通三
// 分支）、_synthetic_map、_facet_or_legacy。Python 的两层缓存
// （list cache / dedup cache）是性能层：普通分支按 _dedup_primary_ids
// 全量基准直算，结果等价（见规格 §7）。

// newSyntheticMapMemo 在单次请求内 memoize syntheticMap（审计 M-6）：
// 一次列表查询可能依次为 GenreIds/StudioIds/Years/ParentId 各调一次，
// 重复扫库；请求内只回源一次（错误也一并 memoize，避免重复查询）。
func newSyntheticMapMemo(ctx context.Context, load func(context.Context) (map[string][2]string, error)) func() (map[string][2]string, error) {
	var once sync.Once
	var val map[string][2]string
	var err error
	return func() (map[string][2]string, error) {
		once.Do(func() { val, err = load(ctx) })
		return val, err
	}
}

// syntheticMap 对齐 _synthetic_map：{md5("Kind:name"): (kind, name)}。
// 结果短 TTL 缓存（30s，并发安全）；回源失败不写缓存、错误原样返回。
func (s *Server) syntheticMap(ctx context.Context) (map[string][2]string, error) {
	if c := s.facetMetaCache(); c != nil {
		return c.synthetic.get(func() (map[string][2]string, error) {
			return s.loadSyntheticMap(ctx)
		})
	}
	return s.loadSyntheticMap(ctx)
}

func (s *Server) loadSyntheticMap(ctx context.Context) (map[string][2]string, error) {
	buckets := map[string]map[string]bool{"Genre": {}, "Studio": {}, "Year": {}}
	if s.facetsReady(ctx) {
		for _, kind := range []struct{ facet, bucket string }{
			{"genre", "Genre"}, {"studio", "Studio"},
		} {
			vals, err := s.kindValuesErr(ctx, kind.facet)
			if err != nil {
				return nil, err
			}
			for _, v := range vals {
				buckets[kind.bucket][v] = true
			}
		}
	} else {
		rows, err := s.store.pool.Query(ctx, `SELECT genres, studios FROM emby_items`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var genres, studios *string
			if err := rows.Scan(&genres, &studios); err != nil {
				return nil, err
			}
			for _, g := range strings.Split(strVal(genres), ",") {
				if g != "" {
					buckets["Genre"][g] = true
				}
			}
			for _, st := range strings.Split(strVal(studios), ",") {
				if st != "" {
					buckets["Studio"][st] = true
				}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	yrows, err := s.store.pool.Query(ctx,
		`SELECT DISTINCT production_year FROM emby_items WHERE production_year IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer yrows.Close()
	for yrows.Next() {
		var y int64
		if err := yrows.Scan(&y); err != nil {
			return nil, err
		}
		buckets["Year"][strconv.FormatInt(y, 10)] = true
	}
	if err := yrows.Err(); err != nil {
		return nil, err
	}
	out := map[string][2]string{}
	for kind, names := range buckets {
		for name := range names {
			out[md5hex(kind+":"+name)] = [2]string{kind, name}
		}
	}
	return out, nil
}

// facetOrLegacy 对齐 _facet_or_legacy：返回条件片段（"" = 不加条件）。
func (s *Server) facetOrLegacy(ctx context.Context, column, kind string, names []string, b *argBuilder) string {
	var wanted []string
	for _, n := range names {
		if n != "" {
			wanted = append(wanted, n)
		}
	}
	if len(wanted) == 0 {
		return ""
	}
	if s.facetsReady(ctx) {
		frag, present := s.facetCondition(ctx, kind, wanted, "i", b)
		if present {
			return frag
		}
		return ""
	}
	var ors []string
	for _, n := range wanted {
		ors = append(ors, "i."+column+" ILIKE "+b.ph("%"+n+"%"))
	}
	return "(" + strings.Join(ors, " OR ") + ")"
}

func (s *Server) handleItems(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	result, herr := s.queryItems(ctx, r, user)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	// 热搜统计（MB-14）：对齐 get_items 在 _query_items 成功后
	// 同步调 _count_search_term 落 emby_search_term_stats
	// （best-effort、失败只记日志，绝不影响搜索响应）。
	if term := strings.TrimSpace(qget(r, "SearchTerm")); term != "" {
		s.recordSearchTerm(ctx, term)
	}
	writeJSON(w, 200, result)
}

var searchTermFolder = cases.Fold()

// normalizeSearchTerm 对齐 search_stats.normalize 与 display_term
// 形态：空白折叠（Python " ".join(raw.split())，strings.Fields
// 同义）后，key = casefold 截 100 字符、display = 原文截 100。
func normalizeSearchTerm(raw string) (key, display string) {
	collapsed := strings.Join(strings.Fields(raw), " ")
	return truncateRunes(searchTermFolder.String(collapsed), 100),
		truncateRunes(collapsed, 100)
}

// recordSearchTerm 对齐 search_stats.record_search_term：按
// (term_key, day) upsert 累加并刷新 display_term/last_seen_at；
// day 与 last_seen_at 取本地墙钟（nowWall 口径，与 Python
// date.today()/datetime.now() 同）。同步 best-effort——与 Python
// 原形态一致（其自带 commit、异常只记日志），不异步化。
func (s *Server) recordSearchTerm(ctx context.Context, raw string) {
	key, display := normalizeSearchTerm(raw)
	if key == "" {
		return
	}
	now := nowWall()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if _, err := s.store.pool.Exec(ctx, `
		INSERT INTO emby_search_term_stats (term_key, display_term, day, count, last_seen_at)
		VALUES ($1, $2, $3, 1, $4)
		ON CONFLICT (term_key, day) DO UPDATE
		SET count = emby_search_term_stats.count + 1,
		    display_term = EXCLUDED.display_term,
		    last_seen_at = EXCLUDED.last_seen_at`,
		key, display, day, now); err != nil {
		s.log.Warn("热搜统计落库失败（不影响搜索）", "error", err)
	}
}

// itemsSegments 是 H2 /Items 普通分支的三段计时（批 1 观测先行）：
// 候选拉取（queryCandRows 窄行全集）、去重（dedupPrimaryIDs
// 进程内去重）、回取＋DTO（itemsByIDs 按页回取全行＋buildResult
// 逐条 DTO＋fillListMediaSources），记耗时（毫秒）与行数。
// 投影/搜索/随机分支不在此列（H2 热点即普通分支，p95 8.7s
// 的根因在两段式全集拉取与进程内去重）。
type itemsSegments struct {
	Branch        string
	CandidateMs   int64
	CandidateRows int
	DedupMs       int64
	DedupIn       int
	DedupOut      int
	PageMs        int64
	PageRows      int
	TotalMs       int64
	// Shape 是 C0 形态键（普通分支）：类型集/排序键/方向/
	// Recursive/ParentId 有无/各过滤维度有无，只记形态，不记
	// 用户身份、不记具体参数值（见 itemsShape）。
	Shape string
	// CacheHit 普通分支去重结果缓存命中（candidate/dedup 段
	// 为零不是真零成本，观测口径须区分）。
	CacheHit bool
}

// logItemsSegments 打一行 H2 分段日志（合法 JSON，带 request_id）。
// 只记观测字段，不改响应行为。
func (s *Server) logItemsSegments(ctx context.Context, seg itemsSegments) {
	args := []any{
		"branch", seg.Branch,
		"candidate_ms", seg.CandidateMs, "candidate_rows", seg.CandidateRows,
		"dedup_ms", seg.DedupMs, "dedup_in", seg.DedupIn, "dedup_out", seg.DedupOut,
		"page_ms", seg.PageMs, "page_rows", seg.PageRows,
		"total_ms", seg.TotalMs,
	}
	if seg.Shape != "" {
		args = append(args, "shape", seg.Shape)
	}
	if seg.CacheHit {
		args = append(args, "cache_hit", true)
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		args = append(args, "request_id", rid)
	}
	s.log.Info("items segments", args...)
}

// itemsShapeInput 是普通分支分段日志 shape 键的输入：只含已解析的
// 请求形态维度，不含任何用户身份与具体参数值。ParentId 只记有无与
// 种类（none/library/other），不记其值。
type itemsShapeInput struct {
	explicitTypes bool
	mappedTypes   []string // mapTypes(includeTypes) 的结果（显式类型时）
	recursive     bool
	sortBy        []string
	desc          bool
	hasParent     bool
	projLib       bool // projLibID != nil：ParentId 命中普通库
	facet         bool // 任一 facet 过滤（Genres/StudioIds/Years/OfficialRatings/Tags）在位
	userFilter    bool // 任一用户态过滤（Filters/IsFavorite/IsPlayed/IsUnplayed/IsResumable）在位
	hasIDs        bool
	provider      bool // 可映射的提供方过滤或 HasAnyProviderId=true 在位
	exclude       bool
	scoped        bool // allowed != nil：限可见范围用户
	dynamic       bool // 动态库联结或动态排序在位
}

// itemsShape 把请求形态压成一条定长字符串（分号分隔的 key=value，
// 键序固定，便于日志聚合时按 C 形态直测占比）：
//
//	types=movie,series;sort=sortname;dir=asc;recursive=true;parent=none;
//	facet=false;userfilter=false;ids=false;provider=false;exclude=false;
//	scoped=false;dynamic=false
//
// 类型集口径与 queryItems 的条件生成一致：显式类型取映射后集合
// （排序＋去重，Movie,Series 与 Series,Movie 同值）；无显式类型
// 时递归即全类型、非递归默认 movie,series。排序键小写化、去空，
// 空则回落 sortname（与 orderCols 缺省一致）。
func itemsShape(in itemsShapeInput) string {
	types := ""
	switch {
	case in.explicitTypes:
		seen := map[string]bool{}
		var ts []string
		for _, t := range in.mappedTypes {
			t = strings.ToLower(strings.TrimSpace(t))
			if t == "" || seen[t] {
				continue
			}
			seen[t] = true
			ts = append(ts, t)
		}
		sort.Strings(ts)
		types = strings.Join(ts, ",")
	case in.recursive:
		types = "all"
	default:
		types = "movie,series"
	}
	var sorts []string
	for _, k := range in.sortBy {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" {
			sorts = append(sorts, k)
		}
	}
	if len(sorts) == 0 {
		sorts = []string{"sortname"}
	}
	dir := "asc"
	if in.desc {
		dir = "desc"
	}
	parent := "none"
	if in.hasParent {
		parent = "other"
		if in.projLib {
			parent = "library"
		}
	}
	return "types=" + types +
		";sort=" + strings.Join(sorts, ",") +
		";dir=" + dir +
		";recursive=" + strconv.FormatBool(in.recursive) +
		";parent=" + parent +
		";facet=" + strconv.FormatBool(in.facet) +
		";userfilter=" + strconv.FormatBool(in.userFilter) +
		";ids=" + strconv.FormatBool(in.hasIDs) +
		";provider=" + strconv.FormatBool(in.provider) +
		";exclude=" + strconv.FormatBool(in.exclude) +
		";scoped=" + strconv.FormatBool(in.scoped) +
		";dynamic=" + strconv.FormatBool(in.dynamic)
}

// logProjectionSegments 打一行投影分支分段日志（C2 的 projection-c
// 读分支将按此口径调用；C0 只定义口径、不建读分支）。
// 与普通分支共用 "items segments" 消息，便于同一口径聚合；只含
// total_ms 与页行数，不含候选/去重字段（投影读法无此两段，
// 零值会误导聚合，故不出现）。
func (s *Server) logProjectionSegments(ctx context.Context, branch string, totalMs int64, pageRows int) {
	args := []any{
		"branch", branch,
		"total_ms", totalMs, "page_rows", pageRows,
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		args = append(args, "request_id", rid)
	}
	s.log.Info("items segments", args...)
}

// queryItems 对齐 _query_items（+ get_items 的 Fields 补齐；热搜
// 计数在 handleItems 成功后落，见 recordSearchTerm（MB-14）；
// first-play 预热仍是写副作用，Go 跳过，见规格偏差清单）。
func (s *Server) queryItems(ctx context.Context, r *http.Request, user *User) (M, *httpError) {
	q := r.URL.Query()
	parentID, hasParent := qgetOK(r, "ParentId")
	includeTypes := strings.Split(qget(r, "IncludeItemTypes"), ",")
	explicitTypes := len(includeTypes) > 0 && includeTypes[0] != ""
	excludeTypes := strings.Split(qget(r, "ExcludeItemTypes"), ",")
	sortBy := strings.Split(qgetDefault(r, "SortBy", "SortName"), ",")
	sortOrder := strings.Split(qgetDefault(r, "SortOrder", "Ascending"), ",")
	search := strings.TrimSpace(qget(r, "SearchTerm"))
	genres := strings.Split(qget(r, "Genres"), "|")
	years := strings.Split(qget(r, "Years"), ",")
	ratings := strings.Split(qget(r, "OfficialRatings"), ",")
	tags := strings.Split(qget(r, "Tags"), "|")
	start := qstart(r)
	limit := qlimit(r, 100, 500)
	recursive := strings.ToLower(qgetDefault(r, "Recursive", "false")) == "true"
	allowed := s.effectiveIDsSafe(ctx, user)
	randomSort := false
	for _, c := range sortBy {
		if strings.ToLower(strings.TrimSpace(c)) == "random" {
			randomSort = true
		}
	}
	var ids []string
	for _, v := range q["Ids"] {
		for _, x := range strings.Split(v, ",") {
			if t := strings.TrimSpace(x); t != "" {
				ids = append(ids, t)
			}
		}
	}
	getSynthetic := newSyntheticMapMemo(ctx, s.syntheticMap)
	syntheticNames := func(kind, param string) []string {
		var raw []string
		for _, v := range q[param] {
			for _, x := range strings.Split(v, ",") {
				if t := strings.TrimSpace(x); t != "" {
					raw = append(raw, t)
				}
			}
		}
		if len(raw) == 0 {
			return nil
		}
		lookup, err := getSynthetic()
		if err != nil {
			return nil
		}
		var out []string
		seen := map[string]bool{}
		for _, rid := range raw {
			if hit, ok := lookup[rid]; ok && hit[0] == kind && !seen[hit[1]] {
				seen[hit[1]] = true
				out = append(out, hit[1])
			}
		}
		return out
	}
	filters := map[string]bool{}
	for _, f := range strings.Split(qget(r, "Filters"), ",") {
		if t := strings.TrimSpace(f); t != "" {
			filters[strings.ToLower(t)] = true
		}
	}
	for _, flag := range []string{"IsFavorite", "IsPlayed", "IsUnplayed", "IsResumable"} {
		if strings.ToLower(qget(r, flag)) == "true" {
			filters[strings.ToLower(flag)] = true
		}
	}

	b := &argBuilder{}
	var conds []string
	// 未播出集占位行只进日历（2026-12-09 日历 W5），货架/片库浏览排除。
	conds = append(conds, "i.is_hidden = false", "i.deleted_at IS NULL", "i.is_announced IS NOT TRUE")
	if len(ids) > 0 {
		conds = append(conds, "i.guid = ANY("+b.ph(ids)+")")
	}
	// AnyProviderIdEquals。
	// provRequested：客户端给出了至少一个形如 provider.id 的提供方过滤。
	// hasProv（下文）为其中能映射到本站列的条数。L-086：本站只有
	// tmdb_id/imdb_id 两列；Tvdb/Trakt 等无列的提供方若被静默丢弃，
	// 查询退化为全库扫描并返回错数据（生产 94 页 3.1s/页实证）。
	// TVDB 真查到（2026-12-11）：tvdb_id 列已建，tvdb 可映射；
	// Trakt 仍无列（TMDB 不给 Trakt 号、无 Trakt 数据源），维持
	// fail-closed。
	// L-003：douban/bangumi/anilist/tvmaze 无专列、编号在
	// external_ids JSON 里（ownProviderIDs 同源），走 LIKE 等值
	// 真查，不再 fail-closed 空回。投影表无 external_ids 列，
	// 含此类条件的请求跳过 C1 影子采样（复算口径对不齐会记
	// 假真差异，污染切读门槛；provider 变体样本本就稀少）。
	var provConds []string
	var provList []providerCond // C1 影子对拍复算用（结构化同口径）
	provRequested := false
	provShadowOK := true
	for _, raw := range strings.Split(qget(r, "AnyProviderIdEquals"), ",") {
		raw = strings.TrimSpace(raw)
		idx := strings.Index(raw, ".")
		if idx < 0 {
			continue
		}
		prov := strings.ToLower(strings.TrimSpace(raw[:idx]))
		pid := strings.TrimSpace(raw[idx+1:])
		col := ""
		switch prov {
		case "tmdb":
			col = "tmdb_id"
		case "imdb":
			col = "imdb_id"
		case "tvdb":
			col = "tvdb_id"
		}
		if prov != "" && pid != "" {
			provRequested = true
		}
		if col != "" && pid != "" {
			provConds = append(provConds, "i."+col+" = "+b.ph(pid))
			provList = append(provList, providerCond{col: col, val: pid})
		} else if pid != "" && externalProviderKeys[prov] {
			provConds = append(provConds, externalIDCond(b, prov, pid))
			provShadowOK = false
		}
	}
	hasProv := len(provConds) > 0
	if hasProv {
		or := strings.Join(provConds, " OR ")
		seriesConds := strings.ReplaceAll(or, "i.", "s.")
		conds = append(conds, "("+or+" OR (i.item_type = 'episode' AND i.series_id IN "+
			"(SELECT s.id FROM emby_items s WHERE s.item_type = 'series' AND ("+seriesConds+"))))")
	}
	if strings.ToLower(qget(r, "HasAnyProviderId")) == "true" {
		conds = append(conds, "(i.tmdb_id IS NOT NULL OR i.imdb_id IS NOT NULL OR i.tvdb_id IS NOT NULL)")
	}
	if s.gateShelf && len(ids) == 0 && search == "" && !hasProv {
		conds = append(conds, identityClauseSQL)
	}
	if len(ids) == 0 {
		// merged 行一律由目标行代表，不单独成卡：去重键含
		// library_id 与 tmdb，与目标键不同的 merged 行（tmdb 不同、
		// 或目标在另一库）会自成一组漏出来，几乎都无海报、渲染成
		// 空白卡（生产 34 行，其中 30 行无海报）。Latest/search
		// 本就先滤 merged 行，episode 分支此前也已如此。
		conds = append(conds, `i.merged_into_id IS NULL`)
	}
	dynamicRankOrder := false
	dynamicJoin := ""
	// projLibID 在 ParentId 命中普通库（非虚拟/非动态）分支时
	// 记下库 id，供下方剧集投影读法判定形态（items_projection.go）。
	var projLibID *int64
	if hasParent {
		parent, _ := s.store.itemByGUID(ctx, parentID, true)
		if parent != nil {
			switch {
			case parent.ItemType == "series":
				dups, err := s.findDuplicateIDs(ctx, parent)
				if err != nil {
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				set := map[int64]bool{parent.ID: true}
				for _, d := range dups {
					set[d] = true
				}
				list := idMapList(set)
				conds = append(conds, "(i.series_id = ANY("+b.ph(list)+") OR i.id = ANY("+b.ph(list)+"))")
			case parent.ItemType == "season":
				conds = append(conds, "(i.parent_id = "+b.ph(parent.ID)+" OR i.id = "+b.ph(parent.ID)+")")
			}
		} else {
			lib, _ := s.store.libraryByGUID(ctx, parentID)
			if lib != nil {
				if allowed != nil && !allowed[lib.ID] {
					return nil, &httpError{Status: 404, Detail: "Not found"}
				}
				switch {
				case lib.IsVirtual:
					if !envx.FlagTruthyOnly(s.cfg.Get("ENABLE_VIRTUAL_LIBRARIES", ""), true) || !lib.IsEnabled {
						return nil, &httpError{Status: 404, Detail: "Not found"}
					}
					platform := strings.TrimSpace(strVal(lib.Platform))
					if platform != "" {
						if c := s.facetOrLegacy(ctx, "platforms", "platform", []string{platform}, b); c != "" {
							conds = append(conds, c)
						} else {
							conds = append(conds, "i.id = -1")
						}
					} else {
						conds = append(conds, "i.id = -1")
					}
				case lib.Kind == "dynamic":
					if !envx.FlagTruthyOnly(s.cfg.Get("ENABLE_DYNAMIC_LIBRARIES", ""), true) || !lib.IsEnabled {
						return nil, &httpError{Status: 404, Detail: "Not found"}
					}
					gen, err := s.currentGeneration(ctx, lib.ID)
					if err != nil {
						return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
					}
					dynamicJoin = " JOIN emby_dynamic_library_items dyn ON dyn.item_id = i.id" +
						" AND dyn.library_id = " + b.ph(lib.ID) + " AND dyn.generation = " + b.ph(gen)
					if qget(r, "SortBy") == "" {
						dynamicRankOrder = true
					}
				default:
					conds = append(conds, "i.library_id = "+b.ph(lib.ID))
					lid := lib.ID
					projLibID = &lid
				}
				if !explicitTypes {
					conds = append(conds, "i.item_type IN ('movie','series')")
				}
			} else {
				lookup, err := getSynthetic()
				if err != nil {
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				hit, ok := lookup[parentID]
				switch {
				case ok && hit[0] == "Genre":
					if c := s.facetOrLegacy(ctx, "genres", "genre", []string{hit[1]}, b); c != "" {
						conds = append(conds, c)
					} else {
						conds = append(conds, "FALSE")
					}
				case ok && hit[0] == "Studio":
					if c := s.facetOrLegacy(ctx, "studios", "studio", []string{hit[1]}, b); c != "" {
						conds = append(conds, c)
					} else {
						conds = append(conds, "FALSE")
					}
				case ok && hit[0] == "Year" && isAllDigits(hit[1]):
					n, _ := strconv.ParseInt(hit[1], 10, 64)
					conds = append(conds, "i.production_year = "+b.ph(n))
				default:
					conds = append(conds, "i.guid = "+b.ph(parentID))
				}
			}
		}
	} else if !recursive && !explicitTypes {
		conds = append(conds, "i.item_type IN ('movie','series')")
	}
	if sf := scopeFilterSQL(allowed, "i", b); sf != "" {
		conds = append(conds, sf)
	}
	if search != "" && !hasParent && !explicitTypes {
		conds = append(conds, "i.item_type IN ('movie','series')")
	}
	typeMap := map[string]string{"Movie": "movie", "Series": "series", "Season": "season", "Episode": "episode"}
	mapTypes := func(list []string) []string {
		var out []string
		for _, t := range list {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if v, ok := typeMap[t]; ok {
				out = append(out, v)
			} else {
				out = append(out, strings.ToLower(t))
			}
		}
		return out
	}
	if explicitTypes {
		if mapped := mapTypes(includeTypes); len(mapped) > 0 {
			conds = append(conds, "i.item_type = ANY("+b.ph(mapped)+")")
		}
	}
	if len(excludeTypes) > 0 && excludeTypes[0] != "" {
		if mapped := mapTypes(excludeTypes); len(mapped) > 0 {
			conds = append(conds, "i.item_type <> ALL("+b.ph(mapped)+")")
		}
	}
	if search != "" {
		variants := s.searchVariants(search)
		var ors []string
		for _, v := range variants {
			// 用户词按字面量匹配：%/_ 转义（dbx.EscapeLike
			// 统一口径，搜索三面同），不然搜 "%" 命中全表。
			like := dbx.LikeContains(v)
			for _, col := range []string{"name", "original_title", "sort_name", "aliases", "pinyin_full", "pinyin_initials", "pinyin_initials_variants"} {
				ors = append(ors, "i."+col+" ILIKE "+b.ph(like)+` ESCAPE '\'`)
			}
		}
		if len(ors) > 0 {
			conds = append(conds, "("+strings.Join(ors, " OR ")+")")
		}
		// P99 修复（L-047）：字元预筛——pg_trgm 提不出 <3 字符字面量
		// 的 trigram，1–2 字词 ILIKE 必然全表扫；先用字元 tsvector
		// 索引把候选收窄到 gram 超集，原 ILIKE 原样保留作 recheck，
		// 结果集与排序不变。与 Python 侧 _apply_search_gram_prefilter
		// 同口径；函数族由 internal/biz/searchgram.go 维护。
		if sq, ok := s.searchTSQueryIfNeeded(ctx, variants); ok {
			conds = append(conds, "aetrix_item_search_vec(i.name, i.original_title, i.sort_name, i.aliases, i.pinyin_full, i.pinyin_initials) @@ CAST("+b.ph(sq)+" AS tsquery)")
		}
	}
	genreNames := []string{}
	for _, g := range genres {
		if g != "" {
			genreNames = append(genreNames, g)
		}
	}
	if len(genreNames) == 0 {
		genreNames = syntheticNames("Genre", "GenreIds")
	}
	if len(genreNames) > 0 {
		if c := s.facetOrLegacy(ctx, "genres", "genre", genreNames, b); c != "" {
			conds = append(conds, c)
		}
	}
	studioNames := syntheticNames("Studio", "StudioIds")
	if len(studioNames) > 0 {
		if c := s.facetOrLegacy(ctx, "studios", "studio", studioNames, b); c != "" {
			conds = append(conds, c)
		}
	}
	var yearValues []int64
	for _, y := range years {
		if t := strings.TrimSpace(y); t != "" && isAllDigits(t) {
			n, _ := strconv.ParseInt(t, 10, 64)
			yearValues = append(yearValues, n)
		}
	}
	for _, name := range syntheticNames("Year", "Years") {
		if isAllDigits(name) {
			n, _ := strconv.ParseInt(name, 10, 64)
			found := false
			for _, v := range yearValues {
				if v == n {
					found = true
				}
			}
			if !found {
				yearValues = append(yearValues, n)
			}
		}
	}
	if len(yearValues) > 0 {
		conds = append(conds, "i.production_year = ANY("+b.ph(yearValues)+")")
	}
	var ratingValues []string
	for _, r := range ratings {
		if t := strings.TrimSpace(r); t != "" {
			ratingValues = append(ratingValues, t)
		}
	}
	if len(ratingValues) > 0 {
		conds = append(conds, "i.official_rating = ANY("+b.ph(ratingValues)+")")
	}
	var tagNames []string
	for _, t := range tags {
		if t != "" {
			tagNames = append(tagNames, t)
		}
	}
	if len(tagNames) > 0 {
		if c := s.facetOrLegacy(ctx, "tags", "tag", tagNames, b); c != "" {
			conds = append(conds, c)
		}
	}
	// UMD 按需联结。
	wantsUserSort := false
	for _, c := range sortBy {
		l := strings.ToLower(strings.TrimSpace(c))
		if l == "dateplayed" || l == "playcount" {
			wantsUserSort = true
		}
	}
	needUMD := wantsUserSort || filters["isfavorite"] || filters["isplayed"] ||
		filters["isunplayed"] || filters["isresumable"]
	// headBaseWhere：用户态过滤（UMD 过滤列条件）追加之前的候选口径，
	// 供 DatePlayed 快路径单独驱动 UMD 小表/未播段（不引用别名 u）。
	headBaseWhere := strings.Join(conds, " AND ")
	umdJoin := ""
	if needUMD {
		umdJoin = " LEFT JOIN emby_user_media_data u ON u.item_id = i.id AND u.user_id = " + b.ph(user.ID)
		if filters["isfavorite"] {
			conds = append(conds, "u.is_favorite = true")
		}
		if filters["isplayed"] {
			conds = append(conds, "u.played = true")
		}
		if filters["isunplayed"] {
			conds = append(conds, "(u.played = false OR u.played IS NULL)")
		}
		if filters["isresumable"] {
			conds = append(conds, "u.playback_position_ticks > 0")
		}
	}
	where := strings.Join(conds, " AND ")
	from := " FROM emby_items i" + dynamicJoin + umdJoin + " WHERE " + where

	// 排序列。
	desc := len(sortOrder) > 0 && strings.HasPrefix(strings.ToLower(sortOrder[0]), "desc")
	dir := func(col string) string {
		if desc {
			return col + " DESC"
		}
		return col + " ASC"
	}
	var orderCols []string
	for _, c := range sortBy {
		key := strings.TrimSpace(c)
		switch key {
		case "DatePlayed":
			orderCols = append(orderCols, "(u.last_played_at IS NULL) ASC", dir("u.last_played_at"))
		case "PlayCount":
			orderCols = append(orderCols, "(u.play_count IS NULL) ASC", dir("u.play_count"))
		case "SortName":
			orderCols = append(orderCols, dir("i.sort_name"))
		case "Name":
			orderCols = append(orderCols, dir("i.name"))
		case "DateCreated":
			orderCols = append(orderCols, dir("i.date_added"))
		case "ProductionYear":
			orderCols = append(orderCols, dir("i.production_year"))
		case "PremiereDate":
			orderCols = append(orderCols, dir("i.premiere_date"))
		case "CommunityRating":
			orderCols = append(orderCols, dir("i.community_rating"))
		case "DateLastContentAdded":
			// 不带相关子查询兜底：COALESCE 里的子查询在 ORDER BY
			// 排序键求值时逐行执行（生产实测 3257 行 1.3–1.9s，
			// 子查询本身从不真正需要——last_content_added_at 由
			// janitor 补齐/维护，生产非空率 99.99%，facetcover
			// 同口径已是 COALESCE(last, date_added)）。
			orderCols = append(orderCols, dir(`COALESCE(i.last_content_added_at, i.date_added)`))
		}
	}
	if len(orderCols) == 0 {
		orderCols = []string{"i.sort_name ASC"}
	}
	if dynamicRankOrder {
		orderCols = []string{"dyn.rank ASC", "i.id ASC"}
	}

	wantTotal := true
	if v := strings.TrimSpace(strings.ToLower(qgetDefault(r, "EnableTotalRecordCount", "true"))); v == "false" || v == "0" || v == "no" || v == "off" {
		wantTotal = false
	}

	dc := s.newDtoCtx(ctx, user)
	base := s.clientBaseURL(r)
	buildResult := func(page []*Item, total int64, hasMore *bool) M {
		// 按需补资料：列表/搜索页刷到的待补条目非阻塞提优先级
		//（货架可见性口径不变，未绑定不上架，见 ondemand_enrich.go）。
		s.triggerOnDemandEnrich(ctx, page)
		_ = dc.prefetch(page)
		out := make([]any, 0, len(page))
		for _, it := range page {
			out = append(out, dc.itemDTO(it, base, false, "", ""))
		}
		res := M{"Items": out, "TotalRecordCount": total, "StartIndex": start}
		if hasMore != nil {
			res["HasMore"] = *hasMore
		}
		return res
	}

	// ---- L-086 fail-closed：未映射的提供方不得静默丢弃 ----
	// 客户端明确要求按 Trakt 等本站无列的提供方过滤、且无一
	// 项能映射时，过滤若被丢弃，查询退化为全库扫描并返回错数据。
	// 本站今日无任何 trakt 数据可查（TMDB 不给 Trakt 号、无
	// Trakt 数据源），空列表即真实答案，故直接返回空结果、不发
	// 任何 SQL。混合请求（部分可映射）不在此列：已映射部分仍过滤，
	// 未映射项今日无数据可配，与 OR 语义一致。
	// 本检查须在全部投影/快路径分支之前，否则分支可能漏出真数据。
	if provRequested && !hasProv {
		return M{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": start}, nil
	}

	// ---- 投影分支·C 形态（投影程序 C2 翻闸） ----
	// 只接管纯 C 形态：无 ParentId＋类型集恰 {movie,series}
	// （显式拼写或无 Recursive 无显式类型的缺省拼写）＋单键
	// SortName 升序＋无搜索/Id 集/提供方/facet/用户态过滤/
	// ExcludeItemTypes＋不限范围。形态判定与 C1 影子对拍共用
	// msShadowVariant（pure 变体），保证翻闸的正是影子样本
	// 证明过的形状；provider/userfilter 等近 C 变体不进本
	// 分支、继续走普通分支。门不过（白名单/新鲜度/计数/
	// merge_same/货架门模式/库外活候选，见
	// projectionMovieSeriesAllGate）回落普通分支，逐字不变。
	// 影子对拍保留作长期看护：近 C 形态到达普通分支时搭
	// 便车合成 pure 采样，本分支回落时 pure 真实样本照常
	// 采样（见普通分支尾部 maybeShadowMovieSeries）。
	if variant, isC := msShadowVariant(msShadowShape{
		hasParent:     hasParent,
		explicitTypes: explicitTypes,
		mappedTypes:   mapTypes(includeTypes),
		recursive:     recursive,
		sortBy:        sortBy,
		desc:          desc,
		search:        search,
		hasIDs:        len(ids) > 0,
		facet: len(genreNames) > 0 || len(studioNames) > 0 || len(yearValues) > 0 ||
			len(ratingValues) > 0 || len(tagNames) > 0,
		exclude:    len(excludeTypes) > 0 && excludeTypes[0] != "",
		scoped:     allowed != nil,
		dynamic:    dynamicJoin != "" || dynamicRankOrder,
		provider:   hasProv || strings.ToLower(qget(r, "HasAnyProviderId")) == "true",
		userFilter: len(filters) > 0,
	}); isC && variant == "pure" && !randomSort {
		segStart := time.Now()
		if pageIDs, ptotal, phasMore, ok := s.projectionMovieSeriesPage(ctx, start, limit, wantTotal); ok {
			page := make([]*Item, 0, len(pageIDs))
			if len(pageIDs) > 0 {
				byID, err := s.store.itemsByIDs(ctx, pageIDs)
				if err != nil {
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				for _, id := range pageIDs {
					if it := byID[id]; it != nil {
						page = append(page, it)
					}
				}
			}
			res := buildResult(page, ptotal, phasMore)
			s.fillListMediaSources(ctx, r, user, dc, res)
			s.logProjectionSegments(ctx, "projection-c",
				time.Since(segStart).Milliseconds(), len(page))
			return res, nil
		}
	}

	// ---- 投影分支（后端长期优化第二步） ----
	// 只接管 A 形态：普通库 ParentId＋递归＋类型恰为 Episode＋
	// SortName 升序单键＋无搜索/无 id 集/无 facet 与用户态过滤。
	// 形态外的请求一律走下方原分支，逐字不变；形态内投影不可用
	// 时 projectionEpisodePage 回 ok=false 同样回落。
	if projLibID != nil && recursive && explicitTypes && !desc && !randomSort &&
		len(includeTypes) == 1 && len(mapTypes(includeTypes)) == 1 &&
		mapTypes(includeTypes)[0] == "episode" &&
		(len(excludeTypes) == 0 || excludeTypes[0] == "") &&
		search == "" && len(ids) == 0 && !hasProv &&
		strings.ToLower(qget(r, "HasAnyProviderId")) != "true" &&
		len(genreNames) == 0 && len(studioNames) == 0 && len(yearValues) == 0 &&
		len(ratingValues) == 0 && len(tagNames) == 0 && len(filters) == 0 &&
		len(sortBy) == 1 && strings.TrimSpace(sortBy[0]) == "SortName" &&
		dynamicJoin == "" && !dynamicRankOrder {
		if pageIDs, ptotal, phasMore, ok := s.projectionEpisodePage(ctx, *projLibID, start, limit, wantTotal); ok {
			page := make([]*Item, 0, len(pageIDs))
			if len(pageIDs) > 0 {
				byID, err := s.store.itemsByIDs(ctx, pageIDs)
				if err != nil {
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				for _, id := range pageIDs {
					if it := byID[id]; it != nil {
						page = append(page, it)
					}
				}
			}
			res := buildResult(page, ptotal, phasMore)
			s.fillListMediaSources(ctx, r, user, dc, res)
			return res, nil
		}
	}

	// ---- 投影分支·DatePlayed（后端长期优化第三步） ----
	// 只接管 B/D 形态的库内子集：普通库 ParentId＋递归＋类型恰为
	// Episode＋SortBy=DatePlayed 降序单键＋无搜索/无 id 集/无 facet
	// 与用户态过滤。live 语义见 projectionDatePlayedPage 的注释：
	// 已播段按 last_played_at DESC、未播段按 item_id ASC（不是
	// SortName——未播行排序键全 NULL、只剩 i.id ASC 决胜）。
	// 形态外的请求一律走下方原分支，逐字不变；形态内投影不可用
	// 时回 ok=false 同样回落。
	if projLibID != nil && recursive && explicitTypes && desc && !randomSort &&
		len(includeTypes) == 1 && len(mapTypes(includeTypes)) == 1 &&
		mapTypes(includeTypes)[0] == "episode" &&
		(len(excludeTypes) == 0 || excludeTypes[0] == "") &&
		search == "" && len(ids) == 0 && !hasProv &&
		strings.ToLower(qget(r, "HasAnyProviderId")) != "true" &&
		len(genreNames) == 0 && len(studioNames) == 0 && len(yearValues) == 0 &&
		len(ratingValues) == 0 && len(tagNames) == 0 && len(filters) == 0 &&
		len(sortBy) == 1 && strings.TrimSpace(sortBy[0]) == "DatePlayed" &&
		dynamicJoin == "" && !dynamicRankOrder {
		if pageIDs, ptotal, phasMore, ok := s.projectionDatePlayedPage(ctx, *projLibID, user.ID, start, limit, wantTotal); ok {
			page := make([]*Item, 0, len(pageIDs))
			if len(pageIDs) > 0 {
				byID, err := s.store.itemsByIDs(ctx, pageIDs)
				if err != nil {
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				for _, id := range pageIDs {
					if it := byID[id]; it != nil {
						page = append(page, it)
					}
				}
			}
			res := buildResult(page, ptotal, phasMore)
			s.fillListMediaSources(ctx, r, user, dc, res)
			return res, nil
		}
	}

	// ---- 投影分支·全库 DatePlayed（后端长期优化第四步·件 1） ----
	// 只接管 D 形态：无 ParentId＋递归＋类型恰为 Episode＋SortBy=
	// DatePlayed 降序单键＋无搜索/无 id 集/无 facet 与用户态过滤，
	// 且用户未限可见范围（allowed == nil；限范围用户走原分支，
	// 其 live 候选集本就只含指定库）。live 语义与单库 B 形态逐字
	// 一致（见 projectionDatePlayedPage 注释），只是候选集跨全部
	// 库：已播段仍是 UMD 小表现查、未播段是各库投影的 item_id ASC
	// 并集。接管门见 projectionAllLibrariesGate（白名单须覆盖
	// 状态表全部库、逐库四道门、库外无活剧集）；形态外或门不过
	// 一律走下方原分支，逐字不变。
	if projLibID == nil && !hasParent && allowed == nil && recursive && explicitTypes && desc && !randomSort &&
		len(includeTypes) == 1 && len(mapTypes(includeTypes)) == 1 &&
		mapTypes(includeTypes)[0] == "episode" &&
		(len(excludeTypes) == 0 || excludeTypes[0] == "") &&
		search == "" && len(ids) == 0 && !hasProv &&
		strings.ToLower(qget(r, "HasAnyProviderId")) != "true" &&
		len(genreNames) == 0 && len(studioNames) == 0 && len(yearValues) == 0 &&
		len(ratingValues) == 0 && len(tagNames) == 0 && len(filters) == 0 &&
		len(sortBy) == 1 && strings.TrimSpace(sortBy[0]) == "DatePlayed" &&
		dynamicJoin == "" && !dynamicRankOrder {
		if pageIDs, ptotal, phasMore, ok := s.projectionDatePlayedAllPage(ctx, user.ID, start, limit, wantTotal); ok {
			page := make([]*Item, 0, len(pageIDs))
			if len(pageIDs) > 0 {
				byID, err := s.store.itemsByIDs(ctx, pageIDs)
				if err != nil {
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				for _, id := range pageIDs {
					if it := byID[id]; it != nil {
						page = append(page, it)
					}
				}
			}
			res := buildResult(page, ptotal, phasMore)
			s.fillListMediaSources(ctx, r, user, dc, res)
			return res, nil
		}
	}

	// ---- DatePlayed 头部快路径（L-078，含零已播/IsUnplayed 未播段） ----
	// 只接管 E 形态：无 ParentId＋递归＋无 IncludeItemTypes（MediaTypes=Video
	// 后端未解析，候选集为全部类型）或 IncludeItemTypes 只含 movie/episode
	//（where 已带 i.item_type = ANY(...) 约束，候选与同组回取复用同一 where，
	// 与 live 逐字一致；生产 CapyPlayer「接着看」轮询
	// Limit=1&IncludeItemTypes=Movie,Episode 正落此格，原先每次全量排序
	// 32.7 万行 2.5–2.9s）＋SortBy=DatePlayed 单键（Descending/Ascending
	// 均可）＋无搜索/无 id 集/无 facet、用户态过滤为空，或仅 Filters=IsUnplayed
	// （生产 yumilo 形态）。EnableTotalRecordCount 关时直接出页；开时仅
	// 显式类型 ⊆ {movie, episode} 且无用户态过滤可从投影状态表取精确总数
	// （datePlayedHeadTotal），其余形态回落。已播段（last_played_at 非空）
	// 由 UMD 小表驱动；未播段（含零已播：整库皆为未播段）按主键 i.id 升序
	// 分段快取组主记录；原分支在此形态下生产 130 次调用均值 3.8s、慢查询
	// 1.5–2s。任一环节不可用时回落下方原分支，结果逐字不变。
	// 另有 SortBy=DatePlayed,SortName 降序多键（生产 Noctra/iOS 形态，
	// EnableTotalRecordCount=true）走投影页＋投影总数分支（见
	// datePlayedSortNameProjPage），任一门不过回落。
	// 范围用户（allowed 非空）仅单键 EnableTotalRecordCount=false 可接管：
	// baseWhere 原样复用，范围、货架门均与 live 同口径。wantTotal 的投影
	// 总数（datePlayedHeadTotal）与多键投影页/总数（datePlayedSortNameProjPage）
	// 只按全库投影状态表/投影行取数，限范围用户必须回落原分支（否则 total
	// 误报全库数、多键页还会越过库范围），故两者都加 allowed == nil 门控。
	headExplicitTypesOK := !explicitTypes
	headTypes := map[string]bool{}
	if explicitTypes {
		mapped := mapTypes(includeTypes)
		headExplicitTypesOK = len(mapped) > 0
		for _, t := range mapped {
			headTypes[t] = true
			if t != "movie" && t != "episode" {
				headExplicitTypesOK = false
			}
		}
	}
	// 用户态过滤：空或不含 IsUnplayed 以外的项（Filters=IsUnplayed /
	// IsUnplayed=true 归一后的唯一键 isunplayed）。
	headFiltersOK := len(filters) == 0 || (len(filters) == 1 && filters["isunplayed"])
	// EnableTotalRecordCount 开时只有显式类型 ⊆ {movie, episode} 且无
	// 用户态过滤才能从投影状态表取精确总数（见 datePlayedHeadTotal）；
	// 其余形态门控直接放行原分支。
	headTotalTypesOK := explicitTypes && len(headTypes) > 0
	for t := range headTypes {
		if t != "movie" && t != "episode" {
			headTotalTypesOK = false
		}
	}
	// allowed == nil：投影总数来自全库投影状态表（datePlayedHeadTotal），
	// 限范围用户用它会误报全库总数，门控直接放行原分支（原分支按
	// headBaseWhere 的范围过滤现算精确 total）。
	headWantTotalOK := !wantTotal || (allowed == nil && len(s.projLibs) > 0 && headTotalTypesOK && len(filters) == 0)
	// headCoreShape 是形态门控中与类型/过滤无关的公共部分；
	// headCommonOK 再加显式类型门（逐字等价于原判定）。
	headCoreShape := projLibID == nil && !hasParent && recursive && !randomSort &&
		(len(excludeTypes) == 0 || excludeTypes[0] == "") &&
		search == "" && len(ids) == 0 && !hasProv &&
		strings.ToLower(qget(r, "HasAnyProviderId")) != "true" &&
		len(genreNames) == 0 && len(studioNames) == 0 && len(yearValues) == 0 &&
		len(ratingValues) == 0 && len(tagNames) == 0 &&
		dynamicJoin == "" && !dynamicRankOrder
	headCommonOK := headCoreShape && headExplicitTypesOK
	headSingleSort := len(sortBy) == 1 && strings.TrimSpace(sortBy[0]) == "DatePlayed"
	headMultiSort := len(sortBy) == 2 &&
		strings.TrimSpace(sortBy[0]) == "DatePlayed" && strings.TrimSpace(sortBy[1]) == "SortName"
	// 门控未接管同样记 reason（只做诊断：不改判定，也不改
	// played_head_misses 计数口径；仅 DatePlayed 单键/多键形态才打）。
	if headCoreShape && headSingleSort {
		var gateReason playedHeadMissReason
		switch {
		case !headExplicitTypesOK:
			gateReason = phGateTypesUnsupported
		case !headFiltersOK:
			gateReason = phGateFiltersUnsupported
		case !headWantTotalOK:
			gateReason = headWantTotalMissReason(wantTotal, allowed, len(s.projLibs), headTotalTypesOK, len(filters))
		}
		s.notePlayedHeadGateMiss(ctx, gateReason, start, limit, wantTotal)
	}
	if headCoreShape && headMultiSort {
		var gateReason playedHeadMissReason
		switch {
		case allowed != nil:
			gateReason = phGateMultiKeyScoped
		case !explicitTypes:
			gateReason = phGateMultiKeyNoExplicitTypes
		case !headExplicitTypesOK:
			gateReason = phGateMultiKeyTypesUnsupported
		case len(filters) != 0:
			gateReason = phGateMultiKeyFiltersUnsupported
		case !desc:
			gateReason = phGateMultiKeyOrderUnsupported
		case len(s.projLibs) == 0:
			gateReason = phGateMultiKeyNoProjectionLibs
		}
		s.notePlayedHeadGateMiss(ctx, gateReason, start, limit, wantTotal)
	}
	// emitHeadPage 回取本页宽行并组装响应；wantTotal 时 total 由调用方
	// 给出（投影总数）且不带 HasMore，否则与 live 同口径 total=本页条数。
	emitHeadPage := func(pageIDs []int64, total int64, hasMore bool) (M, *httpError) {
		page := make([]*Item, 0, len(pageIDs))
		if len(pageIDs) > 0 {
			byID, err := s.store.itemsByIDs(ctx, pageIDs)
			if err != nil {
				return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
			}
			for _, id := range pageIDs {
				if it := byID[id]; it != nil {
					page = append(page, it)
				}
			}
		}
		if wantTotal {
			res := buildResult(page, total, nil)
			s.fillListMediaSources(ctx, r, user, dc, res)
			return res, nil
		}
		hm := hasMore
		res := buildResult(page, int64(len(pageIDs)), &hm)
		s.fillListMediaSources(ctx, r, user, dc, res)
		return res, nil
	}
	if headCommonOK && headFiltersOK && headSingleSort && headWantTotalOK {
		pageIDs, hasMore, miss := s.datePlayedFastPageDiag(ctx, user, headBaseWhere, b.args, start, limit, desc, filters["isunplayed"])
		var headTotal int64
		if miss.reason == "" && wantTotal {
			var totalReason playedHeadMissReason
			headTotal, totalReason = s.datePlayedHeadTotalDiag(ctx, headTypes["movie"], headTypes["episode"])
			if totalReason != "" {
				miss = newPlayedHeadMiss(totalReason, miss.played)
			}
		}
		if miss.reason == "" {
			playedHeadHits.Add(1)
			s.dedupCacheStat(ctx, "played_head_hits")
			if res, herr := emitHeadPage(pageIDs, headTotal, hasMore); herr == nil {
				return res, nil
			}
			return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
		}
		playedHeadMisses.Add(1)
		s.dedupCacheStat(ctx, "played_head_misses")
		s.notePlayedHeadMiss(ctx, "single_key", miss, start, limit, wantTotal, desc, filters["isunplayed"])
	} else if headCommonOK && allowed == nil && desc && headMultiSort &&
		len(s.projLibs) > 0 && headTotalTypesOK && len(filters) == 0 {
		// 多键形态（生产 Noctra/iOS：SortBy=DatePlayed,SortName 降序＋
		// EnableTotalRecordCount=true）：页与总数都走投影（见
		// datePlayedSortNameProjPage）；任一门不过返回 ok=false 回落原分支。
		// 限范围用户（allowed != nil）不接管：投影页/总数均为全库口径，
		// 会在页里漏出范围外库的条目（datePlayedSortNameProjPage 另有
		// 同口径兜底门）。
		pageIDs, headTotal, hasMore, miss := s.datePlayedSortNameProjPageDiag(ctx, user.ID, allowed, start, limit,
			wantTotal, headTypes["movie"], headTypes["episode"])
		if miss.reason == "" {
			playedHeadHits.Add(1)
			s.dedupCacheStat(ctx, "played_head_hits")
			if res, herr := emitHeadPage(pageIDs, headTotal, hasMore); herr == nil {
				return res, nil
			}
			return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
		}
		playedHeadMisses.Add(1)
		s.dedupCacheStat(ctx, "played_head_misses")
		s.notePlayedHeadMiss(ctx, "multikey", miss, start, limit, wantTotal, desc, false)
	}

	// ---- 搜索分支 ----
	if search != "" && !randomSort {
		var total int64
		if err := s.store.pool.QueryRow(ctx, "SELECT COUNT(*)"+from, b.args...).Scan(&total); err != nil {
			return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
		}
		coarse := s.coarseOrderSQL(search, b)
		cands, err := s.store.queryItems(ctx,
			"SELECT "+itemColsAliased("i")+from+" ORDER BY "+coarse+" LIMIT 500", b.args...)
		if err != nil {
			return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
		}
		ranked := s.rankItems(cands, search)
		folded := deduplicateSearchItems(ranked, s.phase3On())
		total -= int64(len(ranked) - len(folded))
		page := pageSlice(folded, start, limit)
		res := buildResult(page, total, nil)
		s.fillListMediaSources(ctx, r, user, dc, res)
		return res, nil
	}

	// ---- 随机分支 ----
	if randomSort {
		if !wantTotal {
			rows, err := s.store.queryItems(ctx,
				"SELECT "+itemColsAliased("i")+from+" ORDER BY random() OFFSET "+strconv.Itoa(start)+
					" LIMIT "+strconv.Itoa(limit+1), b.args...)
			if err != nil {
				return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
			}
			hasMore := len(rows) > limit
			page := rows
			if hasMore {
				page = rows[:limit]
			}
			res := buildResult(page, int64(len(page)), &hasMore)
			s.fillListMediaSources(ctx, r, user, dc, res)
			return res, nil
		}
		var total int64
		if err := s.store.pool.QueryRow(ctx, "SELECT COUNT(*)"+from, b.args...).Scan(&total); err != nil {
			return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
		}
		if total == 0 {
			return M{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": start}, nil
		}
		need := 0
		if start < int(total) {
			need = limit
			if int(total)-start < need {
				need = int(total) - start
			}
		}
		var page []*Item
		if need > 0 {
			offsets := randSample(int(total), need) // 1..total 的行号（升序）
			ph := b.ph(offsets)
			pairs, err := s.store.pool.Query(ctx,
				`SELECT id, rn FROM (
					SELECT i.id AS id, ROW_NUMBER() OVER (ORDER BY i.id) AS rn
					FROM emby_items i`+dynamicJoin+umdJoin+` WHERE `+where+`
				) numbered WHERE rn = ANY(`+ph+`)`, b.args...)
			if err != nil {
				return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
			}
			rnToID := map[int64]int64{}
			var pickedIDs []int64
			for pairs.Next() {
				var id, rn int64
				if err := pairs.Scan(&id, &rn); err != nil {
					pairs.Close()
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				rnToID[rn] = id
			}
			pairs.Close()
			if err := pairs.Err(); err != nil {
				return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
			}
			for _, rn := range offsets {
				if id, ok := rnToID[rn]; ok {
					pickedIDs = append(pickedIDs, id)
				}
			}
			if len(pickedIDs) > 0 {
				rows, err := s.store.queryItems(ctx,
					`SELECT `+itemCols+` FROM emby_items WHERE id = ANY($1)`, pickedIDs)
				if err != nil {
					return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
				}
				byID := map[int64]*Item{}
				for _, row := range rows {
					byID[row.ID] = row
				}
				for _, id := range pickedIDs {
					if it := byID[id]; it != nil {
						page = append(page, it)
					}
				}
				rand.Shuffle(len(page), func(x, y int) { page[x], page[y] = page[y], page[x] })
			}
		}
		res := buildResult(page, total, nil)
		s.fillListMediaSources(ctx, r, user, dc, res)
		return res, nil
	}

	// ---- 普通分支（两段式） ----
	// 一期只取窄行定出去重后的主记录 id 全集（排序仍在 SQL 侧、
	// 口径不变），二期按页 id 集回取全行。旧形态把全集宽行
	// （约 1550B/行）整表拉回再切片：14 万行的递归剧集形态在
	// PG 侧排序外排、进程侧全量扫描，是列表 p95 8.7s 的根因。
	// 分段计时（批 1 观测先行）：候选拉取 / 去重 / 回取＋DTO
	// 三段，分别记耗时与行数（total 为三段外加分页切片开销）。
	segStart := time.Now()
	candT0 := time.Now()
	orderCols = append(orderCols, "i.id ASC")
	// 去重结果缓存（items_dedup_cache.go）：命中时 candidate/
	// dedup 段计时自然趋零；未命中走原两段式并入缓存。
	// 计时变量用 atomic：SWR 后台刷新会在响应后继续写，
	// 与下方分段日志读并发，普通变量是数据竞态。
	var candidateMs, dedupMs, candRows atomic.Int64
	primaryIDs, cacheHit, err := s.cachedPrimaryIDs(ctx,
		s.dedupCacheKey(from, orderCols, b.args),
		func(ctx context.Context) ([]int64, error) {
			cands, err := s.store.queryCandRows(ctx,
				"SELECT "+candColsAliased("i")+from+" ORDER BY "+strings.Join(orderCols, ", "), b.args...)
			if err != nil {
				return nil, err
			}
			candidateMs.Store(time.Since(candT0).Milliseconds())
			candRows.Store(int64(len(cands)))
			dedupT0 := time.Now()
			ids, err := s.dedupPrimaryIDs(ctx, cands)
			dedupMs.Store(time.Since(dedupT0).Milliseconds())
			return ids, err
		})
	if err != nil {
		return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
	}
	var total int64
	var hasMore *bool
	var pageIDs []int64
	if wantTotal {
		total = int64(len(primaryIDs))
		pageIDs = pageSlice(primaryIDs, start, limit)
	} else {
		hm := len(primaryIDs) > start+limit
		hasMore = &hm
		pageIDs = pageSlice(primaryIDs, start, limit)
		total = int64(len(pageIDs))
	}
	pageT0 := time.Now()
	page := make([]*Item, 0, len(pageIDs))
	if len(pageIDs) > 0 {
		byID, err := s.store.itemsByIDs(ctx, pageIDs)
		if err != nil {
			return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
		}
		for _, id := range pageIDs {
			if it := byID[id]; it != nil {
				page = append(page, it)
			}
		}
	}
	res := buildResult(page, total, hasMore)
	s.fillListMediaSources(ctx, r, user, dc, res)
	// C0 形态键：普通分支分段日志带 shape，供 C 形态 24 小时
	// 占比直测（计划 §3.3 的 70% 是分桶推断，以此实测修正）。
	shape := itemsShape(itemsShapeInput{
		explicitTypes: explicitTypes,
		mappedTypes:   mapTypes(includeTypes),
		recursive:     recursive,
		sortBy:        sortBy,
		desc:          desc,
		hasParent:     hasParent,
		projLib:       projLibID != nil,
		facet: len(genreNames) > 0 || len(studioNames) > 0 || len(yearValues) > 0 ||
			len(ratingValues) > 0 || len(tagNames) > 0,
		userFilter: len(filters) > 0,
		hasIDs:     len(ids) > 0,
		provider:   hasProv || strings.ToLower(qget(r, "HasAnyProviderId")) == "true",
		exclude:    len(excludeTypes) > 0 && excludeTypes[0] != "",
		scoped:     allowed != nil,
		dynamic:    dynamicJoin != "" || dynamicRankOrder,
	})
	s.logItemsSegments(ctx, itemsSegments{
		Branch:      "ordinary",
		CandidateMs: candidateMs.Load(), CandidateRows: int(candRows.Load()),
		DedupMs: dedupMs.Load(), DedupIn: int(candRows.Load()), DedupOut: len(primaryIDs),
		PageMs: time.Since(pageT0).Milliseconds(), PageRows: len(page),
		TotalMs: time.Since(segStart).Milliseconds(),
		Shape:   shape, CacheHit: cacheHit,
	})
	// C1 影子对拍（只观测、不切读路径）：C 家族形态异步按
	// 投影表复算代表序列与 live 逐字比对、只记日志；形态外
	// 直接返回，响应恒为上方 live 结果。货架门有效模式与
	// identity 子句挂载条件逐字一致（provider 等值过滤关门）。
	hasAnyProv := strings.ToLower(qget(r, "HasAnyProviderId")) == "true"
	// 缓存命中时 live 序列可滞后 TTL，影子对拍会记假差异污染
	// C1 切读门槛——命中跳过采样，只对新鲜重算采样。
	if !cacheHit && provShadowOK {
		s.maybeShadowMovieSeries(ctx, msShadowShape{
			hasParent:     hasParent,
			explicitTypes: explicitTypes,
			mappedTypes:   mapTypes(includeTypes),
			recursive:     recursive,
			sortBy:        sortBy,
			desc:          desc,
			search:        search,
			hasIDs:        len(ids) > 0,
			facet: len(genreNames) > 0 || len(studioNames) > 0 || len(yearValues) > 0 ||
				len(ratingValues) > 0 || len(tagNames) > 0,
			exclude:    len(excludeTypes) > 0 && excludeTypes[0] != "",
			scoped:     allowed != nil,
			dynamic:    dynamicJoin != "" || dynamicRankOrder,
			provider:   hasProv || hasAnyProv,
			userFilter: len(filters) > 0,
		}, msShadowParams{
			userID:         user.ID,
			filters:        filters,
			prov:           provList,
			hasAnyProvider: hasAnyProv,
			shelfEffective: s.gateShelf && !hasProv,
			liveIDs:        primaryIDs,
		})
	}
	return res, nil
}

// externalProviderKeys 是无专列、编号存 external_ids JSON 的
// 提供方（与 ownProviderIDs/providerKeyMap 同源键名）。
var externalProviderKeys = map[string]bool{
	"douban": true, "bangumi": true, "anilist": true, "tvmaze": true,
}

// externalIDCond 拼 external_ids 里某提供方编号的等值条件
// （L-003）。external_ids 是文本 JSON：现行 Go 写入口径
// {"bangumi":"456"}（无空格、字符串值），Python 时代
// {"bangumi": "456"}（冒号后空格）；两形态都认，值尾引号
// 锚定防前缀误配（456 不误配 4567）。pid 走参数＋LIKE 转义，
// 客户端给的 %/_ 不当通配符。别名固定 i.（series 子查询靠
// ReplaceAll("i.","s.") 同步，参数里的 pid 不进 SQL 文本）。
func externalIDCond(b *argBuilder, prov, pid string) string {
	esc := dbx.EscapeLike(pid)
	p1 := b.ph(`%"` + prov + `": "` + esc + `"%`)
	p2 := b.ph(`%"` + prov + `":"` + esc + `"%`)
	return `(i.external_ids LIKE ` + p1 + ` ESCAPE '\' OR i.external_ids LIKE ` + p2 + ` ESCAPE '\')`
}

// coarseOrderSQL 对齐 search.coarse_order。
func (s *Server) coarseOrderSQL(term string, b *argBuilder) string {
	variants := s.searchVariants(term)
	if len(variants) == 0 {
		return "i.sort_name ASC"
	}
	var exact, prefix []string
	for _, v := range variants {
		// 精确/前缀档同样按字面量：词里的 %/_ 转义，前缀档
		// 末尾的 % 才是有意通配。
		esc := dbx.EscapeLike(v)
		for _, col := range []string{"name", "original_title", "sort_name"} {
			exact = append(exact, "i."+col+" ILIKE "+b.ph(esc)+` ESCAPE '\'`)
			prefix = append(prefix, "i."+col+" ILIKE "+b.ph(esc+"%")+` ESCAPE '\'`)
		}
	}
	return "CASE WHEN (" + strings.Join(exact, " OR ") + ") THEN 0 WHEN (" +
		strings.Join(prefix, " OR ") + ") THEN 1 ELSE 2 END ASC, i.sort_name ASC"
}

// randSample 对齐 random.sample(range(1, total+1), need) 后排序。
func randSample(total, need int) []int64 {
	picked := rand.Perm(total)[:need]
	out := make([]int64, 0, need)
	for _, p := range picked {
		out = append(out, int64(p)+1)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// fillListMediaSources 对齐 _fill_list_media_sources：Fields 明确要
// MediaSources/MediaStreams 时，按详情面同口径逐条补（仅 movie/
// episode；单条失败跳过）。
func (s *Server) fillListMediaSources(ctx context.Context, r *http.Request, user *User, dc *dtoCtx, result M) {
	raw := qget(r, "Fields")
	fields := map[string]bool{}
	for _, f := range strings.Split(raw, ",") {
		fields[strings.ToLower(strings.TrimSpace(f))] = true
	}
	if !fields["mediasources"] && !fields["mediastreams"] {
		return
	}
	items, _ := result["Items"].([]any)
	if len(items) == 0 {
		return
	}
	base := s.clientBaseURL(r)
	// 整页 guid 一条 ANY 回取条目（旧版逐条 itemByGUID），再整页
	// 批量预取 full DTO 输入；预取失败降级逐条旧路径（缓存置空）。
	guids := make([]string, 0, len(items))
	for _, raw := range items {
		if dto, _ := raw.(M); dto != nil {
			if guid, _ := dto["Id"].(string); guid != "" {
				guids = append(guids, guid)
			}
		}
	}
	byGUID := map[string]*Item{}
	if len(guids) > 0 {
		sql := `SELECT ` + itemCols + ` FROM emby_items WHERE guid = ANY($1)`
		if s.softDelete {
			sql += ` AND deleted_at IS NULL`
		}
		if rows, err := s.store.queryItems(ctx, sql, guids); err == nil {
			for _, it := range rows {
				byGUID[it.GUID] = it
			}
		}
	}
	var pageItems []*Item
	for _, raw := range items {
		dto, _ := raw.(M)
		if dto == nil {
			continue
		}
		guid, _ := dto["Id"].(string)
		if it := byGUID[guid]; it != nil && (it.ItemType == "movie" || it.ItemType == "episode") {
			pageItems = append(pageItems, it)
		}
	}
	if err := dc.prefetchFull(pageItems); err != nil {
		dc.streams, dc.segments, dc.versionGroups = nil, nil, nil
		dc.movieSiblings, dc.movieAlternates = nil, nil
	}
	// 逐条补齐互相独立（每条只写自己的 dto；dc 的懒加载关系写
	// 入已由 relMu 串行化、批量缓存只读），有界并发扇出
	// （规格 §20.1）。单条失败口径与串行版一致：跳过该条。
	parallelFor(len(items), 8, func(i int) {
		dto, _ := items[i].(M)
		if dto == nil {
			return
		}
		guid, _ := dto["Id"].(string)
		it := byGUID[guid]
		if it == nil {
			return
		}
		if it.ItemType != "movie" && it.ItemType != "episode" {
			return
		}
		full := dc.itemDTO(it, base, true, "", "")
		sources, _ := full["MediaSources"].([]any)
		if sources == nil {
			sources = []any{}
		}
		dto["MediaSources"] = sources
		dto["MediaSourceCount"] = len(sources)
	})
}

// currentGeneration 对齐 dynamic_library.current_generation。
func (s *Server) currentGeneration(ctx context.Context, libraryID int64) (int64, error) {
	var gen *int64
	err := s.store.pool.QueryRow(ctx,
		`SELECT MAX(generation) FROM emby_dynamic_library_items WHERE library_id = $1`,
		libraryID).Scan(&gen)
	if err != nil {
		return 0, err
	}
	if gen == nil {
		return 0, nil
	}
	return *gen, nil
}
