package readapi

import (
	"context"
	"time"
)

// 本文件是投影程序 C2 的读侧翻闸：纯 C 形态（无 ParentId、
// 类型集恰 {movie,series}、单键 SortName 升序、无搜索/Id/
// 提供方/facet/用户态过滤、无 ExcludeItemTypes、不限范围，
// 判定与影子对拍共用 msShadowVariant 的 pure 变体）直接在
// emby_movie_series_sort_projection 的赢家行（is_winner）上
// 按 (sort_name, item_id) 分页，只回查本页宽行。翻闸判据
// （2026-12-22/23 用户亲定）已于 2027-01-02 达成：影子
// 对拍有内容样本 ≥1000、跨度 ≥24h、true_diff=0、滞后类
// 占比 ≤1%。
//
// 门控与影子对拍同口径、fail-closed（任一不过回 ok=false，
// 调用方回落普通分支，错误只记日志）：白名单
// READAPI_PROJECTION_LIBRARIES 覆盖状态表全部库（清白名单
// 即全关，kill-switch）、状态新鲜（projMaxStaleSec 内）、
// 逐库成员行数与赢家数与状态行对齐且投影无状态表外的库、
// merge_same 构建模式与库表当前值一致、state.shelf_gate
// 与请求当刻 s.gateShelf 一致（is_winner 是构建当刻货架门
// 模式下选的，模式不一致不能用；纯 C 无 provider 过滤，
// 货架门有效模式即 s.gateShelf，与 live identity 子句挂载
// 条件逐字一致）、库外无活 movie/series 候选（library_id
// 为空或落在状态表外——live 全库形态含禁用库条目，投影
// 只含启用非虚拟库）。
//
// 总数 = 状态行 winner_count 之和（已与投影表实际赢家数
// 逐库对齐校验）；!wantTotal 时取 limit+1 判 hasMore，与
// projectionEpisodePage 同款。结果集与 live 逐字等价由
// items_projection_movieseries_test 的等价测试钉死；影子
// 对拍保留作长期看护（近 C 形态到达时搭便车合成 pure
// 采样，C 分支回落普通分支时 pure 真实样本照常采样）。

