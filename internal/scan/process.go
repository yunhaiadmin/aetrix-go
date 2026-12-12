package scan

// process.go —— 写库主循环（scanner.py 的 _process_one 移植）。
//
// 每文件：字段落库 → probe 写回 → 侧图 → episode 层级（series/season
// 骨架 + NFO + 隐式 TMDB）→ 顶层 TMDB（series/movie）→ 海报回退 →
// 内封轨重建 → 外挂字幕刷新 → 条目 diff 写回。Python 的每文件
// db.commit() 在批处理里被替换为同事务写回（批末统一提交，语义等价）。

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// L-053 保存点名（固定名、同事务内串行复用：SAVEPOINT 同名建新
// 点遮蔽旧点，RELEASE / ROLLBACK TO 总作用于最近一个；三处 guid
// 写点串行执行、不嵌套，配对使用即安全）。
const (
	spSeriesInsert  = "sp_l053_series_ins"
	spSeasonInsert  = "sp_l053_season_ins"
	spEpisodeUpdate = "sp_l053_ep_upd"
)

// beginSavepoint / releaseSavepoint / rollbackToSavepoint 保存点
// 三件套（L-053：Postgres 里语句一撞 23505 整个事务即死，事后
// 重查必报 "current transaction is aborted"；想在同一事务里
// 恢复，必须先建保存点、撞了回滚到保存点）。
func beginSavepoint(ctx context.Context, tx pgx.Tx, name string) error {
	_, err := tx.Exec(ctx, "SAVEPOINT "+name)
	return err
}

func releaseSavepoint(ctx context.Context, tx pgx.Tx, name string) error {
	_, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+name)
	return err
}

func rollbackToSavepoint(ctx context.Context, tx pgx.Tx, name string) error {
	_, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+name)
	return err
}

