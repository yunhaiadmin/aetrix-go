package mergeversions

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// 严格/宽松通道与组内合并（dedup.find_duplicate_groups、
// merge_versions_worker._find_series_loose_groups /
// _repair_series_tmdb_loose / merge_group /
// _follow_series_episodes / _repoint_merged_children 的移植）。

type lightRow struct {
	ID             int64
	LibraryID      int64
	ItemType       string
	TMDBID         string
	Name           string
	ProductionYear *int
}

func (r *Runner) findDuplicateGroups(ctx context.Context, limit int) ([][]*item, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT library_id, item_type, tmdb_id
		  FROM emby_items
		 WHERE item_type IN ('movie','series')
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND tmdb_id IS NOT NULL AND tmdb_id <> ''
		 GROUP BY library_id, item_type, tmdb_id
		HAVING COUNT(*) >= 2
		 ORDER BY MIN(id), library_id, item_type, tmdb_id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	type key struct {
		lib  int64
		typ  string
		tmdb string
	}
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.lib, &k.typ, &k.tmdb); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	// 阶段二：按入选键取轻量行（id 序），按 provider key 再分组。
	conds := make([]string, len(keys))
	args := []any{}
	for i, k := range keys {
		base := i * 3
		conds[i] = fmt.Sprintf("(library_id = $%d AND item_type = $%d AND tmdb_id = $%d)",
			base+1, base+2, base+3)
		args = append(args, k.lib, k.typ, k.tmdb)
	}
	lrows, err := r.pool.Query(ctx, `
		SELECT id, library_id, item_type, COALESCE(tmdb_id,'')
		  FROM emby_items
		 WHERE item_type IN ('movie','series')
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND (`+strings.Join(conds, " OR ")+`)
		 ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	type pkey struct {
		lib  int64
		typ  string
		tmdb string
	}
	groupIDs := map[pkey][]int64{}
	var order []pkey
	for lrows.Next() {
		var lr lightRow
		if err := lrows.Scan(&lr.ID, &lr.LibraryID, &lr.ItemType, &lr.TMDBID); err != nil {
			return nil, err
		}
		t := strings.TrimSpace(lr.TMDBID)
		if t == "" {
			continue
		}
		pk := pkey{lr.LibraryID, lr.ItemType, t}
		if _, ok := groupIDs[pk]; !ok {
			order = append(order, pk)
		}
		groupIDs[pk] = append(groupIDs[pk], lr.ID)
	}
	if err := lrows.Err(); err != nil {
		return nil, err
	}
	var mins []groupMin
	for _, pk := range order {
		ids := groupIDs[pk]
		if len(ids) < 2 {
			continue
		}
		mins = append(mins, groupMin{ids[0], ids})
	}
	sortGroupMins(mins)
	var groups [][]*item
	for _, gm := range mins {
		items, err := queryItems(ctx, r.pool, `
			SELECT `+itemCols+` FROM emby_items
			 WHERE id = ANY($1) ORDER BY id`, gm.ids)
		if err != nil {
			return nil, err
		}
		groups = append(groups, items)
	}
	return groups, nil
}

type groupMin struct {
	minID int64
	ids   []int64
}

func sortGroupMins(mins []groupMin) {
	for i := 1; i < len(mins); i++ {
		for j := i; j > 0 && mins[j].minID < mins[j-1].minID; j-- {
			mins[j], mins[j-1] = mins[j-1], mins[j]
		}
	}
}

// findSeriesLooseGroups 对应 _find_series_loose_groups。
func (r *Runner) findSeriesLooseGroups(ctx context.Context, cfg *mergeConfig) ([][]*item, error) {
	if !cfg.Enabled || !cfg.LooseEnabled {
		return nil, nil
	}
	limit := cfg.BatchLimit * candidateMultiplier
	rows, err := r.pool.Query(ctx, `
		SELECT id, library_id, COALESCE(name,''), COALESCE(tmdb_id,''),
		       production_year
		  FROM emby_items
		 WHERE item_type = 'series'
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		 ORDER BY id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type gkey struct {
		lib  int64
		name string
	}
	groups := map[gkey][]lightRow{}
	var order []gkey
	for rows.Next() {
		var lr lightRow
		if err := rows.Scan(&lr.ID, &lr.LibraryID, &lr.Name, &lr.TMDBID,
			&lr.ProductionYear); err != nil {
			return nil, err
		}
		keyName := NormalizeNameLoose(lr.Name, r.cfg.Getenv)
		if keyName == "" {
			continue
		}
		gk := gkey{lr.LibraryID, keyName}
		if _, ok := groups[gk]; !ok {
			order = append(order, gk)
		}
		groups[gk] = append(groups[gk], lr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	candidates, passed, vetoA, vetoB := 0, 0, 0, 0
	var out [][]*item
	for _, gk := range order {
		members := groups[gk]
		if len(members) < 2 {
			continue
		}
		candidates++
		tmdbSet := map[string]bool{}
		var years []int // 非空（且非 0，Python 真值口径）年份列表
		for _, m := range members {
			if t := strings.TrimSpace(m.TMDBID); t != "" {
				tmdbSet[t] = true
			}
			if m.ProductionYear != nil && *m.ProductionYear != 0 {
				years = append(years, *m.ProductionYear)
			}
		}
		if len(tmdbSet) >= 2 {
			vetoA++
			continue
		}
		// 守卫 b：require_year 时年份须齐全（有年份的成员数 == 组
		// 员数）且跨度 <= 1；否则仅跨度 > 1 否决。
		yearSpanBad := false
		if len(years) >= 2 {
			mn, mx := years[0], years[0]
			for _, y := range years[1:] {
				if y < mn {
					mn = y
				}
				if y > mx {
					mx = y
				}
			}
			yearSpanBad = mx-mn > 1
		}
		if cfg.RequireYear && len(years) != len(members) {
			vetoB++
			continue
		}
		if yearSpanBad {
			vetoB++
			continue
		}
		ids := make([]int64, len(members))
		for i, m := range members {
			ids[i] = m.ID
		}
		items, err := queryItems(ctx, r.pool, `
			SELECT `+itemCols+` FROM emby_items
			 WHERE id = ANY($1) ORDER BY id`, ids)
		if err != nil {
			return nil, err
		}
		out = append(out, items)
		passed++
	}
	r.log.Debug("宽松同剧候选扫描完成", "candidates", candidates,
		"passed", passed, "veto_tmdb", vetoA, "veto_year", vetoB)
	return out, nil
}

// repairSeriesTMDBLoose 对应 _repair_series_tmdb_loose（在调用方
// 事务内执行；返回实际处理的候选数）。
func (r *Runner) repairSeriesTMDBLoose(ctx context.Context, q dbtx, cfg *mergeConfig) (int, error) {
	if !cfg.Enabled {
		return 0, nil
	}
	cands, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE item_type = 'series' AND tmdb_id IS NULL
		   AND manual_unbound IS NOT TRUE
		   AND tmdb_loose_repair_at IS NULL
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		 ORDER BY id
		 LIMIT $1`, cfg.BatchLimit)
	if err != nil {
		return 0, err
	}
	if len(cands) == 0 {
		return 0, nil
	}
	libSet := map[int64]bool{}
	var libs []int64
	for _, c := range cands {
		if !libSet[c.LibraryID] {
			libSet[c.LibraryID] = true
			libs = append(libs, c.LibraryID)
		}
	}
	twins, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE item_type = 'series' AND library_id = ANY($1)
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND tmdb_id IS NOT NULL
		 ORDER BY id`, libs)
	if err != nil {
		return 0, err
	}
	type twinKey struct {
		lib  int64
		name string
		year int
	}
	strictMap := map[twinKey]string{}
	looseMap := map[twinKey]*string{}
	for _, t := range twins {
		tid := strStrip(t.TMDBID)
		if tid == "" {
			continue
		}
		year := 0
		if t.ProductionYear != nil {
			year = *t.ProductionYear
		}
		name := strVal(t.Name)
		sk := twinKey{t.LibraryID, NormalizeName(name), year}
		if _, ok := strictMap[sk]; !ok {
			strictMap[sk] = tid
		}
		lk := twinKey{t.LibraryID, NormalizeNameLoose(name, r.cfg.Getenv), year}
		if cur, ok := looseMap[lk]; ok {
			if cur != nil && *cur != tid {
				looseMap[lk] = nil
			}
		} else {
			v := tid
			looseMap[lk] = &v
		}
	}
	repaired, twinHits, apiHits := 0, 0, 0
	now := time.Now()
	for _, c := range cands {
		year := 0
		if c.ProductionYear != nil {
			year = *c.ProductionYear
		}
		name := strVal(c.Name)
		hit := ""
		fromTwin := false
		if v, ok := strictMap[twinKey{c.LibraryID, NormalizeName(name), year}]; ok && v != "" {
			hit, fromTwin = v, true
		} else if v := looseMap[twinKey{c.LibraryID, NormalizeNameLoose(name, r.cfg.Getenv), year}]; v != nil && *v != "" {
			hit, fromTwin = *v, true
		} else if r.tmdb != nil {
			res, serr := r.tmdb.Search(ctx, name, c.ProductionYear, "series",
				tmdbSearchOptions())
			if serr == nil && res != nil {
				if idv, ok := res["id"]; ok && idv != nil {
					hit = pyStrValue(idv)
					apiHits++
				}
			}
		}
		if hit != "" {
			if _, err := q.Exec(ctx, `
				UPDATE emby_items
				   SET tmdb_id = $1, enrich_status = 'pending'
				 WHERE id = $2`, hit, c.ID); err != nil {
				return repaired, err
			}
			if fromTwin {
				twinHits++
			}
		}
		if _, err := q.Exec(ctx,
			`UPDATE emby_items SET tmdb_loose_repair_at = $1 WHERE id = $2`,
			now, c.ID); err != nil {
			return repaired, err
		}
		repaired++
	}
	r.log.Debug("宽松补齐 TMDB 完成", "candidates", len(cands),
		"repaired", repaired, "twin_hits", twinHits, "api_hits", apiHits)
	return repaired, nil
}

// repointMergedChildren 对应 _repoint_merged_children（include_
// deleted 口径：含已软删行）。
func repointMergedChildren(ctx context.Context, q dbtx, oldPrimary, newPrimary int64, phase3 bool) (int, error) {
	if oldPrimary == 0 || oldPrimary == newPrimary {
		return 0, nil
	}
	children, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items WHERE merged_into_id = $1`, oldPrimary)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, child := range children {
		if child.ID == newPrimary {
			continue
		}
		if err := setMergedSettle(ctx, q, child, newPrimary); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// mergeGroup 对应 dedup.merge_group（在调用方事务内执行）。
func (r *Runner) mergeGroup(ctx context.Context, q dbtx, group []*item) (int, error) {
	if len(group) < 2 {
		return 0, nil
	}
	primary := pickPrimary(group, r.phase3)
	merged := 0
	for _, it := range group {
		if it.ID == primary.ID {
			continue
		}
		if it.MergedIntoID != nil {
			continue
		}
		if _, err := repointMergedChildren(ctx, q, it.ID, primary.ID, r.phase3); err != nil {
			return merged, err
		}
		if err := setMergedDone(ctx, q, it, primary.ID); err != nil {
			return merged, err
		}
		merged++
	}
	hasSeries := false
	for _, it := range group {
		if it.ItemType == "series" {
			hasSeries = true
			break
		}
	}
	if hasSeries {
		if err := r.followSeriesEpisodes(ctx, q, group); err != nil {
			return merged, err
		}
	}
	return merged, nil
}

// followSeriesEpisodes 对应 _follow_series_episodes。
func (r *Runner) followSeriesEpisodes(ctx context.Context, q dbtx, group []*item) error {
	primary := pickPrimary(group, r.phase3)
	type epKey struct {
		season, episode *int
	}
	keyOf := func(s, e *int) string {
		sv, ev := "nil", "nil"
		if s != nil {
			sv = fmt.Sprint(*s)
		}
		if e != nil {
			ev = fmt.Sprint(*e)
		}
		return sv + "/" + ev
	}
	mainEps, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE item_type = 'episode' AND series_id = $1
		   AND deleted_at IS NULL AND merged_into_id IS NULL`, primary.ID)
	if err != nil {
		return err
	}
	mainMap := map[string]*item{}
	for _, ep := range mainEps {
		mainMap[keyOf(ep.SeasonNumber, ep.EpisodeNumber)] = ep
	}
	for _, it := range group {
		if it.ID == primary.ID {
			continue
		}
		eps, err := queryItems(ctx, q, `
			SELECT `+itemCols+` FROM emby_items
			 WHERE item_type = 'episode' AND series_id = $1
			   AND deleted_at IS NULL AND merged_into_id IS NULL
			 ORDER BY id`, it.ID)
		if err != nil {
			return err
		}
		for _, ep := range eps {
			key := keyOf(ep.SeasonNumber, ep.EpisodeNumber)
			winner := mainMap[key]
			if winner != nil && winner.ID != ep.ID {
				if err := setMergedSettle(ctx, q, ep, winner.ID); err != nil {
					return err
				}
				if _, err := repointMergedChildren(ctx, q, ep.ID, winner.ID, r.phase3); err != nil {
					return err
				}
			} else {
				if _, err := q.Exec(ctx,
					`UPDATE emby_items SET series_id = $1 WHERE id = $2`,
					primary.ID, ep.ID); err != nil {
					return err
				}
				ep.SeriesID = &primary.ID
				mainMap[key] = ep
			}
		}
	}
	return nil
}
