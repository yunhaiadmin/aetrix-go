package scan

// claim.go —— 批量占位与改名识别（scanner.py 的 _claim_batch_guids /
// _attach_known_items / _match_renames_by_file_id /
// _match_renames_by_content_hash / _match_renames_by_fingerprint 移植）。
//
// 去重键（dedup.dedup_key_for）：有 tmdb → (lib, type, "tmdb", id)；
// 无 → (lib, type, "name", 归一化名, 年份或 0)。键叠加扫描命名空间
// （BYOS 不跨绑定复用）。剧集另有宽松键（去虚词归一+年份），同键出现
// 2 个不同非空 tmdb 时整键剔除；总开关关时宽松复用全停。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// LoadItemsByDriveFileIDs 按 drive_file_id 批量查行（含软删行）。
func (s *Store) LoadItemsByDriveFileIDs(ctx context.Context, q pgxQuerier, libID int64, fids []string) (map[string][]*Item, error) {
	out := map[string][]*Item{}
	for _, chunk := range chunks(fids, 200) {
		rows, err := q.Query(ctx, `SELECT `+itemSelectCols()+` FROM emby_items
			WHERE library_id=$1 AND drive_file_id = ANY($2)`, libID, chunk)
		if err != nil {
			return nil, err
		}
		items, err := scanItemRows(ctx, rows)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if strOr(it.DriveFileID) != "" {
				out[*it.DriveFileID] = append(out[*it.DriveFileID], it)
			}
		}
	}
	return out, nil
}

// LoadItemsByContentHash 按内容哈希查行（含软删行）。
func (s *Store) LoadItemsByContentHash(ctx context.Context, q pgxQuerier, libID int64, hash string) ([]*Item, error) {
	rows, err := q.Query(ctx, `SELECT `+itemSelectCols()+` FROM emby_items
		WHERE library_id=$1 AND content_hash=$2`, libID, hash)
	if err != nil {
		return nil, err
	}
	return scanItemRows(ctx, rows)
}

// LoadItemsBySize 按文件大小查行（指纹认领候选，含软删行）。
func (s *Store) LoadItemsBySize(ctx context.Context, q pgxQuerier, libID int64, size int64) ([]*Item, error) {
	rows, err := q.Query(ctx, `SELECT `+itemSelectCols()+` FROM emby_items
		WHERE library_id=$1 AND size=$2 AND item_type IN ('movie','episode')`, libID, size)
	if err != nil {
		return nil, err
	}
	return scanItemRows(ctx, rows)
}