// processOne 处理一个 pending（批事务内）。
func (c *ScanContext) processOne(tx pgx.Tx, p *Pending) error {
	sf := p.SF
	var item *Item
	isNew := false
	if p.Item != nil {
		item = p.Item
	} else if p.Claimed != nil {
		item = p.Claimed
		isNew = true
		c.Stats.Inc("added", 1)
	} else {
		row, err := c.Store.LoadItemByGUID(c.Ctx, tx, p.GUID)
		if err != nil {
			return err
		}
		if row != nil {
			item = row
			c.Stats.Inc("conflict_taken_over", 1)
		} else {
			c.Stats.Inc("conflict_skipped", 1)
			return nil
		}
	}
	orig := *item
	if !isNew {
		c.Stats.Inc("updated", 1)
		if item.DeletedAt != nil {
			item.DeletedAt = nil
			c.Stats.Inc("resurrected", 1)
		}
	}
	probeData := p.ProbeData
	if probeData != nil {
		c.Stats.Inc("probed", 1)
	}
	// ---- 基础字段 ----
	item.ItemType = p.ItemType
	item.Name = p.Parsed.Name
	item.OriginalTitle = strPtr(p.Parsed.Name)
	item.SortName = strPtr(MakeSortName(c.Cfg, p.Parsed.Name))
	item.ProductionYear = p.Parsed.Year
	scanTitle := p.Parsed.Name
	if p.ItemType == "episode" && p.SeriesName != "" {
		scanTitle = p.SeriesName
	}
	if scanTitle == "" {
		item.ScanTitle = nil
	} else {
		item.ScanTitle = &scanTitle
	}
	item.ScanYear = p.Parsed.Year
	item.FilePath = strPtr(sf.Path)
	// 改名 guid 防线。
	if p.Renamed {
		holder, err := c.Store.GuidHeldByOther(c.Ctx, tx, p.GUID, item.ID)
		if err != nil {
			return err
		}
		if holder != nil {
			h, err := c.Store.LoadItemByID(c.Ctx, tx, *holder)
			if err != nil {
				return err
			}
			if h != nil && h.DeletedAt == nil {
				item = h
				orig = *h
				isNew = false
				c.Stats.Inc("rename_collision_rerouted", 1)
			} else {
				c.Stats.Inc("conflict_skipped", 1)
				return nil
			}
		} else {
			item.GUID = p.GUID
			c.Stats.Inc("renamed_updated", 1)
		}
	}
	fid := sf.DriveFileID
	if fid != "" {
		item.DriveFileID = &fid
		item.ProviderFileID = &fid
	}
	if sf.SourceRowID != nil {
		item.SourceID = sf.SourceRowID
	}
	ApplyScanIdentity(item, sf)
	container := sf.Container
	if container == "" {
		container = strings.TrimPrefix(strings.ToLower(path.Ext(sf.Name)), ".")
	}
	item.Container = &container
	if p.FileFingerprint != "" {
		item.FileFingerprint = &p.FileFingerprint
	}
	ApplyEnrichStatus(item, sf, isNew, p.Layered, p.ItemType, &c.EnrichFlips, ScanHasMetadata(item, p))
	if platforms := DetectPlatforms(sf.Path); len(platforms) > 0 {
		item.Platforms = strPtr(strings.Join(platforms, ","))
	}
	// ---- probe 写回 ----
	if probeData != nil {
		applyProbe(item, probeData, sf)
	} else if p.ProbeDeferred {
		item.ProbeStatus = strPtr("pending")
		sizeChanged := orig.Size == nil || *orig.Size != sf.Size
		if isNew || sizeChanged {
			item.ProbePriority = intPtrV(100)
		} else {
			item.ProbePriority = intPtrV(0)
		}
		item.ProbeAttempts = intPtrV(0)
		item.ProbeNextRetryAt = nil
		c.Stats.Inc("probe_queued", 1)
	} else if strOr(item.ProbeStatus) != "done" && !NeedsProbe(&orig, sf.Path, &sf.Size) {
		item.ProbeStatus = strPtr("done")
	}
	// ---- 侧图 ----
	if p.SidePoster != nil {
		item.PosterPath = p.SidePoster
	}
	if p.SideFanart != nil {
		item.BackdropPath = p.SideFanart
	}
	// ---- episode 层级 / 顶层 TMDB ----
	var seasonItem *Item
	if p.ItemType == "episode" {
		season, err := c.processEpisode(tx, p, item)
		if err != nil {
			return err
		}
		seasonItem = season
	} else if p.ItemType == "series" || p.ItemType == "movie" {
		if err := c.processTopLevelTmdb(tx, p, item); err != nil {
			return err
		}
	}
	// ---- episode 海报回退 ----
	if p.ItemType == "episode" {
		series := c.SeriesItems[p.SeriesGUID]
		for _, cand := range []*Item{seasonItem, series} {
			if cand == nil {
				continue
			}
			if strOr(item.PosterPath) == "" && strOr(item.PrimaryImageURL) == "" {
				if strOr(cand.PosterPath) != "" || strOr(cand.PrimaryImageURL) != "" {
					item.PosterPath = cand.PosterPath
					item.PrimaryImageURL = cand.PrimaryImageURL
				}
			}
			if strOr(item.BackdropPath) == "" && strOr(item.BackdropImageURL) == "" {
				if strOr(cand.BackdropPath) != "" || strOr(cand.BackdropImageURL) != "" {
					item.BackdropPath = cand.BackdropPath
					item.BackdropImageURL = cand.BackdropImageURL
				}
			}
			break
		}
	}
	// ---- 条目写回 ----
	if p.ItemType != "episode" {
		// episode 已在 processEpisode 内按 series 内存态算过。
		applyIdentityFlags(item, nil)
	}
	// L-053：改名写回（guid 在 diff 里）走保存点。Postgres 里
	// 语句一撞 23505 整个事务即死，事后重查必报 "current
	// transaction is aborted"——L-051 的事后收尾在真库根本跑
	// 不通（只在不模拟事务中止的 fake 里绿过）；父行 INSERT
	// 的同款守卫同理（2026-12-03 03:00 波 14 例全是季行
	// INSERT 撞键后守卫重查死在已中止事务里）。先建保存点，
	// 撞了回滚到保存点、事务复活，再走 L-051 收尾。
	rewriteGUID := p.Renamed && item.GUID != orig.GUID
	if rewriteGUID {
		if serr := beginSavepoint(c.Ctx, tx, spEpisodeUpdate); serr != nil {
			return fmt.Errorf("stmt=episode-diff: %w", serr)
		}
	}
	if err := c.Store.UpdateItemDiff(c.Ctx, tx, &orig, item); err != nil {
		if rewriteGUID {
			// 回滚到保存点：只撤销本次 UPDATE，事务复活，
			// 后续重查与同批其余 pending 照常进行。
			_ = rollbackToSavepoint(c.Ctx, tx, spEpisodeUpdate)
		}
		if p.Renamed && IsUniqueViolation(err) {
			// L-051：改名 guid 写回撞唯一键——并发写入方在
			// GuidHeldByOther 检查与本 UPDATE 之间提交了同 guid
			// 行（#53 只设防了剧集父行/季行 INSERT，本处是第三处
			// guid 写点）。按同款口径重查收尾，不得中止来源枚举。
			// （串行扫描波里无并发写入方、到不了这里；保存点
			// 是为它一旦发生时收尾真能跑通。）
			skip, herr := c.handleRenameGUIDConflict(tx, p, item)
			if herr != nil {
				return fmt.Errorf("stmt=episode-diff: %w", herr)
			}
			if skip {
				return nil
			}
		}
		return fmt.Errorf("stmt=episode-diff: %w", err)
	}
	if rewriteGUID {
		// RELEASE 只是提前释放保存点（提交时自动释放），
		// 失败不影响已写回的数据，不中止本批。
		_ = releaseSavepoint(c.Ctx, tx, spEpisodeUpdate)
	}
	// ---- 占位行转正（2026-12-09 日历 W5，方案 §5.5 建后合并）----
	// 本集刚入库为真实行：同（series，季，集，库）的占位行合并
	// 进来（merged+软删），占位行的 premiere_date/tmdb_id 缺失
	// 时补给真实行。列尚未建回时（首版部署窗口）42703 只记
	// 日志不挡扫描，janitor 对账下一轮接上。
	if item.ItemType == "episode" && item.ID != 0 {
		if _, err := c.Store.MergeAnnouncedInto(c.Ctx, tx, item.ID); err != nil {
			if IsUndefinedColumn(err) {
				slog.Warn("scan: 占位行转正跳过，is_announced 列未建回", "item_id", item.ID)
			} else {
				return fmt.Errorf("stmt=announced-merge: %w", err)
			}
		}
	}
	// ---- 内封轨重建（probe 非空才动） ----
	if probeData != nil && item.ID != 0 {
		if err := c.rebuildInternalStreams(tx, item.ID, probeData); err != nil {
			return err
		}
	}
	// ---- 外挂字幕刷新 ----
	if item.ID != 0 {
		dbPaths := c.ExtSubtitles[item.ID]
		if extSubtitlesNeedRefresh(p.SideExternal, dbPaths) {
			// stream_index 基准复刻 Python 的会话可见性：其 max() 查询
			// 看不见本轮刚 add 的内封轨（autoflush 关）——本轮重建过
			// 内封轨时基准恒 0；没重建时基准 = 既有内封轨最大 index。
			extBase := 0
			if probeData == nil {
				m, err := c.Store.MaxEmbeddedStreamIndex(c.Ctx, tx, item.ID)
				if err != nil {
					return err
				}
				extBase = m
			}
			if err := c.refreshExternalSubtitles(tx, item.ID, p.SideExternal, extBase); err != nil {
				return err
			}
		}
	}
	// 新文件 drive_share.note_new_file 钩子未移植（见规格偏差 D-S4）。
	return nil
}

