package readapi

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本文件对齐 api.py 的 _item_dto 家族（字段/空值口径逐字对齐）。
// M 是 JSON 对象（字段顺序不敏感，语义比对为准）。
type M = map[string]any

// ---- 时间格式化 ----

// isoZ 对齐 api._iso：isoformat 后小数秒恰 6 位补 0 成 7 位、无时区补 Z。
func isoZ(t *time.Time) string {
	if t == nil {
		return ""
	}
	base := t.Format("2006-01-02T15:04:05")
	if t.Nanosecond() != 0 {
		base += fmt.Sprintf(".%06d0", t.Nanosecond()/1000)
	}
	return base + "Z"
}

// pyStrTime 对齐 Python str(datetime)（etag 用）：空格分隔、微秒非零
// 时 6 位。
func pyStrTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	base := t.Format("2006-01-02 15:04:05")
	if t.Nanosecond() != 0 {
		base += fmt.Sprintf(".%06d", t.Nanosecond()/1000)
	}
	return base
}

// pyStr 对齐 Python str()：None → "None"（etag 拼接专用）。
func pyStr(p *string) string {
	if p == nil {
		return "None"
	}
	return *p
}

func pyStrInt(p *int64) string {
	if p == nil {
		return "None"
	}
	return strconv.FormatInt(*p, 10)
}

// itemEtag 对齐 _item_etag。
func itemEtag(it *Item) string {
	dateAdded := "None"
	if it.DateAdded != nil {
		dateAdded = pyStrTime(it.DateAdded)
	}
	parts := []string{
		it.GUID,
		pyStr(it.Name),
		pyStr(it.SortName),
		dateAdded,
		pyStr(it.Overview),
		pyStr(it.PosterPath),
		pyStrInt(it.DurationTicks),
		pyStrInt(it.Size),
	}
	return md5hex(strings.Join(parts, "|"))
}

// embyType 对齐 _emby_type。
func embyType(t string) string {
	switch t {
	case "movie":
		return "Movie"
	case "series":
		return "Series"
	case "season":
		return "Season"
	case "episode":
		return "Episode"
	}
	return "Movie"
}

// runTimeTicks 对齐 _run_time_ticks（episode 回退 series 需关系行）。
func (dc *dtoCtx) runTimeTicks(it *Item) int64 {
	if it.DurationTicks != nil && *it.DurationTicks != 0 {
		return *it.DurationTicks
	}
	if it.MetadataRuntimeTicks != nil && *it.MetadataRuntimeTicks != 0 {
		return *it.MetadataRuntimeTicks
	}
	if it.ItemType == "episode" && it.SeriesID != nil {
		if series := dc.relation(it.SeriesID); series != nil {
			if series.MetadataRuntimeTicks != nil && *series.MetadataRuntimeTicks != 0 {
				return *series.MetadataRuntimeTicks
			}
		}
	}
	return 0
}

// ---- 预取（_prefetch_list_data 的行为等价实现） ----

// dtoCtx 是一次 DTO 组装的上下文：预取模式（列表）或单条回退模式
// （详情等）。两种模式的口径差异按 Python 原样保留（见各函数注释）。
type dtoCtx struct {
	s    *Server
	ctx  context.Context
	user *User

	prefetched bool
	relMu      sync.Mutex // 保护 relations 的懒加载写入（列表补齐并发扇出用，规格 §20.1）
	umd        map[int64]*UMD
	counts     map[int64]int64
	recursive  map[int64]int64
	seasonEff  map[int64]*int64
	unplayed   map[int64]int64
	people     map[int64][]*Person
	pageIDs    map[int64]bool
	relations  map[int64]*Item // series/parent 关系行（软删口径同 ORM 钩子）
	seriesName map[int64]string
	// full DTO 批量预取缓存（prefetch_full.go）：nil = 未预取，
	// 逐条旧路径；非 nil 时整页只读共享。
	streams       map[int64][]*Stream
	segments      map[int64][]*Segment
	versionGroups map[int64][]*Item
	// 电影三来源中另两源的整页预取（prefetch_full.go）：
	// movieSiblings 按条目 id、movieAlternates 按 primary id。
	movieSiblings   map[int64][]*Item
	movieAlternates map[int64][]*Item
	signOnce      sync.Once
	signVal       bool
	segOnce       sync.Once
	segVal        bool
	downloadOnce  sync.Once
	downloadVal   bool
	// allowedOnce/allowedIDs 本 dtoCtx 内只解析一次可见库范围
	// （多版本 MediaSources 过滤用；nil = 不过滤）。
	allowedOnce sync.Once
	allowedIDs  idSet
}

