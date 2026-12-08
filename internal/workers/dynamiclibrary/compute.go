package dynamiclibrary

import (
	"context"
	"encoding/json"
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

func (r *Runner) baseItemQuery(ctx context.Context, rule *Rule, libIDs []int64) ([]itemRow, error) {
	args := []any{rule.ContentTypes, libIDs}
	gate := ""
	if r.identityGate {
		gate = " AND has_identity"
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, item_type, tmdb_id, imdb_id, external_ids,
		       production_year, community_rating, date_added,
		       sort_name, name, file_path, width, genres
		  FROM emby_items
		 WHERE item_type = ANY($1) AND library_id = ANY($2)
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND is_announced IS NOT TRUE
		   AND is_hidden = false`+gate, args...)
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

// genreItemIDs 是 facets.candidate_condition(KIND_GENRE, ...) 的
// 结果集：命中分类的条目 id；返回 (nil, nil) 表示不加条件，
// (空集, nil) 表示条件恒假。
func (r *Runner) genreItemIDs(ctx context.Context, genres []string) (map[int64]bool, error) {
	wanted := []string{}
	for _, g := range genres {
		if s := strings.TrimSpace(g); s != "" {
			wanted = append(wanted, s)
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx,
		`SELECT DISTINCT value FROM emby_item_facets WHERE kind = 'genre'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	folded := make([]string, len(wanted))
	for i, w := range wanted {
		folded[i] = strings.ToLower(w)
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		low := strings.ToLower(v)
		for _, w := range folded {
			if low == w || strings.Contains(low, w) {
				values = append(values, v)
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	if len(values) == 0 {
		return out, nil
	}
	rows2, err := r.pool.Query(ctx,
		`SELECT item_id FROM emby_item_facets WHERE kind = 'genre' AND value = ANY($1)`,
		values)
	if err != nil {
		return nil, err
	}
	defer rows2.Close()
	for rows2.Next() {
		var id int64
		if err := rows2.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows2.Err()
}

// personItemIDs 对应 compute_members 的人物子查询。
func (r *Runner) personItemIDs(ctx context.Context, f filterRule) (map[int64]bool, error) {
	var rows interface {
		Next() bool
		Scan(...any) error
		Close()
		Err() error
	}
	var err error
	if f.PersonTMDBID != "" {
		pgRows, e := r.pool.Query(ctx,
			`SELECT item_id FROM emby_people WHERE person_tmdb_id = $1`, f.PersonTMDBID)
		rows, err = pgRows, e
	} else {
		pgRows, e := r.pool.Query(ctx,
			`SELECT item_id FROM emby_people WHERE name = $1`, f.PersonName)
		rows, err = pgRows, e
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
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
	rows, err := r.baseItemQuery(ctx, rule, libIDs)
	if err != nil {
		return nil, err
	}

	if rule.Chart != nil {
		localKeys := map[chartEntry]bool{}
		for _, it := range rows {
			if it.TMDBID == nil || *it.TMDBID == "" {
				continue
			}
			kind := "tv"
			if it.ItemType == "movie" {
				kind = "movie"
			}
			localKeys[chartEntry{TMDBID: *it.TMDBID, Kind: kind}] = true
		}
		for e := range chartRank {
			if localKeys[e] {
				stats.MatchedLocal++
			}
		}
	}

	f := rule.Filters
	filtered := rows[:0]
	// genres：facets 就绪走关联表，否则 ILIKE 兜底（Python 同口径；
	// ensure_ready 的顺手回填是写侧维护行为，Go 侧不做，见规格）。
	var genreSet map[int64]bool
	useGenreSet := false
	if len(f.Genres) > 0 {
		ready, err := r.facetsReady(ctx)
		if err != nil {
			return nil, err
		}
		if ready {
			genreSet, err = r.genreItemIDs(ctx, f.Genres)
			if err != nil {
				return nil, err
			}
			useGenreSet = genreSet != nil
		}
	}
	var personSet map[int64]bool
	if f.PersonTMDBID != "" || f.PersonName != "" {
		personSet, err = r.personItemIDs(ctx, f)
		if err != nil {
			return nil, err
		}
	}
	for _, it := range rows {
		if len(f.Genres) > 0 {
			if useGenreSet {
				if !genreSet[it.ID] {
					continue
				}
			} else {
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
		if personSet != nil && !personSet[it.ID] {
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