// handleRenameGUIDConflict L-051：改名 guid UPDATE 撞唯一键后的
// 收尾（季行/剧集父行 InsertItem 撞键复用/跳过同款口径）。
// 检查与 UPDATE 之间的 TOCTOU 窗口内，并发写入方提交了同 guid
// 行，UPDATE 撞 23505。重查持有者：
//   - 持有者是活行：它已代表本文件（同 guid 即同路径），跳过本
//     文件写回（rename_collision_skipped），不中止来源枚举。
//     事后改道已不可行：本文件字段已按旧行算好落在本对象上，
//     无法再原样搬到持有者行；且持有者行由并发方负责写回，
//     下轮扫描会把本文件当已知行正常对齐，无数据丢失。
//   - 持有者软删：同 processOne 改名前置分支口径，跳过。
//   - 查无持有者：不应发生（23505 必有活行持有），返回 false
//     让调用方原错上抛，emitBatchOnce 的定位包装会带上 culprit。
func (c *ScanContext) handleRenameGUIDConflict(tx pgx.Tx, p *Pending, item *Item) (bool, error) {
	holder, err := c.Store.GuidHeldByOther(c.Ctx, tx, p.GUID, item.ID)
	if err != nil {
		return false, err
	}
	if holder == nil {
		return false, nil
	}
	h, err := c.Store.LoadItemByID(c.Ctx, tx, *holder)
	if err != nil {
		return false, err
	}
	if h == nil {
		return false, nil
	}
	slog.Info("scan: 改名 guid 写回撞唯一键，跳过本文件（并发先建行已占位）",
		"guid", p.GUID, "path", p.SF.Path, "item_id", item.ID,
		"holder_id", *holder, "holder_deleted", h.DeletedAt != nil,
		"library_id", c.LibID)
	c.Stats.Inc("rename_collision_skipped", 1)
	return true, nil
}

