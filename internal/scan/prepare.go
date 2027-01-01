package scan

// prepare.go —— 扫描上下文、预处理与批处理（scanner.py 的 _ScanContext /
// _Pending / _prepare_and_prefetch / _iter_prepared / 改名识别三层移植）。
//
// 批处理事务口径：每批一个 tx，claim+process+目录状态/快照写回同事务
// 提交；唯一键冲突整批重走一次（第二次仍撞 = 真重复数据，报错）；
// PG 死锁 40P01 抖动重试 3 次；重试时 seen_guids 精确回退本批新增。
// IO（probe/侧图/NFO/TMDB）走 errgroup 有界扇出，与 Python 线程池
// future 的结果等价（prepare 内同步收齐）。

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// ParsedName 是 parse_media_filename 的产出（parse.go 的 Parsed）。
type tmdbResult struct {
	Hit     map[string]any
	Details map[string]any
}

// Pending 对应 scanner._Pending（一个待写库文件）。
// nfoForWrite 写库路径可见的 NFO 结果。Python 的预取回收循环对
// layered pending 整段跳过（pending.nfo_data 恒 None），写库路径
// 因此看不到 NFO——分层下 NFO/TMDB 全部推迟给 enrich 工人。
// 本助手复刻该门：Layered 时返回 nil。
func (p *Pending) nfoForWrite() *NfoWork {
	if p.Layered {
		return nil
	}
	return p.Nfo
}

type Pending struct {
	SF        *ScanFile
	GUID      string
	Parsed    Parsed
	ItemType  string
	Item      *Item // 已存在行（_load_items 命中）
	ClaimedID *int64
	Claimed   *Item
	IsNew     bool
	Renamed   bool

	Skipped     bool
	FastSkipped bool
	Layered     bool
	LayeredFast bool

	ProbeDeferred bool
	ProbeData     *probe.ProbeInfo
	SidePoster    *string
	SideFanart    *string
	SideExternal  []SubRef
	Nfo           *NfoWork
	TmdbHit       map[string]any
	TmdbDetails   map[string]any

	FileFingerprint string
	DirKey          string

	SeriesGUID string
	SeasonGUID string
	SeriesName string

	MultiEpisode  bool
	MasterPending *Pending
}

// SubRef 是一条外挂字幕 (lang, path)。
type SubRef struct {
	Lang string
	Path string
}

// NfoWork 是 _nfo_work 的产出。
type NfoWork struct {
	Data   *NfoData // 条目自身 NFO
	Series *NfoData // tvshow.nfo（episode 时）
	Season *NfoData // season NFO（episode 时）
	Ep     *NfoData // 单集 NFO（episode 时）
}

// ScanContext 对应 scanner._ScanContext（一轮扫描内跨批复用）。
type ScanContext struct {
	Ctx   context.Context
	Store *Store
	Pool  *pgxpool.Pool
	Snap  *Snapshot
	Lib   *Library
	LibID int64
	Stats *ScanStats
	Cfg   Config

	SeenGUIDs map[string]bool

	mu            sync.Mutex
	dirCache      map[string][]MountEntry
	mountDirCache map[string][]MountEntry
	DirListFailed map[string]bool

	SeriesItems    map[string]*Item
	SeasonItems    map[string]*Item
	SeasonBySeries map[seasonKey]*Item
	NewSeriesIDs   map[int64]bool
	seriesOrig     map[int64]*Item // series 行的写回基线（diff 用）

	DirFingerprints map[string]string
	DirtyDirs       map[string]string
	DirtySchedule   map[string]DirStateWrite
	DirDecisions    map[string]string

	SnapshotResolved map[string]int64
	SnapshotStates   map[string]SnapState
	SnapshotCounts   map[string]int
	DirtySnapshots   map[string]SnapWrite
	snapRowsLoaded   bool
	snapRows         []LibrarySourceRow

	NfoCache           map[string]*NfoData
	NfoMiss            map[string]bool
	NfoSeriesDetails   map[string]map[string]any
	NfoSeriesImaged    map[string]bool
	SeriesTmdbResults  map[string]tmdbResult
	SeriesTmdbSearched map[string]bool

	ExtSubtitles map[int64]map[string]bool
	EnrichFlips  []Flip

	Mounts    map[int64]*StorageMount
	Providers map[int64]Provider

	TMDB *TmdbRunner
	Now  time.Time

	// ProbeCfg 是 inline probe 用的 probe 工人配置（由 Scanner 注入）。
	ProbeCfg probe.Config
}

type seasonKey struct {
	SeriesID int64
	SeasonNo int
}