// InsertItem 整行插入（series/season 骨架行创建用），返回新 id。
// applyInsertDefaults 复刻 SQLAlchemy 的 Column default：Python 侧
// MediaItem 插入时未赋值的列由 ORM 默认填 ”/0，Go 的裸 INSERT
// 不填就是 NULL，终态会对不上。InsertItem/ClaimGUID 统一过此函数。
func applyInsertDefaults(it *Item) {
	empty := func(p **string) {
		if *p == nil {
			v := ""
			*p = &v
		}
	}
	zeroI64 := func(p **int64) {
		if *p == nil {
			v := int64(0)
			*p = &v
		}
	}
	zeroInt := func(p **int) {
		if *p == nil {
			v := 0
			*p = &v
		}
	}
	empty(&it.Genres)
	empty(&it.Tags)
	empty(&it.Studios)
	empty(&it.Platforms)
	empty(&it.Aliases)
	empty(&it.Countries)
	empty(&it.Languages)
	empty(&it.AudioLanguages)
	empty(&it.SubtitleLanguages)
	zeroI64(&it.Size)
	zeroI64(&it.DurationTicks)
	zeroI64(&it.MetadataRuntimeTicks)
	zeroI64(&it.Bitrate)
	zeroInt(&it.Width)
	zeroInt(&it.Height)
	zeroInt(&it.ProbePriority)
	zeroInt(&it.ProbeAttempts)
	if it.FileMtime == nil {
		v := float64(0)
		it.FileMtime = &v
	}
	// date_added 与身份物化两列同属 Python 侧隐含维护：date_added
	// 是 models.MediaItem 的 Column default（default=datetime.now），
	// identity_bound / has_identity 由 identity_gate 的 flush 钩子
	// 每次落库前重算。裸 INSERT 不填即 NULL——date_added 为空令
	// TG 入库播报断播、has_identity 为空令新集不上货架（L-050）。
	if it.DateAdded == nil {
		v := time.Now()
		it.DateAdded = &v
	}
	own := IsBoundRow(it)
	it.IdentityBound = boolPtrV(own)
	// season/episode 的 series 分量由 InsertItem 按 series_id 现查
	// 补齐；此处先落自身分量。
	it.HasIdentity = boolPtrV(hasIdentityVerdict(it, own, false))
	// MB-03/04/05：模型默认值 False/0 与 date_modified 的插入默认，
	// 此前结构体无字段或默认函数未覆盖，占位/骨架行成片落 NULL。
	if it.IsHidden == nil {
		v := false
		it.IsHidden = &v
	}
	if it.MetadataLocked == nil {
		v := false
		it.MetadataLocked = &v
	}
	zeroInt(&it.EnrichAttempts)
	zeroInt(&it.EnrichPriority)
	zeroInt(&it.EnrichFailedReschedules)
	zeroInt(&it.EnrichNoneReschedules)
	if it.EnrichFieldRefillDone == nil {
		v := false
		it.EnrichFieldRefillDone = &v
	}
	if it.DateModified == nil {
		v := time.Now()
		it.DateModified = &v
	}
	// MB-06：拼音派生列按 name 计算（before_insert 钩子）。
	applyPinyinFields(it)
}

// applyPinyinFields 对应 models.fill_item_pinyin_fields 钩子：按
// name 重算 pinyin_full / pinyin_initials。pinyin 包是
// pinyin_sort.make_pinyin_fields 的移植，搜索派生键全仓只许这一套。
func applyPinyinFields(it *Item) {
	full := pinyin.Full(it.Name)
	initials := pinyin.Initials(it.Name)
	variants := pinyin.InitialsVariants(it.Name)
	it.PinyinFull = &full
	it.PinyinInitials = &initials
	it.PinyinInitialsVariants = &variants
}

// hasIdentityVerdict 对应 identity_gate._resolved_verdict：
// movie/series 看自身；season/episode 自身 OR series 有效判据；
// 其余类型恒真。
func hasIdentityVerdict(it *Item, own, seriesEffective bool) bool {
	switch it.ItemType {
	case "movie", "series":
		return own
	case "season", "episode":
		return own || seriesEffective
	default:
		return true
	}
}

// seriesEffectiveRow series 行「能替子行绑定」的判据
// （identity_gate._series_effective + _row_effective）：自身已绑定
// （物化列在位以它为准、否则按原始字段现算）且未软删。
func seriesEffectiveRow(s *Item) bool {
	if s == nil || s.DeletedAt != nil {
		return false
	}
	if s.IdentityBound != nil {
		return *s.IdentityBound
	}
	return IsBoundRow(s)
}

// applyIdentityFlags 对应 identity_gate flush 钩子在扫描写回点的
// 重算（process 写回前调用）：两列恒按当前字段算，series 分量读
// 扫描流程已持有的 series 内存态、不另查库（与 Python 钩子优先
// 读会话内存同口径）。非子行 series 传 nil。
func applyIdentityFlags(it *Item, series *Item) {
	own := IsBoundRow(it)
	it.IdentityBound = boolPtrV(own)
	it.HasIdentity = boolPtrV(hasIdentityVerdict(it, own, seriesEffectiveRow(series)))
}