// insertParentRowGuarded L-053：父行（series/season 骨架行）插入
// 的防撞包装。生产实证（2026-12-03 03:00 波）：合并后重复剧集行
// 令 root 系列下无季、子行下有季是常态——季行 INSERT 的 guid
// 在另一 series_id 下早已存在，INSERT 必撞 23505；而旧守卫在
// 撞键后于同一（已中止）事务里重查，必报 "current transaction
// is aborted"，守卫等于没有。两层设防：
//  1. 先按 guid 预查：行已存在直接复用，不发 INSERT（串行扫描
//     下撞键行必已提交，预查即命中；含软删行，与旧守卫同口径）。
//  2. 预查未命中才 INSERT，并以保存点兜底并发插入方：23505 →
//     回滚到保存点（事务复活）→ 重查复用；重查无行才原错上抛。
//
// 任何情况下不得把 23505 抛回 emitBatch 中止来源枚举。
// 返回 (行, 是否本次插入, 错误)；stmtTag 用于语句级定位包装，
// logKind 用于日志（"剧集父行" / "季行"）。
func (c *ScanContext) insertParentRowGuarded(tx pgx.Tx, it *Item, spName, stmtTag, logKind string) (*Item, bool, error) {
	if row, err := c.Store.LoadItemByGUID(c.Ctx, tx, it.GUID); err != nil {
		return nil, false, fmt.Errorf("%s: %w", stmtTag, err)
	} else if row != nil {
		slog.Info("scan: "+logKind+" guid 已存在，复用既有行",
			"guid", it.GUID, "row_id", row.ID, "library_id", c.LibID)
		c.Stats.Inc("guid_collision_reused", 1)
		return row, false, nil
	}
	if err := beginSavepoint(c.Ctx, tx, spName); err != nil {
		return nil, false, fmt.Errorf("%s: %w", stmtTag, err)
	}
	if _, err := c.Store.InsertItem(c.Ctx, tx, it); err != nil {
		if IsUniqueViolation(err) {
			// 回滚到保存点：只撤销本次 INSERT，事务复活后重查。
			_ = rollbackToSavepoint(c.Ctx, tx, spName)
			// 剧集父行沿用 L-048 的原日志文本（台账 grep 口径）。
			slog.Info("scan: "+logKind+"撞唯一键，复用并发先建行",
				"guid", it.GUID, "library_id", c.LibID)
			row, lerr := c.Store.LoadItemByGUID(c.Ctx, tx, it.GUID)
			if lerr != nil || row == nil {
				return nil, false, fmt.Errorf("%s: %w", stmtTag, err)
			}
			c.Stats.Inc("guid_collision_reused", 1)
			return row, false, nil
		}
		_ = rollbackToSavepoint(c.Ctx, tx, spName)
		return nil, false, fmt.Errorf("%s: %w", stmtTag, err)
	}
	// RELEASE 只是提前释放保存点（提交时自动释放），失败不影响
	// 已插入的行，不中止本批。
	_ = releaseSavepoint(c.Ctx, tx, spName)
	return it, true, nil
}

// applyProbe probe 结果写回条目字段。
func applyProbe(item *Item, info *probe.ProbeInfo, sf *ScanFile) {
	if info.Size > 0 {
		item.Size = int64PtrV(info.Size)
	} else if item.Size == nil {
		item.Size = int64PtrV(sf.Size)
	}
	item.DurationTicks = int64PtrV(info.DurationTicks)
	item.Bitrate = int64PtrV(info.Bitrate)
	item.Width = intPtrV(info.Width)
	item.Height = intPtrV(info.Height)
	item.VideoCodec = strPtr(info.VideoCodec)
	item.AudioCodec = strPtr(info.AudioCodec)
	// 语言串恒写（探不到为空串，与 Python 落库一致，不留 NULL）。
	item.AudioLanguages = &info.AudioLanguages
	item.SubtitleLanguages = &info.SubtitleLanguages
	if info.MoovPosition != "" {
		item.MoovPosition = strPtr(info.MoovPosition)
	}
	now := time.Now()
	item.LastProbedAt = &now
	if info.Degraded {
		item.ProbeStatus = strPtr("degraded")
	} else {
		item.ProbeStatus = strPtr("done")
	}
	item.ProbeAttempts = intPtrV(0)
	item.ProbeNextRetryAt = nil
}