// NewScanContext 构造一轮扫描的上下文。
func NewScanContext(ctx context.Context, st *Store, pool *pgxpool.Pool, lib *Library, snap *Snapshot, stats *ScanStats, cfg Config, tmdb *TmdbRunner) *ScanContext {
	return &ScanContext{
		Ctx: ctx, Store: st, Pool: pool, Snap: snap, Lib: lib, LibID: lib.ID,
		Stats: stats, Cfg: cfg,
		SeenGUIDs:          map[string]bool{},
		dirCache:           map[string][]MountEntry{},
		mountDirCache:      map[string][]MountEntry{},
		DirListFailed:      map[string]bool{},
		SeriesItems:        map[string]*Item{},
		SeasonItems:        map[string]*Item{},
		SeasonBySeries:     map[seasonKey]*Item{},
		NewSeriesIDs:       map[int64]bool{},
		seriesOrig:         map[int64]*Item{},
		DirFingerprints:    map[string]string{},
		DirtyDirs:          map[string]string{},
		DirtySchedule:      map[string]DirStateWrite{},
		DirDecisions:       map[string]string{},
		SnapshotResolved:   map[string]int64{},
		SnapshotStates:     map[string]SnapState{},
		SnapshotCounts:     map[string]int{},
		DirtySnapshots:     map[string]SnapWrite{},
		NfoCache:           map[string]*NfoData{},
		NfoMiss:            map[string]bool{},
		NfoSeriesDetails:   map[string]map[string]any{},
		NfoSeriesImaged:    map[string]bool{},
		SeriesTmdbResults:  map[string]tmdbResult{},
		SeriesTmdbSearched: map[string]bool{},
		ExtSubtitles:       map[int64]map[string]bool{},
		Mounts:             map[int64]*StorageMount{},
		Providers:          map[int64]Provider{},
		TMDB:               tmdb,
		Now:                time.Now(),
	}
}

// dirKeyOf _dir_key_of。
func dirKeyOf(sf *ScanFile) string {
	if sf.LocalDir != "" {
		return sf.LocalDir
	}
	if strings.HasPrefix(sf.Path, "byos://") {
		return path.Dir(sf.Path)
	}
	if sf.MountID != nil {
		return MountPathStr(*sf.MountID, sf.DirRel)
	}
	return sf.LocalDir
}

// localNames 本机目录列表（ctx 缓存）。
func (c *ScanContext) localNames(dir string) ([]MountEntry, error) {
	c.mu.Lock()
	if ents, ok := c.dirCache[dir]; ok {
		c.mu.Unlock()
		return ents, nil
	}
	c.mu.Unlock()
	ents, err := (&LocalProvider{Root: "/"}).ListDir(c.Ctx, dir)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.dirCache[dir] = ents
	c.mu.Unlock()
	return ents, nil
}

// mountDirEntries 远程目录列表（ctx 缓存 + 单飞由 mutex 近似）。
func (c *ScanContext) mountDirEntries(sf *ScanFile, dirRel string) []MountEntry {
	key := ""
	if sf.MountID != nil {
		key = fmt.Sprintf("%d|%s", *sf.MountID, dirRel)
	}
	c.mu.Lock()
	if ents, ok := c.mountDirCache[key]; ok {
		c.mu.Unlock()
		return ents
	}
	c.mu.Unlock()
	var entries []MountEntry
	if sf.prov != nil {
		ents, err := sf.prov.ListDir(c.Ctx, dirRel)
		if err != nil {
			slog.Warn("scan: 读取挂载目录失败", "dir", dirRel, "err", err)
			c.DirListFailed[dirKeyOf(sf)] = true
			entries = []MountEntry{}
		} else {
			entries = ents
		}
	}
	c.mu.Lock()
	c.mountDirCache[key] = entries
	c.mu.Unlock()
	return entries
}

// mountNames 文件所在目录的远程列举。
func (c *ScanContext) mountNames(sf *ScanFile) []MountEntry {
	return c.mountDirEntries(sf, sf.DirRel)
}

// CacheMountDir 把 walk 阶段已列出的目录清单回填 ctx 缓存（键与
// mountDirEntries 同口径）。已有缓存不覆盖：prepare 自己列的与
// walk 列的是同一目录同一时刻口径，先到为准即可。
func (c *ScanContext) CacheMountDir(mountID int64, dirRel string, entries []MountEntry) {
	key := fmt.Sprintf("%d|%s", mountID, dirRel)
	c.mu.Lock()
	if _, ok := c.mountDirCache[key]; !ok {
		c.mountDirCache[key] = entries
	}
	c.mu.Unlock()
}