func (s *Server) newDtoCtx(ctx context.Context, user *User) *dtoCtx {
	return &dtoCtx{
		s: s, ctx: ctx, user: user,
		umd: map[int64]*UMD{}, counts: map[int64]int64{},
		recursive: map[int64]int64{}, seasonEff: map[int64]*int64{},
		unplayed: map[int64]int64{}, people: map[int64][]*Person{},
		pageIDs: map[int64]bool{}, relations: map[int64]*Item{},
		seriesName: map[int64]string{},
	}
}

// relation 取关系行（series/parent）：预取 map 优先，否则单查
// （软删开启时滤 deleted_at，与 ORM 钩子口径一致）。懒加载写入
// 经 relMu 串行化：列表补齐的并发扇出会多 goroutine 同时调用。
func (dc *dtoCtx) relation(id *int64) *Item {
	if id == nil {
		return nil
	}
	dc.relMu.Lock()
	it, ok := dc.relations[*id]
	dc.relMu.Unlock()
	if ok {
		return it
	}
	sql := `SELECT ` + itemCols + ` FROM emby_items WHERE id = $1`
	if dc.s.softDelete {
		sql += ` AND deleted_at IS NULL`
	}
	it, err := dc.s.store.queryItem(dc.ctx, sql, *id)
	if err != nil {
		return nil
	}
	if it != nil {
		dc.relMu.Lock()
		dc.relations[*id] = it
		dc.relMu.Unlock()
	}
	return it
}

// umdFor 取条目 UMD：预取模式查 map；单条模式单查。
func (dc *dtoCtx) umdFor(it *Item) *UMD {
	if u, ok := dc.umd[it.ID]; ok {
		return u
	}
	if dc.prefetched {
		return nil
	}
	if dc.user == nil {
		return nil
	}
	var u UMD
	err := dc.s.store.pool.QueryRow(dc.ctx,
		`SELECT `+umdCols+` FROM emby_user_media_data WHERE user_id = $1 AND item_id = $2`,
		dc.user.ID, it.ID).Scan(
		&u.ID, &u.UserID, &u.ItemID, &u.PlaybackPositionTicks, &u.MaxPositionTicks,
		&u.PlayCount, &u.Played, &u.IsFavorite, &u.HideFromResume, &u.LastPlayedAt, &u.UpdatedAt)
	if err != nil {
		return nil
	}
	return &u
}

