package seeksvc

// media_seek 的读路径：search_candidates / seasons_for / lookup /
// missing 信息 / plaza_groups / work_detail / 热门 / 我的列表。

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/missingepisodes"
)

// yearOf 对齐 media_seek._year_of。
func yearOf(hit map[string]any, kind string) string {
	var raw any
	if kind == "series" {
		raw = hit["first_air_date"]
	} else {
		raw = hit["release_date"]
	}
	text := strOf(raw)
	if len(text) < 4 {
		return ""
	}
	return text[:4]
}

// openRequestFlags 对齐 media_seek.open_request_flags。
func (s *Service) openRequestFlags(ctx context.Context, q Querier, tmdbIDs []string) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	var ids []string
	seen := map[string]bool{}
	for _, raw := range tmdbIDs {
		t := strings.TrimSpace(raw)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		ids = append(ids, t)
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT tmdb_id, request_kind FROM movie_requests
		 WHERE tmdb_id = ANY($1) AND status IN ('pending', 'approved')`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tmdb *string
		var kind *string
		if err := rows.Scan(&tmdb, &kind); err != nil {
			return nil, err
		}
		key := ""
		if tmdb != nil {
			key = *tmdb
		}
		kindVal := "seek"
		if kind != nil && *kind != "" {
			kindVal = *kind
		}
		if out[key] == nil {
			out[key] = map[string]bool{}
		}
		out[key][kindClass(&kindVal)] = true
	}
	return out, rows.Err()
}

// SearchCandidates 对齐 media_seek.search_candidates。
func (s *Service) SearchCandidates(ctx context.Context, keyword string, kind *string) (*Obj, error) {
	q := s.deps.Pool
	keyword = strings.TrimSpace(keyword)
	cli := s.TMDB()
	if len([]rune(keyword)) < 1 {
		configured := cli != nil && cli.Configured(ctx)
		return NewObj().Set("configured", configured).Set("degraded", false).Set("results", []any{}), nil
	}
	if cli == nil || !cli.Configured(ctx) {
		return NewObj().Set("configured", false).Set("degraded", false).Set("results", []any{}), nil
	}
	var kinds []string
	if kind != nil && (*kind == "movie" || *kind == "series") {
		kinds = []string{*kind}
	} else {
		kinds = []string{"movie", "series"}
	}
	degraded := false
	type cand struct {
		obj     *Obj
		rating  float64
		inLib   bool
		tmdbStr string
	}
	var cands []*cand
	for _, oneKind := range kinds {
		// client.search_candidates 自吞失败回空表（Python 同口径），
		// degraded 实际恒 false；此处保留结构以对齐 media_seek 的
		// try/except 形态。
		hits := cli.SearchCandidates(ctx, keyword, oneKind, 6)
		for _, hit := range hits {
			if !pyTruthy(hit["id"]) {
				continue
			}
			tmdbStr := strings.TrimSpace(strOf(hit["id"]))
			name := strings.TrimSpace(strOf(hit["title"]))
			if name == "" {
				name = strings.TrimSpace(strOf(hit["name"]))
			}
			if tmdbStr == "" || name == "" {
				continue
			}
			year := yearOf(hit, oneKind)
			var yearPtr *string
			if year != "" {
				yearPtr = &year
			}
			kindCopy := oneKind
			hitItem, err := s.libraryHit(ctx, q, &tmdbStr, name, &kindCopy, yearPtr)
			if err != nil {
				return nil, err
			}
			inLib := hitItem != nil
			var libGUID any
			if hitItem != nil {
				libGUID = hitItem.GUID
			}
			original := strOf(hit["original_title"])
			if original == "" {
				original = strOf(hit["original_name"])
			}
			if original == name {
				original = ""
			}
			overview := strOf(hit["overview"])
			if runes := []rune(overview); len(runes) > 300 {
				overview = string(runes[:300])
			}
			var poster any
			if pp := strOf(hit["poster_path"]); pp != "" {
				poster = cli.ImageBase(ctx) + "/w300" + pp
			}
			var rating any
			ratingVal := 0.0
			if rv, ok := floatOf(hit["vote_average"]); ok {
				ratingVal = pyRound1(rv)
				if ratingVal != 0 {
					rating = PyFloat(ratingVal)
				}
			}
			o := NewObj().
				Set("tmdb_id", tmdbStr).
				Set("kind", oneKind).
				Set("name", name).
				Set("original_name", original).
				Set("year", year).
				Set("overview", overview).
				Set("poster_url", poster).
				Set("rating", rating).
				Set("in_library", inLib).
				Set("library_item_id", libGUID)
			cands = append(cands, &cand{obj: o, rating: ratingVal, inLib: inLib, tmdbStr: tmdbStr})
		}
	}
	ids := make([]string, len(cands))
	for i, c := range cands {
		ids[i] = c.tmdbStr
	}
	flags, err := s.openRequestFlags(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	for _, c := range cands {
		f := flags[c.tmdbStr]
		c.obj.Set("open_seek", f != nil && f["seek"])
		c.obj.Set("open_chase", f != nil && f["chase"])
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].inLib != cands[j].inLib {
			return !cands[i].inLib && cands[j].inLib
		}
		return cands[i].rating > cands[j].rating
	})
	if len(cands) > 12 {
		cands = cands[:12]
	}
	results := make([]any, len(cands))
	for i, c := range cands {
		results[i] = c.obj
	}
	return NewObj().Set("configured", true).Set("degraded", degraded).Set("results", results), nil
}

// pyRound1 对齐 Python round(x, 1)（银行家舍入）。
func pyRound1(x float64) float64 {
	scaled := x * 10
	floor := math.Floor(scaled)
	diff := scaled - floor
	var r float64
	switch {
	case diff > 0.5:
		r = floor + 1
	case diff < 0.5:
		r = floor
	default:
		if int64(floor)%2 == 0 {
			r = floor
		} else {
			r = floor + 1
		}
	}
	return r / 10
}

// floatOf 把 TMDB 数值字段取成 float64。
func floatOf(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int64:
		return float64(t), true
	case int:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

// SeasonsFor 对齐 media_seek.seasons_for。
func (s *Service) SeasonsFor(ctx context.Context, tmdbRaw string) ([]any, error) {
	out := []any{}
	tmdbText := NormalizeTmdbID(&tmdbRaw)
	if tmdbText == "" {
		return out, nil
	}
	cli := s.TMDB()
	if cli == nil || !cli.Configured(ctx) {
		return out, nil
	}
	detail, err := cli.Details(ctx, tmdbText, "series")
	if err != nil || detail == nil {
		return out, nil
	}
	seasonsRaw, _ := detail["seasons"].([]any)
	type seasonRow struct {
		num int64
		obj *Obj
	}
	var rows []seasonRow
	for _, raw := range seasonsRaw {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		num, ok := intOf(m["season_number"])
		if !ok {
			continue
		}
		name := strOf(m["name"])
		if name == "" {
			name = "第 " + strconv.FormatInt(num, 10) + " 季"
		}
		epCount, _ := intOf(m["episode_count"])
		rows = append(rows, seasonRow{num: num, obj: NewObj().
			Set("season_number", num).
			Set("name", name).
			Set("episode_count", epCount).
			Set("air_date", strOf(m["air_date"]))})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].num < rows[j].num })
	for _, r := range rows {
		out = append(out, r.obj)
	}
	return out, nil
}

// LookupItems 对齐 GET /media-seek/lookup 的查询段。
func (s *Service) LookupItems(ctx context.Context, user *UserRef, name string) (*Obj, error) {
	q := s.deps.Pool
	keyword := strings.TrimSpace(name)
	if len([]rune(keyword)) < 1 {
		return NewObj().Set("in_library", false).Set("items", []any{}), nil
	}
	scope := s.scopeEffectiveIDs(ctx, q, user)
	clause, args := scopeClause(scope, 2)
	sql := `SELECT ` + itemCols + ` FROM emby_items
		WHERE name ILIKE $1 ESCAPE '\' AND deleted_at IS NULL AND is_hidden = false` + clause + `
		ORDER BY date_added DESC LIMIT 6`
	args = append([]any{"%" + dbx.EscapeLike(keyword) + "%"}, args...)
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		var year any
		if it.ProductionYear != nil {
			year = *it.ProductionYear
		}
		items = append(items, NewObj().
			Set("id", it.GUID).
			Set("item_id", it.ID).
			Set("name", it.Name).
			Set("type", it.ItemType).
			Set("year", year).
			Set("poster_url", s.seasonPosterURL(ctx, q, it)))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return NewObj().Set("in_library", len(items) > 0).Set("items", items), nil
}

// MissingInfo 对齐 GET /media-seek/missing 的 _missing_info_payload。
func (s *Service) MissingInfo(ctx context.Context, user *UserRef, tmdbRaw string) (*Obj, error) {
	q := s.deps.Pool
	tmdbText := NormalizeTmdbID(&tmdbRaw)
	series, err := s.findVisibleSeriesByTmdb(ctx, q, user, tmdbText)
	if err != nil {
		return nil, err
	}
	if series == nil {
		return NewObj().
			Set("in_library", false).Set("series_item_id", nil).
			Set("series_name", "").Set("has_missing", false).
			Set("missing_count", int64(0)).Set("missing_detail", NewObj()).
			Set("missing_text", "").Set("request", nil), nil
	}
	var detailRaw *string
	var recordFound bool
	err = q.QueryRow(ctx,
		`SELECT missing_detail FROM emby_missing_episode_records
		 WHERE series_item_id = $1 AND status = 'open' LIMIT 1`, series.ID).Scan(&detailRaw)
	if err == nil {
		recordFound = true
	} else if err != pgx.ErrNoRows {
		return nil, err
	}
	detail := map[int][]int{}
	if recordFound {
		detail = normalizeDetailAny(decodeJSONAny(strOr(detailRaw, "")))
	}
	detailObj := NewObj()
	for _, sn := range sortedSeasonKeys(detail) {
		eps := make([]any, len(detail[sn]))
		for i, e := range detail[sn] {
			eps[i] = int64(e)
		}
		detailObj.Set(strconv.Itoa(sn), eps)
	}
	var requestObj any
	if active, err := s.activeMissingRequest(ctx, q, series.TMDBID, series.ID); err != nil {
		return nil, err
	} else if active != nil {
		voted, err := s.votedIDs(ctx, q, user.ID, []int64{active.ID})
		if err != nil {
			return nil, err
		}
		requestObj = NewObj().
			Set("id", active.ID).
			Set("vote_count", active.VoteCount).
			Set("voted", voted[active.ID]).
			Set("mine", active.UserID == user.ID).
			Set("status", active.Status)
	}
	return NewObj().
		Set("in_library", true).
		Set("series_item_id", series.ID).
		Set("series_name", series.Name).
		Set("has_missing", len(detail) > 0).
		Set("missing_count", int64(missingCountOf(detail))).
		Set("missing_detail", detailObj).
		Set("missing_text", MissingText(detail)).
		Set("request", requestObj), nil
}

func normalizeDetailAny(raw any) map[int][]int {
	return missingepisodes.NormalizeMissingDetail(raw)
}

func missingCountOf(detail map[int][]int) int {
	n := 0
	for _, eps := range detail {
		n += len(eps)
	}
	return n
}

func sortedSeasonKeys(detail map[int][]int) []int {
	keys := make([]int, 0, len(detail))
	for k := range detail {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

// ---------------- 广场 ----------------

var plazaTitleStripRe = regexp.MustCompile(`[《》\s·•:：,，.。!！?？;；'"“”‘’()（）\-—]`)

// plazaGroupKey 对齐 _plaza_group_key 的标题键部分。
func plazaGroupKey(row *RequestRow) string {
	tmdbText := row.tmdbStr()
	if tmdbText != "" {
		return "tmdb:" + tmdbText
	}
	title := plazaTitleStripRe.ReplaceAllString(strings.ToLower(row.MovieName), "")
	year := ""
	if row.Year != nil {
		year = *row.Year
	}
	typ := ""
	if row.Type != nil {
		typ = *row.Type
	}
	return "title:" + title + "|" + year + "|" + typ
}

type plazaGroup struct {
	key      string
	rows     []*RequestRow
	first    *RequestRow
	poster   any
	inLib    bool
	embyGUID any
}

// PlazaGroups 对齐 media_seek.plaza_groups。
func (s *Service) PlazaGroups(ctx context.Context, user *UserRef, status, kind, query *string) ([]any, error) {
	q := s.deps.Pool
	sql := `SELECT ` + requestCols + ` FROM movie_requests WHERE status <> 'withdrawn'`
	args := []any{}
	n := 1
	if status != nil {
		if mapped, ok := plazaStatusMap[*status]; ok {
			sql += ` AND status = ANY($` + strconv.Itoa(n) + `)`
			args = append(args, mapped)
			n++
		}
	}
	if kind != nil {
		if *kind == "seek" {
			sql += ` AND (request_kind IS NULL OR request_kind = 'seek')`
		} else if *kind == "chase" {
			sql += ` AND request_kind IN ('chase', 'missing_episodes')`
		}
	}
	if query != nil && *query != "" {
		sql += ` AND movie_name ILIKE $` + strconv.Itoa(n) + ` ESCAPE '\'`
		args = append(args, "%"+dbx.EscapeLike(*query)+"%")
		n++
	}
	sql += ` ORDER BY created_at DESC LIMIT 2000`
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []*RequestRow
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 分组（首见顺序）
	var groups []*plazaGroup
	byKey := map[string]*plazaGroup{}
	for _, r := range all {
		key := plazaGroupKey(r)
		g := byKey[key]
		if g == nil {
			g = &plazaGroup{key: key, first: r}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.rows = append(g.rows, r)
	}
	// 库内条目批量查（tmdb 组）
	tmdbKeys := []string{}
	for _, g := range groups {
		if strings.HasPrefix(g.key, "tmdb:") {
			tmdbKeys = append(tmdbKeys, strings.TrimPrefix(g.key, "tmdb:"))
		}
	}
	libByTmdb := map[string][]*ItemRow{}
	if len(tmdbKeys) > 0 {
		irows, err := q.Query(ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE tmdb_id = ANY($1) AND deleted_at IS NULL AND is_hidden = false
			 ORDER BY date_added DESC`, tmdbKeys)
		if err != nil {
			return nil, err
		}
		defer irows.Close()
		for irows.Next() {
			it, err := scanItem(irows)
			if err != nil {
				return nil, err
			}
			libByTmdb[it.TMDBID] = append(libByTmdb[it.TMDBID], it)
		}
		if err := irows.Err(); err != nil {
			return nil, err
		}
	}
	// 票数批量
	allIDs := make([]int64, len(all))
	for i, r := range all {
		allIDs[i] = r.ID
	}
	weighted, err := s.weightedVotesFor(ctx, q, allIDs)
	if err != nil {
		return nil, err
	}
	voted, err := s.votedIDs(ctx, q, user.ID, allIDs)
	if err != nil {
		return nil, err
	}
	type groupOut struct {
		obj       *Obj
		voteTotal int64
		latest    string
	}
	var outs []groupOut
	for _, g := range groups {
		first := g.first
		// 快照海报：组内最新带合法快照的行
		var snapshot any
		for _, r := range g.rows {
			if cp := CleanPosterURL(r.PosterURL); cp != nil {
				snapshot = *cp
				break
			}
		}
		inLib := false
		var embyGUID any
		for _, r := range g.rows {
			if r.Status == "completed" {
				inLib = true
			}
			if embyGUID == nil && r.EmbyItemID != nil && *r.EmbyItemID != "" {
				embyGUID = *r.EmbyItemID
			}
		}
		var poster any
		if strings.HasPrefix(g.key, "tmdb:") {
			tmdbText := strings.TrimPrefix(g.key, "tmdb:")
			var groupType *string
			if first.Type != nil {
				groupType = first.Type
			}
			var matched *ItemRow
			if items := libByTmdb[tmdbText]; len(items) > 0 {
				types := []string(nil)
				if groupType != nil {
					types = typeMatch(*groupType)
				}
				for _, it := range items {
					if types == nil || containsStr(types, it.ItemType) {
						matched = it
						break
					}
				}
			}
			if matched != nil {
				inLib = true
				if embyGUID == nil {
					embyGUID = matched.GUID
				}
				poster = s.plazaPosterURL(matched)
			}
		}
		if poster == nil {
			poster = snapshot
		}
		var processing, seekCount, chaseCount int64
		var voteTotal int64
		for _, r := range g.rows {
			if activeStatuses[r.Status] {
				processing++
			}
			if kindClass(r.RequestKind) == "chase" {
				chaseCount++
			} else {
				seekCount++
			}
			voteTotal += r.VoteCount
		}
		// 明细：只带 pending 行，按加权票数降序（稳定）截 10
		var pendingRows []*RequestRow
		for _, r := range g.rows {
			if r.Status == "pending" {
				pendingRows = append(pendingRows, r)
			}
		}
		sort.SliceStable(pendingRows, func(i, j int) bool {
			return weighted[pendingRows[i].ID] > weighted[pendingRows[j].ID]
		})
		if len(pendingRows) > 10 {
			pendingRows = pendingRows[:10]
		}
		details := make([]any, 0, len(pendingRows))
		for _, r := range pendingRows {
			details = append(details, NewObj().
				Set("id", r.ID).
				Set("movie_name", r.MovieName).
				Set("year", strOrNil(r.Year)).
				Set("type", strOrNil(r.Type)).
				Set("season_label", SeasonLabel(r.Season)).
				Set("title_only", r.TitleOnly).
				Set("request_kind", r.kindStr()).
				Set("missing_text", r.missingText()).
				Set("vote_count", r.VoteCount).
				Set("weighted_vote_count", weighted[r.ID]).
				Set("voted", voted[r.ID]).
				Set("mine", r.UserID == user.ID).
				Set("created_at", pyISOOrEmpty(r.CreatedAt)))
		}
		var tmdbVal any
		if t := first.tmdbStr(); t != "" {
			tmdbVal = t
		}
		latest := pyISOOrEmpty(first.CreatedAt)
		o := NewObj().
			Set("key", g.key).
			Set("tmdb_id", tmdbVal).
			Set("movie_name", first.MovieName).
			Set("year", strOrNil(first.Year)).
			Set("type", strOrNil(first.Type)).
			Set("in_library", inLib).
			Set("emby_item_id", embyGUID).
			Set("poster_url", poster).
			Set("processing_count", processing).
			Set("seek_count", seekCount).
			Set("chase_count", chaseCount).
			Set("feedback_count", int64(0)).
			Set("total_count", int64(len(g.rows))).
			Set("vote_total", voteTotal).
			Set("latest_at", latest).
			Set("requests", details)
		outs = append(outs, groupOut{obj: o, voteTotal: voteTotal, latest: latest})
	}
	sort.SliceStable(outs, func(i, j int) bool {
		if outs[i].voteTotal != outs[j].voteTotal {
			return outs[i].voteTotal > outs[j].voteTotal
		}
		return outs[i].latest > outs[j].latest
	})
	if len(outs) > 60 {
		outs = outs[:60]
	}
	result := make([]any, len(outs))
	for i, o := range outs {
		result[i] = o.obj
	}
	return result, nil
}

func containsStr(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func strOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---------------- 作品页 ----------------

// WorkDetail 对齐 media_seek.work_detail。
func (s *Service) WorkDetail(ctx context.Context, user *UserRef, tmdbRaw, name, year, mediaType *string) (*Obj, error) {
	q := s.deps.Pool
	tmdbText := ""
	if tmdbRaw != nil {
		tmdbText = NormalizeTmdbID(tmdbRaw)
	}
	var rowsList []*RequestRow
	if tmdbText != "" {
		rows, err := q.Query(ctx,
			`SELECT `+requestCols+` FROM movie_requests
			 WHERE tmdb_id = $1 AND status <> 'withdrawn'
			 ORDER BY created_at DESC, id DESC`, tmdbText)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRequest(rows)
			if err != nil {
				return nil, err
			}
			rowsList = append(rowsList, r)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		wantedName := ""
		if name != nil {
			wantedName = *name
		}
		// 对齐 work_detail 的 wanted_key：title 键用请求参数的
		// year/type 原值拼成，与候选行分组键全等比对。
		yearPart, typePart := "", ""
		if year != nil {
			yearPart = *year
		}
		if mediaType != nil {
			typePart = *mediaType
		}
		wantedKey := "title:" + plazaTitleStripRe.ReplaceAllString(strings.ToLower(wantedName), "") +
			"|" + yearPart + "|" + typePart
		if strings.TrimSpace(wantedName) != "" {
			rows, err := q.Query(ctx,
				`SELECT `+requestCols+` FROM movie_requests
				 WHERE tmdb_id IS NULL AND status <> 'withdrawn'
				   AND movie_name ILIKE $1 ESCAPE '\'
				 ORDER BY created_at DESC, id DESC LIMIT 2000`,
				"%"+dbx.EscapeLike(strings.TrimSpace(wantedName))+"%")
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			for rows.Next() {
				r, err := scanRequest(rows)
				if err != nil {
					return nil, err
				}
				if plazaGroupKey(r) == wantedKey {
					rowsList = append(rowsList, r)
				}
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
	}
	var head *RequestRow
	if len(rowsList) > 0 {
		head = rowsList[0]
	}
	workName := ""
	if head != nil {
		workName = head.MovieName
	}
	if workName == "" && name != nil {
		workName = *name
	}
	var workYear any
	if head != nil && head.Year != nil && *head.Year != "" {
		workYear = *head.Year
	} else if year != nil {
		workYear = *year
	}
	var workType any
	if head != nil && head.Type != nil && *head.Type != "" {
		workType = *head.Type
	} else if mediaType != nil {
		workType = *mediaType
	}
	var hit *ItemRow
	if tmdbText != "" || workName != "" {
		var tmdbPtr *string
		if tmdbText != "" {
			tmdbPtr = &tmdbText
		}
		var typePtr *string
		if wt, ok := workType.(string); ok {
			typePtr = &wt
		}
		var yearPtr *string
		if wy, ok := workYear.(string); ok {
			yearPtr = &wy
		}
		var err error
		hit, err = s.libraryHit(ctx, q, tmdbPtr, workName, typePtr, yearPtr)
		if err != nil {
			return nil, err
		}
	}
	poster := s.plazaPosterURL(hit)
	if poster == nil {
		for _, r := range rowsList {
			if cp := CleanPosterURL(r.PosterURL); cp != nil {
				poster = *cp
				break
			}
		}
	}
	// 补充说明批量
	ids := make([]int64, len(rowsList))
	for i, r := range rowsList {
		ids[i] = r.ID
	}
	supps := map[int64][]any{}
	if len(ids) > 0 {
		srows, err := q.Query(ctx,
			`SELECT id, request_id, user_id, body, created_at
			 FROM movie_request_supplements
			 WHERE request_id = ANY($1) ORDER BY created_at, id`, ids)
		if err != nil {
			return nil, err
		}
		defer srows.Close()
		for srows.Next() {
			var sid, rid, uid int64
			var body *string
			var created *time.Time
			if err := srows.Scan(&sid, &rid, &uid, &body, &created); err != nil {
				return nil, err
			}
			supps[rid] = append(supps[rid], NewObj().
				Set("id", sid).
				Set("body", strOr(body, "")).
				Set("mine", uid == user.ID).
				Set("created_at", pyISOOrEmpty(created)))
		}
		if err := srows.Err(); err != nil {
			return nil, err
		}
	}
	voted, err := s.votedIDs(ctx, q, user.ID, ids)
	if err != nil {
		return nil, err
	}
	var seekCount, chaseCount int64
	myOpen := map[string]any{"seek": nil, "chase": nil}
	requestObjs := make([]any, 0, len(rowsList))
	for _, r := range rowsList {
		class := kindClass(r.RequestKind)
		if class == "chase" {
			chaseCount++
		} else {
			seekCount++
		}
		if r.UserID == user.ID && activeStatuses[r.Status] && myOpen[class] == nil {
			myOpen[class] = r.ID
		}
		state := workStateMap[r.Status]
		if _, ok := workStateMap[r.Status]; !ok {
			state = "pending"
		}
		suppList := supps[r.ID]
		if suppList == nil {
			suppList = []any{}
		}
		requestObjs = append(requestObjs, NewObj().
			Set("id", r.ID).
			Set("kind", class).
			Set("request_kind", r.kindStr()).
			Set("status", r.Status).
			Set("state", state).
			Set("movie_name", r.MovieName).
			Set("note", strOrNil(r.Note)).
			Set("season_label", SeasonLabel(r.Season)).
			Set("missing_text", r.missingText()).
			Set("admin_note", strOrNil(r.AdminNote)).
			Set("vote_count", r.VoteCount).
			Set("voted", voted[r.ID]).
			Set("mine", r.UserID == user.ID).
			Set("created_at", pyISOOrEmpty(r.CreatedAt)).
			Set("supplements", suppList))
	}
	var workTmdb any
	if tmdbText != "" {
		workTmdb = tmdbText
	} else if head != nil && head.TMDBID != nil {
		workTmdb = *head.TMDBID
	}
	var libGUID any
	if hit != nil {
		libGUID = hit.GUID
	}
	work := NewObj().
		Set("tmdb_id", workTmdb).
		Set("name", workName).
		Set("year", workYear).
		Set("type", workType).
		Set("poster_url", poster).
		Set("in_library", hit != nil).
		Set("library_item_id", libGUID)
	counts := NewObj().
		Set("seek", seekCount).
		Set("chase", chaseCount).
		Set("feedback", int64(0)).
		Set("total", seekCount+chaseCount)
	myOpenObj := NewObj().Set("seek", myOpen["seek"]).Set("chase", myOpen["chase"])
	return NewObj().
		Set("work", work).
		Set("counts", counts).
		Set("my_open", myOpenObj).
		Set("requests", requestObjs), nil
}

// ---------------- 热门与我的列表 ----------------

// HotList 对齐 GET /media-seek/hot 的行组装。
func (s *Service) HotList(ctx context.Context, user *UserRef) ([]any, error) {
	q := s.deps.Pool
	rows, err := q.Query(ctx,
		`SELECT `+requestCols+` FROM movie_requests
		 WHERE status = 'pending'
		 ORDER BY (SELECT COALESCE(SUM(COALESCE(v.weight_snapshot, 1)), 0)
		           FROM movie_request_votes v WHERE v.request_id = movie_requests.id) DESC,
		          created_at DESC
		 LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*RequestRow
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]int64, len(list))
	for i, r := range list {
		ids[i] = r.ID
	}
	weighted, err := s.weightedVotesFor(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	voted, err := s.votedIDs(ctx, q, user.ID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(list))
	for _, r := range list {
		out = append(out, NewObj().
			Set("id", r.ID).
			Set("movie_name", r.MovieName).
			Set("year", strOrNil(r.Year)).
			Set("type", strOrNil(r.Type)).
			Set("season_label", SeasonLabel(r.Season)).
			Set("title_only", r.TitleOnly).
			Set("request_kind", r.kindStr()).
			Set("missing_text", r.missingText()).
			Set("vote_count", r.VoteCount).
			Set("weighted_vote_count", weighted[r.ID]).
			Set("voted", voted[r.ID]).
			Set("mine", r.UserID == user.ID).
			Set("created_at", pyISOStr(*r.CreatedAt)))
	}
	return out, nil
}

// MyList 对齐 GET /media-seek（我的求片列表 + 额度）。
func (s *Service) MyList(ctx context.Context, user *UserRef, statusFilter *string) (*Obj, error) {
	q := s.deps.Pool
	sql := `SELECT ` + requestCols + ` FROM movie_requests
		WHERE user_id = $1 AND status <> 'withdrawn'`
	args := []any{user.ID}
	if statusFilter != nil {
		sql += ` AND status = $2`
		args = append(args, *statusFilter)
	}
	sql += ` ORDER BY created_at DESC LIMIT 200`
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*RequestRow
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 服名全量
	realmNames := map[int64]string{}
	realms, err := s.listRealms(ctx, q, true)
	if err != nil {
		return nil, err
	}
	for _, r := range realms {
		realmNames[r.ID] = r.Name
	}
	ids := make([]int64, len(list))
	for i, r := range list {
		ids[i] = r.ID
	}
	voted, err := s.votedIDs(ctx, q, user.ID, ids)
	if err != nil {
		return nil, err
	}
	// 缺快照海报的 tmdb 批量查库
	missingTmdb := []string{}
	typeByTmdb := map[string]*string{}
	for _, r := range list {
		if r.PosterURL == nil || *r.PosterURL == "" {
			if t := r.tmdbStr(); t != "" {
				missingTmdb = append(missingTmdb, t)
			}
		}
		if r.TMDBID != nil {
			// Python dict 推导：后行覆盖先行（列表 created_at desc，
			// 即最旧一行胜出）——逐字复刻。
			typeByTmdb[*r.TMDBID] = r.Type
		}
	}
	posterByTmdb := map[string]any{}
	if len(missingTmdb) > 0 {
		irows, err := q.Query(ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE tmdb_id = ANY($1) AND deleted_at IS NULL AND is_hidden = false
			 ORDER BY date_added DESC`, missingTmdb)
		if err != nil {
			return nil, err
		}
		defer irows.Close()
		seenTmdb := map[string]bool{}
		for irows.Next() {
			it, err := scanItem(irows)
			if err != nil {
				return nil, err
			}
			if seenTmdb[it.TMDBID] {
				continue
			}
			// 按该 tmdb 对应求片行的 type 过滤（_TYPE_MATCH）
			var types []string
			if t := typeByTmdb[it.TMDBID]; t != nil {
				types = typeMatch(*t)
			}
			if types != nil && !containsStr(types, it.ItemType) {
				continue
			}
			if p := s.plazaPosterURL(it); p != nil {
				posterByTmdb[it.TMDBID] = p
				seenTmdb[it.TMDBID] = true
			}
		}
		if err := irows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]any, 0, len(list))
	for _, r := range list {
		var poster any
		if r.PosterURL != nil && *r.PosterURL != "" {
			poster = *r.PosterURL
		} else if r.TMDBID != nil {
			poster = posterByTmdb[*r.TMDBID]
		}
		realmName := ""
		if r.RealmID != nil {
			realmName = realmNames[*r.RealmID]
		}
		out = append(out, NewObj().
			Set("id", r.ID).
			Set("movie_name", r.MovieName).
			Set("year", strOrNil(r.Year)).
			Set("type", strOrNil(r.Type)).
			Set("note", strOrNil(r.Note)).
			Set("poster_url", poster).
			Set("status", r.Status).
			Set("admin_note", strOrNil(r.AdminNote)).
			Set("vote_count", r.VoteCount).
			Set("voted", voted[r.ID]).
			Set("season", strOrNil(r.Season)).
			Set("season_label", SeasonLabel(r.Season)).
			Set("tmdb_id", strOrNil(r.TMDBID)).
			Set("title_only", r.TitleOnly).
			Set("request_kind", r.kindStr()).
			Set("missing_text", r.missingText()).
			Set("emby_item_id", strOrNil(r.EmbyItemID)).
			Set("realm_id", int64OrNil(r.RealmID)).
			Set("realm_name", realmName).
			Set("created_at", pyISOStr(*r.CreatedAt)))
	}
	quota, err := s.Quota(ctx, q, user)
	if err != nil {
		return nil, err
	}
	monthly, err := s.MonthlyQuota(ctx, q, user)
	if err != nil {
		return nil, err
	}
	merged := NewObj()
	for _, k := range quota.Keys {
		v, _ := quota.Get(k)
		merged.Set(k, v)
	}
	for _, k := range monthly.Keys {
		v, _ := monthly.Get(k)
		merged.Set(k, v)
	}
	return NewObj().Set("requests", out).Set("quota", merged), nil
}

func int64OrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