// dirFingerprint _dir_fingerprint：目录清单指纹 v2（ctx 缓存）。
// 本机 = DirFingerprintLocal（目录 mtime + 排序条目名）；挂载 =
// DirFingerprintMount（名/大小/远端 ModTime 逐条）。拿不到返回 ""。
func (c *ScanContext) dirFingerprint(sf *ScanFile) string {
	key := dirKeyOf(sf)
	if fp, ok := c.DirFingerprints[key]; ok {
		return fp
	}
	var value string
	if sf.LocalDir != "" {
		ents, err := c.localNames(sf.LocalDir)
		if err == nil {
			names := make([]string, len(ents))
			for i, e := range ents {
				names[i] = e.Name
			}
			if v, ok := DirFingerprintLocal(sf.LocalDir, names); ok {
				value = v
			}
		}
	} else if !c.DirListFailed[key] {
		ents := c.mountNames(sf)
		if !c.DirListFailed[key] {
			value = DirFingerprintMount(ents)
		}
	}
	if value != "" {
		c.DirFingerprints[key] = value
	}
	return value
}

// dirListingCount _dir_listing_count（只读已缓存列举，零额外 IO 的近似：
// 本机走缓存列表，挂载走 _mount_names 缓存）。
func (c *ScanContext) dirListingCount(sf *ScanFile) *int {
	key := dirKeyOf(sf)
	if sf.LocalDir != "" {
		ents, err := c.localNames(sf.LocalDir)
		if err != nil {
			return nil
		}
		n := len(ents)
		return &n
	}
	if c.DirListFailed[key] {
		return nil
	}
	ents := c.mountNames(sf)
	if c.DirListFailed[key] {
		return nil
	}
	n := len(ents)
	return &n
}

// nextDueAt 目录下次复查时刻：基准间隔 + 按 dirKey 派生的确定性
// 抖动。旧实现是 c.Now（整轮同一个起始时刻）+ 固定间隔，同一轮
// 写回的全库目录 next_due_at 分毫不差地相等，间隔一到全库同时
// 到期、全量复查同刻压来（生产实证 due_now=total≈3.8 万）。
// 抖动窗口 = 间隔的 1/4（封顶 24h），同 key 恒同偏移、跨轮稳定。
func (c *ScanContext) nextDueAt(dirKey string) time.Time {
	interval := c.Cfg.DirRecheckAfter()
	return c.Now.Add(interval).Add(dirJitter(dirKey, interval))
}

// dirJitter 由 dirKey 的 md5 派生 [0, window) 的固定偏移。
func dirJitter(dirKey string, interval time.Duration) time.Duration {
	window := interval / 4
	if window > 24*time.Hour {
		window = 24 * time.Hour
	}
	if window <= 0 {
		return 0
	}
	sum := md5.Sum([]byte(dirKey))
	v := binary.BigEndian.Uint64(sum[:8])
	return time.Duration(v % uint64(window))
}

// scheduleDir _schedule_dir：把目录判定记进脏集（批次提交写回）。
func (c *ScanContext) scheduleDir(dirKey, decision string, dueAt *time.Time) {
	if decision == "" {
		return
	}
	if _, ok := c.DirDecisions[dirKey]; !ok {
		c.DirDecisions[dirKey] = decision
		switch decision {
		case "first":
			c.Stats.Inc("dirs_new", 1)
		case "changed":
			c.Stats.Inc("dirs_changed", 1)
		case "due":
			c.Stats.Inc("dirs_due", 1)
		case "not_due":
			c.Stats.Inc("dirs_not_due", 1)
		}
	}
	if dueAt == nil {
		t := c.nextDueAt(dirKey)
		dueAt = &t
	}
	c.DirtySchedule[dirKey] = DirStateWrite{Key: dirKey, NextDueAt: dueAt, Decision: decision}
}

// recordSnapshot _record_snapshot。
func (c *ScanContext) recordSnapshot(dirKey, decision string, dueAt *time.Time) {
	if decision == "" {
		return
	}
	sourceID, ok := c.SnapshotResolved[dirKey]
	if !ok {
		return
	}
	fp, ok := c.DirFingerprints[dirKey]
	if !ok {
		return
	}
	if dueAt == nil {
		t := c.nextDueAt(dirKey)
		dueAt = &t
	}
	var count *int
	if n, ok := c.SnapshotCounts[dirKey]; ok {
		count = &n
	}
	entryCount := 0
	if count != nil {
		entryCount = *count
	}
	_ = decision // 快照表无 decision 列（判定走目录状态表），此处不落
	c.DirtySnapshots[dirKey] = SnapWrite{
		Path: dirKey, SourceID: &sourceID, Fingerprint: fp,
		EntryCount: entryCount, NextDueAt: dueAt,
	}
}