// prefetch 对齐 _prefetch_list_data。
func (dc *dtoCtx) prefetch(items []*Item) error {
	dc.prefetched = true
	if len(items) == 0 {
		return nil
	}
	s := dc.s
	ctx := dc.ctx
	itemIDs := make([]int64, 0, len(items))
	for _, it := range items {
		itemIDs = append(itemIDs, it.ID)
		dc.pageIDs[it.ID] = true
	}
	// 扇出前的输入集（只依赖 items 本身，各分支互不依赖）：
	// 关系 id、series/season 分组、people id 集。
	relIDs := map[int64]bool{}
	for _, it := range items {
		if it.SeriesID != nil && !dc.pageIDs[*it.SeriesID] {
			relIDs[*it.SeriesID] = true
		}
		if it.ParentID != nil && !dc.pageIDs[*it.ParentID] {
			relIDs[*it.ParentID] = true
		}
	}
	var seriesIDs, seasonIDs []int64
	for _, it := range items {
		switch it.ItemType {
		case "series":
			seriesIDs = append(seriesIDs, it.ID)
		case "season":
			seasonIDs = append(seasonIDs, it.ID)
		}
	}
	peopleIDs := map[int64]bool{}
	for _, id := range itemIDs {
		peopleIDs[id] = true
	}
	for _, it := range items {
		if it.SeriesID != nil && (it.ItemType == "episode" || it.ItemType == "season") {
			peopleIDs[*it.SeriesID] = true
		}
	}

	// 并发扇出（规格 §20.1）：五条分支各写自有 map——UMD→umd、
	// 关系→relations/seriesName、计数→counts/recursive/seasonEff、
	// 未看→unplayed、演员→people——键集互不相交，无共享写。
	// 错误口径与串行版同级：任一分支失败即整体失败（fanout 回
	// 第一个错误）；串行版在首错处中断、扇出版其余分支会跑完，
	// 仅失败时的 map 完整度不同，成功路径逐字一致。
	return fanout(ctx, 0,
		// 1) UMD
		func(ctx context.Context) error {
			if dc.user == nil {
				return nil
			}
			rows, err := s.store.pool.Query(ctx,
				`SELECT `+umdCols+` FROM emby_user_media_data WHERE user_id = $1 AND item_id = ANY($2)`,
				dc.user.ID, itemIDs)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var u UMD
				if err := rows.Scan(&u.ID, &u.UserID, &u.ItemID, &u.PlaybackPositionTicks,
					&u.MaxPositionTicks, &u.PlayCount, &u.Played, &u.IsFavorite,
					&u.HideFromResume, &u.LastPlayedAt, &u.UpdatedAt); err != nil {
					return err
				}
				cp := u
				dc.umd[u.ItemID] = &cp
			}
			return rows.Err()
		},
		// 2) series/parent 关系（排除已在页内的 id，与 Python 同口径；
		// 页内关系走 relation() 单查兜底，净效果一致）+ series 名称表。
		func(ctx context.Context) error {
			if len(relIDs) > 0 {
				ids := make([]int64, 0, len(relIDs))
				for id := range relIDs {
					ids = append(ids, id)
				}
				sql := `SELECT ` + itemCols + ` FROM emby_items WHERE id = ANY($1)`
				if dc.s.softDelete {
					sql += ` AND deleted_at IS NULL`
				}
				rels, err := s.store.queryItems(ctx, sql, ids)
				if err != nil {
					return err
				}
				for _, r := range rels {
					dc.relations[r.ID] = r
				}
			}
			// series 名称表（标题美化用，由 get_episodes 显式传入时用
			// seriesName 覆盖；此处预填关系行的名称）。
			for _, it := range items {
				if it.SeriesID != nil {
					if r := dc.relations[*it.SeriesID]; r != nil {
						dc.seriesName[*it.SeriesID] = strVal(r.Name)
					}
				}
			}
			return nil
		},
		// 3) counts / recursive / season_effective（series 与 season
		// 两组同分支内串行：同写 counts/recursive 但键集不相交，
		// 归一分支免锁）。
		func(ctx context.Context) error {
			if len(seriesIDs) > 0 {
				if err := dc.prefetchSeriesCounts(seriesIDs); err != nil {
					return err
				}
			}
			if len(seasonIDs) == 0 {
				return nil
			}
			// 预取口径：parent_id IN 的全部子行计数（无 merged/type 过滤；
			// 软删由钩子口径 deleted_at IS NULL 补齐）——与单条回退口径
			// （count_visible 带 merged 过滤）不同，按 Python 原样保留。
			sql := `SELECT parent_id, COUNT(*) FROM emby_items WHERE parent_id = ANY($1)`
			if dc.s.softDelete {
				sql += ` AND deleted_at IS NULL`
			}
			sql += ` GROUP BY parent_id`
			rows, err := s.store.pool.Query(ctx, sql, seasonIDs)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var pid, n int64
				if err := rows.Scan(&pid, &n); err != nil {
					return err
				}
				dc.counts[pid] = n
				dc.recursive[pid] = n
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, sid := range seasonIDs {
				if _, ok := dc.counts[sid]; !ok {
					dc.counts[sid] = 0
					dc.recursive[sid] = 0
				}
			}
			// 季行有效季号。
			var seasonItems []*Item
			for _, it := range items {
				if it.ItemType == "season" {
					seasonItems = append(seasonItems, it)
				}
			}
			epMap, err := dc.epSeasonNumbersByParent(needModeIDs(seasonItems))
			if err != nil {
				return err
			}
			for _, r := range seasonItems {
				dc.seasonEff[r.ID] = effectiveSeasonNumber(r, epMap)
			}
			return nil
		},
		// 3b) unplayed
		func(ctx context.Context) error {
			if len(seriesIDs) == 0 || dc.user == nil {
				return nil
			}
			rows, err := s.store.pool.Query(ctx,
				`SELECT i.series_id, COUNT(*) FROM emby_items i
				 LEFT JOIN emby_user_media_data u
				   ON u.item_id = i.id AND u.user_id = $2
				 WHERE i.series_id = ANY($1) AND i.item_type = 'episode'
				   AND i.merged_into_id IS NULL AND i.deleted_at IS NULL
				   AND u.played IS NOT TRUE
				 GROUP BY i.series_id`, seriesIDs, dc.user.ID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var sid, n int64
				if err := rows.Scan(&sid, &n); err != nil {
					return err
				}
				dc.unplayed[sid] = n
			}
			return rows.Err()
		},
		// 4) people（条目自身 + episode/season 的 series）
		func(ctx context.Context) error {
			ids := make([]int64, 0, len(peopleIDs))
			for id := range peopleIDs {
				ids = append(ids, id)
			}
			rows, err := s.store.pool.Query(ctx,
				`SELECT id, item_id, name, role, image, sort_order, person_tmdb_id
				 FROM emby_people WHERE item_id = ANY($1)
				 ORDER BY item_id, sort_order, id`, ids)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var p Person
				// sort_order 可空（审计 R5）：*int64 中转扫，
				// NULL 落 0。
				var sortOrder *int64
				if err := rows.Scan(&p.ID, &p.ItemID, &p.Name, &p.Role, &p.Image,
					&sortOrder, &p.PersonTmdbID); err != nil {
					return err
				}
				if sortOrder != nil {
					p.SortOrder = *sortOrder
				}
				cp := p
				dc.people[p.ItemID] = append(dc.people[p.ItemID], &cp)
			}
			return rows.Err()
		},
	)
}