// projectionMovieSeriesAllGate 是 C 分支的全库门。total 是
// 全部库纯 C 赢家数之和。任一不过回 ok=false 并记一条
// 带 reason 的警告（回落次数以此日志聚合，见计划 §8）。
func (s *Server) projectionMovieSeriesAllGate(ctx context.Context) (total int64, ok bool) {
	fail := func(reason string, args ...any) (int64, bool) {
		s.log.Warn("C 投影门不过，回落现算",
			append([]any{"reason", reason}, args...)...)
		return 0, false
	}
	if len(s.projLibs) == 0 {
		// 白名单清空即全关（kill-switch），与影子对拍同口径
		// 不记日志——这是运维主动关闭，不是门故障。
		return 0, false
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT library_id, computed_at, row_count, winner_count, shelf_gate, merge_same
		 FROM emby_movie_series_projection_state`)
	if err != nil {
		return fail("state_read", "error", err)
	}
	type stateRow struct {
		computedAt  time.Time
		rowCount    int64
		winnerCount int64
		shelfGate   bool
		mergeSame   bool
	}
	states := map[int64]stateRow{}
	for rows.Next() {
		var libID int64
		var st stateRow
		if err := rows.Scan(&libID, &st.computedAt, &st.rowCount,
			&st.winnerCount, &st.shelfGate, &st.mergeSame); err != nil {
			rows.Close()
			return fail("state_read", "error", err)
		}
		states[libID] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fail("state_read", "error", err)
	}
	if len(states) == 0 {
		return fail("state_empty")
	}
	maxStale := s.projMaxStaleSec
	if maxStale <= 0 {
		maxStale = 900
	}
	for libID, st := range states {
		if !s.projLibs[libID] {
			return fail("whitelist", "library_id", libID)
		}
		if st.shelfGate != s.gateShelf {
			return fail("shelf_gate_changed", "library_id", libID,
				"projected_gate", st.shelfGate, "gate", s.gateShelf)
		}
		if nowWall().Sub(st.computedAt) > time.Duration(maxStale)*time.Second {
			return fail("stale", "library_id", libID, "computed_at", st.computedAt)
		}
		total += st.winnerCount
	}
	// 计数对齐：逐库成员行数 = row_count、赢家数 =
	// winner_count，且投影表不得有状态表外的库。
	crows, err := s.store.pool.Query(ctx,
		`SELECT library_id, count(*), count(*) FILTER (WHERE is_winner)
		 FROM emby_movie_series_sort_projection GROUP BY library_id`)
	if err != nil {
		return fail("count_read", "error", err)
	}
	counts := map[int64][2]int64{}
	for crows.Next() {
		var libID, n, w int64
		if err := crows.Scan(&libID, &n, &w); err != nil {
			crows.Close()
			return fail("count_read", "error", err)
		}
		counts[libID] = [2]int64{n, w}
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return fail("count_read", "error", err)
	}
	for libID, st := range states {
		if counts[libID][0] != st.rowCount || counts[libID][1] != st.winnerCount {
			return fail("count_mismatch", "library_id", libID,
				"projected", counts[libID][0], "state_rows", st.rowCount,
				"projected_winners", counts[libID][1], "state_winners", st.winnerCount)
		}
	}
	for libID := range counts {
		if _, ok := states[libID]; !ok {
			return fail("count_mismatch", "library_id", libID)
		}
	}
	// merge_same 构建模式门：开关拨动后、工人下一轮重建前，
	// 投影里的去重键与 is_winner 还是旧模式的，不能用
	// （空按开，与工人/readapi 同口径；库行缺失同样回落）。
	libIDs := make([]int64, 0, len(states))
	for libID := range states {
		libIDs = append(libIDs, libID)
	}
	lrows, err := s.store.pool.Query(ctx,
		`SELECT id, merge_same FROM emby_libraries WHERE id = ANY($1)`, libIDs)
	if err != nil {
		return fail("state_read", "error", err)
	}
	seen := 0
	for lrows.Next() {
		var libID int64
		var mergeSame *bool
		if err := lrows.Scan(&libID, &mergeSame); err != nil {
			lrows.Close()
			return fail("state_read", "error", err)
		}
		st, has := states[libID]
		if !has || (mergeSame == nil || *mergeSame) != st.mergeSame {
			lrows.Close()
			return fail("merge_same_changed", "library_id", libID)
		}
		seen++
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return fail("state_read", "error", err)
	}
	if seen != len(states) {
		return fail("merge_same_changed")
	}
	// 库外活候选探针：与 live 候选口径一致（未隐藏/未软删/
	// 非占位/未合并；货架门按 s.gateShelf）。命中即投影
	// 覆盖不全，回落 live。
	var outside bool
	if err := s.store.pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM emby_items i
		   WHERE (i.library_id IS NULL
		          OR i.library_id NOT IN (SELECT library_id FROM emby_movie_series_projection_state))
		     AND i.item_type IN ('movie','series')
		     AND i.merged_into_id IS NULL AND i.is_hidden = false
		     AND i.is_announced IS NOT TRUE
		     AND i.deleted_at IS NULL AND ($1 OR i.has_identity IS TRUE)
		 )`, !s.gateShelf).Scan(&outside); err != nil {
		return fail("outside_read", "error", err)
	}
	if outside {
		return fail("outside")
	}
	return total, true
}

// projectionMovieSeriesPage 取纯 C 形态一页赢家 id：先过
// projectionMovieSeriesAllGate；wantTotal 时 total = 赢家
// 总数；否则 total 与 live 同口径 = 本页条数、hasMore
// 单独给出。排序 sort_name ASC, item_id ASC（NULL
// sort_name 按 PG 缺省 NULLS LAST，与 live 逐字一致）。
func (s *Server) projectionMovieSeriesPage(ctx context.Context, start, limit int, wantTotal bool) (pageIDs []int64, total int64, hasMore *bool, ok bool) {
	total, ok = s.projectionMovieSeriesAllGate(ctx)
	if !ok {
		return nil, 0, nil, false
	}
	fetch := limit
	if !wantTotal {
		fetch = limit + 1
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT item_id FROM emby_movie_series_sort_projection
		 WHERE is_winner
		 ORDER BY sort_name ASC, item_id ASC
		 LIMIT $1 OFFSET $2`, fetch, start)
	if err != nil {
		s.log.Warn("C 投影分页读失败，回落现算", "error", err)
		return nil, 0, nil, false
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			s.log.Warn("C 投影分页读失败，回落现算", "error", err)
			return nil, 0, nil, false
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("C 投影分页读失败，回落现算", "error", err)
		return nil, 0, nil, false
	}
	if wantTotal {
		return ids, total, nil, true
	}
	hm := len(ids) > limit
	if hm {
		ids = ids[:limit]
	}
	return ids, int64(len(ids)), &hm, true
}