// loadSnapshotStates _load_snapshot_states：本批目录的按源快照状态。
func (c *ScanContext) loadSnapshotStates(q pgxQuerier, dirKeys []string) {
	c.SnapshotResolved = map[string]int64{}
	c.SnapshotStates = map[string]SnapState{}
	if !c.snapRowsLoaded {
		c.snapRowsLoaded = true
		rows, err := c.Store.LoadLibrarySourceRows(c.Ctx, q, c.LibID)
		if err == nil {
			c.snapRows = rows
		}
	}
	if len(c.snapRows) == 0 {
		return
	}
	resolved := map[string]int64{}
	for _, key := range dirKeys {
		if key == "" {
			continue
		}
		if sid := resolveSourceID(c.snapRows, key); sid != nil {
			resolved[key] = *sid
		}
	}
	if len(resolved) == 0 {
		return
	}
	c.SnapshotResolved = resolved
	all, err := c.Store.LoadSnapshotStates(c.Ctx, q, c.LibID)
	if err != nil {
		return
	}
	for key := range resolved {
		if st, ok := all[key]; ok {
			c.SnapshotStates[key] = st
		}
	}
}

// resolveSourceID scan_snapshots.resolve_source_id：按 dir_key 前缀匹配源行。
func resolveSourceID(rows []LibrarySourceRow, dirKey string) *int64 {
	if mid, rel, ok := ParseMountPath(dirKey); ok {
		var best *LibrarySourceRow
		bestLen := -1
		for i := range rows {
			r := &rows[i]
			if r.MountID == nil || *r.MountID != mid || !r.IsEnabled {
				continue
			}
			sub := r.SubPath
			if sub == "" {
				sub = "/"
			}
			if rel == sub || strings.HasPrefix(rel, strings.TrimSuffix(sub, "/")+"/") || sub == "/" {
				if len(sub) > bestLen {
					bestLen = len(sub)
					best = r
				}
			}
		}
		if best != nil {
			return &best.ID
		}
		return nil
	}
	var best *LibrarySourceRow
	bestLen := -1
	for i := range rows {
		r := &rows[i]
		if r.MountID != nil || !r.IsEnabled {
			continue
		}
		sub := r.SubPath
		if dirKey == sub || strings.HasPrefix(dirKey, strings.TrimSuffix(sub, "/")+"/") {
			if len(sub) > bestLen {
				bestLen = len(sub)
				best = r
			}
		}
	}
	if best != nil {
		return &best.ID
	}
	return nil
}