// processEpisode episode 分支：series/season 骨架 + NFO + 集名。
// 返回 season 行（海报回退用）。
func (c *ScanContext) processEpisode(tx pgx.Tx, p *Pending, item *Item) (*Item, error) {
	sf := p.SF
	seasonNo := 1
	if p.Parsed.Season != nil {
		seasonNo = *p.Parsed.Season
	}
	var seriesNfo, seasonNfo, epNfo *NfoData
	if nw := p.nfoForWrite(); nw != nil {
		seriesNfo = nw.Series
		seasonNfo = nw.Season
		epNfo = nw.Data
	}
	series := c.SeriesItems[p.SeriesGUID]
	if series == nil {
		var nfoTmdb *string
		if seriesNfo != nil && seriesNfo.TmdbID != "" {
			nfoTmdb = &seriesNfo.TmdbID
		}
		dupIDs, err := c.Store.FindDuplicateSeries(c.Ctx, tx, c.LibID, strOr(nfoTmdb), p.SeriesName, p.Parsed.Year)
		if err != nil {
			return nil, err
		}
		ns := scanNamespace(sf.Path)
		for _, dupID := range dupIDs {
			row, err := c.Store.LoadItemByID(c.Ctx, tx, dupID)
			if err != nil {
				return nil, err
			}
			if row == nil {
				continue
			}
			dns := "shared"
			if row.FilePath != nil {
				dns = scanNamespace(*row.FilePath)
			}
			if dns != ns {
				continue
			}
			series = row
			break
		}
		if series != nil {
			c.SeriesItems[p.SeriesGUID] = series
			c.rememberSeriesOrig(series)
		}
	}
	if series == nil {
		series = &Item{
			GUID: p.SeriesGUID, LibraryID: c.LibID, ItemType: "series",
			Name: p.SeriesName, SortName: strPtr(MakeSortName(c.Cfg, p.SeriesName)),
			ProductionYear: p.Parsed.Year,
			Platforms:      strPtr(strOr(item.Platforms)),
			DateAdded:      timePtr(time.Now()),
			ProbeStatus:    strPtr("done"),
			EnrichStatus:   strPtr(EnrichPending),
		}
		row, inserted, err := c.insertParentRowGuarded(tx, series, spSeriesInsert, "stmt=series-insert", "剧集父行")
		if err != nil {
			return nil, err
		}
		series = row
		if inserted {
			c.NewSeriesIDs[series.ID] = true
		}
		c.SeriesItems[p.SeriesGUID] = series
		c.rememberSeriesOrig(series)
	}
	if series.MergedIntoID != nil {
		root, err := c.Store.ResolveMergedRoot(c.Ctx, tx, series)
		if err != nil {
			return nil, err
		}
		if root != nil && root.ID != series.ID {
			series = root
			c.SeriesItems[p.SeriesGUID] = series
			c.rememberSeriesOrig(series)
		}
	}
	if p.SeriesName != "" && strOr(series.TmdbID) == "" {
		series.Name = p.SeriesName
		series.SortName = strPtr(MakeSortName(c.Cfg, p.SeriesName))
	}
	_, rejected := c.applyImplicitSeriesTmdb(tx, series, p.SeriesGUID)
	if _, searched := c.SeriesTmdbSearched[p.SeriesGUID]; searched {
		if strOr(series.TmdbID) == "" && series.LastScrapedAt == nil && !rejected {
			now := time.Now()
			series.LastScrapedAt = &now
		}
	}
	if seriesNfo != nil {
		if seriesNfo.TmdbID != "" && strOr(series.PosterPath) == "" && strOr(series.PrimaryImageURL) == "" {
			if details := c.NfoSeriesDetails[p.SeriesGUID]; details != nil && !rejected {
				ApplyImages(series, details, c.tmdbImageBase())
			}
		}
		ApplyNFO(series, seriesNfo, "series")
		if series.ID != 0 {
			ApplyNFOCast(c.Ctx, c.Store, tx, series, seriesNfo.Actors)
		}
		c.Stats.Inc("nfo", 1)
		if details := c.NfoSeriesDetails[p.SeriesGUID]; details != nil {
			ApplyScanCast(c.Ctx, c.Store, tx, series, details, c.tmdbImageBase())
		}
	}
	// series 写回（写前按 identity_gate 钩子口径重算身份物化两列）。
	applyIdentityFlags(series, nil)
	if orig, ok := c.seriesOrig[series.ID]; ok {
		if err := c.Store.UpdateItemDiff(c.Ctx, tx, orig, series); err != nil {
			return nil, fmt.Errorf("stmt=series-diff: %w", err)
		}
		c.rememberSeriesOrig(series)
	}
	season, err := c.ensureSeasonRow(tx, series, seasonNo, p.SeasonGUID)
	if err != nil {
		return nil, err
	}
	applyIdentityFlags(season, series)
	if seasonNfo != nil {
		seasonOrig := *season
		ApplyNFO(season, seasonNfo, "season")
		if err := c.Store.UpdateItemDiff(c.Ctx, tx, &seasonOrig, season); err != nil {
			return nil, fmt.Errorf("stmt=season-diff: %w", err)
		}
	}
	item.ParentID = &season.ID
	item.SeriesID = &series.ID
	item.SeasonNumber = intPtrV(seasonNo)
	item.EpisodeNumber = p.Parsed.Episode
	// 集名。
	epTitle := ""
	if epNfo != nil {
		epTitle = epNfo.Title
	}
	switch {
	case epTitle != "":
		item.Name = EpisodeDisplayName(epTitle, &seasonNo, p.Parsed.Episode)
	case p.Parsed.Episode != nil:
		item.Name = fmt.Sprintf("第 %d 集", *p.Parsed.Episode)
	default:
		base := p.Parsed.Name
		if base == "" || IsSeasonLikeName(base) {
			if p.SeriesName != "" {
				base = p.SeriesName
			} else {
				base = series.Name
			}
		}
		item.Name = EpisodeDisplayName(base, &seasonNo, p.Parsed.Episode)
	}
	// 集的 sort_name 用剧名（Python 口径：pending.sort_name 按剧名算），
	// 不是集名拼音。
	item.SortName = strPtr(MakeSortName(c.Cfg, series.Name))
	if epNfo != nil {
		ApplyNFO(item, epNfo, "episode")
		c.Stats.Inc("nfo", 1)
	}
	// 集的身份物化两列在全部字段落定后、随 processOne 的写回一并
	// 落库（identity_gate 钩子口径，series 读内存态）。
	applyIdentityFlags(item, series)
	return season, nil
}

