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

// projectionEpisodePage 取一页主记录 id：依次过白名单、状态行
// 存在、货架门模式一致、新鲜度门（状态行整轮时刻在
// ITEM_SORT_PROJECTION_MAX_STALE_SEC 内）、计数对齐（表内实
// 际行数 = 状态行行数）四道门；任一不过回 ok=false 由调用方
// 回落 live。wantTotal 时 total = 主记录总数；否则 total 与
// live 同口径 = 本页条数、hasMore 单独给出。
func (s *Server) projectionEpisodePage(ctx context.Context, libraryID int64, start, limit int, wantTotal bool) (pageIDs []int64, total int64, hasMore *bool, ok bool) {
	if len(s.projLibs) == 0 || !s.projLibs[libraryID] {
		return nil, 0, nil, false
	}
	var computedAt time.Time
	var rowCount int64
	var shelfGate bool
	err := s.store.pool.QueryRow(ctx,
		`SELECT computed_at, row_count, shelf_gate
		 FROM emby_episode_projection_state WHERE library_id = $1`,
		libraryID).Scan(&computedAt, &rowCount, &shelfGate)
	if err != nil {
		s.log.Warn("剧集投影状态读失败，回落现算", "library_id", libraryID, "error", err)
		return nil, 0, nil, false
	}
	if shelfGate != s.gateShelf {
		s.log.Warn("剧集投影货架门模式不一致，回落现算",
			"library_id", libraryID, "projected_gate", shelfGate, "gate", s.gateShelf)
		return nil, 0, nil, false
	}
	maxStale := s.projMaxStaleSec
	if maxStale <= 0 {
		maxStale = 900
	}
	if nowWall().Sub(computedAt) > time.Duration(maxStale)*time.Second {
		s.log.Warn("剧集投影已过期，回落现算", "library_id", libraryID, "computed_at", computedAt)
		return nil, 0, nil, false
	}
	var actual int64
	if err := s.store.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_episode_sort_projection WHERE library_id = $1`,
		libraryID).Scan(&actual); err != nil {
		s.log.Warn("剧集投影计数读失败，回落现算", "library_id", libraryID, "error", err)
		return nil, 0, nil, false
	}
	if actual != rowCount {
		s.log.Warn("剧集投影覆盖不全，回落现算",
			"library_id", libraryID, "projected", actual, "state_rows", rowCount)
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
