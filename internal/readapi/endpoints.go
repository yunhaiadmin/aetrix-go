package readapi

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 本文件对齐 api.py 的 Views、条目详情、Resume、Latest、NextUp、
// FavoriteItems、PlayedItems、Items/Counts、Items/Filters(2)、
// Items/Intros 端点。

// ---- Views ----

// viewLib 是 handleViews 的可见库条目（库本体＋虚拟/动态标记），
// 媒体库设置应用（library_settings.go）也按此形态过滤/重排。
type viewLib struct {
	lib       *Library
	isVirtual bool
	isDynamic bool
}

func (s *Server) handleViews(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	allLibs, err := s.store.allLibraries(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var libs []*Library
	for _, lib := range allLibs {
		if lib.IsEnabled {
			libs = append(libs, lib)
		}
	}
	// 默认序（canonical：sort_order→id，零值殿后）是唯一
	// 排序底，计算在 library_settings.go 一处；用户存序在
	// 其上叠加（见下方生效排序），不再有第二套排序机制。
	libs = canonicalLibraryOrder(libs)
	virtualOn := envFlag(s.cfg, "ENABLE_VIRTUAL_LIBRARIES", true)
	allowed := s.effectiveIDsSafe(ctx, user)
	// created_at 为空的库：库内最早 movie/series 的 date_added。
	// 该聚合贵且极稳，走进程内缓存（规格 §20.2）：先取缓存命中，
	// 只对未命中的库跑一条聚合查询并回填。
	earliest := map[int64]*time.Time{}
	var needEarliest []int64
	for _, lib := range libs {
		if lib.CreatedAt == nil {
			if dt, ok := s.libEarliest.peek(lib.ID); ok {
				earliest[lib.ID] = dt
			} else {
				needEarliest = append(needEarliest, lib.ID)
			}
		}
	}
	if len(needEarliest) > 0 {
		sql := `SELECT library_id, MIN(date_added) FROM emby_items
			WHERE library_id = ANY($1) AND item_type IN ('movie','series')`
		if s.softDelete {
			sql += ` AND deleted_at IS NULL`
		}
		sql += ` GROUP BY library_id`
		rows, err := s.store.pool.Query(ctx, sql, needEarliest)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var lid int64
				var dt *time.Time
				if err := rows.Scan(&lid, &dt); err == nil && dt != nil {
					earliest[lid] = dt
					s.libEarliest.set(lid, dt)
				}
			}
		}
	}
	downloadOK := s.downloadOK(ctx)
	// 可见库先过滤定序；每库的封面派生与条目计数（贵、互相独立）
	// 有界并发扇出，结果按原顺序汇合（规格 §20.1/§20.2）。
	var visible []viewLib
	dynamicOn := envFlag(s.cfg, "ENABLE_DYNAMIC_LIBRARIES", true)
	for _, lib := range libs {
		if allowed != nil && !allowed[lib.ID] {
			continue
		}
		isVirtual := lib.IsVirtual
		if isVirtual && !virtualOn {
			continue
		}
		isDynamic := lib.Kind == "dynamic"
		if isDynamic && !dynamicOn {
			continue
		}
		visible = append(visible, viewLib{lib: lib, isVirtual: isVirtual, isDynamic: isDynamic})
	}
	// 媒体库设置（library_settings.go）：生效排序对全部
	// Views 出口统一应用——用户存了 sort 的库按用户 sort
	// 在前、没存的按默认序跟随（片库索引页、第三方客户端
	// 同一出口同序）。主题过滤与隐藏仍只在请求显式 opt-in
	// （ApplyLibrarySettings=true，首页片库行专用）时应用，
	// 语义与合并前一致。
	uo := s.loadUserLibOrder(ctx, user, libs)
	visible = orderViewLibsByUser(visible, uo)
	if truthy(qget(r, "ApplyLibrarySettings")) {
		visible = applyUserLibrarySettings(visible, uo)
	}
	type viewFacet struct {
		coverTag      string
		imageTags     M
		primaryAspect any
		childCount    int64
	}
	facets := make([]viewFacet, len(visible))
	parallelFor(len(visible), 8, func(i int) {
		vl := visible[i]
		lib := vl.lib
		var f viewFacet
		coverPath := strVal(lib.CoverPath)
		if coverPath != "" {
			f.primaryAspect = 0.6666667
			f.coverTag = s.libraryCoverTag(lib.CoverPath)
			f.imageTags = M{"Primary": f.coverTag}
		} else if vl.isVirtual || vl.isDynamic {
			derived := s.derivedLibraryCover(ctx, lib, !vl.isVirtual)
			f.coverTag = derived.tag
			switch derived.source {
			case "borrow", "fallback":
				f.imageTags = M{"Primary": f.coverTag}
				f.primaryAspect = 0.6666667
			case "svg":
				f.imageTags = M{"Primary": f.coverTag}
				f.primaryAspect = 800.0 / 450.0
			default:
				f.coverTag = s.libraryCoverTag(lib.CoverPath)
				f.imageTags = M{}
			}
		} else {
			f.coverTag = s.libraryCoverTag(lib.CoverPath)
			f.imageTags = M{}
		}
		switch {
		case vl.isVirtual:
			f.childCount, _ = s.libCounts.get(lib.ID, func() (int64, error) {
				return s.countVirtualItems(ctx, lib), nil
			})
		case vl.isDynamic:
			f.childCount = intVal(lib.ItemCount)
		default:
			f.childCount, _ = s.libCounts.get(lib.ID, func() (int64, error) {
				return s.libraryItemCount(ctx, lib), nil
			})
		}
		facets[i] = f
	})
	items := []any{}
	for i, vl := range visible {
		lib := vl.lib
		f := facets[i]
		coverTag := f.coverTag
		imageTags := f.imageTags
		primaryAspect := f.primaryAspect
		childCount := f.childCount
		collectionType := strVal(lib.CollectionType)
		if vl.isVirtual {
			collectionType = "mixed"
		}
		entry := M{
			"Name": lib.Name, "ServerId": s.serverID, "Id": lib.GUID,
			"Etag":                 md5hex(lib.GUID + "|" + lib.Name + "|" + coverTag + "|" + strconv.FormatInt(childCount, 10)),
			"Type":                 "CollectionFolder",
			"MediaType":            "Unknown",
			"SortName":             lib.Name,
			"LocationType":         "FileSystem",
			"IsFolder":             true,
			"CanDelete":            false,
			"CanDownload":          downloadOK,
			"Tags":                 []any{},
			"ImageTags":            imageTags,
			"BackdropImageTags":    []any{},
			"ImageBlurHashes":      M{},
			"DisplayPreferencesId": lib.GUID,
			"UserData": M{
				"PlaybackPositionTicks": int64(0), "PlayCount": int64(0),
				"Played": false, "IsFavorite": false, "PlayedPercentage": float64(0),
				"ItemId": lib.GUID, "Key": lib.GUID,
			},
			"ChildCount": childCount,
		}
		if collectionType != "" {
			entry["CollectionType"] = collectionType
		}
		if primaryAspect != nil {
			entry["PrimaryImageAspectRatio"] = primaryAspect
		}
		created := lib.CreatedAt
		if created == nil {
			created = earliest[lib.ID]
		}
		if created == nil {
			fallback := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			created = &fallback
		}
		entry["DateCreated"] = isoZ(created)
		items = append(items, entry)
	}
	writeJSON(w, 200, M{
		"Items":            items,
		"TotalRecordCount": len(items),
		"StartIndex":       0,
	})
}

