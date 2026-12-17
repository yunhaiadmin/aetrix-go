package readapi

import (
	"net/http"
	"strconv"
	"strings"
)

// 本文件对齐 api.py 的 get_episodes 与 _season_sibling_ids、
// _season_belongs_to、_parse_virtual_season_id。

// parseVirtualSeasonID 对齐 _parse_virtual_season_id。
func parseVirtualSeasonID(s string) (int64, int64, bool) {
	if !strings.HasPrefix(s, "vseason-") {
		return 0, 0, false
	}
	rest := s[len("vseason-"):]
	idx := strings.LastIndex(rest, "-")
	if idx < 0 {
		return 0, 0, false
	}
	dbID, err1 := strconv.ParseInt(rest[:idx], 10, 64)
	num, err2 := strconv.ParseInt(rest[idx+1:], 10, 64)
	if err1 != nil || err2 != nil || dbID <= 0 || num < 0 {
		return 0, 0, false
	}
	return dbID, num, true
}

// seasonBelongsTo 对齐 _season_belongs_to。
func seasonBelongsTo(season, show *Item) bool {
	if season.ItemType != "season" {
		return false
	}
	if show.ItemType == "season" {
		return season.ID == show.ID
	}
	return season.SeriesID != nil && *season.SeriesID == show.ID
}

// seasonSiblingIDs 对齐 _season_sibling_ids。
func (s *Server) seasonSiblingIDs(dc *dtoCtx, season *Item, seriesIDs map[int64]bool) ([]int64, error) {
	ctx := dc.ctx
	delCond := ""
	if s.softDelete {
		delCond = ` AND deleted_at IS NULL`
	}
	rows, err := s.store.queryItems(ctx,
		`SELECT `+itemCols+` FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'season' AND merged_into_id IS NULL`+delCond,
		idMapList(seriesIDs))
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []int64{season.ID}, nil
	}
	epMap, err := dc.epSeasonNumbersByParent(needModeIDs(rows))
	if err != nil {
		return nil, err
	}
	target := effectiveSeasonNumber(season, epMap)
	if target == nil {
		return []int64{season.ID}, nil
	}
	var sibs []int64
	for _, row := range rows {
		if eff := effectiveSeasonNumber(row, epMap); eff != nil && *eff == *target {
			sibs = append(sibs, row.ID)
		}
	}
	if len(sibs) == 0 {
		return []int64{season.ID}, nil
	}
	return sibs, nil
}