// needModeIDs 挑出需要众数兜底的季行 id（season_number 空且名字解析不出）。
func needModeIDs(seasons []*Item) []int64 {
	var out []int64
	for _, r := range seasons {
		if r.SeasonNumber == nil && parseSeasonNumberFromName(strVal(r.Name)) == nil {
			out = append(out, r.ID)
		}
	}
	return out
}

// epSeasonNumbersByParent 对齐 _ep_season_numbers_by_parent。
func (dc *dtoCtx) epSeasonNumbersByParent(parentIDs []int64) (map[int64][]int64, error) {
	out := map[int64][]int64{}
	if len(parentIDs) == 0 {
		return out, nil
	}
	sql := `SELECT parent_id, season_number FROM emby_items
		WHERE parent_id = ANY($1) AND item_type = 'episode'
		  AND merged_into_id IS NULL AND season_number IS NOT NULL`
	if dc.s.softDelete {
		sql += ` AND deleted_at IS NULL`
	}
	rows, err := dc.s.store.pool.Query(dc.ctx, sql, parentIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid, num int64
		if err := rows.Scan(&pid, &num); err != nil {
			return nil, err
		}
		out[pid] = append(out[pid], num)
	}
	return out, rows.Err()
}

// prefetchSeriesCounts 对齐 _prefetch_list_data 第 3 节的 series 部分
// （与 _series_counts 同口径）。
func (dc *dtoCtx) prefetchSeriesCounts(seriesIDs []int64) error {
	s := dc.s
	ctx := dc.ctx
	delCond := ""
	if dc.s.softDelete {
		delCond = ` AND deleted_at IS NULL`
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT series_id, COUNT(*) FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'episode' AND merged_into_id IS NULL`+
			delCond+` GROUP BY series_id`, seriesIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sid, n int64
		if err := rows.Scan(&sid, &n); err != nil {
			return err
		}
		dc.recursive[sid] = n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	seasonNumbers := map[int64]map[int64]bool{}
	rows2, err := s.store.pool.Query(ctx,
		`SELECT DISTINCT series_id, season_number FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'episode' AND merged_into_id IS NULL
		   AND season_number IS NOT NULL`+delCond, seriesIDs)
	if err != nil {
		return err
	}
	defer rows2.Close()
	for rows2.Next() {
		var sid, num int64
		if err := rows2.Scan(&sid, &num); err != nil {
			return err
		}
		if seasonNumbers[sid] == nil {
			seasonNumbers[sid] = map[int64]bool{}
		}
		seasonNumbers[sid][num] = true
	}
	if err := rows2.Err(); err != nil {
		return err
	}
	seasonRows, err := s.store.queryItems(ctx,
		`SELECT `+itemCols+` FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'season' AND merged_into_id IS NULL`+
			delCond, seriesIDs)
	if err != nil {
		return err
	}
	epMap, err := dc.epSeasonNumbersByParent(needModeIDs(seasonRows))
	if err != nil {
		return err
	}
	for _, r := range seasonRows {
		if eff := effectiveSeasonNumber(r, epMap); eff != nil && r.SeriesID != nil {
			if seasonNumbers[*r.SeriesID] == nil {
				seasonNumbers[*r.SeriesID] = map[int64]bool{}
			}
			seasonNumbers[*r.SeriesID][*eff] = true
		}
	}
	for _, sid := range seriesIDs {
		dc.counts[sid] = int64(len(seasonNumbers[sid]))
		if _, ok := dc.recursive[sid]; !ok {
			dc.recursive[sid] = 0
		}
	}
	return nil
}

// seriesCounts 对齐 _series_counts（单条回退）。
func (dc *dtoCtx) seriesCounts(seriesID int64) (int64, int64, error) {
	delCond := ""
	if dc.s.softDelete {
		delCond = ` AND deleted_at IS NULL`
	}
	epCount, err := dc.s.store.count(dc.ctx,
		`SELECT COUNT(*) FROM emby_items WHERE series_id = $1 AND item_type = 'episode'
		   AND merged_into_id IS NULL`+delCond, seriesID)
	if err != nil {
		return 0, 0, err
	}
	rows, err := dc.s.store.pool.Query(dc.ctx,
		`SELECT DISTINCT season_number FROM emby_items WHERE series_id = $1
		   AND item_type = 'episode' AND merged_into_id IS NULL
		   AND season_number IS NOT NULL`+delCond, seriesID)
	if err != nil {
		return 0, 0, err
	}
	numbers := map[int64]bool{}
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return 0, 0, err
		}
		numbers[n] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	seasonRows, err := dc.s.store.queryItems(dc.ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE series_id = $1 AND item_type = 'season'
		   AND merged_into_id IS NULL`+delCond, seriesID)
	if err != nil {
		return 0, 0, err
	}
	epMap, err := dc.epSeasonNumbersByParent(needModeIDs(seasonRows))
	if err != nil {
		return 0, 0, err
	}
	for _, r := range seasonRows {
		if eff := effectiveSeasonNumber(r, epMap); eff != nil {
			numbers[*eff] = true
		}
	}
	return int64(len(numbers)), epCount, nil
}