// prepareBatch _prepare_and_prefetch 的移植：解析、策略过滤、去重、
// 已知行挂载、改名识别三层、父行预取、指纹/目录判定、IO 扇出。
// q 是读用 querier（连接池）；写在后续批次 tx 里做。
func (c *ScanContext) prepareBatch(q pgxQuerier, files []*ScanFile) ([]*Pending, error) {
	parseType := c.Snap.ParseType()
	var pendings []*Pending
	var guids []string
	for _, sf := range files {
		if !SnapshotPolicyAllows(c.Snap, sf.Path) {
			c.Stats.Inc("policy_skipped", 1)
			continue
		}
		guid := ItemGUID(sf.Path)
		if c.SeenGUIDs[guid] {
			c.Stats.Inc("duplicate_files", 1)
			continue
		}
		c.SeenGUIDs[guid] = true
		parsed := ParseMediaFilename(sf.Path, parseType)
		p := &Pending{SF: sf, GUID: guid, Parsed: parsed}
		if parsed.Season != nil {
			p.ItemType = "episode"
		} else if parseType == "tvshows" {
			p.ItemType = "series"
		} else {
			p.ItemType = "movie"
		}
		if p.ItemType == "episode" {
			p.SeriesGUID = SeriesGUIDOf(sf)
			p.SeriesName = SeriesNameOf(sf, &p.Parsed)
			seasonNo := 1
			if parsed.Season != nil {
				seasonNo = *parsed.Season
			}
			p.SeasonGUID = ItemGUID(fmt.Sprintf("%s:S%02d", p.SeriesGUID, seasonNo))
		}
		pendings = append(pendings, p)
		guids = append(guids, guid)
		// 多集文件追加第二行（_maybe_make_multi_episode_pending）。
		if parsed.Episode != nil && parsed.EpisodeEnd != nil && *parsed.EpisodeEnd > *parsed.Episode {
			guid2 := ItemGUID(fmt.Sprintf("%s#E%03d", sf.Path, *parsed.EpisodeEnd))
			if c.SeenGUIDs[guid2] {
				c.Stats.Inc("duplicate_files", 1)
				continue
			}
			c.SeenGUIDs[guid2] = true
			// 用 p.Parsed（SeriesNameOf 已回填 Year 的那份），不用解析
			// 原稿 parsed——否则第二行丢年份。
			parsed2 := p.Parsed
			ep := *parsed.EpisodeEnd
			parsed2.Episode = &ep
			p2 := &Pending{SF: sf, GUID: guid2, Parsed: parsed2, ItemType: "episode",
				SeriesGUID: p.SeriesGUID, SeasonGUID: p.SeasonGUID, SeriesName: p.SeriesName,
				MultiEpisode: true, MasterPending: p}
			pendings = append(pendings, p2)
			guids = append(guids, guid2)
		}
	}
	if len(pendings) == 0 {
		return pendings, nil
	}
	known, err := c.Store.LoadItemsByGUIDs(c.Ctx, q, guids)
	if err != nil {
		return nil, err
	}
	claimed := map[int64]bool{}
	for _, p := range pendings {
		if it, ok := known[p.GUID]; ok {
			p.Item = it
			claimed[it.ID] = true
		}
	}
	// 改名识别三层。
	if err := c.matchRenames(q, pendings, claimed); err != nil {
		return nil, err
	}
	// 外挂字幕现状（本批已知行一次查齐）。
	var knownIDs []int64
	for _, p := range pendings {
		if p.Item != nil {
			knownIDs = append(knownIDs, p.Item.ID)
		}
	}
	if len(knownIDs) > 0 {
		if subs, err := c.Store.LoadExternalSubtitles(c.Ctx, q, knownIDs); err == nil {
			for id, set := range subs {
				c.ExtSubtitles[id] = set
			}
		}
	}
	// 父行（series/season）一次查齐。
	var parentGUIDs []string
	for _, p := range pendings {
		if p.ItemType == "episode" {
			parentGUIDs = append(parentGUIDs, p.SeriesGUID, p.SeasonGUID)
		}
	}
	if len(parentGUIDs) > 0 {
		parents, err := c.Store.LoadItemsByGUIDs(c.Ctx, q, parentGUIDs)
		if err == nil {
			for g, it := range parents {
				if it.ItemType == "series" {
					c.SeriesItems[g] = it
					c.rememberSeriesOrig(it)
				} else if it.ItemType == "season" {
					c.SeasonItems[g] = it
				}
			}
		}
	}
	// 季行随批预取。
	c.prefetchSeasonRows(q, pendings)
	// 目录状态与快照状态。
	dirKeysSet := map[string]bool{}
	var dirKeys []string
	for _, p := range pendings {
		k := dirKeyOf(p.SF)
		if !dirKeysSet[k] {
			dirKeysSet[k] = true
			dirKeys = append(dirKeys, k)
		}
	}
	storedStates, _ := c.Store.LoadDirStates(c.Ctx, q, c.LibID, dirKeys)
	if c.Cfg.SnapshotsEnabled() {
		c.loadSnapshotStates(q, dirKeys)
	} else {
		c.SnapshotResolved = map[string]int64{}
		c.SnapshotStates = map[string]SnapState{}
	}
	// 逐 pending 判定 + IO 提交。
	type ioTask struct {
		p *Pending
	}
	var tasks []*Pending
	for _, p := range pendings {
		sf := p.SF
		fp := FileFingerprint(sf)
		p.FileFingerprint = fp
		p.DirKey = dirKeyOf(sf)
		isNew := p.Item == nil
		// fast-skip（秒跳）。
		if c.Cfg.Incremental && FastSkipEnabled() && !isNew && p.Item.DeletedAt == nil &&
			p.Item.MergedIntoID == nil && fp != "" && strOr(p.Item.FileFingerprint) == fp &&
			enrichStatusOr(p.Item.EnrichStatus) == EnrichDone && p.Item.RepairRequestedAt == nil {
			if !c.externalSubtitlesChanged(p) {
				p.FastSkipped = true
				c.Stats.Inc("unchanged", 1)
				continue
			}
		}
		var storedFP *string
		var storedDue *time.Time
		if st, ok := storedStates[p.DirKey]; ok {
			fpCopy := st.Fingerprint
			storedFP = &fpCopy
			storedDue = st.NextDueAt
		}
		if _, resolved := c.SnapshotResolved[p.DirKey]; resolved {
			if st, ok := c.SnapshotStates[p.DirKey]; ok {
				fpCopy := st.Fingerprint
				storedFP = &fpCopy
				storedDue = st.NextDueAt
			} else {
				storedFP = nil
				storedDue = nil
			}
			if cnt := c.dirListingCount(sf); cnt != nil {
				c.SnapshotCounts[p.DirKey] = *cnt
			}
		}
		dirFP := c.dirFingerprint(sf)
		var decision string
		if dirFP != "" {
			var storedArg *DirStored
			if storedFP != nil {
				storedArg = &DirStored{Fingerprint: *storedFP, NextDueAt: storedDue,
					EntryCount: c.snapshotEntryCount(p), HasEntry: true}
			}
			decision = DirDecision(storedArg, dirFP, c.snapshotEntryCount(p), c.Now)
		}
		if decision == "not_due" && c.canSkipFile(p, dirFP, storedFP, true) {
			p.Skipped = true
			c.Stats.Inc("unchanged", 1)
			c.scheduleDir(p.DirKey, "not_due", storedDue)
			c.recordSnapshot(p.DirKey, "not_due", storedDue)
			continue
		}
		if c.canSkipFile(p, dirFP, storedFP, false) {
			p.Skipped = true
			c.Stats.Inc("updated", 1)
			c.Stats.Inc("unchanged", 1)
			if decision != "" {
				c.scheduleDir(p.DirKey, decision, nil)
				c.recordSnapshot(p.DirKey, decision, nil)
			}
			continue
		}
		if dirFP != "" {
			c.DirtyDirs[p.DirKey] = dirFP
		}
		if decision != "" {
			c.scheduleDir(p.DirKey, decision, nil)
			c.recordSnapshot(p.DirKey, decision, nil)
		}
		tasks = append(tasks, p)
	}
	// IO 扇出（probe/侧图/NFO）——errgroup 有界并发。
	if len(tasks) > 0 {
		c.runIO(tasks)
	}
	// TMDB 预取决策（NFO 结果已知后）。
	c.runTmdbDecisions(tasks)
	// 结果收齐（IO 已同步完成；此处只做 series 详情登记等收尾）。
	for _, p := range tasks {
		if p.Skipped || p.FastSkipped || p.Layered {
			continue
		}
		_ = p
	}
	return pendings, nil
}