// applyImplicitSeriesTmdb _apply_implicit_series_tmdb。
func (c *ScanContext) applyImplicitSeriesTmdb(tx pgx.Tx, series *Item, seriesGUID string) (bool, bool) {
	res, ok := c.SeriesTmdbResults[seriesGUID]
	if !ok || strOr(series.TmdbID) != "" {
		return false, false
	}
	if series.ManualUnbound != nil && *series.ManualUnbound {
		return false, false
	}
	hit, details := res.Hit, res.Details
	if hit == nil {
		if details != nil {
			ApplyDetails(series, details, TextFillOnly(c.Ctx, c.Store, tx))
			ApplyScanCast(c.Ctx, c.Store, tx, series, details, c.tmdbImageBase())
		}
		return false, false
	}
	check := details
	if check == nil {
		check = hit
	}
	if rej := BindingRejectReason(check, "series", series.ProductionYear); rej != "" {
		return false, true
	}
	ApplyHit(series, hit, "series", c.tmdbImageBase(), TextFillOnly(c.Ctx, c.Store, tx))
	c.Stats.Inc("scraped", 1)
	if details != nil {
		ApplyDetails(series, details, TextFillOnly(c.Ctx, c.Store, tx))
		ApplyScanCast(c.Ctx, c.Store, tx, series, details, c.tmdbImageBase())
	}
	return true, false
}

