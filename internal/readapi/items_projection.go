package readapi

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// 本文件是普通库递归剧集列表（A 形态）的投影读法（后端长期
// 优化第二步）：物化主记录序在 emby_episode_sort_projection
// （工人 internal/workers/itemproj 增量维护），命中灰度白名单
// （READAPI_PROJECTION_LIBRARIES）的库直接在投影表上按
// (sort_name, item_id) 分页、只回查本页宽行；投影不可用/过期/
// 计数对不齐/货架门模式不一致时回落现有两段式（queryItems 的
// 普通分支），错误只记日志——口径与 biz loadCursorPage 的
// 「投影优先、live 兜底」一致。结果集与 live 逐字等价由
// items_projection_test 的等价测试钉死。

// parseProjectionLibraries 解析 READAPI_PROJECTION_LIBRARIES：
// 逗号分隔的库 id 白名单；空/全非法 = 空集（投影全关）。
func parseProjectionLibraries(raw string) map[int64]bool {
	out := map[int64]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.ParseInt(part, 10, 64); err == nil {
			out[n] = true
		}
	}
	return out
}

// projectionEpisodeGate 是剧集投影读法的共用门（第二步 SortName
// 与第三步 DatePlayed 共用）：白名单、状态行存在、货架门模式一致、
// merge_same 构建模式一致（P2-5）、新鲜度门（状态行整轮时刻在
// ITEM_SORT_PROJECTION_MAX_STALE_SEC 内）、计数对齐（表内实际行数
// = 状态行行数）。任一不过回 ok=false，由调用方回落 live；错误只
// 记日志。merge_same 门在老表缺列（列不存在 → 查询报错）、老状态行
// 列为 NULL、或与 emby_libraries 当前值不一致时同样安全回落。
func (s *Server) projectionEpisodeGate(ctx context.Context, libraryID int64) (rowCount int64, ok bool) {
	if len(s.projLibs) == 0 || !s.projLibs[libraryID] {
		return 0, false
	}
	var computedAt time.Time
	var shelfGate bool
	var mergeSame *bool
	err := s.store.pool.QueryRow(ctx,
		`SELECT computed_at, row_count, shelf_gate, merge_same
		 FROM emby_episode_projection_state WHERE library_id = $1`,
		libraryID).Scan(&computedAt, &rowCount, &shelfGate, &mergeSame)
	if err != nil {
		s.log.Warn("剧集投影状态读失败，回落现算", "library_id", libraryID, "error", err)
		return 0, false
	}
	if shelfGate != s.gateShelf {
		s.log.Warn("剧集投影货架门模式不一致，回落现算",
			"library_id", libraryID, "projected_gate", shelfGate, "gate", s.gateShelf)
		return 0, false
	}
	// merge_same 构建模式门（P2-5）：投影按 libMergeSame 构建（关库每行
	// 各自主保留），开关拨动后下一轮重建前打出的行是旧模式算的，不能
	// 用。空按开（与工人同口径）；状态值 NULL（老表补列后尚未重建）
	// 同样回落。
	if mergeSame == nil {
		s.log.Warn("剧集投影 merge_same 构建模式未知，回落现算", "library_id", libraryID)
		return 0, false
	}
	var libMerge *bool
	if err := s.store.pool.QueryRow(ctx,
		`SELECT merge_same FROM emby_libraries WHERE id = $1`, libraryID).Scan(&libMerge); err != nil {
		s.log.Warn("剧集投影库 merge_same 读失败，回落现算", "library_id", libraryID, "error", err)
		return 0, false
	}
	if cur := libMerge == nil || *libMerge; cur != *mergeSame {
		s.log.Warn("剧集投影 merge_same 模式不一致，回落现算",
			"library_id", libraryID, "projected_merge_same", *mergeSame, "merge_same", cur)
		return 0, false
	}
	maxStale := s.projMaxStaleSec
	if maxStale <= 0 {
		maxStale = 900
	}
	if nowWall().Sub(computedAt) > time.Duration(maxStale)*time.Second {
		s.log.Warn("剧集投影已过期，回落现算", "library_id", libraryID, "computed_at", computedAt)
		return 0, false
	}
	var actual int64
	if err := s.store.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_episode_sort_projection WHERE library_id = $1`,
		libraryID).Scan(&actual); err != nil {
		s.log.Warn("剧集投影计数读失败，回落现算", "library_id", libraryID, "error", err)
		return 0, false
	}
	if actual != rowCount {
		s.log.Warn("剧集投影覆盖不全，回落现算",
			"library_id", libraryID, "projected", actual, "state_rows", rowCount)
		return 0, false
	}
	return rowCount, true
}

// projectionEpisodePage 取一页主记录 id：先过 projectionEpisodeGate
// 四道门；wantTotal 时 total = 主记录总数；否则 total 与 live 同口径
// = 本页条数、hasMore 单独给出。
func (s *Server) projectionEpisodePage(ctx context.Context, libraryID int64, start, limit int, wantTotal bool) (pageIDs []int64, total int64, hasMore *bool, ok bool) {
	rowCount, ok := s.projectionEpisodeGate(ctx, libraryID)
	if !ok {
		return nil, 0, nil, false
	}
	fetch := limit
	if !wantTotal {
		fetch = limit + 1
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT item_id FROM emby_episode_sort_projection
		 WHERE library_id = $1
		 ORDER BY sort_name ASC, item_id ASC
		 LIMIT $2 OFFSET $3`, libraryID, fetch, start)
	if err != nil {
		s.log.Warn("剧集投影分页读失败，回落现算", "library_id", libraryID, "error", err)
		return nil, 0, nil, false
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			s.log.Warn("剧集投影分页读失败，回落现算", "library_id", libraryID, "error", err)
			return nil, 0, nil, false
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("剧集投影分页读失败，回落现算", "library_id", libraryID, "error", err)
		return nil, 0, nil, false
	}
	if wantTotal {
		return ids, rowCount, nil, true
	}
	hm := len(ids) > limit
	if hm {
		ids = ids[:limit]
	}
	return ids, int64(len(ids)), &hm, true
}

