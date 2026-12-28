package readapi

import (
	"context"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/dedup"
)

// 本文件对齐 dedup.py 与 api.py 的去重机器：_dedup_keep_ids、
// _dedup_primary_ids（含 N4-3 关库门控）、pick_primary、
// deduplicate_items、deduplicate_search_items。

// dedupKeyFor 对齐 dedup.dedup_key_for（字段版）。
// 单源在 internal/dedup.KeyFor，此处只留薄包装（调用方众多）。
func dedupKeyFor(libID *int64, itemType string, tmdbID, name *string, year *int64) (string, bool) {
	return dedup.KeyFor(libID, itemType, tmdbID, name, year)
}

// searchDedupKey 对齐 dedup.search_dedup_key：dedup_key 剥首元（库）。
func searchDedupKey(it *Item) (string, bool) {
	key, ok := dedupKey(it)
	if !ok {
		return "", false
	}
	idx := strings.Index(key, "|")
	if idx < 0 {
		return "", false
	}
	return key[idx+1:], true
}

// seriesKeyMap 对齐 _series_key_map。
func (s *Server) seriesKeyMap(ctx context.Context, seriesIDs map[int64]bool) (map[int64]string, error) {
	out := map[int64]string{}
	if len(seriesIDs) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(seriesIDs))
	for id := range seriesIDs {
		ids = append(ids, id)
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT id, library_id, tmdb_id, name, production_year FROM emby_items WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid int64
		var libID, year *int64
		var tmdb, name *string
		if err := rows.Scan(&sid, &libID, &tmdb, &name, &year); err != nil {
			return nil, err
		}
		key, ok := dedupKeyFor(libID, "series", tmdb, name, year)
		if !ok {
			key = "__raw__|" + strconv.FormatInt(sid, 10)
		}
		out[sid] = key
	}
	return out, rows.Err()
}

// dedupGroups 按去重键分组（键口径与 dedupKeepIDs 逐字一致），
// 返回组键序与每组成员行。
func dedupGroups(rows []*candRow, skm map[int64]string) ([]string, map[string][]*candRow) {
	groups := map[string][]*candRow{}
	var order []string
	for _, r := range rows {
		var key string
		switch {
		case r.ItemType == "movie" || r.ItemType == "series":
			k, ok := dedupKeyFor(r.LibraryID, r.ItemType, r.TmdbID, r.Name, r.ProductionYear)
			if !ok {
				k = "__raw__|" + strconv.FormatInt(r.ID, 10)
			}
			key = k
		case r.ItemType == "episode":
			skey := "__raw__|0"
			if r.SeriesID != nil {
				if v, ok := skm[*r.SeriesID]; ok {
					skey = v
				} else {
					skey = "__raw__|" + strconv.FormatInt(*r.SeriesID, 10)
				}
			}
			key = "episode|" + skey + "|" + strconv.FormatInt(intVal(r.SeasonNumber), 10) +
				"|" + strconv.FormatInt(intVal(r.EpisodeNumber), 10)
		default:
			key = "__raw__|" + strconv.FormatInt(r.ID, 10)
		}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], r)
	}
	return order, groups
}

// dedupKeepIDs 对齐 _dedup_keep_ids。输入为一期候选窄行
// （candRow）：优选输入（海报/tmdb/简介有无）与全行版逐项一致，
// 简介只用 has_overview 布尔。调用方须先对多成员组回填
// has_poster/has_overview（fillWinnerInputs），单成员组不看。
func dedupKeepIDs(rows []*candRow, skm map[int64]string) map[int64]bool {
	order, groups := dedupGroups(rows, skm)
	return keepFromGroups(order, groups)
}

func keepFromGroups(order []string, groups map[string][]*candRow) map[int64]bool {
	keep := map[int64]bool{}
	for _, key := range order {
		group := groups[key]
		members := make([]dedup.Member, 0, len(group))
		for _, r := range group {
			members = append(members, dedup.Member{
				ID:       r.ID,
				Poster:   r.HasPoster,
				Tmdb:     strings.TrimSpace(strVal(r.TmdbID)) != "",
				Overview: r.HasOverview,
			})
		}
		best, _ := dedup.SelectWinner(members)
		keep[best.ID] = true
	}
	return keep
}

