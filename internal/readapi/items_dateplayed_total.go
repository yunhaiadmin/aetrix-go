package readapi

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是 DatePlayed 头部快路径的 EnableTotalRecordCount=true 总数来源：
// 快路径分页本身只按段取页（不扫全库、不定总数），总数 = 候选集经
// 去重后的主记录数，与排序/用户播放状态无关（纯 DatePlayed 形态下
// 去重在排序之后、选主不看 UMD），因此可按类型拆成两张投影投影表的
// 计数量之和：
//
//   - 剧集（episode）：emby_episode_sort_projection 只存每库去重赢家，
//     行数即该库剧集主记录数；projectionAllLibrariesGate 逐库校验
//     白名单/新鲜度/计数对齐/货架门模式/库外无活剧集，与既有全库剧集
//     DatePlayed 投影读法（projectionDatePlayedAllPage）同一道门、
//     同一口径，通过后 total = 各库 state.row_count 之和。
//   - 电影（movie）：emby_movie_series_sort_projection 存成员行，
//     is_winner 是构建当刻货架门模式下按 (有海报>有 tmdb>有简介>id 小)
//     选出的每组赢家（movie/series 键含 item_type，电影不会与剧集同组）；
//     门要求：白名单覆盖状态表全部库、新鲜、计数对齐、merge_same 与库表
//     当前值一致、state.shelf_gate 与请求当刻 s.gateShelf 一致（否则
//     is_winner 是另一模式的赢家，不能用）、库外无活电影候选（library_id
//     为空或落在状态表外且满足 live 候选谓词，货架门按 s.gateShelf）。
//     通过后 total = is_winner AND item_type='movie' 行数。
//
// 任意一道门/查询不过返回 ok=false，调用方回落原分支（结果逐字不变，
// 只是慢）。此路径只服务无过滤、显式类型集 ⊆ {movie, episode}，
// 且要求 s.softDelete 开（投影候选恒滤 deleted_at IS NULL）。
//
// 范围门（P1-1）：上述投影表/状态表与总数都是全库口径，不含库可见
// 范围（allowed）；限范围用户（allowed != nil）一律不接管，
// 由调用方回落 live 原分支（原分支的 where 已带 scopeFilterSQL，页
// 与 total 都只算允许库）。datePlayedSortNameProjPage 在函数内另
// 有一道同口径兜底门，防止将来新增调用方漏传范围。

// datePlayedHeadTotal 返回快路径形态的精确主记录总数（去重后）。
// wantMovie/wantEpisode 为请求显式类型集（至少一个为 true）。
func (s *Server) datePlayedHeadTotal(ctx context.Context, wantMovie, wantEpisode bool) (int64, bool) {
	if !wantMovie && !wantEpisode {
		return 0, false
	}
	if !s.softDelete {
		// 投影候选恒按 deleted_at IS NULL 构建；软删关时 live 候选含
		// 已软删行，投影计数会少，不用。
		return 0, false
	}
	var total int64
	if wantEpisode {
		ep, ok := s.projectionAllLibrariesGate(ctx)
		if !ok {
			return 0, false
		}
		total += ep
	}
	if wantMovie {
		mv, ok := s.movieProjectionWinnerCount(ctx)
		if !ok {
			return 0, false
		}
		total += mv
	}
	return total, true
}