// libraryItemCount 对齐 _library_item_count（投影/计数缓存为性能层，
// 现算等价）。
func (s *Server) libraryItemCount(ctx context.Context, lib *Library) int64 {
	b := &argBuilder{}
	where := "library_id = " + b.ph(lib.ID) + " AND item_type IN ('movie','series') AND merged_into_id IS NULL"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.gateShelf {
		where += " AND " + identityClauseSQL
		n, err := s.store.count(ctx, "SELECT COUNT(*) FROM emby_items WHERE "+where, b.args...)
		if err != nil {
			return 0
		}
		return n
	}
	if lib.ItemCount != nil {
		return *lib.ItemCount
	}
	n, err := s.store.count(ctx, "SELECT COUNT(*) FROM emby_items WHERE "+where, b.args...)
	if err != nil {
		return 0
	}
	return n
}

// ---- 条目详情 ----

func (s *Server) handleItemDetail(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	itemID := params["id"]
	dc := s.newDtoCtx(ctx, user)
	if isAllDigits(itemID) {
		if n, err := strconv.ParseInt(itemID, 10, 64); err == nil {
			if person := dc.personByID(n); person != nil {
				writeJSON(w, 200, dc.personItemDTO(person))
				return
			}
		}
	}
	item, herr := s.requireVisibleItem(ctx, user, itemID)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	// probe/transfer/first_play 三个后台副作用 Go 跳过（规格偏差）。
	_ = dc.prefetch([]*Item{item})
	base := s.clientBaseURL(r)
	apiKey := s.apiKeyFor(r)
	authQs := s.urlAuthQs(r, user, item.GUID, dc.runTimeTicks(item)/10000000)
	writeJSON(w, 200, dc.itemDTO(item, base, true, apiKey, authQs))
}

