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

// projectionEpisodeGate 是剧集投影读法的共用四道门（第二步 SortName
// 与第三步 DatePlayed 共用）：白名单、状态行存在、货架门模式一致、
// 新鲜度门（状态行整轮时刻在 ITEM_SORT_PROJECTION_MAX_STALE_SEC
// 内）、计数对齐（表内实际行数 = 状态行行数）。任一不过回 ok=false，
// 由调用方回落 live；错误只记日志。
func (s *Server) projectionEpisodeGate(ctx context.Context, libraryID int64) (rowCount int64, ok bool) {
	if len(s.projLibs) == 0 || !s.projLibs[libraryID] {
		return 0, false
	}
	var computedAt time.Time
	var shelfGate bool
	err := s.store.pool.QueryRow(ctx,
		`SELECT computed_at, row_count, shelf_gate
		 FROM emby_episode_projection_state WHERE library_id = $1`,
		libraryID).Scan(&computedAt, &rowCount, &shelfGate)
	if err != nil {
		s.log.Warn("剧集投影状态读失败，回落现算", "library_id", libraryID, "error", err)
		return 0, false
	}
	if shelfGate != s.gateShelf {
		s.log.Warn("剧集投影货架门模式不一致，回落现算",
			"library_id", libraryID, "projected_gate", shelfGate, "gate", s.gateShelf)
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
//   ORDER BY (u.last_played_at IS NULL) ASC, u.last_played_at DESC, i.id ASC，
//   其中 u 是按 (item_id, user_id) 左联的 emby_user_media_data；
//   去重在排序之后（dedupPrimaryIDs），选主只看海报/tmdb/简介/id，
//   不看播放状态——一组的“已播/未播”由其主记录自己的 UMD 行决定，
//   非主副本播过不提升该组；总数 = 主记录数；EnableTotalRecordCount
//   关时总数 = 本页条数、HasMore = 主记录数 > start+limit。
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