// movieProjectionWinnerCount 从 movie/series 投影表取电影去重主记录数。
// 任一门不过返回 ok=false。gate 口径见文件头。
func (s *Server) movieProjectionWinnerCount(ctx context.Context) (int64, bool) {
	if len(s.projLibs) == 0 {
		return 0, false
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT library_id, computed_at, row_count, shelf_gate, merge_same
		 FROM emby_movie_series_projection_state`)
	if err != nil {
		return 0, false
	}
	type stateRow struct {
		computedAt time.Time
		rowCount   int64
		shelfGate  bool
		mergeSame  bool
	}
	states := map[int64]stateRow{}
	for rows.Next() {
		var libID int64
		var st stateRow
		if err := rows.Scan(&libID, &st.computedAt, &st.rowCount, &st.shelfGate, &st.mergeSame); err != nil {
			rows.Close()
			return 0, false
		}
		states[libID] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(states) == 0 {
		return 0, false
	}
	maxStale := s.projMaxStaleSec
	if maxStale <= 0 {
		maxStale = 900
	}
	libIDs := make([]int64, 0, len(states))
	for libID, st := range states {
		if !s.projLibs[libID] {
			return 0, false
		}
		if st.shelfGate != s.gateShelf {
			return 0, false
		}
		if nowWall().Sub(st.computedAt) > time.Duration(maxStale)*time.Second {
			return 0, false
		}
		libIDs = append(libIDs, libID)
	}
	// 计数对齐：投影表实际行数逐库等于状态行 row_count，且不得有
	// 状态表外的库（与 projectionAllLibrariesGate 同口径）。
	counts := map[int64]int64{}
	crows, err := s.store.pool.Query(ctx,
		`SELECT library_id, count(*) FROM emby_movie_series_sort_projection GROUP BY library_id`)
	if err != nil {
		return 0, false
	}
	for crows.Next() {
		var libID, n int64
		if err := crows.Scan(&libID, &n); err != nil {
			crows.Close()
			return 0, false
		}
		counts[libID] = n
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return 0, false
	}
	for libID, st := range states {
		if counts[libID] != st.rowCount {
			return 0, false
		}
	}
	for libID := range counts {
		if _, ok := states[libID]; !ok {
			return 0, false
		}
	}
	// merge_same 构建模式门：开关拨动后下一轮重建前，投影的 dedup_key
	// 与 is_winner 是旧模式算的，不能用（空按开，与工人同口径）。
	lrows, err := s.store.pool.Query(ctx,
		`SELECT id, merge_same FROM emby_libraries WHERE id = ANY($1)`, libIDs)
	if err != nil {
		return 0, false
	}
	seen := 0
	for lrows.Next() {
		var libID int64
		var mergeSame *bool
		if err := lrows.Scan(&libID, &mergeSame); err != nil {
			lrows.Close()
			return 0, false
		}
		st, ok := states[libID]
		if !ok || (mergeSame == nil || *mergeSame) != st.mergeSame {
			lrows.Close()
			return 0, false
		}
		seen++
	}
	lrows.Close()
	if err := lrows.Err(); err != nil || seen != len(states) {
		return 0, false
	}
	// 库外活电影候选探针：live 全库候选含状态表外的库（如刚停用的库）
	// 或 library_id 为空的行；命中即投影覆盖不全，不用。
	var outside bool
	if err := s.store.pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM emby_items i
		   WHERE (i.library_id IS NULL
		          OR i.library_id NOT IN (SELECT library_id FROM emby_movie_series_projection_state))
		     AND i.item_type = 'movie'
		     AND i.merged_into_id IS NULL AND i.is_hidden = false
		     AND i.is_announced IS NOT TRUE
		     AND i.deleted_at IS NULL AND ($1 OR i.has_identity IS TRUE)
		 )`, !s.gateShelf).Scan(&outside); err != nil || outside {
		return 0, false
	}
	var n int64
	if err := s.store.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_movie_series_sort_projection
		  WHERE item_type = 'movie' AND is_winner`).Scan(&n); err != nil {
		return 0, false
	}
	return n, true
}

// ---- DatePlayed,SortName 降序（多键）投影页 ----
//
// 生产 Noctra/iOS 形态：IncludeItemTypes=Movie,Episode、SortBy=
// DatePlayed,SortName、SortOrder=Descending、EnableTotalRecordCount=true
// （step178 实测 2 次 3.2–3.7s，原分支全库 327k 排序＋去重）。live 排序
// 口径（items.go orderCols + 末尾 i.id ASC）：
//   已播段：last_played_at DESC, sort_name DESC NULLS FIRST, id ASC
//   未播段：sort_name DESC NULLS FIRST, id ASC（last_played_at 全 NULL）
// 去重主记录集与单键形态同一批（movie 组主 + episode 组主），故投影表
// 已足够：movie 取 is_winner 的电影行、episode 取剧集投影主记录行（逐
// 库）。已播段是 UMD 小表联结投影赢家（PG 排序，与 live 同 collation）；
// 未播段从 movie + 各库 episode 的有序索引流做 k 路归并（每源只需
// offset+need+1 行）；总数复用 datePlayedHeadTotal 的两道投影门。
//
// 任一门不过/查询失败/翻页过深（offset+need+1 > dpSortNameMaxFetch）/
// 已播行过多均返回 ok=false，调用方回落原分支，结果逐字不变。

const (
	// dpSortNameMaxFetch：未播段归并时每源最多取的条数（offset+need+1）。
	// 生产常见 Limit≤200、start 0..几十；更深翻页回落原分支保稳妥。
	dpSortNameMaxFetch = 2000
)

// dpSortProjRow 是投影有序流的一行（item_id + sort_name）。
type dpSortProjRow struct {
	id       int64
	sortName *string
}

// datePlayedSortNameProjPage 取 SortBy=DatePlayed,SortName 降序、显式
// 类型 ⊆ {movie, episode}、无过滤形态的一页。返回本页 id、总数（
// wantTotal 时投影总数、否则本页条数）、HasMore（wantTotal 时无意义）
// 与 ok。allowed 非 nil（限范围用户）直接回 ok=false：本函数只读全库
// 投影表/投影状态表，页与总数都无库范围过滤，限范围用户必须回落
// 原分支（原分支 where 带 scopeFilterSQL）。
func (s *Server) datePlayedSortNameProjPage(ctx context.Context, userID int64, allowed idSet,
	start, limit int, wantTotal, wantMovie, wantEpisode bool) (page []int64, total int64, hasMore bool, ok bool) {
	if allowed != nil {
		return nil, 0, false, false
	}
	if userID <= 0 || start < 0 || limit <= 0 || (!wantMovie && !wantEpisode) {
		return nil, 0, false, false
	}
	if len(s.projLibs) == 0 {
		return nil, 0, false, false
	}
	total, ok = s.datePlayedHeadTotal(ctx, wantMovie, wantEpisode)
	if !ok {
		return nil, 0, false, false
	}
	var epLibs []int64
	if wantEpisode {
		rows, err := s.store.pool.Query(ctx,
			`SELECT library_id FROM emby_episode_projection_state ORDER BY library_id`)
		if err != nil {
			return nil, 0, false, false
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, 0, false, false
			}
			epLibs = append(epLibs, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(epLibs) == 0 {
			return nil, 0, false, false
		}
	}
	// 已播段：用户 UMD（last_played_at 非空）联结投影赢家，按 live 已播
	// 段序（last_played_at DESC, sort_name DESC NULLS FIRST, id ASC）。
	var qparts []string
	var qargs []any
	qargs = append(qargs, userID)
	if wantMovie {
		qparts = append(qparts, `SELECT p.item_id AS item_id, p.sort_name AS sort_name, u.last_played_at AS last_played_at
			FROM emby_user_media_data u
			JOIN emby_movie_series_sort_projection p ON p.item_id = u.item_id
			WHERE u.user_id = $1 AND u.last_played_at IS NOT NULL
			  AND p.item_type = 'movie' AND p.is_winner`)
	}
	if wantEpisode {
		qparts = append(qparts, `SELECT e.item_id AS item_id, e.sort_name AS sort_name, u.last_played_at AS last_played_at
			FROM emby_user_media_data u
			JOIN emby_episode_sort_projection e ON e.item_id = u.item_id
			WHERE u.user_id = $1 AND u.last_played_at IS NOT NULL`)
	}
	playedSQL := `SELECT item_id FROM (` + strings.Join(qparts, " UNION ALL ") +
		`) w ORDER BY last_played_at DESC, sort_name DESC NULLS FIRST, item_id ASC`
	prows, err := s.store.pool.Query(ctx, playedSQL, qargs...)
	if err != nil {
		return nil, 0, false, false
	}
	var playedIDs []int64
	for prows.Next() {
		var id int64
		if err := prows.Scan(&id); err != nil {
			prows.Close()
			return nil, 0, false, false
		}
		playedIDs = append(playedIDs, id)
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return nil, 0, false, false
	}
	if len(playedIDs) > playedHeadMaxRows {
		return nil, 0, false, false
	}

	// fetchUnplayed 取未播段 [off, off+need) 并判段内是否还有下一条。
	fetchUnplayed := func(off, need int) ([]int64, bool, bool) {
		if need <= 0 {
			return nil, false, true
		}
		fetchK := off + need + 1
		if fetchK > dpSortNameMaxFetch {
			return nil, false, false
		}
		excl := playedIDs
		if excl == nil {
			excl = []int64{}
		}
		// 每源各取前 fetchK 行（PG 排序，同 collation）：全局前 fetchK
		// 必在这些候选内，再交给 PG 对候选并集做一次同口径排序定序，
		// 避免 Go 字符串比较与库内 collation 不一致。
		var candIDs []int64
		var candNames []*string
		collect := func(rows pgx.Rows) error {
			defer rows.Close()
			for rows.Next() {
				var r dpSortProjRow
				if err := rows.Scan(&r.id, &r.sortName); err != nil {
					return err
				}
				candIDs = append(candIDs, r.id)
				candNames = append(candNames, r.sortName)
			}
			return rows.Err()
		}
		if wantMovie {
			mrows, err := s.store.pool.Query(ctx,
				`SELECT item_id, sort_name FROM emby_movie_series_sort_projection
				  WHERE item_type = 'movie' AND is_winner AND item_id <> ALL($1)
				  ORDER BY sort_name DESC NULLS FIRST, item_id ASC LIMIT $2`, excl, fetchK)
			if err != nil || collect(mrows) != nil {
				return nil, false, false
			}
		}
		for _, libID := range epLibs {
			erows, err := s.store.pool.Query(ctx,
				`SELECT item_id, sort_name FROM emby_episode_sort_projection
				  WHERE library_id = $1 AND item_id <> ALL($2)
				  ORDER BY sort_name DESC NULLS FIRST, item_id ASC LIMIT $3`, libID, excl, fetchK)
			if err != nil || collect(erows) != nil {
				return nil, false, false
			}
		}
		if len(candIDs) == 0 {
			return nil, false, true
		}
		orows, err := s.store.pool.Query(ctx,
			`SELECT item_id FROM unnest($1::bigint[], $2::text[]) AS w(item_id, sort_name)
			  ORDER BY sort_name DESC NULLS FIRST, item_id ASC
			  LIMIT $3 OFFSET $4`, candIDs, candNames, need+1, off)
		if err != nil {
			return nil, false, false
		}
		var got []int64
		for orows.Next() {
			var id int64
			if err := orows.Scan(&id); err != nil {
				orows.Close()
				return nil, false, false
			}
			got = append(got, id)
		}
		orows.Close()
		if err := orows.Err(); err != nil {
			return nil, false, false
		}
		if len(got) > need {
			return got[:need], true, true
		}
		return got, false, true
	}

	P := len(playedIDs)
	var uMore bool
	if start < P {
		end := start + limit
		if end > P {
			end = P
		}
		page = append(page, playedIDs[start:end]...)
		rem := limit - len(page)
		if rem > 0 {
			uPage, m, ok2 := fetchUnplayed(0, rem)
			if !ok2 {
				return nil, 0, false, false
			}
			page = append(page, uPage...)
			uMore = m
		} else if end < P {
			uMore = true
		} else {
			// 页恰贴满已播段：探一条未播段判 HasMore。
			probe, _, ok2 := fetchUnplayed(0, 1)
			if !ok2 {
				return nil, 0, false, false
			}
			uMore = len(probe) > 0
		}
	} else {
		uPage, m, ok2 := fetchUnplayed(start-P, limit)
		if !ok2 {
			return nil, 0, false, false
		}
		page = uPage
		uMore = m
	}
	if !wantTotal {
		total = int64(len(page))
	}
	hasMore = start+limit < P || uMore
	return page, total, hasMore, true
}
