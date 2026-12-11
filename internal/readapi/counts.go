package readapi

// /Items/Counts 计数（工程攻坚批 6b）：优先读写侧物化
// 聚合（internal/countsagg 触发器维护），物化表不存在/
// 查询失败/COUNTS_AGG_TABLE=0 时回落旧现算。两路口径
// 逐字段对拍一致（counts_agg_test.go）。

import (
	"context"
	"os"
	"sort"
)

type countsResult struct {
	movie, series, episode, total int64
}

// computeCounts 是 handleCounts 的计数入口。
func (s *Server) computeCounts(ctx context.Context, allowed idSet) (countsResult, error) {
	if os.Getenv("COUNTS_AGG_TABLE") != "0" {
		if res, ok := s.computeCountsAgg(ctx, allowed); ok {
			return res, nil
		}
	}
	return s.computeCountsLegacy(ctx, allowed)
}

// computeCountsAgg 读物化小表求和。ok=false 表示物化
// 不可用（表未建/查询失败），调用方回落现算。
func (s *Server) computeCountsAgg(ctx context.Context, allowed idSet) (countsResult, bool) {
	// scope 口径与旧 scopeFilterSQL 一致：allowed=nil 全量
	// （含 NULL 库桶 library_key=-1）；否则 library_id 在集内。
	var scopeCond string
	var scopeIDs []int64
	if allowed != nil {
		scopeIDs = make([]int64, 0, len(allowed))
		for id := range allowed {
			scopeIDs = append(scopeIDs, id)
		}
		sort.Slice(scopeIDs, func(i, j int) bool { return scopeIDs[i] < scopeIDs[j] })
		scopeCond = " AND library_key = ANY($3)"
	}
	// gate/softDelete 开关在读侧按维度过滤，与旧 where 逐项
	// 对应：softDelete → is_deleted=false；gateShelf →
	// movie/series/season/episode 须 has_identity。
	qargs := []any{s.softDelete, s.gateShelf}
	if allowed != nil {
		qargs = append(qargs, scopeIDs)
	}
	rows, err := s.store.pool.Query(ctx, `
		SELECT item_type, SUM(n) FROM item_counts_agg
		WHERE ($1 = false OR is_deleted = false)
		  AND ($2 = false OR item_type NOT IN ('movie','series','season','episode')
		       OR has_identity = true)`+scopeCond+`
		GROUP BY item_type`, qargs...)
	if err != nil {
		return countsResult{}, false
	}
	byType := map[string]int64{}
	var total int64
	for rows.Next() {
		var t string
		var n int64
		if err := rows.Scan(&t, &n); err != nil {
			rows.Close()
			return countsResult{}, false
		}
		byType[t] = n
		total += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return countsResult{}, false
	}
	movieC, seriesC, episodeC := byType["movie"], byType["series"], byType["episode"]
	if s.phase3On() {
		// phase3 恒与 gate 同开：movie/series 须 has_identity，
		// 与旧 gwhere 的 identityClause 一致。
		gScope := ""
		if allowed != nil {
			gScope = " AND library_id = ANY($2)"
		}
		gargs := []any{s.softDelete}
		if allowed != nil {
			gargs = append(gargs, scopeIDs)
		}
		// is_deleted 是物化维度：softDelete 关时同一逻辑组可能
		// 同时有已删/未删两桶，须按逻辑组键去重计数。
		grows, err := s.store.pool.Query(ctx, `
			SELECT item_type, COUNT(DISTINCT (library_id, src, grp_key))
			FROM item_counts_groups
			WHERE n > 0 AND has_identity = true
			  AND ($1 = false OR is_deleted = false)`+gScope+`
			GROUP BY item_type`, gargs...)
		if err != nil {
			return countsResult{}, false
		}
		groups := map[string]int64{}
		for grows.Next() {
			var t string
			var n int64
			if err := grows.Scan(&t, &n); err != nil {
				grows.Close()
				return countsResult{}, false
			}
			groups[t] = n
		}
		grows.Close()
		if err := grows.Err(); err != nil {
			return countsResult{}, false
		}
		others := total - movieC - seriesC - episodeC
		movieC = groups["movie"]
		seriesC = groups["series"]
		total = movieC + seriesC + episodeC + others
	}
	return countsResult{movie: movieC, series: seriesC, episode: episodeC, total: total}, true
}

// computeCountsLegacy 是批 6b 前的现算口径（回落与对拍
// 基准），逻辑与原 handleCounts 逐字一致。
func (s *Server) computeCountsLegacy(ctx context.Context, allowed idSet) (countsResult, error) {
	b := &argBuilder{}
	where := "is_hidden = false"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.gateShelf {
		where += " AND " + identityClauseSQL
	}
	if sf := scopeFilterSQL(allowed, "", b); sf != "" {
		where += " AND " + sf
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT item_type, COUNT(*) FROM emby_items WHERE `+where+` GROUP BY item_type`, b.args...)
	if err != nil {
		return countsResult{}, err
	}
	byType := map[string]int64{}
	var total int64
	for rows.Next() {
		var t string
		var n int64
		if err := rows.Scan(&t, &n); err != nil {
			rows.Close()
			return countsResult{}, err
		}
		byType[t] = n
		total += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return countsResult{}, err
	}
	movieC, seriesC, episodeC := byType["movie"], byType["series"], byType["episode"]
	if s.phase3On() {
		gb := &argBuilder{}
		gwhere := "is_hidden = false AND item_type IN ('movie','series')"
		if s.softDelete {
			gwhere += " AND deleted_at IS NULL"
		}
		if s.gateShelf {
			gwhere += " AND " + identityClauseSQL
		}
		if sf := scopeFilterSQL(allowed, "", gb); sf != "" {
			gwhere += " AND " + sf
		}
		grows, err := s.store.pool.Query(ctx,
			`SELECT item_type,
				COUNT(DISTINCT CASE WHEN tmdb_id IS NOT NULL AND TRIM(tmdb_id) <> ''
					THEN CAST(library_id AS TEXT) || '|' || TRIM(tmdb_id) END) +
				COUNT(DISTINCT CASE WHEN (tmdb_id IS NULL OR TRIM(tmdb_id) = '')
					AND imdb_id IS NOT NULL AND TRIM(imdb_id) <> ''
					THEN CAST(library_id AS TEXT) || '|' || TRIM(imdb_id) END)
			 FROM emby_items WHERE `+gwhere+` GROUP BY item_type`, gb.args...)
		if err != nil {
			return countsResult{}, err
		}
		groups := map[string]int64{}
		for grows.Next() {
			var t string
			var n int64
			if err := grows.Scan(&t, &n); err != nil {
				grows.Close()
				return countsResult{}, err
			}
			groups[t] = n
		}
		grows.Close()
		if err := grows.Err(); err != nil {
			return countsResult{}, err
		}
		others := total - movieC - seriesC - episodeC
		movieC = groups["movie"]
		seriesC = groups["series"]
		total = movieC + seriesC + episodeC + others
	}
	return countsResult{movie: movieC, series: seriesC, episode: episodeC, total: total}, nil
}