func (c *ScanContext) snapshotEntryCount(p *Pending) *int {
	if _, resolved := c.SnapshotResolved[p.DirKey]; !resolved {
		return nil
	}
	if st, ok := c.SnapshotStates[p.DirKey]; ok {
		return st.EntryCount
	}
	return nil
}

func (c *ScanContext) rememberSeriesOrig(it *Item) {
	if it == nil || it.ID == 0 {
		return
	}
	if _, ok := c.seriesOrig[it.ID]; !ok {
		cp := *it
		c.seriesOrig[it.ID] = &cp
	}
}

// prefetchSeasonRows _prefetch_batch_season_rows。
func (c *ScanContext) prefetchSeasonRows(q pgxQuerier, pendings []*Pending) {
	type pair struct {
		sid int64
		no  int
	}
	pairs := map[pair]bool{}
	for _, p := range pendings {
		if p.ItemType != "episode" || p.Parsed.Season == nil {
			continue
		}
		srow := c.SeriesItems[p.SeriesGUID]
		if srow != nil && srow.ID != 0 {
			pairs[pair{srow.ID, *p.Parsed.Season}] = true
		}
	}
	for pr := range pairs {
		row, err := c.Store.LoadSeasonBySeriesNo(c.Ctx, q, pr.sid, pr.no)
		if err == nil && row != nil {
			c.SeasonBySeries[seasonKey{pr.sid, pr.no}] = row
		}
	}
}

