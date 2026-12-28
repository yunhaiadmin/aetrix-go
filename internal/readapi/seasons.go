package readapi

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// 本文件对齐 api.py 的有效季号口径、_family_series_ids、
// find_duplicate_ids 与 get_seasons / get_episodes 两端点。

var seasonNamePatterns = []*regexp.Regexp{
	regexp.MustCompile(`第\s*(\d+)\s*季`),
	regexp.MustCompile(`[Ss]eason\s*(\d+)`),
	regexp.MustCompile(`^[Ss](\d+)$`),
	regexp.MustCompile(`^第\s*(\d+)\s*$`),
}

// parseSeasonNumberFromName 对齐 _parse_season_number_from_name。
func parseSeasonNumberFromName(name string) *int64 {
	if name == "" {
		return nil
	}
	text := strings.TrimSpace(name)
	for _, pat := range seasonNamePatterns {
		if m := pat.FindStringSubmatch(text); m != nil {
			n, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil {
				return nil
			}
			return &n
		}
	}
	return nil
}

// effectiveSeasonNumber 对齐 _effective_season_number（纯函数）。
func effectiveSeasonNumber(row *Item, epNumbersByParent map[int64][]int64) *int64 {
	if row.SeasonNumber != nil {
		return row.SeasonNumber
	}
	if parsed := parseSeasonNumberFromName(strVal(row.Name)); parsed != nil {
		return parsed
	}
	if epNumbersByParent != nil {
		nums := epNumbersByParent[row.ID]
		if len(nums) > 0 {
			counts := map[int64]int{}
			for _, n := range nums {
				counts[n]++
			}
			var best *int64
			for n, c := range counts {
				if best == nil || c > counts[*best] || (c == counts[*best] && n < *best) {
					cp := n
					best = &cp
				}
			}
			return best
		}
	}
	return nil
}