// splitPlayedRange 把请求页 [start, start+limit) 切到已播/未播两段上，
// 返回每段的 (offset, count)：已播段在前、未播段在后；count 为 0
// 的段调用方可跳过查询。边界：start 落在已播段内（页可跨段）、
// start 恰为已播段长度（整页落未播段）、start 落在未播段内。
func splitPlayedRange(playedTotal, start, limit int) (playedOff, playedN, unplayedOff, unplayedN int) {
	if limit <= 0 || start < 0 {
		return 0, 0, 0, 0
	}
	if start < playedTotal {
		playedOff = start
		playedN = limit
		if start+limit > playedTotal {
			playedN = playedTotal - start
		}
		return playedOff, playedN, 0, limit - playedN
	}
	return 0, 0, start - playedTotal, limit
}

// projectionDatePlayedPage 取 DatePlayed 降序形态的一页主记录 id
// （后端长期优化第三步）。
//
// live 语义（items.go 普通分支，逐字复核）：
//
//	ORDER BY (u.last_played_at IS NULL) ASC, u.last_played_at DESC, i.id ASC，
//	其中 u 是按 (item_id, user_id) 左联的 emby_user_media_data；
//	去重在排序之后（dedupPrimaryIDs），选主只看海报/tmdb/简介/id，
//	不看播放状态——一组的“已播/未播”由其主记录自己的 UMD 行决定，
//	非主副本播过不提升该组；总数 = 主记录数；EnableTotalRecordCount
//	关时总数 = 本页条数、HasMore = 主记录数 > start+limit。
//
// 由此拆成两段拼合：已播段 = 主记录中 last_played_at 非空者，按
// last_played_at DESC, item_id ASC；未播段 = 其余主记录——注意 live
// 里未播段的排序键全是 NULL、最终只剩 i.id ASC 的决胜键，所以未播段
// 按 item_id ASC，不按 sort_name（第二步的 SortName 序在此形态下
// 并不等价，特此钉死）。UMD 全表仅 300 行级、且 (user_id, item_id)
// 唯一，现查即可，不另建 per-user 预聚合表。两段拼合后分页与总数
// 口径与 live 逐字一致；任一门不过回 ok=false 由调用方回落 live。
func (s *Server) projectionDatePlayedPage(ctx context.Context, libraryID, userID int64, start, limit int, wantTotal bool) (pageIDs []int64, total int64, hasMore *bool, ok bool) {
	rowCount, ok := s.projectionEpisodeGate(ctx, libraryID)
	if !ok {
		return nil, 0, nil, false
	}
	var playedTotal int64
	if err := s.store.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_user_media_data u
		  JOIN emby_episode_sort_projection p
		    ON p.item_id = u.item_id AND p.library_id = $1
		 WHERE u.user_id = $2 AND u.last_played_at IS NOT NULL`,
		libraryID, userID).Scan(&playedTotal); err != nil {
		s.log.Warn("DatePlayed 投影已播计数读失败，回落现算", "library_id", libraryID, "error", err)
		return nil, 0, nil, false
	}
	pOff, pN, uOff, uN := splitPlayedRange(int(playedTotal), start, limit)
	var ids []int64
	if pN > 0 {
		rows, err := s.store.pool.Query(ctx,
			`SELECT u.item_id FROM emby_user_media_data u
			  JOIN emby_episode_sort_projection p
			    ON p.item_id = u.item_id AND p.library_id = $1
			 WHERE u.user_id = $2 AND u.last_played_at IS NOT NULL
			 ORDER BY u.last_played_at DESC, u.item_id ASC
			 LIMIT $3 OFFSET $4`,
			libraryID, userID, pN, pOff)
		if err != nil {
			s.log.Warn("DatePlayed 投影已播段读失败，回落现算", "library_id", libraryID, "error", err)
			return nil, 0, nil, false
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				s.log.Warn("DatePlayed 投影已播段读失败，回落现算", "library_id", libraryID, "error", err)
				return nil, 0, nil, false
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Warn("DatePlayed 投影已播段读失败，回落现算", "library_id", libraryID, "error", err)
			return nil, 0, nil, false
		}
	}
	if uN > 0 {
		rows, err := s.store.pool.Query(ctx,
			`SELECT p.item_id FROM emby_episode_sort_projection p
			 WHERE p.library_id = $1
			   AND NOT EXISTS (
			     SELECT 1 FROM emby_user_media_data u
			      WHERE u.item_id = p.item_id AND u.user_id = $2
			        AND u.last_played_at IS NOT NULL)
			 ORDER BY p.item_id ASC
			 LIMIT $3 OFFSET $4`,
			libraryID, userID, uN, uOff)
		if err != nil {
			s.log.Warn("DatePlayed 投影未播段读失败，回落现算", "library_id", libraryID, "error", err)
			return nil, 0, nil, false
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				s.log.Warn("DatePlayed 投影未播段读失败，回落现算", "library_id", libraryID, "error", err)
				return nil, 0, nil, false
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Warn("DatePlayed 投影未播段读失败，回落现算", "library_id", libraryID, "error", err)
			return nil, 0, nil, false
		}
	}
	if wantTotal {
		return ids, rowCount, nil, true
	}
	hm := rowCount > int64(start+limit)
	return ids, int64(len(ids)), &hm, true
}

// projectionAllLibrariesGate 是全库 DatePlayed 读法的门（后端长期
// 优化第四步·件 1）：
//   - 白名单须覆盖状态表全部库——并集只含白名单库的投影，live
//     全库形态的候选集却跨全部库；任一状态库不在白名单即回落，
//     否则总数与序列都会静默少库（生产白名单现覆盖全部库，
//     本门可过；仍逐库校验，配置回退时自动回落 live）；
//   - 逐库四道门与单库共用（projectionEpisodeGate）：货架门模式
//     一致、merge_same 构建模式一致（P2-5，老表缺列/NULL/不一致
//     均回落）、新鲜度、计数对齐（投影表逐库行数 = 状态行行数，
//     且投影表不得有状态表外的库的行）；
//   - 库外无活剧集候选：library_id 为空、或落在状态表外的库里
//     仍有活剧集（合并/隐藏/软删/货架门过滤与 live 同口径）时
//     回落——覆盖“库刚被禁用、工人已清掉其状态行与投影行，但
//     live 全库查询仍含该库剧集”的窗口。生产实查（2026-12-05）
//     此刻库外活剧集为 0 行，两探针均为索引查找级开销。
//
// 任一不过回 ok=false，由调用方回落 live；错误只记日志。
// total = 全部库主记录数之和。
func (s *Server) projectionAllLibrariesGate(ctx context.Context) (total int64, ok bool) {
	total, reason := s.projectionAllLibrariesGateDiag(ctx)
	return total, reason == ""
}

const (
	pepNoWhitelist       playedHeadMissReason = "proj_ep_no_whitelist"
	pepStateQueryErr     playedHeadMissReason = "proj_ep_state_query_err"
	pepStateScanErr      playedHeadMissReason = "proj_ep_state_scan_err"
	pepStateRowsErr      playedHeadMissReason = "proj_ep_state_rows_err"
	pepStateEmpty        playedHeadMissReason = "proj_ep_state_empty"
	pepCountsQueryErr    playedHeadMissReason = "proj_ep_counts_query_err"
	pepCountsScanErr     playedHeadMissReason = "proj_ep_counts_scan_err"
	pepMergeLibsQueryErr playedHeadMissReason = "proj_ep_merge_libs_query_err"
	pepMergeLibsScanErr  playedHeadMissReason = "proj_ep_merge_libs_scan_err"
	pepMergeLibsRowsErr  playedHeadMissReason = "proj_ep_merge_libs_rows_err"
	pepWhitelistMissing  playedHeadMissReason = "proj_ep_whitelist_missing"
	pepShelfGateMismatch playedHeadMissReason = "proj_ep_shelf_gate_mismatch"
	pepMergeSameUnknown  playedHeadMissReason = "proj_ep_merge_same_unknown"
	pepMergeSameMismatch playedHeadMissReason = "proj_ep_merge_same_mismatch"
	pepStale             playedHeadMissReason = "proj_ep_stale"
	pepCountMismatch     playedHeadMissReason = "proj_ep_count_mismatch"
	pepExtraLib          playedHeadMissReason = "proj_ep_extra_lib"
	pepOutsideProbeErr   playedHeadMissReason = "proj_ep_outside_probe_err"
	pepOutsideRows       playedHeadMissReason = "proj_ep_outside_rows"
)

// projectionAllLibrariesGateDiag 是 projectionAllLibrariesGate 的带原因
// 版本：第二返回值非空即回落（每道门对应一个 pep* 常量，逻辑与日志
// 逐字不变）。
func (s *Server) projectionAllLibrariesGateDiag(ctx context.Context) (total int64, reason playedHeadMissReason) {
	if len(s.projLibs) == 0 {
		return 0, pepNoWhitelist
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT library_id, computed_at, row_count, shelf_gate, merge_same
		 FROM emby_episode_projection_state`)
	if err != nil {
		if s.log != nil {
			s.log.Warn("全库剧集投影状态读失败，回落现算", "error", err)
		}
		return 0, pepStateQueryErr
	}
	type stateRow struct {
		computedAt time.Time
		rowCount   int64
		shelfGate  bool
		mergeSame  *bool
	}
	states := map[int64]stateRow{}
	for rows.Next() {
		var libID int64
		var st stateRow
		if err := rows.Scan(&libID, &st.computedAt, &st.rowCount, &st.shelfGate, &st.mergeSame); err != nil {
			rows.Close()
			if s.log != nil {
				s.log.Warn("全库剧集投影状态读失败，回落现算", "error", err)
			}
			return 0, pepStateScanErr
		}
		states[libID] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		if s.log != nil {
			s.log.Warn("全库剧集投影状态读失败，回落现算", "error", err)
		}
		return 0, pepStateRowsErr
	}
	if len(states) == 0 {
		return 0, pepStateEmpty
	}
	maxStale := s.projMaxStaleSec
	if maxStale <= 0 {
		maxStale = 900
	}
	counts := map[int64]int64{}
	crows, err := s.store.pool.Query(ctx,
		`SELECT library_id, count(*) FROM emby_episode_sort_projection GROUP BY library_id`)
	if err != nil {
		if s.log != nil {
			s.log.Warn("全库剧集投影计数读失败，回落现算", "error", err)
		}
		return 0, pepCountsQueryErr
	}
	for crows.Next() {
		var libID, n int64
		if err := crows.Scan(&libID, &n); err != nil {
			crows.Close()
			if s.log != nil {
				s.log.Warn("全库剧集投影计数读失败，回落现算", "error", err)
			}
			return 0, pepCountsScanErr
		}
		counts[libID] = n
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		if s.log != nil {
			s.log.Warn("全库剧集投影计数读失败，回落现算", "error", err)
		}
		return 0, pepCountsQueryErr
	}
	// merge_same 构建模式门（P2-5）：逐库与 emby_libraries 当前值比对，
	// 空按开（与工人同口径）。状态值为 NULL（老表补列后未重建）、库行
	// 缺失或取值不一致都回落。
	libIDs := make([]int64, 0, len(states))
	for libID := range states {
		libIDs = append(libIDs, libID)
	}
	lrows, err := s.store.pool.Query(ctx,
		`SELECT id, merge_same FROM emby_libraries WHERE id = ANY($1)`, libIDs)
	if err != nil {
		if s.log != nil {
			s.log.Warn("全库剧集投影库 merge_same 读失败，回落现算", "error", err)
		}
		return 0, pepMergeLibsQueryErr
	}
	curMerge := map[int64]bool{}
	for lrows.Next() {
		var libID int64
		var ms *bool
		if err := lrows.Scan(&libID, &ms); err != nil {
			lrows.Close()
			if s.log != nil {
				s.log.Warn("全库剧集投影库 merge_same 读失败，回落现算", "error", err)
			}
			return 0, pepMergeLibsScanErr
		}
		curMerge[libID] = ms == nil || *ms
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		if s.log != nil {
			s.log.Warn("全库剧集投影库 merge_same 读失败，回落现算", "error", err)
		}
		return 0, pepMergeLibsRowsErr
	}
	for libID, st := range states {
		if !s.projLibs[libID] {
			if s.log != nil {
				s.log.Warn("全库剧集投影白名单未覆盖全部库，回落现算", "library_id", libID)
			}
			return 0, pepWhitelistMissing
		}
		if st.shelfGate != s.gateShelf {
			if s.log != nil {
				s.log.Warn("全库剧集投影货架门模式不一致，回落现算", "library_id", libID)
			}
			return 0, pepShelfGateMismatch
		}
		cur, hasLib := curMerge[libID]
		if !hasLib || st.mergeSame == nil {
			if s.log != nil {
				s.log.Warn("全库剧集投影 merge_same 构建模式未知，回落现算", "library_id", libID)
			}
			return 0, pepMergeSameUnknown
		}
		if *st.mergeSame != cur {
			if s.log != nil {
				s.log.Warn("全库剧集投影 merge_same 模式不一致，回落现算",
					"library_id", libID, "projected_merge_same", *st.mergeSame, "merge_same", cur)
			}
			return 0, pepMergeSameMismatch
		}
		if nowWall().Sub(st.computedAt) > time.Duration(maxStale)*time.Second {
			if s.log != nil {
				s.log.Warn("全库剧集投影已过期，回落现算", "library_id", libID, "computed_at", st.computedAt)
			}
			return 0, pepStale
		}
		if counts[libID] != st.rowCount {
			if s.log != nil {
				s.log.Warn("全库剧集投影覆盖不全，回落现算",
					"library_id", libID, "projected", counts[libID], "state_rows", st.rowCount)
			}
			return 0, pepCountMismatch
		}
		total += st.rowCount
	}
	for libID := range counts {
		if _, ok := states[libID]; !ok {
			if s.log != nil {
				s.log.Warn("全库剧集投影有状态表外的库，回落现算", "library_id", libID)
			}
			return 0, pepExtraLib
		}
	}
	// 库外活剧集探针（见函数头注释）：任一命中即回落。
	var outside bool
	if err := s.store.pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM emby_items i
		   WHERE i.library_id IS NULL AND i.item_type = 'episode'
		     AND i.merged_into_id IS NULL AND i.is_hidden = false
		     AND i.is_announced IS NOT TRUE
		     AND i.deleted_at IS NULL AND ($1 OR i.has_identity IS TRUE)
		 ) OR EXISTS(
		   SELECT 1 FROM emby_libraries lib
		   WHERE lib.id NOT IN (SELECT library_id FROM emby_episode_projection_state)
		     AND EXISTS (
		       SELECT 1 FROM emby_items i
		       WHERE i.library_id = lib.id AND i.item_type = 'episode'
		         AND i.merged_into_id IS NULL AND i.is_hidden = false
		         AND i.is_announced IS NOT TRUE
		         AND i.deleted_at IS NULL AND ($1 OR i.has_identity IS TRUE))
		 )`, !s.gateShelf).Scan(&outside); err != nil {
		if s.log != nil {
			s.log.Warn("全库剧集投影库外探针读失败，回落现算", "error", err)
		}
		return 0, pepOutsideProbeErr
	}
	if outside {
		if s.log != nil {
			s.log.Warn("全库剧集投影库外仍有活剧集，回落现算")
		}
		return 0, pepOutsideRows
	}
	return total, ""
}

// projectionDatePlayedAllPage 取全库 DatePlayed 降序形态的一页主记录
// id（后端长期优化第四步·件 1），与单库 projectionDatePlayedPage
// 同一拆段语义、只是候选集跨全部库：
//   - 已播段 = 全部库主记录中 last_played_at 非空者，按
//     last_played_at DESC, item_id ASC（UMD 小表现查）；
//   - 未播段 = 其余全部主记录，按 item_id ASC（live 里未播行排序
//     键全是 NULL、只剩 i.id ASC 决胜，与单库逐字一致）；
//   - 两段拼合、分页与总数口径与 live 逐字一致；任一门不过回
//     ok=false 由调用方回落 live。单库函数保持原样不动。
func (s *Server) projectionDatePlayedAllPage(ctx context.Context, userID int64, start, limit int, wantTotal bool) (pageIDs []int64, total int64, hasMore *bool, ok bool) {
	total, ok = s.projectionAllLibrariesGate(ctx)
	if !ok {
		return nil, 0, nil, false
	}
	var playedTotal int64
	if err := s.store.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_user_media_data u
		  JOIN emby_episode_sort_projection p ON p.item_id = u.item_id
		 WHERE u.user_id = $1 AND u.last_played_at IS NOT NULL`,
		userID).Scan(&playedTotal); err != nil {
		s.log.Warn("全库 DatePlayed 投影已播计数读失败，回落现算", "error", err)
		return nil, 0, nil, false
	}
	pOff, pN, uOff, uN := splitPlayedRange(int(playedTotal), start, limit)
	var ids []int64
	if pN > 0 {
		rows, err := s.store.pool.Query(ctx,
			`SELECT u.item_id FROM emby_user_media_data u
			  JOIN emby_episode_sort_projection p ON p.item_id = u.item_id
			 WHERE u.user_id = $1 AND u.last_played_at IS NOT NULL
			 ORDER BY u.last_played_at DESC, u.item_id ASC
			 LIMIT $2 OFFSET $3`,
			userID, pN, pOff)
		if err != nil {
			s.log.Warn("全库 DatePlayed 投影已播段读失败，回落现算", "error", err)
			return nil, 0, nil, false
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				s.log.Warn("全库 DatePlayed 投影已播段读失败，回落现算", "error", err)
				return nil, 0, nil, false
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Warn("全库 DatePlayed 投影已播段读失败，回落现算", "error", err)
			return nil, 0, nil, false
		}
	}
	if uN > 0 {
		rows, err := s.store.pool.Query(ctx,
			`SELECT p.item_id FROM emby_episode_sort_projection p
			 WHERE NOT EXISTS (
			     SELECT 1 FROM emby_user_media_data u
			      WHERE u.item_id = p.item_id AND u.user_id = $1
			        AND u.last_played_at IS NOT NULL)
			 ORDER BY p.item_id ASC
			 LIMIT $2 OFFSET $3`,
			userID, uN, uOff)
		if err != nil {
			s.log.Warn("全库 DatePlayed 投影未播段读失败，回落现算", "error", err)
			return nil, 0, nil, false
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				s.log.Warn("全库 DatePlayed 投影未播段读失败，回落现算", "error", err)
				return nil, 0, nil, false
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Warn("全库 DatePlayed 投影未播段读失败，回落现算", "error", err)
			return nil, 0, nil, false
		}
	}
	if wantTotal {
		return ids, total, nil, true
	}
	hm := total > int64(start+limit)
	return ids, int64(len(ids)), &hm, true
}