// ---- Resume ----

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	limit := qlimit(r, 12, 200)
	b := &argBuilder{}
	where := `u.user_id = ` + b.ph(user.ID) + ` AND u.playback_position_ticks > 0
		AND u.played = false AND u.hide_from_resume = false
		AND i.item_type IN ('movie','series','episode') AND i.is_hidden = false
		AND i.deleted_at IS NULL AND i.merged_into_id IS NULL`
	if s.phase2On() {
		where += " AND " + identityClauseSQL
	}
	if sf := scopeFilterSQL(s.effectiveIDsSafe(ctx, user), "i", b); sf != "" {
		where += " AND " + sf
	}
	rows, err := s.store.queryItems(ctx,
		`SELECT `+itemColsAliased("i")+` FROM emby_user_media_data u
		 JOIN emby_items i ON i.id = u.item_id WHERE `+where+
			` ORDER BY u.last_played_at DESC LIMIT `+strconv.Itoa(limit), b.args...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// episode 折叠成 series。
	sidSet := map[int64]bool{}
	for _, it := range rows {
		if it.ItemType == "episode" && it.SeriesID != nil {
			sidSet[*it.SeriesID] = true
		}
	}
	seriesMap := map[int64]*Item{}
	if len(sidSet) > 0 {
		b2 := &argBuilder{}
		swhere := `id = ANY(` + b2.ph(idMapList(sidSet)) + `) AND is_hidden = false AND merged_into_id IS NULL`
		if s.softDelete {
			swhere += ` AND deleted_at IS NULL`
		}
		if s.phase2On() {
			swhere += " AND " + identityClauseSQL
		}
		if sf := scopeFilterSQL(s.effectiveIDsSafe(ctx, user), "", b2); sf != "" {
			swhere += " AND " + sf
		}
		srows, err := s.store.queryItems(ctx, `SELECT `+itemCols+` FROM emby_items WHERE `+swhere, b2.args...)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for _, sr := range srows {
			seriesMap[sr.ID] = sr
		}
	}
	var shown []*Item
	seenSeries := map[int64]bool{}
	for _, it := range rows {
		if it.ItemType == "episode" {
			if it.SeriesID == nil || seenSeries[*it.SeriesID] {
				continue
			}
			ser, ok := seriesMap[*it.SeriesID]
			if !ok {
				continue
			}
			seenSeries[*it.SeriesID] = true
			shown = append(shown, ser)
			continue
		}
		if it.ItemType == "series" {
			if seenSeries[it.ID] {
				continue
			}
			seenSeries[it.ID] = true
		}
		shown = append(shown, it)
	}
	dc := s.newDtoCtx(ctx, user)
	var libIDs []int64
	for _, it := range shown {
		if it.LibraryID != nil {
			libIDs = append(libIDs, *it.LibraryID)
		}
	}
	items := deduplicateItems(shown, dc.librarySwitches(libIDs), s.phase3On())
	_ = dc.prefetch(items)
	base := s.clientBaseURL(r)
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, dc.itemDTO(it, base, false, "", ""))
	}
	writeJSON(w, 200, M{
		"Items":            out,
		"TotalRecordCount": len(out),
		"StartIndex":       0,
	})
}

// ---- Latest ----

// latestPlan 是 Latest 条目查询的组装结果（纯组装，不打 DB）。
type latestPlan struct {
	sql  string
	args []any
}

// latestDynamicApplies 判定 ParentId 命中的库在 Latest 里是否走动态
// 成员口径：kind='dynamic'、非虚拟（Python get_items 里虚拟分支先于
// dynamic 判定，Latest 维持虚拟库既有直查行为）、动态总开关开且库
// 启用。总开关关/库停用时回落 library_id 直查——与 Python get_latest
// 对动态库的现行结果一致（成员不在本体库下、直查恒空），且 Views
// 本就不展示这类库。
func latestDynamicApplies(lib *Library, dynamicOn bool) bool {
	return lib.Kind == "dynamic" && !lib.IsVirtual && dynamicOn && lib.IsEnabled
}