// processTopLevelTmdb series/movie 顶层 TMDB + NFO 分支。
func (c *ScanContext) processTopLevelTmdb(tx pgx.Tx, p *Pending, item *Item) error {
	kind := p.ItemType
	var nfoData *NfoData
	if nw := p.nfoForWrite(); nw != nil {
		nfoData = nw.Data
	}
	needsRepair := item.RepairRequestedAt != nil
	fillOnly := TextFillOnly(c.Ctx, c.Store, tx)
	base := c.tmdbImageBase()
	if nfoData != nil && nfoData.TmdbID != "" {
		// NFO 优先支。
		if nfoData.ImdbID == "" && (needsRepair || strOr(item.ImdbID) == "" || strOr(item.Aliases) == "") {
			if p.TmdbDetails != nil {
				ApplyDetails(item, p.TmdbDetails, fillOnly)
			}
		}
		if needsRepair || (strOr(item.PosterPath) == "" && strOr(item.PrimaryImageURL) == "") {
			if p.TmdbDetails != nil {
				ApplyImages(item, p.TmdbDetails, base)
			}
		}
		ApplyNFO(item, nfoData, kind)
		if item.ID != 0 {
			ApplyNFOCast(c.Ctx, c.Store, tx, item, nfoData.Actors)
		}
		c.Stats.Inc("nfo", 1)
		if needsRepair {
			item.RepairRequestedAt = nil
			c.Stats.Inc("repaired", 1)
		}
	} else if nfoData != nil || needsRepair || (item != nil && ShouldScrape(item, c.Snap.ScrapePolicy, c.Now)) {
		if needsRepair || ShouldScrape(item, c.Snap.ScrapePolicy, c.Now) {
			hit := p.TmdbHit
			if hit != nil {
				if rej := BindingRejectReason(hit, kind, item.ProductionYear); rej != "" {
					hit = nil
				}
			}
			if hit != nil {
				ApplyHit(item, hit, kind, base, fillOnly)
				c.Stats.Inc("scraped", 1)
			}
		}
		if nfoData != nil {
			ApplyNFO(item, nfoData, kind)
			if item.ID != 0 {
				ApplyNFOCast(c.Ctx, c.Store, tx, item, nfoData.Actors)
			}
			c.Stats.Inc("nfo", 1)
		}
	} else if nfoData != nil {
		ApplyNFO(item, nfoData, kind)
		c.Stats.Inc("nfo", 1)
	}
	// 补详情支。
	if strOr(item.TmdbID) != "" && (needsRepair || strOr(item.ImdbID) == "" || strOr(item.Aliases) == "") {
		if p.TmdbDetails != nil {
			if !needsRepair || ApplyImages(item, p.TmdbDetails, base) {
				ApplyDetails(item, p.TmdbDetails, fillOnly)
			}
		}
		if needsRepair {
			item.RepairRequestedAt = nil
			c.Stats.Inc("repaired", 1)
		}
	}
	ApplyScanCast(c.Ctx, c.Store, tx, item, p.TmdbDetails, base)
	return nil
}

// ensureSeasonRow _ensure_season_row。
func (c *ScanContext) ensureSeasonRow(tx pgx.Tx, series *Item, seasonNo int, seasonGUIDHint string) (*Item, error) {
	key := seasonKey{series.ID, seasonNo}
	visible := func(it *Item) bool {
		return it != nil && it.DeletedAt == nil && it.MergedIntoID == nil
	}
	if it := c.SeasonBySeries[key]; visible(it) {
		return it, nil
	}
	if it := c.SeasonItems[seasonGUIDHint]; visible(it) {
		if it.SeriesID != nil && *it.SeriesID == series.ID && it.SeasonNumber != nil && *it.SeasonNumber == seasonNo {
			c.SeasonBySeries[key] = it
			return it, nil
		}
	}
	var season *Item
	if !c.NewSeriesIDs[series.ID] {
		row, err := c.Store.LoadSeasonBySeriesNo(c.Ctx, tx, series.ID, seasonNo)
		if err != nil {
			return nil, err
		}
		season = row
	}
	if season == nil {
		season = &Item{
			GUID: seasonGUIDHint, LibraryID: c.LibID, ItemType: "season",
			Name:         fmt.Sprintf("第 %d 季", seasonNo),
			ParentID:     &series.ID,
			SeriesID:     &series.ID,
			SeasonNumber: intPtrV(seasonNo),
			DateAdded:    timePtr(time.Now()),
			ProbeStatus:  strPtr("done"),
			EnrichStatus: strPtr(EnrichPending),
		}
		row, _, err := c.insertParentRowGuarded(tx, season, spSeasonInsert, "stmt=season-insert", "季行")
		if err != nil {
			return nil, err
		}
		season = row
	}
	c.SeasonBySeries[key] = season
	c.SeasonItems[seasonGUIDHint] = season
	return season, nil
}