// fillWinnerInputs 只对多成员组的成员回填优选输入
// （has_poster/has_overview）：一期候选不取这两项（overview
// 存在性逐行 detoast 是 32 万行形态约 1s 的主因），单成员组
// 优选结果与这两项无关。has_overview 用 (overview ~ '\S')
// （单反斜杠：standard_conforming_strings=on 下 '\\S' 匹配字面
// 反斜杠+S、恒假，#446 真库测试已纠正），与 TrimSpace 非空等价
// （纯空白 overview 生产实测 0 行）。
func (s *Server) fillWinnerInputs(ctx context.Context, groups map[string][]*candRow) error {
	byID := map[int64]*candRow{}
	var ids []int64
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		for _, r := range group {
			byID[r.ID] = r
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	qrows, err := s.store.pool.Query(ctx,
		`SELECT id,
		   ((poster_path IS NOT NULL AND poster_path <> '') OR
		    (primary_image_url IS NOT NULL AND primary_image_url <> '')) AS has_poster,
		   (overview IS NOT NULL AND overview ~ '\S') AS has_overview
		 FROM emby_items WHERE id = ANY($1)`, ids)
	if err != nil {
		return err
	}
	defer qrows.Close()
	for qrows.Next() {
		var id int64
		var hasPoster, hasOverview bool
		if err := qrows.Scan(&id, &hasPoster, &hasOverview); err != nil {
			return err
		}
		if r := byID[id]; r != nil {
			r.HasPoster = hasPoster
			r.HasOverview = hasOverview
		}
	}
	return qrows.Err()
}

// dedupPrimaryIDs 对齐 _dedup_primary_ids（全量基准实现）：输入为已按
// 展示排序排好的一期候选窄行，返回保留的主记录 id（保持原顺序）。
func (s *Server) dedupPrimaryIDs(ctx context.Context, rows []*candRow) ([]int64, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	needSeries := map[int64]bool{}
	for _, r := range rows {
		if r.ItemType == "episode" && r.SeriesID != nil {
			needSeries[*r.SeriesID] = true
		}
	}
	skm, err := s.seriesKeyMap(ctx, needSeries)
	if err != nil {
		return nil, err
	}
	order, groups := dedupGroups(rows, skm)
	if err := s.fillWinnerInputs(ctx, groups); err != nil {
		return nil, err
	}
	keep := keepFromGroups(order, groups)
	// N4-3 关库门控。
	offLibs, err := s.dedupOffLibraries(ctx)
	if err != nil {
		return nil, err
	}
	if len(offLibs) > 0 {
		var offIDs []int64
		for _, r := range rows {
			if r.LibraryID != nil && offLibs[*r.LibraryID] {
				offIDs = append(offIDs, r.ID)
			}
		}
		if len(offIDs) > 0 {
			mrows, err := s.store.pool.Query(ctx,
				`SELECT id, merged_into_id FROM emby_items WHERE id = ANY($1)`, offIDs)
			if err != nil {
				return nil, err
			}
			defer mrows.Close()
			for mrows.Next() {
				var id int64
				var merged *int64
				if err := mrows.Scan(&id, &merged); err != nil {
					return nil, err
				}
				if merged != nil {
					delete(keep, id)
				} else {
					keep[id] = true
				}
			}
			if err := mrows.Err(); err != nil {
				return nil, err
			}
		}
	}
	out := make([]int64, 0, len(rows))
	for _, r := range rows {
		if keep[r.ID] {
			out = append(out, r.ID)
		}
	}
	return out, nil
}

// dedupOffLibraries 对齐 _dedup_off_libraries：merge_same 关的库集合；
// 解析失败 fail-open 空集。
func (s *Server) dedupOffLibraries(ctx context.Context) (map[int64]bool, error) {
	rows, err := s.store.pool.Query(ctx, `SELECT id FROM emby_libraries`)
	if err != nil {
		return map[int64]bool{}, nil
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return map[int64]bool{}, nil
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return map[int64]bool{}, nil
	}
	dc := s.newDtoCtx(ctx, nil)
	switches := dc.librarySwitches(ids)
	out := map[int64]bool{}
	for _, id := range ids {
		if !switches[id].mergeSame {
			out[id] = true
		}
	}
	return out, nil
}

// primaryScore 对齐 dedup._primary_score。
func primaryScore(it *Item) [5]int64 {
	var file, poster, tmdb, overview int64 = 1, 1, 1, 1
	if strVal(it.FilePath) != "" {
		file = 0
	}
	if strVal(it.PosterPath) != "" || strVal(it.PrimaryImageURL) != "" {
		poster = 0
	}
	if strings.TrimSpace(strVal(it.TmdbID)) != "" {
		tmdb = 0
	}
	if strings.TrimSpace(strVal(it.Overview)) != "" {
		overview = 0
	}
	return [5]int64{file, poster, tmdb, overview, it.ID}
}

// pickPrimary 对齐 dedup.pick_primary（phase3 开时先滤已绑定成员）。
func pickPrimary(group []*Item, phase3 bool) *Item {
	cands := group
	if len(group) > 1 && phase3 {
		var bound []*Item
		for _, g := range group {
			if isBoundRow(g) {
				bound = append(bound, g)
			}
		}
		if len(bound) > 0 {
			cands = bound
		}
	}
	best := cands[0]
	bestScore := primaryScore(best)
	for _, g := range cands[1:] {
		sc := primaryScore(g)
		if scoreLess(sc, bestScore) {
			best, bestScore = g, sc
		}
	}
	return best
}

func scoreLess(a, b [5]int64) bool {
	for i := 0; i < 5; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// deduplicateItems 对齐 dedup.deduplicate_items。
// switches 为 nil 时全部按缺省（同库开）。
func deduplicateItems(items []*Item, switches map[int64]libSwitch, phase3 bool) []*Item {
	var filtered []*Item
	for _, it := range items {
		if it.MergedIntoID == nil {
			filtered = append(filtered, it)
		}
	}
	groups := map[string][]*Item{}
	var order []string
	for _, it := range filtered {
		key, ok := dedupKey(it)
		if ok && switches != nil {
			lib := int64(-1)
			if it.LibraryID != nil {
				lib = *it.LibraryID
			}
			sw := libSwitch{mergeSame: true, enableMerge: false}
			if v, hit := switches[lib]; hit {
				sw = v
			}
			if !sw.mergeSame {
				ok = false
			}
		}
		if !ok {
			key = "__raw__|" + it.GUID
		}
		if _, hit := groups[key]; !hit {
			order = append(order, key)
		}
		groups[key] = append(groups[key], it)
	}
	out := make([]*Item, 0, len(order))
	for _, key := range order {
		group := groups[key]
		if len(group) == 1 {
			out = append(out, group[0])
			continue
		}
		out = append(out, pickPrimary(group, phase3))
	}
	return out
}

// deduplicateSearchItems 对齐 dedup.deduplicate_search_items。
func deduplicateSearchItems(items []*Item, phase3 bool) []*Item {
	var filtered []*Item
	for _, it := range items {
		if it.MergedIntoID == nil {
			filtered = append(filtered, it)
		}
	}
	groups := map[string][]*Item{}
	var order []string
	for _, it := range filtered {
		key, ok := searchDedupKey(it)
		if !ok {
			key = "__raw__|" + it.GUID
		}
		if _, hit := groups[key]; !hit {
			order = append(order, key)
		}
		groups[key] = append(groups[key], it)
	}
	out := make([]*Item, 0, len(order))
	for _, key := range order {
		group := groups[key]
		if len(group) == 1 {
			out = append(out, group[0])
			continue
		}
		out = append(out, pickPrimary(group, phase3))
	}
	return out
}
