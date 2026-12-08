package biz

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// 本文件是 api.py 的 _item_dto 本体及其预取/关系/图片链辅助的
// 移植（日历端点用，full=False 形态），与 readapi 的 dto.go /
// dto_item.go 同口径——biz 独立二进制内自备一份。字段顺序按
// Python dict 的插入顺序用 PyObj 保序输出。

// ---- 时间与字符串口径 ----

// isoZ 对齐 api._iso：isoformat 后小数秒恰 6 位补 0 成 7 位、
// 无时区补 Z。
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

// pyStrTime 对齐 Python str(datetime)（etag 用）。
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

func pyStrPtr(p *string) string {
	if p == nil {
		return "None"
	}
	return *p
}

func pyStrIntPtr(p *int64) string {
	if p == nil {
		return "None"
	}
	return strconv.FormatInt(*p, 10)
}

func md5hexStr(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// itemEtag 对齐 _item_etag。
func itemEtag(it *mlItem) string {
	dateAdded := "None"
	if it.DateAdded != nil {
		dateAdded = pyStrTime(it.DateAdded)
	}
	parts := []string{
		it.GUID,
		pyStrPtr(it.Name),
		pyStrPtr(it.SortName),
		dateAdded,
		pyStrPtr(it.Overview),
		pyStrPtr(it.PosterPath),
		pyStrIntPtr(it.DurationTicks),
		pyStrIntPtr(it.Size),
	}
	return md5hexStr(strings.Join(parts, "|"))
}

// embyTypeOf 对齐 _emby_type。
func embyTypeOf(t string) string {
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

// splitCommaRaw 对齐 (value or "").split(",") 后滤空（不 strip）。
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

func listAnyOf(list []string) []any {
	out := make([]any, 0, len(list))
	for _, s := range list {
		out = append(out, s)
	}
	return out
}

// externalIDsMapBiz 对齐 identity_gate._external_ids_map。
func externalIDsMapBiz(it *mlItem) map[string]string {
	out := map[string]string{}
	raw := strings.TrimSpace(strPtrVal(it.ExternalIDs))
	if raw == "" {
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return out
	}
	for k, v := range parsed {
		switch t := v.(type) {
		case string:
			out[k] = t
		case float64:
			out[k] = strconv.FormatFloat(t, 'f', -1, 64)
		case bool:
			if t {
				out[k] = "True"
			} else {
				out[k] = "False"
			}
		}
	}
	return out
}

// ---- 有效季号（seasons 口径） ----

var seasonNamePatterns = []*regexp.Regexp{
	regexp.MustCompile(`第\s*(\d+)\s*季`),
	regexp.MustCompile(`[Ss]eason\s*(\d+)`),
	regexp.MustCompile(`^[Ss](\d+)$`),
	regexp.MustCompile(`^第\s*(\d+)\s*$`),
}

// parseSeasonNumberFromName 对齐 _parse_season_number_from_name。
func parseSeasonNumberFromName(name string) *int64 {
	if name == "" {
		return nil
	}
	text := strings.TrimSpace(name)
	for _, pat := range seasonNamePatterns {
		if m := pat.FindStringSubmatch(text); m != nil {
			n, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil {
				return nil
			}
			return &n
		}
	}
	return nil
}

// effectiveSeasonNumber 对齐 _effective_season_number（纯函数）。
func effectiveSeasonNumber(row *mlItem, epNumbersByParent map[int64][]int64) *int64 {
	if row.SeasonNumber != nil {
		return row.SeasonNumber
	}
	if parsed := parseSeasonNumberFromName(strPtrVal(row.Name)); parsed != nil {
		return parsed
	}
	if epNumbersByParent != nil {
		nums := epNumbersByParent[row.ID]
		if len(nums) > 0 {
			counts := map[int64]int{}
			for _, n := range nums {
				counts[n]++
			}
			var best *int64
			for n, c := range counts {
				if best == nil || c > counts[*best] || (c == counts[*best] && n < *best) {
					cp := n
					best = &cp
				}
			}
			return best
		}
	}
	return nil
}

// ---- 集标题美化（title_beautify.py 逐字移植） ----

var (
	placeholderRes = []*regexp.Regexp{
		regexp.MustCompile(`^第\s*\d+\s*集$`),
		regexp.MustCompile(`(?i)^Episode\s*\d+$`),
		regexp.MustCompile(`(?i)^EP?\s*\d+$`),
		regexp.MustCompile(`(?i)^S\d{1,2}E\d{1,3}$`),
		regexp.MustCompile(`^\d+$`),
	}
	garbageRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^Season\s*\d+\s*S\d+\s*$`),
		regexp.MustCompile(`^\d+\s*S\d+\s*$`),
	}
	descTagRes = []*regexp.Regexp{
		regexp.MustCompile(`[Ss]\d{1,2}[Ee]\d{1,3}`),
		regexp.MustCompile(`\b\d{1,2}x\d{1,3}\b`),
		regexp.MustCompile(`(?i)\b(480|720|1080|2160)p\b`),
		regexp.MustCompile(`(?i)\b(4K|UHD)\b`),
		regexp.MustCompile(`(?i)\b(WEB-DL|WEBRip|BluRay|Blu-ray|HDTV|HDSWEB|DVDRip|BDRip|HDRip)\b`),
		regexp.MustCompile(`\b(x264|x265|[hH]\.?264|[hH]\.?265|HEVC|AVC|Xvid)\b`),
		regexp.MustCompile(`(?i)\b(AAC|AC3|DTS(?:-HD)?|FLAC|MP3|Opus|2Audio|DDP?\d?)\b`),
		regexp.MustCompile(`(?i)\b(10bit|8bit|HDR\d*|DoVi|DV)\b`),
		regexp.MustCompile(`(?i)\b(CMCTV|CMCT|FRDS|PTH|TTG|CHD|HDChina|OurTV|ZMCTV)\b`),
		regexp.MustCompile(`\b\d{3,4}[Kk]\b`),
	}
	splitSepRe    = regexp.MustCompile(`[\s.\-_]+`)
	extStripRe    = regexp.MustCompile(`\.[A-Za-z0-9]{2,4}$`)
	epTokenJunkRe = regexp.MustCompile(`^第?\s*\d+\s*集?$`)
	epFromFileRes = []*regexp.Regexp{
		regexp.MustCompile(`[Ss]\d{1,2}[Ee][Pp]?(\d{1,3})`),
		regexp.MustCompile(`[Ee][Pp]?(\d{1,3})`),
		regexp.MustCompile(`第\s*(\d{1,3})\s*集`),
	}
)

func canonicalEpisodeLabel(episodeNumber *int64) string {
	if episodeNumber == nil || *episodeNumber <= 0 {
		return ""
	}
	return "第" + strconv.FormatInt(*episodeNumber, 10) + "集"
}

func stripSep(s string) string { return splitSepRe.ReplaceAllString(s, "") }

func isAllDigitsPy(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// extractDescTitle 对齐 title_beautify._extract_desc_title。
func extractDescTitle(filePath string, seriesName *string) string {
	if filePath == "" {
		return ""
	}
	base := filepath.Base(filePath)
	base = extStripRe.ReplaceAllString(base, "")
	text := base
	for _, pat := range descTagRes {
		text = pat.ReplaceAllString(text, " ")
	}
	var tokens []string
	for _, t := range splitSepRe.Split(text, -1) {
		if t != "" {
			tokens = append(tokens, t)
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	if seriesName != nil && *seriesName != "" {
		normSeries := strings.ToLower(stripSep(*seriesName))
		var kept []string
		for _, t := range tokens {
			nt := strings.ToLower(stripSep(t))
			if nt == normSeries || strings.Contains(nt, normSeries) {
				continue
			}
			kept = append(kept, t)
		}
		tokens = kept
		seriesWords := map[string]bool{}
		for _, w := range splitSepRe.Split(*seriesName, -1) {
			if w != "" {
				seriesWords[strings.ToLower(w)] = true
			}
		}
		kept = kept[:0]
		for _, t := range tokens {
			if !seriesWords[strings.ToLower(t)] {
				kept = append(kept, t)
			}
		}
		tokens = kept
	}
	var out []string
	for _, t := range tokens {
		if epTokenJunkRe.MatchString(t) {
			continue
		}
		if t == "第" || t == "集" || t == "S" || t == "E" {
			continue
		}
		if _, err := strconv.Atoi(t); err == nil {
			continue
		}
		if isAllDigitsPy(t) {
			continue
		}
		out = append(out, t)
	}
	return strings.TrimSpace(strings.Join(out, " "))
}

// beautifyEpisodeTitle 对齐 title_beautify.beautify_episode_title。
func beautifyEpisodeTitle(name string, filePath *string, episodeNumber *int64, seriesName *string) string {
	raw := strings.TrimSpace(name)
	if raw != "" {
		for _, re := range garbageRes {
			if re.MatchString(raw) {
				ep := episodeNumber
				if ep == nil && filePath != nil && *filePath != "" {
					base := filepath.Base(*filePath)
					for _, fre := range epFromFileRes {
						if m := fre.FindStringSubmatch(base); m != nil {
							if n, err := strconv.Atoi(m[1]); err == nil {
								v := int64(n)
								ep = &v
								break
							}
						}
					}
				}
				if label := canonicalEpisodeLabel(ep); label != "" {
					return label
				}
				return raw
			}
		}
	}
	isPlaceholder := raw == ""
	if !isPlaceholder {
		for _, re := range placeholderRes {
			if re.MatchString(raw) {
				isPlaceholder = true
				break
			}
		}
	}
	if isPlaceholder {
		label := canonicalEpisodeLabel(episodeNumber)
		if label == "" {
			label = raw
		}
		desc := extractDescTitle(strPtrVal(filePath), seriesName)
		if desc != "" {
			if label != "" {
				return label + " · " + desc
			}
			return desc
		}
		return label
	}
	return raw
}

// ---- DTO 上下文（_prefetch_list_data 的串行等价实现） ----

type mlDtoCtx struct {
	s       *Server
	ctx     context.Context
	userID  int64
	hasUser bool

	prefetched bool
	umd        map[int64]*umdRow
	counts     map[int64]int64
	recursive  map[int64]int64
	seasonEff  map[int64]*int64
	unplayed   map[int64]int64
	people     map[int64][]*personCreditRow
	pageIDs    map[int64]bool
	relations  map[int64]*mlItem
	seriesName map[int64]string

	downloadOK    bool
	downloadOKSet bool
}

func (s *Server) newMlDtoCtx(ctx context.Context, userID int64, hasUser bool) *mlDtoCtx {
	return &mlDtoCtx{
		s: s, ctx: ctx, userID: userID, hasUser: hasUser,
		umd: map[int64]*umdRow{}, counts: map[int64]int64{},
		recursive: map[int64]int64{}, seasonEff: map[int64]*int64{},
		unplayed: map[int64]int64{}, people: map[int64][]*personCreditRow{},
		pageIDs: map[int64]bool{}, relations: map[int64]*mlItem{},
		seriesName: map[int64]string{},
	}
}

// downloadAllowedCached 对齐 _download_ok 的按请求缓存口径。
func (dc *mlDtoCtx) downloadAllowedCached() bool {
	if !dc.downloadOKSet {
		ok, err := dc.s.downloadAllowed(dc.ctx, nil, 0)
		if err == nil {
			dc.downloadOK = ok
		}
		dc.downloadOKSet = true
	}
	return dc.downloadOK
}

// relation 取关系行（预取优先，否则单查；软删口径 deleted_at
// IS NULL，与 ORM 钩子一致）。
func (dc *mlDtoCtx) relation(id *int64) *mlItem {
	if id == nil {
		return nil
	}
	if it, ok := dc.relations[*id]; ok {
		return it
	}
	it, err := dc.s.mlItemByID(dc.ctx, *id, true)
	if err != nil || it == nil {
		return nil
	}
	dc.relations[*id] = it
	return it
}

func (dc *mlDtoCtx) umdFor(it *mlItem) *umdRow {
	if u, ok := dc.umd[it.ID]; ok {
		return u
	}
	if dc.prefetched || !dc.hasUser {
		return nil
	}
	u, err := dc.s.umdByUserItem(dc.ctx, dc.userID, it.ID)
	if err != nil {
		return nil
	}
	return u
}

// prefetch 对齐 _prefetch_list_data（串行版，成功路径逐字一致）。
func (dc *mlDtoCtx) prefetch(items []*mlItem) error {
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
	// 1) UMD
	if dc.hasUser {
		rows, err := s.pool.Query(ctx,
			`SELECT `+umdCols+` FROM emby_user_media_data
			 WHERE user_id = $1 AND item_id = ANY($2)`, dc.userID, itemIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			u, err := scanUMD(rows)
			if err != nil {
				rows.Close()
				return err
			}
			dc.umd[u.ItemID] = u
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	// 2) 关系行 + series 名称表
	if len(relIDs) > 0 {
		ids := make([]int64, 0, len(relIDs))
		for id := range relIDs {
			ids = append(ids, id)
		}
		rels, err := s.mlItemsByIDs(ctx, ids, true)
		if err != nil {
			return err
		}
		for id, r := range rels {
			dc.relations[id] = r
		}
	}
	for _, it := range items {
		if it.SeriesID != nil {
			if r := dc.relations[*it.SeriesID]; r != nil {
				dc.seriesName[*it.SeriesID] = strPtrVal(r.Name)
			}
		}
	}
	// 3) counts / recursive / season_effective
	if len(seriesIDs) > 0 {
		if err := dc.prefetchSeriesCounts(seriesIDs); err != nil {
			return err
		}
	}
	if len(seasonIDs) > 0 {
		rows, err := s.pool.Query(ctx,
			`SELECT parent_id, COUNT(*) FROM emby_items
			 WHERE parent_id = ANY($1) AND deleted_at IS NULL
			 GROUP BY parent_id`, seasonIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var pid, n int64
			if err := rows.Scan(&pid, &n); err != nil {
				rows.Close()
				return err
			}
			dc.counts[pid] = n
			dc.recursive[pid] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, sid := range seasonIDs {
			if _, ok := dc.counts[sid]; !ok {
				dc.counts[sid] = 0
				dc.recursive[sid] = 0
			}
		}
		var seasonItems []*mlItem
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
	}
	// 3b) unplayed
	if len(seriesIDs) > 0 && dc.hasUser {
		rows, err := s.pool.Query(ctx,
			`SELECT i.series_id, COUNT(*) FROM emby_items i
			 LEFT JOIN emby_user_media_data u
			   ON u.item_id = i.id AND u.user_id = $2
			 WHERE i.series_id = ANY($1) AND i.item_type = 'episode'
			   AND i.merged_into_id IS NULL AND i.deleted_at IS NULL
			   AND i.is_announced IS NOT TRUE
			   AND u.played IS NOT TRUE
			 GROUP BY i.series_id`, seriesIDs, dc.userID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sid, n int64
			if err := rows.Scan(&sid, &n); err != nil {
				rows.Close()
				return err
			}
			dc.unplayed[sid] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	// 4) people
	{
		ids := make([]int64, 0, len(peopleIDs))
		for id := range peopleIDs {
			ids = append(ids, id)
		}
		rows, err := s.pool.Query(ctx,
			`SELECT `+personCols+` FROM emby_people WHERE item_id = ANY($1)
			 ORDER BY item_id, sort_order, id`, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			p, err := scanPerson(rows)
			if err != nil {
				rows.Close()
				return err
			}
			dc.people[p.ItemID] = append(dc.people[p.ItemID], p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

func needModeIDs(seasons []*mlItem) []int64 {
	var out []int64
	for _, r := range seasons {
		if r.SeasonNumber == nil && parseSeasonNumberFromName(strPtrVal(r.Name)) == nil {
			out = append(out, r.ID)
		}
	}
	return out
}

// epSeasonNumbersByParent 对齐 _ep_season_numbers_by_parent。
func (dc *mlDtoCtx) epSeasonNumbersByParent(parentIDs []int64) (map[int64][]int64, error) {
	out := map[int64][]int64{}
	if len(parentIDs) == 0 {
		return out, nil
	}
	rows, err := dc.s.pool.Query(dc.ctx,
		`SELECT parent_id, season_number FROM emby_items
		 WHERE parent_id = ANY($1) AND item_type = 'episode'
		   AND merged_into_id IS NULL AND season_number IS NOT NULL
		   AND deleted_at IS NULL AND is_announced IS NOT TRUE`, parentIDs)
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

// prefetchSeriesCounts 对齐 _prefetch_list_data 的 series 部分。
func (dc *mlDtoCtx) prefetchSeriesCounts(seriesIDs []int64) error {
	s := dc.s
	ctx := dc.ctx
	rows, err := s.pool.Query(ctx,
		`SELECT series_id, COUNT(*) FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'episode'
		   AND merged_into_id IS NULL AND deleted_at IS NULL
		   AND is_announced IS NOT TRUE
		 GROUP BY series_id`, seriesIDs)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sid, n int64
		if err := rows.Scan(&sid, &n); err != nil {
			rows.Close()
			return err
		}
		dc.recursive[sid] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	seasonNumbers := map[int64]map[int64]bool{}
	rows2, err := s.pool.Query(ctx,
		`SELECT DISTINCT series_id, season_number FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'episode'
		   AND merged_into_id IS NULL AND season_number IS NOT NULL
		   AND deleted_at IS NULL AND is_announced IS NOT TRUE`, seriesIDs)
	if err != nil {
		return err
	}
	for rows2.Next() {
		var sid, num int64
		if err := rows2.Scan(&sid, &num); err != nil {
			rows2.Close()
			return err
		}
		if seasonNumbers[sid] == nil {
			seasonNumbers[sid] = map[int64]bool{}
		}
		seasonNumbers[sid][num] = true
	}
	rows2.Close()
	if err := rows2.Err(); err != nil {
		return err
	}
	seasonRows, err := s.mlItemsByIDsFiltered(ctx, seriesIDs)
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

// mlItemsByIDsFiltered 取某批 series 的全部 season 行（series
// 计数口径：series_id IN + type='season' + merged 空 + 未软删）。
func (s *Server) mlItemsByIDsFiltered(ctx context.Context, seriesIDs []int64) ([]*mlItem, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+mlItemCols+` FROM emby_items
		 WHERE series_id = ANY($1) AND item_type = 'season'
		   AND merged_into_id IS NULL AND deleted_at IS NULL`, seriesIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*mlItem
	for rows.Next() {
		it, err := scanMlItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// seriesCounts 对齐 _series_counts（单条回退）。
func (dc *mlDtoCtx) seriesCounts(seriesID int64) (int64, int64, error) {
	s := dc.s
	ctx := dc.ctx
	var epCount int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM emby_items WHERE series_id = $1
		   AND item_type = 'episode' AND merged_into_id IS NULL
		   AND deleted_at IS NULL AND is_announced IS NOT TRUE`, seriesID).Scan(&epCount)
	if err != nil {
		return 0, 0, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT season_number FROM emby_items WHERE series_id = $1
		   AND item_type = 'episode' AND merged_into_id IS NULL
		   AND season_number IS NOT NULL AND deleted_at IS NULL
		   AND is_announced IS NOT TRUE`, seriesID)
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
	seasonRows, err := s.mlItemsByIDsFiltered(ctx, []int64{seriesID})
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

// childCount 对齐 _child_count（0 → nil 表示不发）。
func (dc *mlDtoCtx) childCount(it *mlItem) *int64 {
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
	var n int64
	err := dc.s.pool.QueryRow(dc.ctx,
		`SELECT COUNT(*) FROM emby_items WHERE parent_id = $1
		   AND merged_into_id IS NULL AND deleted_at IS NULL
		   AND is_announced IS NOT TRUE`, it.ID).Scan(&n)
	if err != nil || n == 0 {
		return nil
	}
	return &n
}

// recursiveItemCount 对齐 _recursive_item_count。
func (dc *mlDtoCtx) recursiveItemCount(it *mlItem) *int64 {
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
	var n int64
	err := dc.s.pool.QueryRow(dc.ctx,
		`SELECT COUNT(*) FROM emby_items WHERE parent_id = $1
		   AND merged_into_id IS NULL AND deleted_at IS NULL
		   AND is_announced IS NOT TRUE`, it.ID).Scan(&n)
	if err != nil || n == 0 {
		return nil
	}
	return &n
}

// unplayedFor 对齐 series 的 UnplayedItemCount（恒发、含 0）。
func (dc *mlDtoCtx) unplayedFor(it *mlItem) int64 {
	if dc.prefetched {
		return dc.unplayed[it.ID]
	}
	if !dc.hasUser {
		return 0
	}
	var n int64
	err := dc.s.pool.QueryRow(dc.ctx,
		`SELECT COUNT(*) FROM emby_items i
		 LEFT JOIN emby_user_media_data u ON u.item_id = i.id AND u.user_id = $2
		 WHERE i.series_id = $1 AND i.item_type = 'episode'
		   AND i.merged_into_id IS NULL AND i.deleted_at IS NULL
		   AND i.is_announced IS NOT TRUE
		   AND u.played IS NOT TRUE`, it.ID, dc.userID).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

// effectiveSeasonNumberResolved 对齐
// _effective_season_number_resolved。
func (dc *mlDtoCtx) effectiveSeasonNumberResolved(row *mlItem) *int64 {
	if dc.prefetched {
		if v, ok := dc.seasonEff[row.ID]; ok {
			return v
		}
	}
	if v := effectiveSeasonNumber(row, nil); v != nil {
		return v
	}
	epMap, err := dc.epSeasonNumbersByParent([]int64{row.ID})
	if err != nil {
		return nil
	}
	return effectiveSeasonNumber(row, epMap)
}

// runTimeTicks 对齐 _run_time_ticks。
func (dc *mlDtoCtx) runTimeTicks(it *mlItem) int64 {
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

// ---- 图片链（_image_chain / _first_image） ----

// isCachedPathBiz 对齐 image_store.is_cached_path。
func isCachedPathBiz(path string) bool {
	if path == "" || strings.HasPrefix(path, "http") {
		return false
	}
	root, err := filepath.Abs(imageDirBiz())
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	return strings.HasPrefix(abs, root+string(os.PathSeparator))
}

func (dc *mlDtoCtx) imageSrcs(it *mlItem, kind string) []string {
	var remote, local string
	if kind == "Primary" {
		remote, local = strPtrVal(it.PrimaryImageURL), strPtrVal(it.PosterPath)
	} else {
		remote, local = strPtrVal(it.BackdropImageURL), strPtrVal(it.BackdropPath)
	}
	if local != "" && isCachedPathBiz(local) {
		if st, err := os.Stat(local); err == nil && st.Mode().IsRegular() {
			return []string{local, remote}
		}
	}
	return []string{remote, local}
}

// imageChain 对齐 _image_chain（含人工覆盖层）。
func (dc *mlDtoCtx) imageChain(it *mlItem, kind string) []string {
	var chain []string
	if itemArtworkOverrideEnabled && (kind == "Primary" || kind == "Backdrop") {
		if url, err := dc.s.artworkOverrideURL(dc.ctx, it.ID, kind); err == nil && url != "" {
			chain = append(chain, url)
		}
	}
	chain = append(chain, dc.imageSrcs(it, kind)...)
	if it.ItemType == "episode" || it.ItemType == "season" {
		var parents []*mlItem
		if it.ParentID != nil {
			if p := dc.relation(it.ParentID); p != nil && p.DeletedAt == nil {
				parents = append(parents, p)
			}
		}
		if it.SeriesID != nil {
			dup := false
			for _, p := range parents {
				if p.ID == *it.SeriesID {
					dup = true
					break
				}
			}
			if !dup {
				if sr := dc.relation(it.SeriesID); sr != nil {
					parents = append(parents, sr)
				}
			}
		}
		for _, p := range parents {
			chain = append(chain, dc.imageSrcs(p, kind)...)
		}
	}
	seen := map[string]bool{}
	out := chain[:0]
	for _, src := range chain {
		if src == "" || seen[src] {
			continue
		}
		seen[src] = true
		out = append(out, src)
	}
	return out
}

// firstImage 对齐 _first_image。
func (dc *mlDtoCtx) firstImage(it *mlItem, kind string) string {
	for _, src := range dc.imageChain(it, kind) {
		if src != "" {
			return src
		}
	}
	return ""
}

// visibleInSession 对齐 soft_delete._visible_in_session（本仓
// 口径：deleted_at 为空才可见）。
func visibleInSession(it *mlItem) bool { return it.DeletedAt == nil }

// blurHashes 对齐 _image_blur_hashes。
func (dc *mlDtoCtx) blurHashes(it *mlItem) *PyObj {
	posterHash := strPtrVal(it.PosterBlurHash)
	backdropHash := strPtrVal(it.BackdropBlurHash)
	if it.ItemType == "episode" || it.ItemType == "season" {
		needPoster := posterHash == "" && strPtrVal(it.PosterPath) == "" && strPtrVal(it.PrimaryImageURL) == ""
		needBackdrop := backdropHash == "" && strPtrVal(it.BackdropPath) == "" && strPtrVal(it.BackdropImageURL) == ""
		if needPoster || needBackdrop {
			var parents []*mlItem
			if it.ParentID != nil {
				if p := dc.relation(it.ParentID); p != nil && visibleInSession(p) {
					parents = append(parents, p)
				}
			}
			if series := dc.relation(it.SeriesID); series != nil {
				dup := false
				for _, p := range parents {
					if p.ID == series.ID {
						dup = true
					}
				}
				if !dup {
					parents = append(parents, series)
				}
			}
			for _, parent := range parents {
				if needPoster && posterHash == "" {
					posterHash = strPtrVal(parent.PosterBlurHash)
				}
				if needBackdrop && backdropHash == "" {
					backdropHash = strPtrVal(parent.BackdropBlurHash)
				}
				if posterHash != "" && backdropHash != "" {
					break
				}
			}
		}
	}
	out := newPyObj()
	if posterHash != "" {
		inner := newPyObj()
		inner.Set("1", posterHash)
		out.Set("Primary", inner)
	}
	if backdropHash != "" {
		inner := newPyObj()
		inner.Set("1", backdropHash)
		out.Set("Backdrop", inner)
	}
	return out
}

// ---- People / ProviderIds / ExternalUrls / Genres ----

func (dc *mlDtoCtx) peopleRows(itemID int64) []*personCreditRow {
	if dc.prefetched {
		return dc.people[itemID]
	}
	rows, err := dc.s.pool.Query(dc.ctx,
		`SELECT `+personCols+` FROM emby_people WHERE item_id = $1
		 ORDER BY sort_order, id`, itemID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*personCreditRow
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			return nil
		}
		out = append(out, p)
	}
	return out
}

// peopleDTO 对齐 _people_dto。
func (dc *mlDtoCtx) peopleDTO(it *mlItem) []any {
	rows := dc.peopleRows(it.ID)
	if len(rows) == 0 && (it.ItemType == "episode" || it.ItemType == "season") && it.SeriesID != nil {
		rows = dc.peopleRows(*it.SeriesID)
	}
	out := []any{}
	for _, p := range rows {
		entry := newPyObj()
		entry.Set("Name", strPtrVal(p.Name))
		entry.Set("Id", strconv.FormatInt(p.ID, 10))
		entry.Set("Role", strPtrVal(p.Role))
		entry.Set("Type", "Actor")
		if p.Image != nil && *p.Image != "" {
			entry.Set("PrimaryImageTag", strconv.FormatInt(p.ID, 10))
		}
		out = append(out, entry)
	}
	return out
}

var providerKeyMap = []struct{ key, name string }{
	{"tmdb", "Tmdb"}, {"imdb", "Imdb"}, {"tvdb", "Tvdb"}, {"tvmaze", "TvMaze"},
	{"douban", "Douban"}, {"bangumi", "Bangumi"}, {"anilist", "AniList"},
}

// ownProviderIDs 对齐 _own_provider_ids。
func ownProviderIDs(it *mlItem) *PyObj {
	out := newPyObj()
	ext := externalIDsMapBiz(it)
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
			out.Set(km.name, text)
		}
	}
	return out
}

// providerIDs 对齐 _provider_ids（episode 从 series 继承缺失键）。
func (dc *mlDtoCtx) providerIDs(it *mlItem) *PyObj {
	out := ownProviderIDs(it)
	if it.ItemType == "episode" {
		if series := dc.relation(it.SeriesID); series != nil {
			for k, v := range ownProviderIDs(series).Vals {
				if _, ok := out.Vals[k]; !ok {
					out.Set(k, v)
				}
			}
		}
	}
	return out
}

// externalURLs 对齐 _external_urls。
func externalURLs(it *mlItem) []any {
	out := []any{}
	isSeriesLike := it.ItemType == "series" || it.ItemType == "season" || it.ItemType == "episode"
	if it.TmdbID != nil && *it.TmdbID != "" {
		kind := "movie"
		if isSeriesLike {
			kind = "tv"
		}
		entry := newPyObj()
		entry.Set("Name", "TMDB")
		entry.Set("Url", "https://www.themoviedb.org/"+kind+"/"+*it.TmdbID)
		out = append(out, entry)
	}
	if it.ImdbID != nil && *it.ImdbID != "" {
		entry := newPyObj()
		entry.Set("Name", "IMDb")
		entry.Set("Url", "https://www.imdb.com/title/"+*it.ImdbID+"/")
		out = append(out, entry)
	}
	if (isSeriesLike || strPtrVal(it.MetadataSource) == "douban") && strPtrVal(it.Name) != "" {
		entry := newPyObj()
		entry.Set("Name", "Douban")
		entry.Set("Url", "https://search.douban.com/movie/subject_search?search_text="+
			pyQuote(strPtrVal(it.Name), "/"))
		out = append(out, entry)
	}
	return out
}

// genresOf 对齐 _genres_of。
func (dc *mlDtoCtx) genresOf(it *mlItem) []any {
	genres := splitCommaRaw(it.Genres)
	if len(genres) == 0 && it.ItemType == "episode" {
		if series := dc.relation(it.SeriesID); series != nil {
			genres = splitCommaRaw(series.Genres)
		}
	}
	return listAnyOf(genres)
}

// userDataDTO 对齐 _user_data_dto。
func (dc *mlDtoCtx) userDataDTO(it *mlItem) *PyObj {
	umd := dc.umdFor(it)
	runtime := dc.runTimeTicks(it)
	dto := newPyObj()
	pos := int64(0)
	if umd != nil {
		pos = umd.PlaybackPositionTicks
	}
	var pct float64
	if pos > 0 && runtime != 0 {
		pct = float64(pos) / float64(runtime) * 100
		if pct > 100 {
			pct = 100
		}
		if pct < 0 {
			pct = 0
		}
	}
	if umd != nil {
		dto.Set("PlaybackPositionTicks", pos)
		dto.Set("PlayCount", umd.PlayCount)
		dto.Set("Played", umd.Played)
		dto.Set("IsFavorite", umd.IsFavorite)
		dto.Set("PlayedPercentage", floatField(pct))
		if umd.LastPlayedAt != nil {
			dto.Set("LastPlayedDate", isoZ(umd.LastPlayedAt))
		}
	} else {
		dto.Set("PlaybackPositionTicks", int64(0))
		dto.Set("PlayCount", int64(0))
		dto.Set("Played", false)
		dto.Set("IsFavorite", false)
		dto.Set("PlayedPercentage", floatField(0))
	}
	dto.Set("ItemId", it.GUID)
	dto.Set("Key", it.GUID)
	return dto
}

// displayName 对齐 _display_name。
func (dc *mlDtoCtx) displayName(it *mlItem) string {
	if it.ItemType == "episode" {
		var seriesName *string
		if it.SeriesID != nil {
			if n, ok := dc.seriesName[*it.SeriesID]; ok {
				seriesName = &n
			} else if r := dc.relation(it.SeriesID); r != nil {
				seriesName = r.Name
			}
		}
		return beautifyEpisodeTitle(strPtrVal(it.Name), it.FilePath, it.EpisodeNumber, seriesName)
	}
	return strPtrVal(it.Name)
}

// itemDTO 对齐 _item_dto（full=False 形态；日历端点专用）。
func (dc *mlDtoCtx) itemDTO(it *mlItem) *PyObj {
	downloadOK := dc.downloadAllowedCached()
	dto := newPyObj()
	dto.Set("Name", dc.displayName(it))
	sortName := strPtrVal(it.SortName)
	if sortName == "" {
		sortName = strPtrVal(it.Name)
	}
	dto.Set("SortName", sortName)
	dto.Set("Id", it.GUID)
	dto.Set("ServerId", serverIDBiz)
	dto.Set("Etag", itemEtag(it))
	dto.Set("Type", embyTypeOf(it.ItemType))
	dto.Set("IsFolder", it.ItemType == "series" || it.ItemType == "season")
	dto.Set("MediaType", "Video")
	dto.Set("LocationType", "FileSystem")
	dto.Set("IsHidden", false)
	dto.Set("CanDelete", false)
	dto.Set("CanDownload", downloadOK)
	dto.Set("SupportsSync", false)
	dto.Set("SupportsContentDownloading", downloadOK)
	dto.Set("LockData", false)
	dto.Set("LockedFields", []any{})
	dto.Set("Genres", dc.genresOf(it))
	dto.Set("GenreItems", []any{})
	dto.Set("Tags", listAnyOf(splitCommaRaw(it.Tags)))
	dto.Set("Taglines", []any{})
	studios := []any{}
	for _, name := range splitCommaRaw(it.Studios) {
		entry := newPyObj()
		entry.Set("Name", name)
		entry.Set("Id", name)
		studios = append(studios, entry)
	}
	dto.Set("Studios", studios)
	dto.Set("Countries", listAnyOf(splitCommaRaw(it.Countries)))
	dto.Set("Languages", listAnyOf(splitCommaRaw(it.Languages)))
	dto.Set("People", dc.peopleDTO(it))
	dto.Set("RemoteTrailers", []any{})
	dto.Set("ExternalUrls", externalURLs(it))
	dto.Set("Subviews", []any{})
	backdropTags := []any{}
	if strPtrVal(it.BackdropPath) != "" || strPtrVal(it.BackdropImageURL) != "" ||
		((it.ItemType == "episode" || it.ItemType == "season") &&
			dc.firstImage(it, "Backdrop") != "") {
		backdropTags = []any{"1"}
	}
	dto.Set("BackdropImageTags", backdropTags)
	imageTags := newPyObj()
	if strPtrVal(it.PosterPath) != "" || strPtrVal(it.PrimaryImageURL) != "" ||
		((it.ItemType == "episode" || it.ItemType == "season") &&
			dc.firstImage(it, "Primary") != "") {
		imageTags.Set("Primary", "1")
	}
	dto.Set("ImageTags", imageTags)
	dto.Set("ImageBlurHashes", dc.blurHashes(it))
	dto.Set("ProviderIds", dc.providerIDs(it))
	userData := dc.userDataDTO(it)
	dto.Set("UserData", userData)
	dto.Set("MediaSources", []any{})
	dto.Set("PrimaryImageAspectRatio", PyNum{Raw: "0.6666667"})
	dto.Set("SyncStatus", "Synced")
	if it.ItemType == "series" {
		dto.Set("Status", "Continuing")
	}
	if it.ProductionYear != nil && *it.ProductionYear != 0 {
		dto.Set("ProductionYear", *it.ProductionYear)
	}
	if it.CommunityRating != nil && *it.CommunityRating != 0 {
		dto.Set("CommunityRating", floatField(*it.CommunityRating))
	}
	if it.OfficialRating != nil && *it.OfficialRating != "" {
		dto.Set("OfficialRating", *it.OfficialRating)
	}
	ov := strPtrVal(it.Overview)
	if ov != "" {
		ov = truncRunes(ov, 300)
	}
	if ov != "" {
		dto.Set("Overview", ov)
	}
	if it.PremiereDate != nil {
		dto.Set("PremiereDate", isoZ(it.PremiereDate))
	}
	// 未播出集占位行标记（2026-12-09 日历 W5）：前端据此在日历页
	// 渲染“预计播出”，详情页不露占位行（Q2 定版）。
	if it.IsAnnounced {
		dto.Set("IsAnnounced", true)
	}
	if it.DateAdded != nil {
		dto.Set("DateCreated", isoZ(it.DateAdded))
	}
	dto.Set("RunTimeTicks", dc.runTimeTicks(it))
	dto.Set("Container", strPtrVal(it.Container))
	if it.Bitrate != nil && *it.Bitrate != 0 {
		dto.Set("Bitrate", *it.Bitrate)
	}
	if it.Width != nil && *it.Width != 0 {
		dto.Set("Width", *it.Width)
	}
	if it.Height != nil && *it.Height != 0 {
		dto.Set("Height", *it.Height)
	}
	if it.VideoCodec != nil && *it.VideoCodec != "" {
		dto.Set("VideoCodec", *it.VideoCodec)
	}
	if it.AudioCodec != nil && *it.AudioCodec != "" {
		dto.Set("AudioCodec", *it.AudioCodec)
	}
	dto.Set("IsHD", int64Val(it.Height) >= 720)
	if it.OriginalTitle != nil && *it.OriginalTitle != "" {
		dto.Set("OriginalTitle", *it.OriginalTitle)
	}
	if cc := dc.childCount(it); cc != nil {
		dto.Set("ChildCount", *cc)
	}
	if rc := dc.recursiveItemCount(it); rc != nil {
		dto.Set("RecursiveItemCount", *rc)
	}
	if it.ItemType == "series" {
		userData.Set("UnplayedItemCount", dc.unplayedFor(it))
	}
	if it.ItemType == "episode" {
		var seriesID, seriesName, seasonID, seasonName any
		if series := dc.relation(it.SeriesID); series != nil {
			seriesID = series.GUID
			seriesName = strPtrVal(series.Name)
		}
		if parent := dc.relation(it.ParentID); parent != nil {
			seasonID = parent.GUID
			seasonName = strPtrVal(parent.Name)
		}
		dto.Set("SeriesId", seriesID)
		dto.Set("SeriesName", seriesName)
		dto.Set("SeasonId", seasonID)
		dto.Set("SeasonName", seasonName)
		dto.Set("ParentIndexNumber", it.SeasonNumber)
		dto.Set("IndexNumber", it.EpisodeNumber)
	}
	if it.ItemType == "season" {
		var seriesID, seriesName any
		if series := dc.relation(it.SeriesID); series != nil {
			seriesID = series.GUID
			seriesName = strPtrVal(series.Name)
		}
		dto.Set("SeriesId", seriesID)
		dto.Set("SeriesName", seriesName)
		dto.Set("IndexNumber", dc.effectiveSeasonNumberResolved(it))
	}
	return dto
}