// runIO 并发跑 probe/侧图/NFO 三类 IO（提交条件与 Python 一致：
// probe_needed 且（非 layered 或 layered_local_fast）才真跑 probe）。
func (c *ScanContext) runIO(tasks []*Pending) {
	g, gctx := errgroup.WithContext(c.Ctx)
	g.SetLimit(c.Cfg.Workers)
	_ = gctx
	for _, p := range tasks {
		p := p
		isNew := p.Item == nil
		probeNeeded := isNew || (p.Item != nil && NeedsProbe(p.Item, p.SF.Path, &p.SF.Size))
		if c.Cfg.Layered {
			p.Layered = true
			p.LayeredFast = p.SF.LocalDir != "" && !c.Cfg.ForceRemote
		}
		master := p.MasterPending
		// probe
		if probeNeeded && !p.ProbeDeferred {
			if c.Cfg.ProbeBackground {
				p.ProbeDeferred = true
			} else if !p.Layered || p.LayeredFast {
				if master != nil && master.ProbeData != nil {
					p.ProbeData = master.ProbeData
				} else {
					g.Go(func() error {
						info := c.probeOne(p)
						p.ProbeData = info
						if master != nil {
							master.ProbeData = info
						}
						return nil
					})
				}
			}
		}
		// side（本地图 + 外挂字幕）
		if !p.Layered || p.LayeredFast {
			if master != nil && (master.SidePoster != nil || master.SideExternal != nil) {
				p.SidePoster, p.SideFanart, p.SideExternal = master.SidePoster, master.SideFanart, master.SideExternal
			} else {
				g.Go(func() error {
					poster, fanart, ext := c.sideInfo(p.SF)
					p.SidePoster, p.SideFanart, p.SideExternal = poster, fanart, ext
					if master != nil {
						master.SidePoster, master.SideFanart, master.SideExternal = poster, fanart, ext
					}
					return nil
				})
			}
		}
		// NFO
		if p.ItemType == "series" || p.ItemType == "movie" || p.ItemType == "episode" {
			if !p.Layered || p.LayeredFast {
				g.Go(func() error {
					p.Nfo = c.nfoWork(p.SF, p.ItemType)
					return nil
				})
			}
		}
	}
	_ = g.Wait()
}

// probeBudget 是 inline probe 的单条目总预算，与 probe 工人
// processItem 同口径：ItemTimeoutSec（默认 60s）。此前传 0 =
// 无截止，扫描内联探测的子进程总时长无界；ProbeCfg 未注入
// （ItemTimeoutSec<=0）时仍为无截止，与旧行为一致。
func (c *ScanContext) probeBudget() *probe.Budget {
	return probe.NewBudget(time.Duration(c.ProbeCfg.ItemTimeoutSec * float64(time.Second)))
}

// probeOne 跑一次 inline probe（复用第 3 步 probe 工人的 ProbeMetadata）。
func (c *ScanContext) probeOne(p *Pending) *probe.ProbeInfo {
	target, headers, err := p.SF.ProbeInput()
	if err != nil {
		return nil
	}
	budget := c.probeBudget()
	info := c.ProbeCfg.ProbeMetadata(c.Ctx, budget, target, headers, p.SF.Size, p.SF.Container)
	return info
}

// externalSubtitlesChanged _external_subtitles_changed（fast-skip 与
// can_skip 共用）：本机/挂载都按当前目录列表重算外挂字幕与 DB 现状比。
func (c *ScanContext) externalSubtitlesChanged(p *Pending) bool {
	_, _, ext := c.sideInfo(p.SF)
	var current map[string]bool
	if p.Item != nil {
		current = c.ExtSubtitles[p.Item.ID]
	}
	return extSubtitlesNeedRefresh(ext, current)
}

// extSubtitlesNeedRefresh _ext_subtitles_need_refresh。
func extSubtitlesNeedRefresh(external []SubRef, dbPaths map[string]bool) bool {
	if len(external) > 0 {
		return true
	}
	return len(dbPaths) > 0
}

// canSkipFile _can_skip_file 的移植。
func (c *ScanContext) canSkipFile(p *Pending, fingerprint string, storedFP *string, deferScrape bool) bool {
	if !c.Cfg.Incremental || p.Item == nil || fingerprint == "" {
		return false
	}
	item := p.Item
	if item.DeletedAt != nil {
		return false
	}
	if storedFP == nil || fingerprint != *storedFP {
		return false
	}
	if NeedsProbe(item, p.SF.Path, &p.SF.Size) {
		return false
	}
	if item.RepairRequestedAt != nil {
		return false
	}
	if !deferScrape && c.TMDB != nil && c.TMDB.Configured() {
		if p.ItemType == "series" || p.ItemType == "movie" {
			if ShouldScrape(item, c.Snap.ScrapePolicy, c.Now) {
				return false
			}
			if strOr(item.TmdbID) != "" && (strOr(item.ImdbID) == "" || strOr(item.Aliases) == "") {
				return false
			}
		}
		if p.ItemType == "episode" && p.SeriesGUID != "" {
			if srow := c.SeriesItems[p.SeriesGUID]; srow != nil {
				if strOr(srow.TmdbID) == "" && srow.LastScrapedAt == nil {
					return false
				}
			}
		}
	}
	if p.ItemType == "episode" && (item.SeriesID == nil || item.ParentID == nil) {
		return false
	}
	return true
}

var errBatchConflict = errors.New("batch unique conflict")