// findDuplicateIDs 对齐 dedup.find_duplicate_ids（api.py 内的同名实现
// 口径）：同库同类型、deleted_at 空；有 tmdb → tmdb 相等；无 tmdb →
// production_year ±1 粗筛 + normalize_name 相等 + 年份双方有值 |Δ|≤1。
func (s *Server) findDuplicateIDs(ctx context.Context, item *Item) ([]int64, error) {
	if item.LibraryID == nil {
		return nil, nil
	}
	base := `SELECT id FROM emby_items WHERE library_id = $1 AND item_type = $2 AND deleted_at IS NULL`
	if tmdb := strings.TrimSpace(strVal(item.TmdbID)); tmdb != "" {
		rows, err := s.store.pool.Query(ctx, base+` AND tmdb_id = $3`,
			*item.LibraryID, item.ItemType, tmdb)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, rows.Err()
	}
	year := intVal(item.ProductionYear)
	// 粗筛 + 归一化名精确比对（年份双方有值时 |Δ|≤1）。
	items, err := s.store.queryItems(ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE library_id = $1 AND item_type = $2
		   AND deleted_at IS NULL
		   AND (production_year IS NULL OR production_year BETWEEN $3 AND $4)`,
		*item.LibraryID, item.ItemType, year-1, year+1)
	if err != nil {
		return nil, err
	}
	wantName := normalizeName(strVal(item.Name))
	var out []int64
	for _, cand := range items {
		if normalizeName(strVal(cand.Name)) != wantName {
			continue
		}
		if item.ProductionYear != nil && cand.ProductionYear != nil {
			d := *item.ProductionYear - *cand.ProductionYear
			if d < 0 {
				d = -d
			}
			if d > 1 {
				continue
			}
		}
		out = append(out, cand.ID)
	}
	return out, nil
}

// familySeriesIDs 对齐 _family_series_ids：沿 merged_into_id 上行到
// 露面行（防环、深度 8、环退回入口为根），再反向 BFS 子行；准入＝
// 与露面行同库且（tmdb 非空相等或 normalize_name 相等）。
func (s *Server) familySeriesIDs(ctx context.Context, item *Item) (map[int64]bool, error) {
	out := map[int64]bool{item.ID: true}
	// 上行。
	root := item
	seen := map[int64]bool{item.ID: true}
	cur := item
	for depth := 0; depth < 8; depth++ {
		if cur.MergedIntoID == nil {
			root = cur
			break
		}
		next, err := s.store.itemByID(ctx, *cur.MergedIntoID)
		if err != nil || next == nil {
			root = cur
			break
		}
		if seen[next.ID] {
			root = item
			break
		}
		seen[next.ID] = true
		cur = next
		root = cur
	}
	out[root.ID] = true
	// 反向 BFS。
	rootName := normalizeName(strVal(root.Name))
	rootTmdb := strings.TrimSpace(strVal(root.TmdbID))
	frontier := []int64{root.ID}
	visited := map[int64]bool{root.ID: true}
	for len(frontier) > 0 {
		rows, err := s.store.queryItems(ctx,
			`SELECT `+itemCols+` FROM emby_items WHERE merged_into_id = ANY($1)`, frontier)
		if err != nil {
			return out, err
		}
		var next []int64
		for _, child := range rows {
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true
			sameLib := (child.LibraryID == nil && root.LibraryID == nil) ||
				(child.LibraryID != nil && root.LibraryID != nil && *child.LibraryID == *root.LibraryID)
			if !sameLib {
				continue
			}
			childTmdb := strings.TrimSpace(strVal(child.TmdbID))
			if (rootTmdb != "" && childTmdb == rootTmdb) ||
				normalizeName(strVal(child.Name)) == rootName {
				out[child.ID] = true
				next = append(next, child.ID)
			}
		}
		frontier = next
	}
	return out, nil
}

// seriesIDsFor 对齐 get_seasons/get_episodes 的 series_ids 组装。
func (s *Server) seriesIDsFor(ctx context.Context, item *Item) (map[int64]bool, error) {
	ids := map[int64]bool{item.ID: true}
	if item.ItemType != "series" {
		return ids, nil
	}
	dups, err := s.findDuplicateIDs(ctx, item)
	if err != nil {
		return nil, err
	}
	for _, id := range dups {
		ids[id] = true
	}
	fam, err := s.familySeriesIDs(ctx, item)
	if err != nil {
		return nil, err
	}
	for id := range fam {
		ids[id] = true
	}
	return ids, nil
}

func idMapList(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

// requireVisibleItem 对齐 _require_visible_item。
func (s *Server) requireVisibleItem(ctx context.Context, user *User, guid string) (*Item, *httpError) {
	it, err := s.store.itemByGUID(ctx, guid, true)
	if err != nil {
		return nil, &httpError{Status: 500, Detail: "Internal Server Error"}
	}
	if it == nil {
		return nil, &httpError{Status: 404, Detail: "Item not found"}
	}
	allowed := s.effectiveIDsSafe(ctx, user)
	if !itemVisible(allowed, it) {
		return nil, &httpError{Status: 403, Detail: "Library not accessible"}
	}
	return it, nil
}

// ---- Seasons ----

func (s *Server) handleSeasons(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	item, herr := s.requireVisibleItem(ctx, user, params["id"])
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	dc := s.newDtoCtx(ctx, user)
	dtos, err := s.getSeasons(dc, item, r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	start := qstart(r)
	limit := qlimit(r, 100, 200)
	writeJSON(w, 200, M{
		"Items":            pageSlice(dtos, start, limit),
		"TotalRecordCount": len(dtos),
		"StartIndex":       start,
	})
}

// getSeasons 对齐 get_seasons 全程（分组去重 → DTO → 桶 B 虚拟季并入
// → 同一排序），返回未分页的 DTO 列表。
func (s *Server) getSeasons(dc *dtoCtx, item *Item, r *http.Request) ([]M, error) {
	ctx := dc.ctx
	seriesIDs, err := s.seriesIDsFor(ctx, item)
	if err != nil {
		return nil, err
	}
	sidList := idMapList(seriesIDs)
	delCond := ""
	if s.softDelete {
		delCond = ` AND deleted_at IS NULL`
	}
	seasonRows, err := s.store.queryItems(ctx,
		`SELECT `+itemCols+` FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'season' AND merged_into_id IS NULL`+
			delCond+` ORDER BY id`, sidList)
	if err != nil {
		return nil, err
	}
	epMap, err := dc.epSeasonNumbersByParent(needModeIDs(seasonRows))
	if err != nil {
		return nil, err
	}
	epCounts, err := s.episodeCountsByParent(ctx, seasonRowIDs(seasonRows))
	if err != nil {
		return nil, err
	}
	type repEntry struct {
		eff     *int64
		rep     *Item
		members []*Item
	}
	groups := map[string]*repEntry{}
	var groupOrder []*repEntry
	for _, row := range seasonRows {
		eff := effectiveSeasonNumber(row, epMap)
		key := "none-" + strconv.FormatInt(row.ID, 10)
		if eff != nil {
			key = "n-" + strconv.FormatInt(*eff, 10)
		}
		g, ok := groups[key]
		if !ok {
			g = &repEntry{eff: eff}
			groups[key] = g
			groupOrder = append(groupOrder, g)
		}
		g.members = append(g.members, row)
	}
	var reps []*repEntry
	for _, g := range groupOrder {
		g.rep = pickSeasonRep(g.members, epCounts)
		reps = append(reps, g)
	}
	sort.SliceStable(reps, func(i, j int) bool {
		ei, ej := reps[i].eff, reps[j].eff
		if (ei == nil) != (ej == nil) {
			return ej == nil // None 排末尾
		}
		if ei != nil && ej != nil && *ei != *ej {
			return *ei < *ej
		}
		return reps[i].rep.ID < reps[j].rep.ID
	})
	repItems := make([]*Item, 0, len(reps))
	for _, g := range reps {
		repItems = append(repItems, g.rep)
	}
	if err := dc.prefetch(repItems); err != nil {
		return nil, err
	}
	base := s.clientBaseURL(r)
	inf := 1 << 62
	type keyed struct {
		k0  int64
		k1  int64
		dto M
	}
	var all []keyed
	present := map[int64]bool{}
	for _, g := range reps {
		dto := dc.itemDTO(g.rep, base, false, "", "")
		if len(g.members) > 1 {
			var total int64
			for _, m := range g.members {
				total += epCounts[m.ID]
			}
			if total > 0 {
				dto["ChildCount"] = total
				dto["RecursiveItemCount"] = total
			}
		}
		k0 := int64(inf)
		if g.eff != nil {
			k0 = *g.eff
			present[*g.eff] = true
		}
		all = append(all, keyed{k0: k0, k1: g.rep.ID, dto: dto})
	}
	// 桶 B 虚拟季。
	missing, err := s.missingSeasonNumbers(ctx, item, sidList, present)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		counts, err := s.episodeCountsBySeasonNumber(ctx, item, sidList, missing)
		if err != nil {
			return nil, err
		}
		for _, n := range missing {
			all = append(all, keyed{k0: n, k1: int64(inf),
				dto: s.virtualSeasonDTO(dc, item, n, counts[n])})
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].k0 != all[j].k0 {
			return all[i].k0 < all[j].k0
		}
		return all[i].k1 < all[j].k1
	})
	out := make([]M, 0, len(all))
	for _, k := range all {
		out = append(out, k.dto)
	}
	return out, nil
}

// missingSeasonNumbers 对齐 _missing_season_numbers。
func (s *Server) missingSeasonNumbers(ctx context.Context, item *Item, sidList []int64, present map[int64]bool) ([]int64, error) {
	sql := `SELECT DISTINCT season_number FROM emby_items
		WHERE (series_id = ANY($1) OR parent_id = $2) AND item_type = 'episode'
		  AND merged_into_id IS NULL AND season_number IS NOT NULL`
	if s.softDelete {
		sql += ` AND deleted_at IS NULL`
	}
	rows, err := s.store.pool.Query(ctx, sql, sidList, item.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if !present[n] {
			out = append(out, n)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// episodeCountsBySeasonNumber 对齐桶 B 的集数统计（_episode_base_filters
// + season_number IN missing 分组）。
func (s *Server) episodeCountsBySeasonNumber(ctx context.Context, item *Item, sidList []int64, nums []int64) (map[int64]int64, error) {
	sql := `SELECT season_number, COUNT(*) FROM emby_items
		WHERE (series_id = ANY($1) OR parent_id = $2) AND item_type = 'episode'
		  AND merged_into_id IS NULL AND season_number = ANY($3)`
	if s.softDelete {
		sql += ` AND deleted_at IS NULL`
	}
	sql += ` GROUP BY season_number`
	rows, err := s.store.pool.Query(ctx, sql, sidList, item.ID, nums)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var n, c int64
		if err := rows.Scan(&n, &c); err != nil {
			return nil, err
		}
		out[n] = c
	}
	return out, rows.Err()
}

// virtualSeasonDTO 对齐 _virtual_season_dto。
func (s *Server) virtualSeasonDTO(dc *dtoCtx, series *Item, num int64, epCount int64) M {
	vid := "vseason-" + strconv.FormatInt(series.ID, 10) + "-" + strconv.FormatInt(num, 10)
	name := "第 " + strconv.FormatInt(num, 10) + " 季"
	etag := md5hex("vseason|" + series.GUID + "|" + strconv.FormatInt(num, 10) + "|" + strconv.FormatInt(epCount, 10))
	ok := dc.s.downloadOK(dc.ctx)
	dto := M{
		"Name": name, "SortName": name, "Id": vid, "ServerId": dc.s.serverID,
		"Etag": etag, "Type": "Season", "IsFolder": true, "MediaType": "Video",
		"LocationType": "FileSystem", "IsHidden": false, "CanDelete": false,
		"CanDownload": ok, "SupportsSync": false, "SupportsContentDownloading": ok,
		"LockData": false, "LockedFields": []any{},
		// L-002：虚拟季继承剧 Genres（与 ProviderIds 同口径）
		"Genres": dc.genresOf(series), "GenreItems": []any{},
		"Tags": []any{}, "Taglines": []any{},
		"Studios": []any{}, "Countries": []any{}, "Languages": []any{},
		"People": []any{}, "RemoteTrailers": []any{}, "ExternalUrls": []any{},
		"Subviews": []any{}, "BackdropImageTags": []any{}, "ImageTags": M{},
		"ImageBlurHashes": M{}, "ProviderIds": dc.providerIDs(series),
		"UserData": M{
			"PlaybackPositionTicks": int64(0),
			"PlayCount":             int64(0),
			"Played":                false,
			"IsFavorite":            false,
			"PlayedPercentage":      float64(0),
			"ItemId":                vid,
			"Key":                   vid,
		},
		"MediaSources":            []any{},
		"PrimaryImageAspectRatio": 0.6666667, "SyncStatus": "Synced",
		"RunTimeTicks": int64(0), "Container": "", "IsHD": false,
		"ChildCount": epCount, "RecursiveItemCount": epCount,
		"SeriesId": series.GUID, "SeriesName": strVal(series.Name),
		"IndexNumber": num,
	}
	if series.ProductionYear != nil {
		dto["ProductionYear"] = *series.ProductionYear
	}
	return dto
}

func seasonRowIDs(rows []*Item) []int64 {
	out := make([]int64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// episodeCountsByParent 对齐 _ep_counts_by_parent：parent_id IN 季行、
// episode、merged 空（软删经钩子口径显式带）。
func (s *Server) episodeCountsByParent(ctx context.Context, parentIDs []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if len(parentIDs) == 0 {
		return out, nil
	}
	sql := `SELECT parent_id, COUNT(*) FROM emby_items
		WHERE parent_id = ANY($1) AND item_type = 'episode' AND merged_into_id IS NULL`
	if s.softDelete {
		sql += ` AND deleted_at IS NULL`
	}
	sql += ` GROUP BY parent_id`
	rows, err := s.store.pool.Query(ctx, sql, parentIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid, n int64
		if err := rows.Scan(&pid, &n); err != nil {
			return nil, err
		}
		out[pid] = n
	}
	return out, rows.Err()
}

// pickSeasonRep 对齐 _rep_key：season_number 非空优先 → 名下集数多 →
// 有图优先 → id 小。
func pickSeasonRep(members []*Item, epCounts map[int64]int64) *Item {
	best := members[0]
	for _, m := range members[1:] {
		if seasonRepLess(m, best, epCounts) {
			best = m
		}
	}
	return best
}

func seasonRepLess(a, b *Item, epCounts map[int64]int64) bool {
	an, bn := a.SeasonNumber != nil, b.SeasonNumber != nil
	if an != bn {
		return an
	}
	if epCounts[a.ID] != epCounts[b.ID] {
		return epCounts[a.ID] > epCounts[b.ID]
	}
	ah := strVal(a.PosterPath) != "" || strVal(a.PrimaryImageURL) != ""
	bh := strVal(b.PosterPath) != "" || strVal(b.PrimaryImageURL) != ""
	if ah != bh {
		return ah
	}
	return a.ID < b.ID
}

// pageSlice 对齐 qstart/qlimit 的切片。
func pageSlice[T any](list []T, start, limit int) []T {
	if start < 0 {
		start = 0
	}
	if start >= len(list) {
		return list[:0]
	}
	end := start + limit
	if end > len(list) {
		end = len(list)
	}
	return list[start:end]
}