// rebuildInternalStreams 内封轨重建（删旧内封 + 按 probe 流表重建）。
func (c *ScanContext) rebuildInternalStreams(tx pgx.Tx, itemID int64, info *probe.ProbeInfo) error {
	if err := c.Store.DeleteInternalStreams(c.Ctx, tx, itemID); err != nil {
		return err
	}
	var rows []StreamRow
	for _, s := range info.Streams {
		rows = append(rows, streamInfoToRow(s))
	}
	if len(rows) > 0 {
		return c.Store.InsertStreams(c.Ctx, tx, itemID, rows)
	}
	return nil
}

// streamInfoToRow probe.StreamInfo → StreamRow（_PROBE_STREAM_COLS 口径）。
func streamInfoToRow(s probe.StreamInfo) StreamRow {
	lang := s.Language
	row := StreamRow{
		StreamIndex:    s.StreamIndex,
		StreamType:     s.StreamType,
		Codec:          s.Codec,
		Language:       &lang,
		DisplayTitle:   sanitizeStreamStr(s.DisplayTitle),
		Title:          sanitizeStreamStr(s.Title),
		Channels:       s.Channels,
		VideoRange:     s.VideoRange,
		Profile:        s.Profile,
		PixelFormat:    s.PixelFormat,
		AspectRatio:    s.AspectRatio,
		BitDepth:       s.BitDepth,
		SampleRate:     s.SampleRate,
		ChannelLayout:  s.ChannelLayout,
		SampleFormat:   s.SampleFormat,
		CodecTag:       sanitizeStreamStr(s.CodecTag),
		ColorPrimaries: sanitizeStreamStr(s.ColorPrimaries),
		ColorSpace:     sanitizeStreamStr(s.ColorSpace),
		ColorTransfer:  sanitizeStreamStr(s.ColorTransfer),
		DvVersionMajor: s.DvVersionMajor,
		DvVersionMinor: s.DvVersionMinor,
		DvProfile:      s.DvProfile,
		DvLevel:        s.DvLevel,
		DvRpuPresent:   s.DvRpuPresent,
		DvElPresent:    s.DvElPresent,
		DvBlPresent:    s.DvBlPresent,
		DvBlCompatID:   s.DvBlCompatID,
		Hdr10Plus:      s.Hdr10Plus,
	}
	// Python 落库 bit_rate 恒有值（探不到为 0），不留 NULL。
	row.BitRate = int64PtrV(s.BitRate)
	// level 列是 varchar（存 "40" 这类原始串），与 Python 一致直传。
	row.Level = s.Level
	// frame_rate 列是 varchar，存 ffprobe 原始分数串（"25/1"），
	// 与 Python 落库一致，不转 float。
	row.FrameRate = s.FrameRate
	return row
}

func sanitizeStreamStr(s *string) *string {
	if s == nil {
		return nil
	}
	v := strings.ReplaceAll(*s, "\x00", "")
	return &v
}

// refreshExternalSubtitles 外挂字幕删旧重建（index 基准由调用点按
// Python 会话可见性语义算好传入）。
func (c *ScanContext) refreshExternalSubtitles(tx pgx.Tx, itemID int64, external []SubRef, next int) error {
	if err := c.Store.DeleteExternalStreams(c.Ctx, tx, itemID); err != nil {
		return err
	}
	if len(external) == 0 {
		return nil
	}
	var rows []StreamRow
	for i, sub := range external {
		ext := strings.TrimPrefix(strings.ToLower(path.Ext(sub.Path)), ".")
		rows = append(rows, StreamRow{
			StreamIndex:  next + i + 1,
			StreamType:   "Subtitle",
			Codec:        strPtr(ext),
			Language:     strPtr(sub.Lang),
			DisplayTitle: strPtr(path.Base(sub.Path)),
			IsDefault:    i == 0,
			IsExternal:   true,
			ExternalPath: strPtr(sub.Path),
		})
	}
	return c.Store.InsertStreams(c.Ctx, tx, itemID, rows)
}

// tmdbImageBase 本轮 TMDB 图片基址。
func (c *ScanContext) tmdbImageBase() string {
	if c.TMDB != nil {
		return c.TMDB.ImageBase()
	}
	return "https://image.tmdb.org/t/p"
}