func (s *Server) handleEpisodes(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.requireUser(ctx, r)
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	item, herr := s.requireVisibleItem(ctx, user, params["id"])
	if herr != nil {
		s.fail(w, r, herr)
		return
	}
	dc := s.newDtoCtx(ctx, user)
	seriesIDs, err := s.seriesIDsFor(ctx, item)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	delCond := ""
	if s.softDelete {
		delCond = ` AND deleted_at IS NULL`
	}
	where := `(series_id = ANY($1) OR parent_id = $2) AND item_type = 'episode' AND merged_into_id IS NULL AND is_announced IS NOT TRUE` + delCond
	args := []any{idMapList(seriesIDs), item.ID}
	seasonID := qget(r, "SeasonId")
	if seasonID != "" {
		season, _ := s.store.itemByGUID(ctx, seasonID, true)
		familySeason := item.ItemType == "series" && season != nil && season.ItemType == "season" &&
			season.SeriesID != nil && seriesIDs[*season.SeriesID]
		if season != nil && (seasonBelongsTo(season, item) || familySeason) {
			sibs, err := s.seasonSiblingIDs(dc, season, seriesIDs)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			where += ` AND parent_id = ANY($3)`
			args = append(args, sibs)
		} else if season == nil {
			if dbID, num, ok := parseVirtualSeasonID(seasonID); ok && seriesIDs[dbID] {
				// 先验真有可见集。
				probe, err := s.store.queryItems(ctx,
					`SELECT `+itemCols+` FROM emby_items WHERE `+where+` AND season_number = $3 LIMIT 1`,
					append(append([]any{}, args...), num))
				if err == nil && len(probe) > 0 {
					where += ` AND season_number = $3`
					args = append(args, num)
				}
			}
			// 校验失败 → 忽略 SeasonId（返回全剧集）。
		}
		// season 存在但不属于本剧 → 同样忽略。
	}
	// 窄列两阶段：先只取去重输入（季/集号 + 有效码率三列）
	// 全集扫描、去重选页，再按页回取宽行。旧版整剧宽行
	// （itemCols 含 overview/chapters_json，1436 集约 1.25MB）
	// 每页全量回取后才分页，空页也付全价。
	cands, err := s.store.queryEpCands(ctx,
		`SELECT id, season_number, episode_number, bitrate, size, duration_ticks
		 FROM emby_items WHERE `+where+
			` ORDER BY season_number, episode_number`, args...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	winnerIDs := dedupEpisodeWinnerIDs(cands)
	total := len(winnerIDs)
	start := qstart(r)
	limit := qlimit(r, 100, 200)
	pageIDs := pageSlice(winnerIDs, start, limit)
	byID, err := s.store.itemsByIDs(ctx, pageIDs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page := make([]*Item, 0, len(pageIDs))
	for _, id := range pageIDs {
		if it := byID[id]; it != nil {
			page = append(page, it)
		}
	}
	if err := dc.prefetch(page); err != nil {
		s.fail(w, r, err)
		return
	}
	fields := map[string]bool{}
	for _, f := range strings.Split(qget(r, "Fields"), ",") {
		fields[strings.ToLower(strings.TrimSpace(f))] = true
	}
	wantSources := fields["mediasources"]
	if wantSources {
		// full DTO 输入整页批量预取（逐集 N+1 是 p50 95ms 根因）。
		if err := dc.prefetchFull(page); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	base := s.clientBaseURL(r)
	apiKey := s.apiKeyFor(r)
	out := make([]any, 0, len(page))
	for _, e := range page {
		authQs := ""
		if wantSources {
			authQs = s.urlAuthQs(r, user, e.GUID, dc.runTimeTicks(e)/10000000)
		}
		out = append(out, dc.itemDTO(e, base, wantSources, apiKey, authQs))
	}
	writeJSON(w, 200, M{
		"Items":            out,
		"TotalRecordCount": total,
		"StartIndex":       start,
	})
}

// epCandRow 是 Episodes 全集扫描的窄行：只带集级去重输入
// （季/集号分组键 + 有效码率三列），宽行按页回取。
type epCandRow struct {
	ID            int64  `db:"id"`
	SeasonNumber  *int64 `db:"season_number"`
	EpisodeNumber *int64 `db:"episode_number"`
	Bitrate       *int64 `db:"bitrate"`
	Size          *int64 `db:"size"`
	DurationTicks *int64 `db:"duration_ticks"`
}

// dedupEpisodeWinnerIDs 集级去重：(season or 0, episode or 0)
// 分组、有效码率最高者胜（空码率最低、同码率首现胜）、
// 组序为首现序——与旧版整行分组后 sortVersionsByBitrate
// 取首逐字等价（等价性由 perf_regression_test 钉住）。
func dedupEpisodeWinnerIDs(cands []epCandRow) []int64 {
	type epKey struct{ season, episode int64 }
	type winner struct {
		id      int64
		bitrate *int64
	}
	groups := map[epKey]*winner{}
	var order []epKey
	for _, c := range cands {
		k := epKey{intVal(c.SeasonNumber), intVal(c.EpisodeNumber)}
		br := effectiveBitrateOf(c.Bitrate, c.Size, c.DurationTicks)
		w, ok := groups[k]
		if !ok {
			groups[k] = &winner{id: c.ID, bitrate: br}
			order = append(order, k)
			continue
		}
		if br != nil && (w.bitrate == nil || *br > *w.bitrate) {
			w.id = c.ID
			w.bitrate = br
		}
	}
	out := make([]int64, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k].id)
	}
	return out
}