// emitBatch 一批的写库事务（_iter_prepared 的 emit_batch 口径）：
// claim → process → 目录状态/快照写回 → 提交；冲突/死锁整批重试。
func (c *ScanContext) emitBatch(batch []*Pending) error {
	beforeSeen := map[string]bool{}
	for g := range c.SeenGUIDs {
		beforeSeen[g] = true
	}
	conflictRetries := 0
	deadlockRetries := 0
	for {
		err := c.emitBatchOnce(batch)
		if err == nil {
			return nil
		}
		// seen 精确回退（本批新增的 guid 删掉）。
		for g := range c.SeenGUIDs {
			if !beforeSeen[g] {
				delete(c.SeenGUIDs, g)
			}
		}
		if errors.Is(err, errBatchConflict) {
			conflictRetries++
			if conflictRetries >= 2 {
				return fmt.Errorf("批次第二次仍撞唯一键（真重复数据）: %w", err)
			}
			// 重走前把 claimed 状态清掉，process 会走冲突兜底。
			for _, p := range batch {
				p.Claimed = nil
				p.ClaimedID = nil
			}
			continue
		}
		if IsDeadlock(err) && deadlockRetries < 3 {
			deadlockRetries++
			time.Sleep(deadlockBackoff(deadlockRetries))
			continue
		}
		return err
	}
}

func (c *ScanContext) emitBatchOnce(batch []*Pending) error {
	tx, err := c.Pool.Begin(c.Ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(c.Ctx)
	if err := c.claimBatchGUIDs(tx, batch); err != nil {
		// L-053 语句级定位：六个 guid 写点各带 stmt= 标签，
		// 下次撞键直接报出是哪条语句（ClaimGUID 本身是
		// ON CONFLICT DO NOTHING，不会 23505，此处只为补齐）。
		return fmt.Errorf("stmt=claim: %w", err)
	}
	for _, p := range batch {
		if p.Skipped || p.FastSkipped {
			continue
		}
		if err := c.processOne(tx, p); err != nil {
			// L-051 定位手段：批失败必须直接报出 culprit pending
			//（guid＋路径＋改名标记），不许再出现“撞了但不知道
			// 哪条语句/哪个文件”的局面。%w 保留 errBatchConflict
			// 与死锁判定链。
			return fmt.Errorf("emitBatch guid=%s path=%s type=%s renamed=%v: %w",
				p.GUID, p.SF.Path, p.ItemType, p.Renamed, err)
		}
	}
	if err := c.storeDirStates(tx); err != nil {
		return err
	}
	if err := c.storeSnapshots(tx); err != nil {
		return err
	}
	if err := tx.Commit(c.Ctx); err != nil {
		if IsUniqueViolation(err) {
			return errBatchConflict
		}
		return err
	}
	return nil
}

// storeDirStates _store_dir_states。
func (c *ScanContext) storeDirStates(tx pgx.Tx) error {
	dirty := c.DirtyDirs
	schedule := c.DirtySchedule
	c.DirtyDirs = map[string]string{}
	c.DirtySchedule = map[string]DirStateWrite{}
	if len(dirty) == 0 && len(schedule) == 0 {
		return nil
	}
	keySet := map[string]bool{}
	for k := range dirty {
		keySet[k] = true
	}
	for k := range schedule {
		keySet[k] = true
	}
	var writes []DirStateWrite
	for k := range keySet {
		w := DirStateWrite{Key: k}
		if fp, ok := dirty[k]; ok {
			w.Fingerprint = fp
		} else if st, ok := c.SnapshotStates[k]; ok {
			w.Fingerprint = st.Fingerprint
		}
		if sw, ok := schedule[k]; ok {
			w.NextDueAt = sw.NextDueAt
			w.Decision = sw.Decision
		}
		writes = append(writes, w)
	}
	return c.Store.UpsertDirStates(c.Ctx, tx, c.LibID, writes)
}

// storeSnapshots _store_snapshots。
func (c *ScanContext) storeSnapshots(tx pgx.Tx) error {
	if len(c.DirtySnapshots) == 0 {
		return nil
	}
	writes := make([]SnapWrite, 0, len(c.DirtySnapshots))
	for _, w := range c.DirtySnapshots {
		writes = append(writes, w)
	}
	c.DirtySnapshots = map[string]SnapWrite{}
	return c.Store.UpsertSnapshots(c.Ctx, tx, c.LibID, writes)
}

// deadlockBackoff 死锁重试抖动（db_helpers.deadlock_backoff 近似）。
func deadlockBackoff(attempt int) time.Duration {
	base := time.Duration(attempt) * 50 * time.Millisecond
	return base + time.Duration(time.Now().UnixNano()%40)*time.Millisecond
}
