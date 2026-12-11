package dynamiclibrary

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/filenamemeta"
)

// 成员计算（dynamic_library.compute_members 的逐字移植，纯计算
// 不写库）：榜单交集 → 本地条件过滤 → 文件名派生过滤 → 排序 →
// 身份去重 → 上限截断。

type itemRow struct {
	ID              int64
	ItemType        string
	TMDBID          *string
	IMDBID          *string
	ExternalIDs     *string
	ProductionYear  *int
	CommunityRating *float64
	DateAdded       *time.Time
	SortName        *string
	Name            *string
	FilePath        *string
	Width           *int
	Genres          *string
}

type member struct {
	ItemID int64  `json:"item_id"`
	Rank   int    `json:"rank"`
	Source string `json:"source"`
}

// stats 的 JSON 形态与 Python json.dumps 的键序一致
// （chart_returned / matched_local / after_filters / total）。
type refreshStats struct {
	ChartReturned int `json:"chart_returned"`
	MatchedLocal  int `json:"matched_local"`
	AfterFilters  int `json:"after_filters"`
	Total         int `json:"total"`
}

type computeResult struct {
	Members []member
	Stats   refreshStats
}

// pushdown 是可下推到 baseItemQuery WHERE 的过滤谓词（批17 H11）：
// 年份/评分走列比较，流派/人物走 EXISTS 子查询，谓词定义与旧
// Go 内过滤逐字等价（NULL 年份/评分在比较中落选，与 Go 的 nil
// 判定一致；EXISTS 集合与旧 genreItemIDs/personItemIDs 集合一致），
// 只把候选集拉回内存。流派 facets 未就绪或流派名全空白时不下推
// 流派，仍走旧 ILIKE 兜底。
type pushdown struct {
	genreValues  []string // 非 nil（含空）= 已下推流派 EXISTS
	genrePushed  bool
	personPushed bool
}

// resolvePushdown 解析流派下推所需的 facet 匹配值（facets 就绪才下推）。
func (r *Runner) resolvePushdown(ctx context.Context, rule *Rule) (*pushdown, error) {
	pd := &pushdown{}
	f := rule.Filters
	if len(f.Genres) > 0 {
		ready, err := r.facetsReady(ctx)
		if err != nil {
			return nil, err
		}
		if ready {
			values, wanted, err := r.genreMatchValues(ctx, f.Genres)
			if err != nil {
				return nil, err
			}
			if wanted {
				pd.genreValues = values
				pd.genrePushed = true
			}
		}
	}
	if f.PersonTMDBID != "" || f.PersonName != "" {
		pd.personPushed = true
	}
	return pd, nil
}

// baseWhere 是 baseItemQuery 与榜单 MatchedLocal 共用的基础条件
// （源库/类型/可见性/身份门），args 前两项固定为类型与源库 id 集。
func (r *Runner) baseWhere() string {
	gate := ""
	if r.identityGate {
		gate = " AND has_identity"
	}
	return `item_type = ANY($1) AND library_id = ANY($2)
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND is_announced IS NOT TRUE
		   AND is_hidden = false` + gate
}