// buildLatestPlan 组装 Latest 的条目查询。parent 为 ParentId 命中的
// 媒体库（nil = 未传或未命中）；parent 走动态成员口径时 gen 为该库
// 当前代（调用方先行解析，见 currentGeneration）。
//
// 动态库口径对齐 Python get_items 的动态分支：成员住
// emby_dynamic_library_items 当前代，条目本体的 library_id 是原库，
// 按 library_id 直查恒空（2026-12-02 生产实证：动态库 Latest 全空）。
// JOIN 成员表当前代、无客户端排序（Latest 无 SortBy 概念）时按成员
// rank 出（dyn.rank ASC, i.id ASC，与 queryItems 同形）。成员的可见
// 范围照旧按条目原库走 scope 过滤、身份门照旧进 SQL（与 Python
// get_latest 的 identity_clause 及 get_items 的 _scope_items 同口径）。
// id/library_id 与成员表同名，取列与范围过滤都走 i 别名。
func (s *Server) buildLatestPlan(parent *Library, gen int64, dynamicOn bool, allowed idSet, limit int) latestPlan {
	b := &argBuilder{}
	alias := ""
	cols := itemCols
	from := " FROM emby_items"
	order := "date_added DESC"
	where := "item_type IN ('movie','series') AND is_hidden = false AND merged_into_id IS NULL"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.gateShelf {
		where += " AND " + identityClauseSQL
	}
	if parent != nil {
		if latestDynamicApplies(parent, dynamicOn) {
			alias = "i"
			cols = itemColsAliased("i")
			from = " FROM emby_items i JOIN emby_dynamic_library_items dyn" +
				" ON dyn.item_id = i.id AND dyn.library_id = " + b.ph(parent.ID) +
				" AND dyn.generation = " + b.ph(gen)
			order = "dyn.rank ASC, i.id ASC"
		} else {
			where += " AND library_id = " + b.ph(parent.ID)
		}
	}
	if sf := scopeFilterSQL(allowed, alias, b); sf != "" {
		where += " AND " + sf
	}
	return latestPlan{
		sql: "SELECT " + cols + from + " WHERE " + where +
			" ORDER BY " + order + " LIMIT " + strconv.Itoa(limit*3),
		args: b.args,
	}
}

func (s *Server) handleLatest(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	limit := qlimit(r, 16, 200)
	dynamicOn := envFlag(s.cfg, "ENABLE_DYNAMIC_LIBRARIES", true)
	var parent *Library
	var gen int64
	if parentID := qget(r, "ParentId"); parentID != "" {
		parent, _ = s.store.libraryByGUID(ctx, parentID)
		if parent != nil && latestDynamicApplies(parent, dynamicOn) {
			var err error
			gen, err = s.currentGeneration(ctx, parent.ID)
			if err != nil {
				s.fail(w, r, err)
				return
			}
		}
	}
	plan := s.buildLatestPlan(parent, gen, dynamicOn, s.effectiveIDsSafe(ctx, user), limit)
	items, err := s.store.queryItems(ctx, plan.sql, plan.args...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	dc := s.newDtoCtx(ctx, user)
	var libIDs []int64
	for _, it := range items {
		if it.LibraryID != nil {
			libIDs = append(libIDs, *it.LibraryID)
		}
	}
	items = deduplicateItems(items, dc.librarySwitches(libIDs), s.phase3On())
	if len(items) > limit {
		items = items[:limit]
	}
	_ = dc.prefetch(items)
	base := s.clientBaseURL(r)
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, dc.itemDTO(it, base, false, "", ""))
	}
	writeJSON(w, 200, out)
}

// ---- NextUp ----