// childCount 对齐 _child_count（0 → 不发由调用方处理）。
func (dc *dtoCtx) childCount(it *Item) *int64 {
	if it.ItemType != "series" && it.ItemType != "season" {
		return nil
	}
	if dc.prefetched {
		if n, ok := dc.counts[it.ID]; ok {
			if n == 0 {
				return nil
			}
			return &n
		}
	}
	if it.ItemType == "series" {
		sc, _, err := dc.seriesCounts(it.ID)
		if err != nil || sc == 0 {
			return nil
		}
		return &sc
	}
	delCond := ""
	if dc.s.softDelete {
		delCond = ` AND deleted_at IS NULL`
	}
	n, err := dc.s.store.count(dc.ctx,
		`SELECT COUNT(*) FROM emby_items WHERE parent_id = $1 AND merged_into_id IS NULL`+delCond,
		it.ID)
	if err != nil || n == 0 {
		return nil
	}
	return &n
}

// recursiveItemCount 对齐 _recursive_item_count。
func (dc *dtoCtx) recursiveItemCount(it *Item) *int64 {
	if it.ItemType != "series" && it.ItemType != "season" {
		return nil
	}
	if dc.prefetched {
		if n, ok := dc.recursive[it.ID]; ok {
			if n == 0 {
				return nil
			}
			return &n
		}
	}
	if it.ItemType == "series" {
		_, rc, err := dc.seriesCounts(it.ID)
		if err != nil || rc == 0 {
			return nil
		}
		return &rc
	}
	delCond := ""
	if dc.s.softDelete {
		delCond = ` AND deleted_at IS NULL`
	}
	n, err := dc.s.store.count(dc.ctx,
		`SELECT COUNT(*) FROM emby_items WHERE parent_id = $1 AND merged_into_id IS NULL`+delCond,
		it.ID)
	if err != nil || n == 0 {
		return nil
	}
	return &n
}

