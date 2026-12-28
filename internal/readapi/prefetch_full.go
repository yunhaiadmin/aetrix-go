package readapi

import (
	"context"
	"strings"
)

// full DTO 批量预取：Episodes 页（Limit≤200、Fields 含
// MediaSources）逐集走 fillFullDTO 时，每集各查 streams、
// segments、versionGroup（2 查询）、sign 资格（2 查询），合计
// 约 6 查询/集串行 ≈1200 次往返——生产 p50 95ms/p90 280ms 的
// 根因。prefetchFull 把这四类输入整页批量取回填进 dtoCtx
// 缓存，逐集组装只读缓存；未预取的单条路径（详情等）行为
// 逐字不变。缓存只在 prefetchFull 后只读，fillListMediaSources
// 的并发扇出可安全共享；sign/segments 开关经 sync.Once 定格。

// prefetchFull 整页预取 full DTO 输入。失败即整体返回错误，
// 调用方按 prefetch 同口径处理（Episodes 整页失败；列表补齐
// 降级逐条旧路径）。
func (dc *dtoCtx) prefetchFull(items []*Item) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	dc.streams = map[int64][]*Stream{}
	dc.segments = map[int64][]*Segment{}
	for _, id := range ids {
		dc.streams[id] = nil
		dc.segments[id] = nil
	}
	if err := fanout(dc.ctx, 0,
		func(ctx context.Context) error { return dc.prefetchStreams(ids) },
		func(ctx context.Context) error { return dc.prefetchSegments(ids) },
		func(ctx context.Context) error { return dc.prefetchVersionGroups(items) },
		func(ctx context.Context) error { return dc.prefetchMovieVersions(items) },
	); err != nil {
		return err
	}
	// 多版本组：同组其他有效副本的流与片段也整页批量预取。
	// fillFullDTO 为每条副本组装 MediaSource 时会读副本自己的流与片段，
	// 不预取则逐副本单查（N+1）。仅在页内真有多版本时多一轮批查；
	// 单版本页与旧版往返数一致。
	extra := dc.versionGroupExtraIDs(items)
	if len(extra) == 0 {
		return nil
	}
	for _, id := range extra {
		if _, ok := dc.streams[id]; !ok {
			dc.streams[id] = nil
		}
		if _, ok := dc.segments[id]; !ok {
			dc.segments[id] = nil
		}
	}
	return fanout(dc.ctx, 0,
		func(ctx context.Context) error { return dc.prefetchStreams(extra) },
		func(ctx context.Context) error { return dc.prefetchSegments(extra) },
	)
}

// versionGroupExtraIDs 返回整页版本组中除页内条目本身以外的有效副本 id
// （去重、保持首次出现序）。过滤口径与 fillFullDTO 追加副本一致：
// 跳过空 FilePath 与用户不可见库的副本。
func (dc *dtoCtx) versionGroupExtraIDs(items []*Item) []int64 {
	page := make(map[int64]bool, len(items))
	for _, it := range items {
		page[it.ID] = true
	}
	seen := map[int64]bool{}
	var out []int64
	var allowed idSet
	allowedReady := false
	for _, it := range items {
		// 三来源合并：版本组 + 电影 siblings + alternates，任一
		// 来源独有的副本流/片段都要批量预取，否则逐副本单查。
		var group []*Item
		group = append(group, dc.versionGroups[it.ID]...)
		group = append(group, dc.movieSiblings[it.ID]...)
		primaryID := it.ID
		if it.MergedIntoID != nil {
			primaryID = *it.MergedIntoID
		}
		group = append(group, dc.movieAlternates[primaryID]...)
		if len(group) <= 1 {
			continue
		}
		if !allowedReady {
			allowed = dc.allowedLibraries()
			allowedReady = true
		}
		for _, v := range group {
			if v == nil || page[v.ID] || seen[v.ID] {
				continue
			}
			if !dc.versionSourceEligible(v, allowed) {
				continue
			}
			seen[v.ID] = true
			out = append(out, v.ID)
		}
	}
	return out
}