func (s *Server) handleNextUp(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	limit := qlimit(r, 20, 200)
	start := qstart(r)
	allowed := s.effectiveIDsSafe(ctx, user)
	dc := s.newDtoCtx(ctx, user)
	base := s.clientBaseURL(r)
	empty := M{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}
	if guid := strings.TrimSpace(qget(r, "SeriesId")); guid != "" {
		b := &argBuilder{}
		where := "guid = " + b.ph(guid) + " AND item_type = 'series'"
		if s.softDelete {
			where += " AND deleted_at IS NULL"
		}
		if s.phase2On() {
			where += " AND " + identityClauseSQL
		}
		series, err := s.store.queryItem(ctx, `SELECT `+itemCols+` FROM emby_items WHERE `+where, b.args...)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if series == nil || (allowed != nil && (series.LibraryID == nil || !allowed[*series.LibraryID])) {
			writeJSON(w, 200, empty)
			return
		}
		ep, err := s.nextUnwatchedEpisode(ctx, user.ID, []int64{series.ID})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		next := ep[series.ID]
		if next == nil {
			writeJSON(w, 200, empty)
			return
		}
		_ = dc.prefetch([]*Item{next})
		writeJSON(w, 200, M{
			"Items":            []any{dc.itemDTO(next, base, false, "", "")},
			"TotalRecordCount": 1,
			"StartIndex":       0,
		})
		return
	}
	// 主分支。
	watched, err := s.store.pool.Query(ctx,
		`SELECT item_id, last_played_at FROM emby_user_media_data
		 WHERE user_id = $1 AND (played = true OR playback_position_ticks > 0 OR play_count > 0)`,
		user.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	lastPlayed := map[int64]*time.Time{}
	watchedCount := 0
	for watched.Next() {
		var itemID int64
		var lp *time.Time
		if err := watched.Scan(&itemID, &lp); err != nil {
			watched.Close()
			s.fail(w, r, err)
			return
		}
		watchedCount++
		if lp != nil {
			if _, ok := lastPlayed[itemID]; !ok {
				lastPlayed[itemID] = lp
			}
		}
	}
	watched.Close()
	if err := watched.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	if watchedCount == 0 {
		writeJSON(w, 200, empty)
		return
	}
	b := &argBuilder{}
	epWhere := `EXISTS (SELECT 1 FROM emby_user_media_data u WHERE u.item_id = i.id AND u.user_id = ` +
		b.ph(user.ID) + ` AND (u.played = true OR u.playback_position_ticks > 0 OR u.play_count > 0))` + `
		AND i.series_id IS NOT NULL`
	if s.softDelete {
		epWhere += " AND i.deleted_at IS NULL"
	}
	if sf := scopeFilterSQL(allowed, "i", b); sf != "" {
		epWhere += " AND " + sf
	}
	epRows, err := s.store.pool.Query(ctx,
		`SELECT i.id, i.series_id FROM emby_items i WHERE `+epWhere, b.args...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	type epSeries struct{ epID, sid int64 }
	var epSeriesList []epSeries
	seriesSet := map[int64]bool{}
	for epRows.Next() {
		var eid int64
		var sid *int64
		if err := epRows.Scan(&eid, &sid); err != nil {
			epRows.Close()
			s.fail(w, r, err)
			return
		}
		if sid == nil {
			continue
		}
		epSeriesList = append(epSeriesList, epSeries{eid, *sid})
		seriesSet[*sid] = true
	}
	epRows.Close()
	if err := epRows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	seriesIDs := idMapList(seriesSet)
	sort.Slice(seriesIDs, func(i, j int) bool { return seriesIDs[i] < seriesIDs[j] })
	if s.phase2On() && len(seriesIDs) > 0 {
		bound, err := s.store.pool.Query(ctx,
			`SELECT id FROM emby_items WHERE id = ANY($1) AND `+identityClauseSQL, seriesIDs)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		boundSet := map[int64]bool{}
		for bound.Next() {
			var id int64
			if err := bound.Scan(&id); err == nil {
				boundSet[id] = true
			}
		}
		bound.Close()
		var kept []int64
		for _, sid := range seriesIDs {
			if boundSet[sid] {
				kept = append(kept, sid)
			}
		}
		seriesIDs = kept
	}
	if len(seriesIDs) == 0 {
		writeJSON(w, 200, empty)
		return
	}
	seriesRecent := map[int64]*time.Time{}
	for _, es := range epSeriesList {
		ts := lastPlayed[es.epID]
		if ts == nil {
			continue
		}
		if cur, ok := seriesRecent[es.sid]; !ok || ts.After(*cur) {
			seriesRecent[es.sid] = ts
		}
	}
	ordered := append([]int64{}, seriesIDs...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ti, tj := seriesRecent[ordered[i]], seriesRecent[ordered[j]]
		if ti == nil && tj == nil {
			return false
		}
		if ti == nil {
			return false
		}
		if tj == nil {
			return true
		}
		return ti.After(*tj)
	})
	batch := limit * 2
	if batch < 32 {
		batch = 32
	}
	var ranked []*Item
	for i := 0; i < len(ordered); i += batch {
		end := i + batch
		if end > len(ordered) {
			end = len(ordered)
		}
		chunk := ordered[i:end]
		nextMap, err := s.nextUnwatchedEpisode(ctx, user.ID, chunk)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for _, sid := range chunk {
			if nxt := nextMap[sid]; nxt != nil {
				ranked = append(ranked, nxt)
			}
		}
	}
	// dismissals：当前下一集恰为被关集的剧剔除。
	if len(ranked) > 0 {
		var sids []int64
		for _, e := range ranked {
			if e.SeriesID != nil {
				sids = append(sids, *e.SeriesID)
			}
		}
		dmap, err := s.dismissalMap(ctx, user.ID, sids)
		if err == nil && len(dmap) > 0 {
			var kept []*Item
			for _, e := range ranked {
				if e.SeriesID != nil && dmap[*e.SeriesID] == e.GUID {
					continue
				}
				kept = append(kept, e)
			}
			ranked = kept
		}
	}
	// 看完门（用户 2026-12-10 亲令）：候选集已开看未看完的剧整条
	// 剔除，不顺延到再下一集。查库失败时沿用 dismissals 的容错口径，
	// 不挡整次请求。
	if len(ranked) > 0 {
		epIDs := make([]int64, 0, len(ranked))
		for _, e := range ranked {
			epIDs = append(epIDs, e.ID)
		}
		started := map[int64]bool{}
		srows, serr := s.store.pool.Query(ctx,
			`SELECT item_id FROM emby_user_media_data
			 WHERE user_id = $1 AND item_id = ANY($2)
			   AND (playback_position_ticks > 0 OR play_count > 0)`,
			user.ID, epIDs)
		if serr == nil {
			for srows.Next() {
				var id int64
				if err := srows.Scan(&id); err == nil {
					started[id] = true
				}
			}
			serr = srows.Err()
			srows.Close()
		}
		if serr == nil && len(started) > 0 {
			var kept []*Item
			for _, e := range ranked {
				if started[e.ID] {
					continue
				}
				kept = append(kept, e)
			}
			ranked = kept
		}
	}
	total := len(ranked)
	page := pageSlice(ranked, start, limit)
	_ = dc.prefetch(page)
	out := make([]any, 0, len(page))
	for _, it := range page {
		out = append(out, dc.itemDTO(it, base, false, "", ""))
	}
	writeJSON(w, 200, M{
		"Items":            out,
		"TotalRecordCount": total,
		"StartIndex":       start,
	})
}

// nextUnwatchedEpisode 对齐 _next_up_first_unwatched：一批剧各自第一
// 集未看完（ROW_NUMBER 窗口）。“未看完”只认 played=true：已开看
// 未看完的集仍是接着看的那集，不算已看过（用户 2026-12-10 亲令）。
func (s *Server) nextUnwatchedEpisode(ctx context.Context, userID int64, seriesIDs []int64) (map[int64]*Item, error) {
	out := map[int64]*Item{}
	if len(seriesIDs) == 0 {
		return out, nil
	}
	delCond := ""
	if s.softDelete {
		delCond = " AND i2.deleted_at IS NULL"
	}
	rows, err := s.store.queryItems(ctx,
		`SELECT `+itemColsAliased("i")+` FROM emby_items i WHERE i.id IN (
			SELECT eid FROM (
				SELECT i2.id AS eid,
					ROW_NUMBER() OVER (PARTITION BY i2.series_id ORDER BY
						i2.season_number ASC NULLS LAST, i2.episode_number ASC NULLS LAST, i2.id ASC) AS rn
				FROM emby_items i2
				WHERE i2.item_type = 'episode' AND i2.series_id = ANY($1)
				  AND i2.is_hidden = false AND i2.merged_into_id IS NULL AND i2.is_announced IS NOT TRUE`+delCond+`
				  AND NOT EXISTS (SELECT 1 FROM emby_user_media_data u
					WHERE u.item_id = i2.id AND u.user_id = $2
					  AND u.played = true)
			) ranked WHERE rn = 1
		)`, seriesIDs, userID)
	if err != nil {
		return nil, err
	}
	for _, it := range rows {
		if it.SeriesID != nil {
			out[*it.SeriesID] = it
		}
	}
	return out, nil
}

// dismissalMap 对齐 nextup_dismissals.dismissal_map。
func (s *Server) dismissalMap(ctx context.Context, userID int64, seriesIDs []int64) (map[int64]string, error) {
	out := map[int64]string{}
	uniq := map[int64]bool{}
	var ids []int64
	for _, id := range seriesIDs {
		if !uniq[id] {
			uniq[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT series_id, dismissed_episode_guid FROM user_nextup_dismissals
		 WHERE user_id = $1 AND series_id = ANY($2)`, userID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid int64
		var guid string
		if err := rows.Scan(&sid, &guid); err != nil {
			return nil, err
		}
		out[sid] = guid
	}
	return out, rows.Err()
}

// ---- Favorites / PlayedItems ----

func (s *Server) handleFavorites(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.handleUMDList(w, r, "u.is_favorite = true", "u.updated_at DESC")
}

func (s *Server) handlePlayed(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.handleUMDList(w, r, "u.played = true", "u.last_played_at DESC")
}

func (s *Server) handleUMDList(w http.ResponseWriter, r *http.Request, umdCond, order string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	start := qstart(r)
	limit := qlimit(r, 100, 200)
	b := &argBuilder{}
	where := "u.user_id = " + b.ph(user.ID) + " AND " + umdCond +
		" AND i.deleted_at IS NULL AND i.is_hidden = false"
	if s.phase2On() {
		where += " AND " + identityClauseSQL
	}
	from := ` FROM emby_user_media_data u JOIN emby_items i ON i.id = u.item_id WHERE ` + where
	var total int64
	if err := s.store.pool.QueryRow(ctx, "SELECT COUNT(*)"+from, b.args...).Scan(&total); err != nil {
		s.fail(w, r, err)
		return
	}
	rows, err := s.store.queryItems(ctx,
		`SELECT `+itemColsAliased("i")+from+` ORDER BY `+order+
			` OFFSET `+strconv.Itoa(start)+` LIMIT `+strconv.Itoa(limit), b.args...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	dc := s.newDtoCtx(ctx, user)
	_ = dc.prefetch(rows)
	base := s.clientBaseURL(r)
	out := make([]any, 0, len(rows))
	for _, it := range rows {
		out = append(out, dc.itemDTO(it, base, false, "", ""))
	}
	writeJSON(w, 200, M{
		"Items":            out,
		"TotalRecordCount": total,
		"StartIndex":       start,
	})
}

// ---- Counts ----

func (s *Server) handleCounts(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	allowed := s.effectiveIDsSafe(ctx, user)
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
		s.fail(w, r, err)
		return
	}
	byType := map[string]int64{}
	var total int64
	for rows.Next() {
		var t string
		var n int64
		if err := rows.Scan(&t, &n); err != nil {
			rows.Close()
			s.fail(w, r, err)
			return
		}
		byType[t] = n
		total += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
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
			s.fail(w, r, err)
			return
		}
		groups := map[string]int64{}
		for grows.Next() {
			var t string
			var n int64
			if err := grows.Scan(&t, &n); err != nil {
				grows.Close()
				s.fail(w, r, err)
				return
			}
			groups[t] = n
		}
		grows.Close()
		if err := grows.Err(); err != nil {
			s.fail(w, r, err)
			return
		}
		others := total - movieC - seriesC - episodeC
		movieC = groups["movie"]
		seriesC = groups["series"]
		total = movieC + seriesC + episodeC + others
	}
	writeJSON(w, 200, M{
		"MovieCount": movieC, "SeriesCount": seriesC,
		"EpisodeCount": episodeC, "ItemCount": total,
		"AlbumCount": 0, "SongCount": 0, "ArtistCount": 0, "AlbumArtistCount": 0,
		"MusicVideoCount": 0, "TrailerCount": 0, "BoxSetCount": 0, "BookCount": 0,
	})
}

// ---- Filters / Filters2 ----

func (s *Server) handleFilters(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	if _, herr := s.requireUser(ctx, r); herr != nil {
		s.fail(w, r, herr)
		return
	}
	payload, err := s.FiltersPayload(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, payload)
}

// ---- Intros ----

func (s *Server) handleIntros(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	if _, herr := s.requireUser(ctx, r); herr != nil {
		s.fail(w, r, herr)
		return
	}
	writeJSON(w, 200, M{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
}