// unplayedFor 对齐 series 的 UnplayedItemCount 取值（恒发、含 0）。
func (dc *dtoCtx) unplayedFor(it *Item) int64 {
	if dc.prefetched {
		return dc.unplayed[it.ID]
	}
	if dc.user == nil {
		return 0
	}
	n, err := dc.s.store.count(dc.ctx,
		`SELECT COUNT(*) FROM emby_items i
		 LEFT JOIN emby_user_media_data u ON u.item_id = i.id AND u.user_id = $2
		 WHERE i.series_id = $1 AND i.item_type = 'episode'
		   AND i.merged_into_id IS NULL AND i.deleted_at IS NULL
		   AND u.played IS NOT TRUE`, it.ID, dc.user.ID)
	if err != nil {
		return 0
	}
	return n
}

// 有效季号（parseSeasonNumberFromName / effectiveSeasonNumber）在
// seasons.go 实现（与 get_seasons 共用）。

// ---- People / ProviderIds / ExternalUrls ----

// peopleDTO 对齐 _people_dto。
func (dc *dtoCtx) peopleDTO(it *Item) []any {
	rows := dc.peopleRows(it.ID)
	if len(rows) == 0 && (it.ItemType == "episode" || it.ItemType == "season") && it.SeriesID != nil {
		rows = dc.peopleRows(*it.SeriesID)
	}
	out := []any{}
	for _, p := range rows {
		entry := M{
			"Name": strVal(p.Name),
			"Id":   strconv.FormatInt(p.ID, 10),
			"Role": strVal(p.Role),
			"Type": "Actor",
		}
		if p.Image != nil && *p.Image != "" {
			entry["PrimaryImageTag"] = strconv.FormatInt(p.ID, 10)
		}
		out = append(out, entry)
	}
	return out
}