// prefetchStreams 批量取整页流（ORDER BY id 与 streamsOf 同序）。
func (dc *dtoCtx) prefetchStreams(ids []int64) error {
	rows, err := dc.s.store.pool.Query(dc.ctx,
		`SELECT `+streamCols+` FROM emby_media_streams WHERE item_id = ANY($1) ORDER BY id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		st, err := scanStream(rows)
		if err != nil {
			return err
		}
		dc.streams[st.ItemID] = append(dc.streams[st.ItemID], st)
	}
	return rows.Err()
}

// prefetchSegments 批量取整页片段并逐条选优胜（口径同
// winningSegments）。
func (dc *dtoCtx) prefetchSegments(ids []int64) error {
	rows, err := dc.s.store.pool.Query(dc.ctx,
		`SELECT id, item_id, segment_type, start_ticks, end_ticks, source, is_suppressed
		 FROM emby_media_segments WHERE item_id = ANY($1) ORDER BY id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	byItem := map[int64][]*Segment{}
	for rows.Next() {
		seg, err := scanSegment(rows)
		if err != nil {
			return err
		}
		byItem[seg.ItemID] = append(byItem[seg.ItemID], seg)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, segs := range byItem {
		dc.segments[id] = pickWinningSegments(segs)
	}
	return nil
}

// prefetchVersionGroups 批量算整页 versionGroupItems：anchor
// 批量回取、episode 按 (series,season,episode) 元组集、movie
// 按 tmdb 集、merged_into 一条 ANY，组装口径与逐条版逐字一致
// （含缺号/空 tmdb 时只回自身、anchor 已删时锚自身）。
func (dc *dtoCtx) prefetchVersionGroups(items []*Item) error {
	dc.versionGroups = map[int64][]*Item{}
	// anchor 回取。
	var anchorIDs []int64
	for _, it := range items {
		if (it.ItemType == "movie" || it.ItemType == "episode") && it.MergedIntoID != nil {
			anchorIDs = append(anchorIDs, *it.MergedIntoID)
		}
	}
	anchors, err := dc.s.store.itemsByIDs(dc.ctx, anchorIDs)
	if err != nil {
		return err
	}
	type epTuple struct{ series, season, episode int64 }
	anchorOf := map[int64]*Item{}
	epTuples := map[epTuple]bool{}
	tmdbSet := map[string]bool{}
	for _, it := range items {
		if it.ItemType != "movie" && it.ItemType != "episode" {
			dc.versionGroups[it.ID] = []*Item{it}
			continue
		}
		anchor := it
		if it.MergedIntoID != nil {
			if primary := anchors[*it.MergedIntoID]; primary != nil && primary.DeletedAt == nil {
				anchor = primary
			}
		}
		anchorOf[it.ID] = anchor
		if it.ItemType == "episode" {
			if anchor.SeriesID == nil || anchor.SeasonNumber == nil || anchor.EpisodeNumber == nil {
				dc.versionGroups[it.ID] = []*Item{it}
				continue
			}
			epTuples[epTuple{*anchor.SeriesID, *anchor.SeasonNumber, *anchor.EpisodeNumber}] = true
		} else {
			tmdb := strings.TrimSpace(strVal(anchor.TmdbID))
			if tmdb == "" {
				dc.versionGroups[it.ID] = []*Item{it}
				continue
			}
			tmdbSet[tmdb] = true
		}
	}
	// 同组行：episode 元组集 + movie tmdb 集，两条查询。
	epRows := map[epTuple][]*Item{}
	if len(epTuples) > 0 {
		// series_id 只进 ANY 一次、(season, episode) 元组集做
		// hash semi join：整剧只扫一遍。旧版三列元组 IN 让
		// 规划器对每个元组各走一遍 idx_item_series 扫整剧
		// 过滤季/集号——1436 集剧 Limit=200 页即 200 遍
		// （生产实测单查询约 300ms，Episodes 整页约 500ms）。
		// 跨剧同 (season, episode) 误带的行按自身三元组入
		// epRows，未被请求的元组永不被读，组装结果不变。
		seriesSet := map[int64]bool{}
		seasonArr := make([]int64, 0, len(epTuples))
		episodeArr := make([]int64, 0, len(epTuples))
		for t := range epTuples {
			seriesSet[t.series] = true
			seasonArr = append(seasonArr, t.season)
			episodeArr = append(episodeArr, t.episode)
		}
		seriesArr := make([]int64, 0, len(seriesSet))
		for id := range seriesSet {
			seriesArr = append(seriesArr, id)
		}
		rows, err := dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE item_type = 'episode' AND deleted_at IS NULL
			   AND series_id = ANY($1)
			   AND (season_number, episode_number) IN
			       (SELECT * FROM unnest($2::bigint[], $3::bigint[]))`,
			seriesArr, seasonArr, episodeArr)
		if err != nil {
			return err
		}
		for _, r := range rows {
			k := epTuple{intVal(r.SeriesID), intVal(r.SeasonNumber), intVal(r.EpisodeNumber)}
			epRows[k] = append(epRows[k], r)
		}
	}
	movieRows := map[string][]*Item{}
	if len(tmdbSet) > 0 {
		tmdbs := make([]string, 0, len(tmdbSet))
		for t := range tmdbSet {
			tmdbs = append(tmdbs, t)
		}
		rows, err := dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE item_type = 'movie' AND tmdb_id = ANY($1) AND deleted_at IS NULL`, tmdbs)
		if err != nil {
			return err
		}
		for _, r := range rows {
			movieRows[strVal(r.TmdbID)] = append(movieRows[strVal(r.TmdbID)], r)
		}
	}
	// merged_into 展开：整页组员 id 集一条 ANY（逐条版每集一条）。
	memberIDs := map[int64]bool{}
	groups := map[int64]map[int64]*Item{}
	for _, it := range items {
		if _, done := dc.versionGroups[it.ID]; done {
			continue
		}
		anchor := anchorOf[it.ID]
		group := map[int64]*Item{}
		var rows []*Item
		if it.ItemType == "episode" {
			rows = epRows[epTuple{*anchor.SeriesID, *anchor.SeasonNumber, *anchor.EpisodeNumber}]
		} else {
			rows = movieRows[strings.TrimSpace(strVal(anchor.TmdbID))]
		}
		for _, r := range rows {
			group[r.ID] = r
			memberIDs[r.ID] = true
		}
		groups[it.ID] = group
	}
	if len(memberIDs) > 0 {
		keys := make([]int64, 0, len(memberIDs))
		for id := range memberIDs {
			keys = append(keys, id)
		}
		mergedRows, err := dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE merged_into_id = ANY($1) AND deleted_at IS NULL`, keys)
		if err != nil {
			return err
		}
		byMergedInto := map[int64][]*Item{}
		for _, r := range mergedRows {
			if r.MergedIntoID != nil {
				byMergedInto[*r.MergedIntoID] = append(byMergedInto[*r.MergedIntoID], r)
			}
		}
		for _, group := range groups {
			for id := range group {
				for _, r := range byMergedInto[id] {
					if _, ok := group[r.ID]; !ok {
						group[r.ID] = r
					}
				}
			}
		}
	}
	for _, it := range items {
		if _, done := dc.versionGroups[it.ID]; done {
			continue
		}
		anchor := anchorOf[it.ID]
		group := groups[it.ID]
		group[anchor.ID] = anchor
		group[it.ID] = it
		out := make([]*Item, 0, len(group))
		for _, r := range group {
			out = append(out, r)
		}
		dc.versionGroups[it.ID] = out
	}
	return nil
}

// signAllowed 本 dtoCtx 内只算一次播放签名资格（逐集版每集
// 查订阅+团队，整页 200 集重复 200 遍）。
func (dc *dtoCtx) signAllowed() bool {
	dc.signOnce.Do(func() {
		if dc.user != nil {
			dc.signVal = dc.s.signAllowedForItem(dc.ctx, dc.user)
		}
	})
	return dc.signVal
}

// downloadOK 本 dtoCtx 内只算一次下载资格（逐条版每条查
// realm is_active + allow_download 两条未缓存查询，整页
// 200 集重复 400 遍——大剧 Episodes p50 567ms 主因）。
// 资格与条目无关（全局开关 + realm 策略），整页同值。
func (dc *dtoCtx) downloadOK() bool {
	dc.downloadOnce.Do(func() {
		dc.downloadVal = dc.s.downloadOK(dc.ctx)
	})
	return dc.downloadVal
}

// segmentsEnabled 本 dtoCtx 内只读一次 media_segments_enabled。
func (dc *dtoCtx) segmentsEnabled() bool {
	dc.segOnce.Do(func() {
		dc.segVal = dc.s.mediaSegmentsEnabled(dc.ctx)
	})
	return dc.segVal
}

// prefetchMovieVersions 整页批量算电影另两来源：versionSiblings
// （同库同目录同基名）与 alternateVersions（merged_into 传递闭包）。
// 原先只预取 versionGroups，电影列表页逐条 fillFullDTO 仍逐电影
// 查 siblings（开关快照+LIKE 查询）与 alternates（primary 单查+
// 逐层 BFS+开关），且两来源独有副本的流/片段不在批量预取内。
// 组装口径与逐条版一致；失败整体返回错误，调用方降级逐条旧路径。
func (dc *dtoCtx) prefetchMovieVersions(items []*Item) error {
	var movies []*Item
	for _, it := range items {
		if it.ItemType == "movie" {
			movies = append(movies, it)
		}
	}
	if len(movies) == 0 {
		return nil
	}
	dc.movieSiblings = map[int64][]*Item{}
	dc.movieAlternates = map[int64][]*Item{}
	return fanout(dc.ctx, 0,
		func(ctx context.Context) error { return dc.prefetchMovieSiblings(movies) },
		func(ctx context.Context) error { return dc.prefetchMovieAlternates(movies) },
	)
}

// prefetchMovieSiblings 一条 LIKE ANY 查询取整页候选，再按
// (库, 基名) 分组逐条过滤（口径同 versionSiblings：mergeSame
// 开关、同目录前缀、基名相等、软删过滤）。
func (dc *dtoCtx) prefetchMovieSiblings(movies []*Item) error {
	var libIDs []int64
	for _, it := range movies {
		libIDs = append(libIDs, intVal(it.LibraryID))
		dc.movieSiblings[it.ID] = nil
	}
	switches := dc.librarySwitches(libIDs)
	type target struct {
		it   *Item
		pdir string
		base string
	}
	var targets []target
	patternSet := map[string]bool{}
	libSet := map[int64]bool{}
	for _, it := range movies {
		if !dc.switchOf(switches, it.LibraryID).mergeSame {
			continue
		}
		pdir := parentDirOf(it.FilePath)
		base := versionBaseName(it.FilePath)
		if pdir == "" || base == "" {
			continue
		}
		targets = append(targets, target{it, pdir, base})
		patternSet[pdir+"/%"] = true
		libSet[intVal(it.LibraryID)] = true
	}
	if len(targets) == 0 {
		return nil
	}
	patterns := make([]string, 0, len(patternSet))
	for p := range patternSet {
		patterns = append(patterns, p)
	}
	libs := make([]int64, 0, len(libSet))
	for id := range libSet {
		libs = append(libs, id)
	}
	cands, err := dc.s.store.queryItems(dc.ctx,
		`SELECT `+itemCols+` FROM emby_items
		 WHERE library_id = ANY($1) AND item_type = 'movie' AND is_hidden = false
		   AND file_path LIKE ANY($2) ORDER BY id`, libs, patterns)
	if err != nil {
		return err
	}
	type groupKey struct {
		lib  int64
		base string
	}
	byGroup := map[groupKey][]*Item{}
	for _, c := range cands {
		if dc.s.softDelete && c.DeletedAt != nil {
			continue
		}
		k := groupKey{intVal(c.LibraryID), versionBaseName(c.FilePath)}
		byGroup[k] = append(byGroup[k], c)
	}
	for _, tg := range targets {
		var out []*Item
		for _, c := range byGroup[groupKey{intVal(tg.it.LibraryID), tg.base}] {
			// 字面前缀判定（逐条版 LIKE 未转义 %/_，含通配符的
			// 目录名会多带行；批量版以字面前缀为准收紧）。
			if strings.HasPrefix(strVal(c.FilePath), tg.pdir+"/") {
				out = append(out, c)
			}
		}
		dc.movieSiblings[tg.it.ID] = out
	}
	return nil
}

// prefetchMovieAlternates 整页 primary 一次回取 + merged_into 逐层
// ANY 展开（全页共享层查询，深度上限 32 与逐条版一致），最后按
// 展示开关过滤（口径同 alternateVersions）。
func (dc *dtoCtx) prefetchMovieAlternates(movies []*Item) error {
	primarySet := map[int64]bool{}
	var primaryIDs []int64
	for _, it := range movies {
		pid := it.ID
		if it.MergedIntoID != nil {
			pid = *it.MergedIntoID
		}
		if !primarySet[pid] {
			primarySet[pid] = true
			primaryIDs = append(primaryIDs, pid)
		}
		dc.movieAlternates[pid] = nil
	}
	primaries, err := dc.s.store.itemsByIDs(dc.ctx, primaryIDs)
	if err != nil {
		return err
	}
	type entry struct {
		root  int64
		id    int64
		depth int
	}
	seen := map[int64]map[int64]bool{}
	alternates := map[int64][]*Item{}
	var frontier []entry
	for _, pid := range primaryIDs {
		primary := primaries[pid]
		if primary == nil || primary.DeletedAt != nil {
			continue
		}
		seen[pid] = map[int64]bool{pid: true}
		frontier = append(frontier, entry{pid, pid, 0})
	}
	for len(frontier) > 0 {
		idSet := map[int64]bool{}
		var ids []int64
		for _, e := range frontier {
			if e.depth >= 32 {
				continue
			}
			if !idSet[e.id] {
				idSet[e.id] = true
				ids = append(ids, e.id)
			}
		}
		if len(ids) == 0 {
			break
		}
		rows, err := dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE merged_into_id = ANY($1) AND deleted_at IS NULL`, ids)
		if err != nil {
			return err
		}
		children := map[int64][]*Item{}
		for _, row := range rows {
			if row.MergedIntoID != nil {
				children[*row.MergedIntoID] = append(children[*row.MergedIntoID], row)
			}
		}
		var next []entry
		for _, e := range frontier {
			if e.depth >= 32 {
				continue
			}
			for _, child := range children[e.id] {
				if seen[e.root][child.ID] {
					continue
				}
				seen[e.root][child.ID] = true
				alternates[e.root] = append(alternates[e.root], child)
				next = append(next, entry{e.root, child.ID, e.depth + 1})
			}
		}
		frontier = next
	}
	// 展示开关过滤：整页库 id 一次取开关。
	var libIDs []int64
	for _, pid := range primaryIDs {
		if primary := primaries[pid]; primary != nil {
			libIDs = append(libIDs, intVal(primary.LibraryID))
		}
		for _, a := range alternates[pid] {
			libIDs = append(libIDs, intVal(a.LibraryID))
		}
	}
	switches := dc.librarySwitches(libIDs)
	for _, pid := range primaryIDs {
		primary := primaries[pid]
		if primary == nil || primary.DeletedAt != nil {
			continue
		}
		alts := alternates[pid]
		if len(alts) > 0 {
			filtered := make([]*Item, 0, len(alts))
			for _, a := range alts {
				if dc.versionGroupAllowed(switches, primary.LibraryID, a.LibraryID) {
					filtered = append(filtered, a)
				}
			}
			alts = filtered
		}
		dc.movieAlternates[pid] = append([]*Item{primary}, alts...)
	}
	return nil
}