func (r *Runner) baseItemQuery(ctx context.Context, rule *Rule, libIDs []int64, pd *pushdown) ([]itemRow, error) {
	args := []any{rule.ContentTypes, libIDs}
	where := r.baseWhere()
	f := rule.Filters
	if f.YearMin != nil {
		args = append(args, *f.YearMin)
		where += fmt.Sprintf(" AND production_year >= $%d", len(args))
	}
	if f.YearMax != nil {
		args = append(args, *f.YearMax)
		where += fmt.Sprintf(" AND production_year <= $%d", len(args))
	}
	if f.RatingMin != nil {
		args = append(args, *f.RatingMin)
		where += fmt.Sprintf(" AND community_rating >= $%d", len(args))
	}
	if pd != nil && pd.genrePushed {
		args = append(args, pd.genreValues)
		where += fmt.Sprintf(` AND EXISTS (SELECT 1 FROM emby_item_facets gf
			WHERE gf.item_id = emby_items.id AND gf.kind = 'genre' AND gf.value = ANY($%d))`, len(args))
	}
	if pd != nil && pd.personPushed {
		if f.PersonTMDBID != "" {
			args = append(args, f.PersonTMDBID)
			where += fmt.Sprintf(` AND EXISTS (SELECT 1 FROM emby_people pp
				WHERE pp.item_id = emby_items.id AND pp.person_tmdb_id = $%d)`, len(args))
		} else {
			args = append(args, f.PersonName)
			where += fmt.Sprintf(` AND EXISTS (SELECT 1 FROM emby_people pp
				WHERE pp.item_id = emby_items.id AND pp.name = $%d)`, len(args))
		}
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, item_type, tmdb_id, imdb_id, external_ids,
		       production_year, community_rating, date_added,
		       sort_name, name, file_path, width, genres
		  FROM emby_items
		 WHERE `+where+`
		 ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []itemRow
	for rows.Next() {
		var it itemRow
		if err := rows.Scan(&it.ID, &it.ItemType, &it.TMDBID, &it.IMDBID,
			&it.ExternalIDs, &it.ProductionYear, &it.CommunityRating,
			&it.DateAdded, &it.SortName, &it.Name, &it.FilePath, &it.Width,
			&it.Genres); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// sourceLibraryIDs 对应 _source_library_ids：指定 ∩ 现存 local 库；
// 未指定 = 全部 local 库。
func (r *Runner) sourceLibraryIDs(ctx context.Context, rule *Rule) ([]int64, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT id FROM emby_libraries WHERE kind = 'local' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		all = append(all, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(rule.SourceLibraryIDs) == 0 {
		return all, nil
	}
	keep := map[int64]bool{}
	for _, id := range all {
		keep[id] = true
	}
	out := []int64{}
	for _, id := range rule.SourceLibraryIDs {
		if keep[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// facetsReady 对应 facets.ready：水位 >= 最新条目 id。
func (r *Runner) facetsReady(ctx context.Context) (bool, error) {
	var watermark *string
	var maxID *int64
	err := r.pool.QueryRow(ctx, `
		SELECT (SELECT value FROM system_configs WHERE key = 'item_facets_backfill_max_id'),
		       (SELECT MAX(id) FROM emby_items)`).Scan(&watermark, &maxID)
	if err != nil {
		return false, err
	}
	wm := 0
	if watermark != nil {
		if n, err := strconv.Atoi(*watermark); err == nil {
			wm = n
		}
	}
	var mx int64
	if maxID != nil {
		mx = *maxID
	}
	return int64(wm) >= mx, nil
}

// genreMatchValues 是 facets.candidate_condition(KIND_GENRE, ...) 的
// 匹配值集：facet 流派值中与任一 wanted 名相等或包含 wanted 名的
// （大小写不敏感，与旧 genreItemIDs 同口径）。wanted 全空白时
// 返回 wanted=false（不加条件、走 ILIKE 兜底）；匹配值为空集时
// 条件恒假。
func (r *Runner) genreMatchValues(ctx context.Context, genres []string) (values []string, wanted bool, err error) {
	var want []string
	for _, g := range genres {
		if s := strings.TrimSpace(g); s != "" {
			want = append(want, s)
		}
	}
	if len(want) == 0 {
		return nil, false, nil
	}
	rows, err := r.pool.Query(ctx,
		`SELECT DISTINCT value FROM emby_item_facets WHERE kind = 'genre'`)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	values = []string{}
	folded := make([]string, len(want))
	for i, w := range want {
		folded[i] = strings.ToLower(w)
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, true, err
		}
		low := strings.ToLower(v)
		for _, w := range folded {
			if low == w || strings.Contains(low, w) {
				values = append(values, v)
				break
			}
		}
	}
	return values, true, rows.Err()
}

// chartMatchedLocal 算榜单条目在本地源库的命中数（stats.MatchedLocal
// 旧口径：不受本地过滤影响）。批17 下推后 base 行已过滤，改走
// 同基础条件的独立查询，集合与旧全量行扫描逐字一致。
func (r *Runner) chartMatchedLocal(ctx context.Context, rule *Rule, libIDs []int64, chartRank map[chartEntry]int) (int, error) {
	ids := make([]string, 0, len(chartRank))
	seen := map[string]bool{}
	for e := range chartRank {
		if !seen[e.TMDBID] {
			seen[e.TMDBID] = true
			ids = append(ids, e.TMDBID)
		}
	}
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT tmdb_id, item_type FROM emby_items
		 WHERE `+r.baseWhere()+` AND tmdb_id = ANY($3)`,
		rule.ContentTypes, libIDs, ids)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	localKeys := map[chartEntry]bool{}
	for rows.Next() {
		var tmdbID, itemType *string
		if err := rows.Scan(&tmdbID, &itemType); err != nil {
			return 0, err
		}
		if tmdbID == nil || *tmdbID == "" || itemType == nil {
			continue
		}
		kind := "tv"
		if *itemType == "movie" {
			kind = "movie"
		}
		localKeys[chartEntry{TMDBID: *tmdbID, Kind: kind}] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	matched := 0
	for e := range chartRank {
		if localKeys[e] {
			matched++
		}
	}
	return matched, nil
}

func widthBucket(width *int) string {
	w := 0
	if width != nil {
		w = *width
	}
	switch {
	case w >= 3000:
		return "2160p"
	case w >= 1700:
		return "1080p"
	case w >= 1100:
		return "720p"
	case w > 0:
		return "480p"
	}
	return ""
}

// derivedSourceSet 对应 _derived_source_set（文件名派生 + REMUX 附加值）。
func derivedSourceSet(item itemRow) map[string]bool {
	out := map[string]bool{}
	path := ""
	if item.FilePath != nil {
		path = *item.FilePath
	}
	if path == "" {
		return out
	}
	base := path
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if src := filenamemeta.ParseFilename(base).Source; src != "" {
		out[src] = true
	}
	if remuxRe.MatchString(base) {
		out["REMUX"] = true
	}
	return out
}

// derivedResolution 对应 _derived_resolution：文件名优先，探测宽度兜底。
func derivedResolution(item itemRow) string {
	path := ""
	if item.FilePath != nil {
		path = *item.FilePath
	}
	if path != "" {
		base := path
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		if res := filenamemeta.ParseFilename(base).Resolution; res != "" {
			return res
		}
	}
	return widthBucket(item.Width)
}

// identityKeyOf 对应 library_covers._identity_key_of。
func identityKeyOf(tmdb, imdb string) string {
	if t := strings.TrimSpace(tmdb); t != "" {
		return "tmdb:" + t
	}
	if i := strings.TrimSpace(imdb); i != "" {
		return "imdb:" + i
	}
	return ""
}

// externalIDsMap 对应 identity_gate._external_ids_map。
func externalIDsMap(raw *string) map[string]any {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return map[string]any{}
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(*raw), &data); err != nil || data == nil {
		return map[string]any{}
	}
	return data
}

func extIDStr(ext map[string]any, key string) string {
	v, ok := ext[key]
	if !ok || v == nil {
		return ""
	}
	return pyStr(v)
}

// dedupeByIdentity 对应 _dedupe_by_identity：同身份只留最低 id 行，
// 代表占首次出现的位置。
func dedupeByIdentity(rows []itemRow) []itemRow {
	keyOf := func(item itemRow) string {
		tmdb, imdb := "", ""
		if item.TMDBID != nil {
			tmdb = strings.TrimSpace(*item.TMDBID)
		}
		if item.IMDBID != nil {
			imdb = strings.TrimSpace(*item.IMDBID)
		}
		if tmdb == "" || imdb == "" {
			ext := externalIDsMap(item.ExternalIDs)
			if tmdb == "" {
				tmdb = strings.TrimSpace(extIDStr(ext, "tmdb"))
			}
			if imdb == "" {
				imdb = strings.TrimSpace(extIDStr(ext, "imdb"))
			}
		}
		if k := identityKeyOf(tmdb, imdb); k != "" {
			return k
		}
		return "item:" + strconv.FormatInt(item.ID, 10)
	}
	order := []string{}
	reps := map[string]itemRow{}
	for _, item := range rows {
		key := keyOf(item)
		rep, ok := reps[key]
		if !ok {
			reps[key] = item
			order = append(order, key)
		} else if item.ID < rep.ID {
			reps[key] = item
		}
	}
	out := make([]itemRow, 0, len(order))
	for _, key := range order {
		out = append(out, reps[key])
	}
	return out
}

// ComputeMembers 对应 compute_members（不写库）。
func (r *Runner) ComputeMembers(ctx context.Context, rule *Rule) (*computeResult, error) {
	stats := refreshStats{}
	var chartRank map[chartEntry]int
	if rule.Chart != nil {
		entries, err := r.fetchChartEntries(ctx, rule.Chart)
		if err != nil {
			return nil, err
		}
		stats.ChartReturned = len(entries)
		chartRank = make(map[chartEntry]int, len(entries))
		for i, e := range entries {
			chartRank[e] = i
		}
	}
	libIDs, err := r.sourceLibraryIDs(ctx, rule)
	if err != nil {
		return nil, err
	}
	if len(libIDs) == 0 {
		return &computeResult{Members: []member{}, Stats: stats}, nil
	}
	// 批17 H11：过滤谓词下推 SQL，只拉候选集（语义等价见 pushdown）。
	pd, err := r.resolvePushdown(ctx, rule)
	if err != nil {
		return nil, err
	}
	rows, err := r.baseItemQuery(ctx, rule, libIDs, pd)
	if err != nil {
		return nil, err
	}

	if rule.Chart != nil {
		matched, err := r.chartMatchedLocal(ctx, rule, libIDs, chartRank)
		if err != nil {
			return nil, err
		}
		stats.MatchedLocal = matched
	}

	f := rule.Filters
	filtered := rows[:0]
	// genres：facets 就绪已下推 EXISTS；未就绪（或流派名全空白）
	// 走 ILIKE 兜底（Python 同口径；ensure_ready 的顺手回填是写侧
	// 维护行为，Go 侧不做，见规格）。人物已下推 EXISTS。年份/评分
	// 已下推且此处复核（同一谓词，零成本防线）。
	for _, it := range rows {
		if len(f.Genres) > 0 && !pd.genrePushed {
			genres := ""
			if it.Genres != nil {
				genres = *it.Genres
			}
			hit := false
			for _, g := range f.Genres {
				if ilikeContains(genres, g) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if f.YearMin != nil && (it.ProductionYear == nil || *it.ProductionYear < *f.YearMin) {
			continue
		}
		if f.YearMax != nil && (it.ProductionYear == nil || *it.ProductionYear > *f.YearMax) {
			continue
		}
		if f.RatingMin != nil && (it.CommunityRating == nil || *it.CommunityRating < *f.RatingMin) {
			continue
		}
		filtered = append(filtered, it)
	}
	rows = filtered

	if rule.Chart != nil {
		type ranked struct {
			rank int
			item itemRow
		}
		kept := []ranked{}
		for _, it := range rows {
			if it.TMDBID == nil || *it.TMDBID == "" {
				continue
			}
			kind := "tv"
			if it.ItemType == "movie" {
				kind = "movie"
			}
			if rank, ok := chartRank[chartEntry{TMDBID: *it.TMDBID, Kind: kind}]; ok {
				kept = append(kept, ranked{rank, it})
			}
		}
		sort.SliceStable(kept, func(i, j int) bool { return kept[i].rank < kept[j].rank })
		rows = make([]itemRow, len(kept))
		for i, k := range kept {
			rows[i] = k.item
		}
	}

	wantSources := map[string]bool{}
	for _, s := range f.MediaSources {
		wantSources[s] = true
	}
	wantRes := map[string]bool{}
	for _, s := range f.Resolutions {
		wantRes[s] = true
	}
	if len(wantSources) > 0 || len(wantRes) > 0 {
		out := []itemRow{}
		for _, it := range rows {
			if len(wantSources) > 0 {
				hit := false
				for s := range derivedSourceSet(it) {
					if wantSources[s] {
						hit = true
						break
					}
				}
				if !hit {
					continue
				}
			}
			if len(wantRes) > 0 && !wantRes[derivedResolution(it)] {
				continue
			}
			out = append(out, it)
		}
		rows = out
	}
	stats.AfterFilters = len(rows)

	switch rule.Sort {
	case "rating":
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			an, bn := a.CommunityRating == nil, b.CommunityRating == nil
			if an != bn {
				return bn
			}
			var av, bv float64
			if a.CommunityRating != nil {
				av = *a.CommunityRating
			}
			if b.CommunityRating != nil {
				bv = *b.CommunityRating
			}
			if av != bv {
				return av > bv
			}
			return a.ID < b.ID
		})
	case "year_desc":
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			an, bn := a.ProductionYear == nil, b.ProductionYear == nil
			if an != bn {
				return bn
			}
			var av, bv int
			if a.ProductionYear != nil {
				av = *a.ProductionYear
			}
			if b.ProductionYear != nil {
				bv = *b.ProductionYear
			}
			if av != bv {
				return av > bv
			}
			return a.ID < b.ID
		})
	case "date_added_desc":
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
		sort.SliceStable(rows, func(i, j int) bool {
			var at, bt time.Time
			if rows[i].DateAdded != nil {
				at = *rows[i].DateAdded
			}
			if rows[j].DateAdded != nil {
				bt = *rows[j].DateAdded
			}
			return at.After(bt)
		})
	case "name":
		sort.SliceStable(rows, func(i, j int) bool {
			an, bn := sortKeyName(rows[i]), sortKeyName(rows[j])
			if an != bn {
				return an < bn
			}
			return rows[i].ID < rows[j].ID
		})
	}

	rows = dedupeByIdentity(rows)
	capLimit := HardLimit
	if rule.Limit != 0 {
		capLimit = rule.Limit
		if capLimit > HardLimit {
			capLimit = HardLimit
		}
	}
	if len(rows) > capLimit {
		rows = rows[:capLimit]
	}
	sourceTag := "local"
	if rule.Chart != nil {
		sourceTag = "chart:" + rule.Chart.Source
	}
	members := make([]member, len(rows))
	for i, it := range rows {
		members[i] = member{ItemID: it.ID, Rank: i, Source: sourceTag}
	}
	stats.Total = len(members)
	return &computeResult{Members: members, Stats: stats}, nil
}

func sortKeyName(it itemRow) string {
	if it.SortName != nil && *it.SortName != "" {
		return *it.SortName
	}
	if it.Name != nil {
		return *it.Name
	}
	return ""
}

// ilikeContains 复刻 PG ILIKE '%g%'（大小写不敏感子串；g 里的 %/_
// 通配符语义在对拍夹具的流派名里不出现，此处按字面子串处理，
// 与 match_values 的包含口径一致）。
func ilikeContains(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}