func (dc *dtoCtx) peopleRows(itemID int64) []*Person {
	if dc.prefetched {
		return dc.people[itemID]
	}
	rows, err := dc.s.store.pool.Query(dc.ctx,
		`SELECT id, item_id, name, role, image, sort_order, person_tmdb_id
		 FROM emby_people WHERE item_id = $1 ORDER BY sort_order, id`, itemID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Person
	for rows.Next() {
		var p Person
		// sort_order 可空（审计 R5）：*int64 中转扫，NULL 落 0。
		var sortOrder *int64
		if err := rows.Scan(&p.ID, &p.ItemID, &p.Name, &p.Role, &p.Image,
			&sortOrder, &p.PersonTmdbID); err != nil {
			return nil
		}
		if sortOrder != nil {
			p.SortOrder = *sortOrder
		}
		cp := p
		out = append(out, &cp)
	}
	return out
}

// providerIDs 对齐 _provider_ids（episode 从 series 继承缺失键）。
func (dc *dtoCtx) providerIDs(it *Item) M {
	out := ownProviderIDs(it)
	if it.ItemType == "episode" {
		if series := dc.relation(it.SeriesID); series != nil {
			for k, v := range ownProviderIDs(series) {
				if _, ok := out[k]; !ok {
					out[k] = v
				}
			}
		}
	}
	return out
}

var providerKeyMap = []struct{ key, name string }{
	{"tmdb", "Tmdb"}, {"imdb", "Imdb"}, {"tvdb", "Tvdb"}, {"tvmaze", "TvMaze"},
	{"douban", "Douban"}, {"bangumi", "Bangumi"}, {"anilist", "AniList"},
}

// ownProviderIDs 对齐 _own_provider_ids。
func ownProviderIDs(it *Item) M {
	out := M{}
	ext := externalIDsMap(it)
	for _, km := range providerKeyMap {
		var value *string
		switch km.key {
		case "tmdb":
			value = it.TmdbID
		case "imdb":
			value = it.ImdbID
		}
		var text string
		if value != nil && strings.TrimSpace(*value) != "" {
			text = strings.TrimSpace(*value)
		} else if v, ok := ext[km.key]; ok {
			text = strings.TrimSpace(v)
		}
		if text != "" {
			out[km.name] = text
		}
	}
	return out
}

// externalURLs 对齐 _external_urls。
func externalURLs(it *Item) []any {
	out := []any{}
	isSeriesLike := it.ItemType == "series" || it.ItemType == "season" || it.ItemType == "episode"
	if it.TmdbID != nil && *it.TmdbID != "" {
		kind := "movie"
		if isSeriesLike {
			kind = "tv"
		}
		out = append(out, M{
			"Name": "TMDB",
			"Url":  "https://www.themoviedb.org/" + kind + "/" + *it.TmdbID,
		})
	}
	if it.ImdbID != nil && *it.ImdbID != "" {
		out = append(out, M{
			"Name": "IMDb",
			"Url":  "https://www.imdb.com/title/" + *it.ImdbID + "/",
		})
	}
	// L-001：external_ids 里的 bangumi/douban/anilist 编号补直达
	// 链接（ownProviderIDs 早已认这些键，ExternalUrls 此前漏给，
	// Bangumi 无兜底永不生成）。豆瓣有编号走 subject 直达，
	// 无编号保持旧搜索入口口径（series 或豆瓣来源）。
	ext := externalIDsMap(it)
	if v := strings.TrimSpace(ext["bangumi"]); v != "" {
		out = append(out, M{
			"Name": "Bangumi",
			"Url":  "https://bgm.tv/subject/" + v,
		})
	}
	if v := strings.TrimSpace(ext["douban"]); v != "" {
		out = append(out, M{
			"Name": "Douban",
			"Url":  "https://movie.douban.com/subject/" + v + "/",
		})
	} else if (isSeriesLike || strVal(it.MetadataSource) == "douban") && strVal(it.Name) != "" {
		out = append(out, M{
			"Name": "Douban",
			"Url": "https://search.douban.com/movie/subject_search?search_text=" +
				pythonQuote(strVal(it.Name)),
		})
	}
	if v := strings.TrimSpace(ext["anilist"]); v != "" {
		out = append(out, M{
			"Name": "AniList",
			"Url":  "https://anilist.co/anime/" + v,
		})
	}
	return out
}

// genresOf 对齐 _genres_of（自身切分；episode 空时继承 series）。
func (dc *dtoCtx) genresOf(it *Item) []any {
	genres := splitCommaRaw(it.Genres)
	if len(genres) == 0 && it.ItemType == "episode" {
		if series := dc.relation(it.SeriesID); series != nil {
			genres = splitCommaRaw(series.Genres)
		}
	}
	out := make([]any, 0, len(genres))
	for _, g := range genres {
		out = append(out, g)
	}
	return out
}

// splitCommaRaw 对齐 (value or "").split(",") 后 [x for x in ... if x]
// （不 strip）。
func splitCommaRaw(raw *string) []string {
	if raw == nil || *raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(*raw, ",") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func strListAny(list []string) []any {
	out := make([]any, 0, len(list))
	for _, s := range list {
		out = append(out, s)
	}
	return out
}

// userDataDTO 对齐 _user_data_dto。
func (dc *dtoCtx) userDataDTO(it *Item) M {
	umd := dc.umdFor(it)
	dto := M{
		"PlaybackPositionTicks": int64(0),
		"PlayCount":             int64(0),
		"Played":                false,
		"IsFavorite":            false,
		"PlayedPercentage":      float64(0),
	}
	if umd != nil {
		pos := umd.PlaybackPositionTicks
		dto["PlaybackPositionTicks"] = pos
		dto["PlayCount"] = umd.PlayCount
		dto["Played"] = umd.Played
		dto["IsFavorite"] = umd.IsFavorite
		pct := float64(0)
		if runtime := dc.runTimeTicks(it); pos > 0 && runtime > 0 {
			pct = float64(pos) / float64(runtime) * 100
			if pct > 100 {
				pct = 100
			}
			if pct < 0 {
				pct = 0
			}
		}
		dto["PlayedPercentage"] = pct
		if umd.LastPlayedAt != nil {
			dto["LastPlayedDate"] = isoZ(umd.LastPlayedAt)
		}
	}
	dto["ItemId"] = it.GUID
	dto["Key"] = it.GUID
	return dto
}

// displayName 对齐 _display_name。
func (dc *dtoCtx) displayName(it *Item) string {
	if it.ItemType == "episode" {
		var seriesName *string
		if it.SeriesID != nil {
			if n, ok := dc.seriesName[*it.SeriesID]; ok {
				seriesName = &n
			} else if r := dc.relation(it.SeriesID); r != nil {
				seriesName = r.Name
			}
		}
		return beautifyEpisodeTitle(strVal(it.Name), it.FilePath, it.EpisodeNumber, seriesName)
	}
	return strVal(it.Name)
}

// sortStrings 对齐 Python sorted（字符串按码点序；Go string 比较为
// 字节序，对 UTF-8 与码点序一致）。
func sortStrings(list []string) {
	sort.Strings(list)
}