func (s *Store) InsertItem(ctx context.Context, q pgxQuerier, it *Item) (int64, error) {
	applyInsertDefaults(it)
	// season/episode 的 has_identity 含 series 分量：骨架行插入时
	// 按 series_id 现查所属 series 行补齐（仅建行时一次；后续写回
	// 由 process 层的 applyIdentityFlags 用内存态维护）。查失败不
	// 拦插入——与 Python 钩子失败靠回填兜底同口径。
	if (it.ItemType == "season" || it.ItemType == "episode") && it.SeriesID != nil {
		if srow, err := s.LoadItemByID(ctx, q, *it.SeriesID); err == nil && srow != nil {
			if seriesEffectiveRow(srow) {
				v := true
				it.HasIdentity = &v
			}
		}
	}
	cols := itemColumns
	placeholders := make([]string, len(cols))
	args := make([]any, len(cols))
	vals := itemFieldValues(it)
	for i := range cols {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = vals[i]
	}
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO emby_items (`+strings.Join(cols, ",")+`)
		VALUES (`+strings.Join(placeholders, ",")+`) RETURNING id`, args...).Scan(&id)
	if err != nil {
		return 0, err
	}
	it.ID = id
	return id, nil
}

// dedupKey dedup_key_for 的字符串形态。
func dedupKey(libID int64, itemType string, tmdbID *string, name string, year *int) string {
	if t := strings.TrimSpace(strOr(tmdbID)); t != "" {
		return fmt.Sprintf("%d|%s|tmdb|%s", libID, itemType, t)
	}
	norm := tmdb.NormalizeNameDedup(name)
	if norm == "" {
		return ""
	}
	y := 0
	if year != nil {
		y = *year
	}
	return fmt.Sprintf("%d|%s|name|%s|%d", libID, itemType, norm, y)
}

// seriesMergeEnabled merge_versions 的剧集宽松合并总开关
// （series_merge_config：system_configs 键，默认开）。
func (c *ScanContext) seriesMergeEnabled(q pgxQuerier) (enabled, loose bool) {
	enabled, loose = true, true
	if raw, ok, err := c.Store.ConfigRead(c.Ctx, q, "series_merge_enabled"); err == nil && ok {
		enabled = raw != "0" && !strings.EqualFold(raw, "false")
	}
	if raw, ok, err := c.Store.ConfigRead(c.Ctx, q, "series_merge_loose_enabled"); err == nil && ok {
		loose = raw != "0" && !strings.EqualFold(raw, "false")
	}
	return enabled, loose
}

// claimBatchGUIDs _claim_batch_guids 的移植。
func (c *ScanContext) claimBatchGUIDs(tx pgx.Tx, prepared []*Pending) error {
	var toClaim []*Pending
	for _, p := range prepared {
		p.ClaimedID = nil
		p.Claimed = nil
		if p.Item == nil {
			toClaim = append(toClaim, p)
		}
	}
	if len(toClaim) == 0 {
		return nil
	}
	// 系统性去重（电影 + 剧集）。
	movieDup := map[*Pending]int64{}
	seriesDup := map[*Pending]int64{}
	var moviePendings, seriesPendings []*Pending
	for _, p := range toClaim {
		switch p.ItemType {
		case "movie":
			moviePendings = append(moviePendings, p)
		case "series":
			seriesPendings = append(seriesPendings, p)
		}
	}
	if len(moviePendings) > 0 {
		existing, err := c.Store.LoadLibraryByType(c.Ctx, tx, c.LibID, "movie")
		if err == nil {
			keyToID := map[string]int64{}
			for _, e := range existing {
				ekey := dedupKey(c.LibID, "movie", e.Tmdb, e.Name, e.Year)
				nsKey := scanNamespace(strOr(e.Path)) + "|" + ekey
				if ekey != "" {
					if _, ok := keyToID[nsKey]; !ok {
						keyToID[nsKey] = e.ID
					}
				}
			}
			for _, p := range moviePendings {
				pkey := dedupKey(c.LibID, "movie", nil, p.Parsed.Name, p.Parsed.Year)
				if pkey == "" {
					continue
				}
				if id, ok := keyToID[scanNamespace(p.SF.Path)+"|"+pkey]; ok {
					movieDup[p] = id
				}
			}
		}
	}
	if len(seriesPendings) > 0 {
		existing, err := c.Store.LoadLibraryByType(c.Ctx, tx, c.LibID, "series")
		if err == nil {
			keyToID := map[string]int64{}
			looseToTmdb := map[string]map[string]bool{}
			looseToID := map[string]int64{}
			looseYear := map[string]*int{}
			for _, e := range existing {
				ns := scanNamespace(strOr(e.Path))
				ekey := dedupKey(c.LibID, "series", e.Tmdb, e.Name, e.Year)
				if ekey != "" {
					nsKey := ns + "|" + ekey
					if _, ok := keyToID[nsKey]; !ok {
						keyToID[nsKey] = e.ID
					}
				}
				y := 0
				if e.Year != nil {
					y = *e.Year
				}
				lkey := fmt.Sprintf("%s|loose|%d|%s|%d", ns, c.LibID, tmdb.NormalizeNameLoose(e.Name), y)
				tmdbNorm := strings.TrimSpace(strOr(e.Tmdb))
				seen := looseToTmdb[lkey]
				if seen == nil {
					seen = map[string]bool{}
					looseToTmdb[lkey] = seen
				}
				if tmdbNorm != "" {
					seen[tmdbNorm] = true
				}
				if len(seen) > 1 {
					delete(looseToID, lkey)
				} else if _, ok := looseToID[lkey]; !ok {
					looseToID[lkey] = e.ID
					looseYear[lkey] = e.Year
				}
			}
			mergeEnabled, looseEnabled := c.seriesMergeEnabled(tx)
			for _, p := range seriesPendings {
				pns := scanNamespace(p.SF.Path)
				pkey := dedupKey(c.LibID, "series", nil, p.Parsed.Name, p.Parsed.Year)
				if pkey != "" {
					if id, ok := keyToID[pns+"|"+pkey]; ok {
						seriesDup[p] = id
						continue
					}
				}
				if !mergeEnabled || !looseEnabled {
					continue
				}
				y := 0
				if p.Parsed.Year != nil {
					y = *p.Parsed.Year
				}
				lkey := fmt.Sprintf("%s|loose|%d|%s|%d", pns, c.LibID, tmdb.NormalizeNameLoose(p.Parsed.Name), y)
				eid, ok := looseToID[lkey]
				if !ok {
					continue
				}
				if p.Parsed.Year != nil && looseYear[lkey] != nil {
					diff := *p.Parsed.Year - *looseYear[lkey]
					if diff < 0 {
						diff = -diff
					}
					if diff > 1 {
						continue
					}
				}
				seriesDup[p] = eid
			}
		}
	}
	var wonIDs []int64
	var toInsert []*Pending
	for _, p := range toClaim {
		if id, ok := movieDup[p]; ok {
			p.ClaimedID = &id
			wonIDs = append(wonIDs, id)
			continue
		}
		if id, ok := seriesDup[p]; ok {
			p.ClaimedID = &id
			wonIDs = append(wonIDs, id)
			continue
		}
		toInsert = append(toInsert, p)
	}
	if len(toInsert) > 0 {
		// 批17 H12：整批一条多行 INSERT 占位（旧逐条 ClaimGUID）；
		// 赢/输判定与逐条一致，未赢的 processOne 走既有兜底。
		reqs := make([]ClaimRequest, len(toInsert))
		for i, p := range toInsert {
			reqs[i] = ClaimRequest{GUID: p.GUID, ItemType: p.ItemType, Name: p.Parsed.Name, FilePath: p.SF.Path}
		}
		won, err := c.Store.ClaimGUIDs(c.Ctx, tx, c.LibID, reqs)
		if err != nil {
			return err
		}
		assigned := map[string]bool{}
		for _, p := range toInsert {
			// 批内同 guid 只给首个 pending（旧逐条口径：首个赢、
			// 其余走 processOne 冲突兜底）；prepare 已按 SeenGUIDs
			// 去重，此处是防线。
			if assigned[p.GUID] {
				continue
			}
			if id, ok := won[p.GUID]; ok {
				id := id
				p.ClaimedID = &id
				wonIDs = append(wonIDs, id)
				assigned[p.GUID] = true
			}
		}
	}
	if len(wonIDs) > 0 {
		byID, err := c.Store.LoadItemsByIDs(c.Ctx, tx, wonIDs)
		if err != nil {
			return err
		}
		for _, p := range toClaim {
			if p.ClaimedID != nil {
				p.Claimed = byID[*p.ClaimedID]
			}
		}
	}
	return nil
}

// matchRenames 改名识别三层（file_id → content_hash → fingerprint）。
func (c *ScanContext) matchRenames(q pgxQuerier, pendings []*Pending, claimed map[int64]bool) error {
	if err := c.matchRenamesByFileID(q, pendings, claimed); err != nil {
		return err
	}
	if err := c.matchRenamesByContentHash(q, pendings, claimed); err != nil {
		return err
	}
	return c.matchRenamesByFingerprint(q, pendings, claimed)
}

func (c *ScanContext) matchRenamesByFileID(q pgxQuerier, pendings []*Pending, claimed map[int64]bool) error {
	var need []*Pending
	var fids []string
	seenFid := map[string]bool{}
	for _, p := range pendings {
		if p.Item != nil || p.SF.DriveFileID == "" {
			continue
		}
		need = append(need, p)
		if !seenFid[p.SF.DriveFileID] {
			seenFid[p.SF.DriveFileID] = true
			fids = append(fids, p.SF.DriveFileID)
		}
	}
	if len(need) == 0 {
		return nil
	}
	found, err := c.Store.LoadItemsByDriveFileIDs(c.Ctx, q, c.LibID, fids)
	if err != nil {
		return err
	}
	matched := 0
	for _, p := range need {
		var rows []*Item
		for _, r := range found[p.SF.DriveFileID] {
			if claimed[r.ID] {
				continue
			}
			if scanNamespace(strOr(r.FilePath)) != scanNamespace(p.SF.Path) {
				continue
			}
			rows = append(rows, r)
		}
		if len(rows) == 0 {
			continue
		}
		if p.ItemType == "episode" {
			var filtered []*Item
			for _, r := range rows {
				if r.EpisodeNumber != nil && p.Parsed.Episode != nil && *r.EpisodeNumber == *p.Parsed.Episode {
					filtered = append(filtered, r)
				}
			}
			rows = filtered
			if len(rows) != 1 {
				continue
			}
		}
		row := rows[0]
		claimed[row.ID] = true
		if strOr(row.FilePath) == p.SF.Path {
			p.Item = row
			continue
		}
		if holder, err := c.Store.GuidHeldByOther(c.Ctx, q, p.GUID, row.ID); err == nil && holder != nil {
			c.Stats.Inc("rename_collision_skipped", 1)
			continue
		}
		p.Item = row
		p.Renamed = true
		matched++
	}
	if matched > 0 {
		c.Stats.Inc("renamed", int64(matched))
	}
	return nil
}

func (c *ScanContext) matchRenamesByContentHash(q pgxQuerier, pendings []*Pending, claimed map[int64]bool) error {
	matched := 0
	for _, p := range pendings {
		if p.Item != nil || p.SF.ContentHash == "" {
			continue
		}
		rows, err := c.Store.LoadItemsByContentHash(c.Ctx, q, c.LibID, p.SF.ContentHash)
		if err != nil {
			return err
		}
		var candidates []*Item
		for _, r := range rows {
			if claimed[r.ID] {
				continue
			}
			if scanNamespace(strOr(r.FilePath)) != scanNamespace(p.SF.Path) {
				continue
			}
			if p.ItemType == "episode" {
				if r.EpisodeNumber == nil || p.Parsed.Episode == nil || *r.EpisodeNumber != *p.Parsed.Episode {
					continue
				}
			}
			candidates = append(candidates, r)
		}
		if len(candidates) != 1 {
			continue
		}
		row := candidates[0]
		if strOr(row.FilePath) == p.SF.Path {
			p.Item = row
			claimed[row.ID] = true
			continue
		}
		if holder, err := c.Store.GuidHeldByOther(c.Ctx, q, p.GUID, row.ID); err == nil && holder != nil {
			c.Stats.Inc("rename_collision_skipped", 1)
			continue
		}
		claimed[row.ID] = true
		p.Item = row
		p.Renamed = true
		matched++
	}
	if matched > 0 {
		c.Stats.Inc("renamed", int64(matched))
	}
	return nil
}

// matchRenamesByFingerprint 指纹层：同 size + 同解析身份 1:1 才认领。
func (c *ScanContext) matchRenamesByFingerprint(q pgxQuerier, pendings []*Pending, claimed map[int64]bool) error {
	matched := 0
	for _, p := range pendings {
		if p.Item != nil || p.SF.DriveFileID != "" {
			continue
		}
		if p.SF.Size <= 0 {
			continue
		}
		rows, err := c.Store.LoadItemsBySize(c.Ctx, q, c.LibID, p.SF.Size)
		if err != nil {
			return err
		}
		var candidates []*Item
		for _, r := range rows {
			if claimed[r.ID] || strOr(r.FilePath) == p.SF.Path {
				continue
			}
			if scanNamespace(strOr(r.FilePath)) != scanNamespace(p.SF.Path) {
				continue
			}
			if r.ItemType != p.ItemType {
				continue
			}
			title, year := rowScanTitleYear(r)
			if title == "" {
				continue
			}
			if tmdb.NormalizeNameDedup(title) != tmdb.NormalizeNameDedup(p.Parsed.Name) {
				continue
			}
			if p.ItemType == "movie" && year != nil && p.Parsed.Year != nil && *year != *p.Parsed.Year {
				continue
			}
			if p.ItemType == "episode" {
				if r.EpisodeNumber == nil || p.Parsed.Episode == nil || *r.EpisodeNumber != *p.Parsed.Episode {
					continue
				}
				if r.SeasonNumber != nil && p.Parsed.Season != nil && *r.SeasonNumber != *p.Parsed.Season {
					continue
				}
			}
			candidates = append(candidates, r)
		}
		if len(candidates) != 1 {
			continue
		}
		row := candidates[0]
		if holder, err := c.Store.GuidHeldByOther(c.Ctx, q, p.GUID, row.ID); err == nil && holder != nil {
			c.Stats.Inc("rename_collision_skipped", 1)
			continue
		}
		claimed[row.ID] = true
		p.Item = row
		p.Renamed = true
		matched++
	}
	if matched > 0 {
		c.Stats.Inc("renamed", int64(matched))
	}
	return nil
}

// rowScanTitleYear _row_scan_title_year：优先 scan_title/scan_year 列，
// 缺失回落重 parse 旧路径。
func rowScanTitleYear(r *Item) (string, *int) {
	title := strOr(r.ScanTitle)
	var year *int
	if r.ScanYear != nil {
		year = r.ScanYear
	}
	if title != "" && r.ItemType != "movie" {
		return title, nil
	}
	if title != "" && year != nil {
		return title, year
	}
	if strOr(r.FilePath) == "" {
		return title, year
	}
	if r.ItemType == "movie" {
		parsed := ParseMediaFilename(*r.FilePath, "movies")
		if title == "" {
			title = parsed.Name
		}
		if year == nil {
			year = parsed.Year
		}
		return title, year
	}
	// episode：scan_title 存剧名；缺失时从旧路径推导剧名。
	if title == "" {
		parsed := ParseMediaFilename(*r.FilePath, "tvshows")
		sf := scanFileForStoredPath(*r.FilePath)
		title = SeriesNameOf(sf, &parsed)
	}
	return title, year
}
