// store.go — 扫描器的 pgx 数据层。写口径与 Python SQLAlchemy 侧逐项对齐：
// 占位用 INSERT ... ON CONFLICT (guid) DO NOTHING（_claim_guid）、
// 批量查 guid（_load_items）、清理走 Core 语句同款谓词。
package scan

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// Item 对应 emby_items 行（只含扫描器读写的列）。
type Item struct {
	ID                   int64      `db:"id"`
	GUID                 string     `db:"guid"`
	LibraryID            int64      `db:"library_id"`
	ItemType             string     `db:"item_type"`
	Name                 string     `db:"name"`
	OriginalTitle        *string    `db:"original_title"`
	SortName             *string    `db:"sort_name"`
	Overview             *string    `db:"overview"`
	Tagline              *string    `db:"tagline"`
	ParentID             *int64     `db:"parent_id"`
	SeriesID             *int64     `db:"series_id"`
	SeasonNumber         *int       `db:"season_number"`
	EpisodeNumber        *int       `db:"episode_number"`
	ProductionYear       *int       `db:"production_year"`
	CommunityRating      *float64   `db:"community_rating"`
	OfficialRating       *string    `db:"official_rating"`
	Genres               *string    `db:"genres"`
	Tags                 *string    `db:"tags"`
	Studios              *string    `db:"studios"`
	Platforms            *string    `db:"platforms"`
	TmdbID               *string    `db:"tmdb_id"`
	ImdbID               *string    `db:"imdb_id"`
	TvdbID               *string    `db:"tvdb_id"`
	Aliases              *string    `db:"aliases"`
	Countries            *string    `db:"countries"`
	Languages            *string    `db:"languages"`
	FilePath             *string    `db:"file_path"`
	DriveFileID          *string    `db:"drive_file_id"`
	SourceID             *int64     `db:"source_id"`
	ProviderFileID       *string    `db:"provider_file_id"`
	ScanTitle            *string    `db:"scan_title"`
	ScanYear             *int       `db:"scan_year"`
	ContentHash          *string    `db:"content_hash"`
	ContentHashAlgo      *string    `db:"content_hash_algo"`
	IdentityJSON         *string    `db:"identity_json"`
	Container            *string    `db:"container"`
	Size                 *int64     `db:"size"`
	FileMtime            *float64   `db:"file_mtime"`
	DurationTicks        *int64     `db:"duration_ticks"`
	MetadataRuntimeTicks *int64     `db:"metadata_runtime_ticks"`
	Bitrate              *int64     `db:"bitrate"`
	Width                *int       `db:"width"`
	Height               *int       `db:"height"`
	VideoCodec           *string    `db:"video_codec"`
	AudioCodec           *string    `db:"audio_codec"`
	AudioLanguages       *string    `db:"audio_languages"`
	SubtitleLanguages    *string    `db:"subtitle_languages"`
	PosterPath           *string    `db:"poster_path"`
	BackdropPath         *string    `db:"backdrop_path"`
	PrimaryImageURL      *string    `db:"primary_image_url"`
	BackdropImageURL     *string    `db:"backdrop_image_url"`
	LastProbedAt         *time.Time `db:"last_probed_at"`
	MoovPosition         *string    `db:"moov_position"`
	ProbeStatus          *string    `db:"probe_status"`
	ProbePriority        *int       `db:"probe_priority"`
	ProbeAttempts        *int       `db:"probe_attempts"`
	ProbeNextRetryAt     *time.Time `db:"probe_next_retry_at"`
	LastScrapedAt        *time.Time `db:"last_scraped_at"`
	RepairRequestedAt    *time.Time `db:"repair_requested_at"`
	DateAdded            *time.Time `db:"date_added"`
	PremiereDate         *time.Time `db:"premiere_date"`
	MetadataSource       *string    `db:"metadata_source"`
	ExternalIDs          *string    `db:"external_ids"`
	FileFingerprint      *string    `db:"file_fingerprint"`
	EnrichStatus         *string    `db:"enrich_status"`
	EnrichAttempts       *int       `db:"enrich_attempts"`
	EnrichNextRetryAt    *time.Time `db:"enrich_next_retry_at"`
	MetadataLocked       *bool      `db:"metadata_locked"`
	ManualUnbound        *bool      `db:"manual_unbound"`
	DeletedAt            *time.Time `db:"deleted_at"`
	MissingSince         *time.Time `db:"missing_since"`
	MissingCount         int        `db:"missing_count"`
	MergedIntoID         *int64     `db:"merged_into_id"`
	UpstreamSourceID     *int64     `db:"upstream_source_id"`
	HasIdentity          *bool      `db:"has_identity"`
	IdentityBound        *bool      `db:"identity_bound"`
	// L-050 扩围（MB-03/04/05/06）：Python 模型默认值 / onupdate /
	// before_insert+before_update 钩子维护的列，此前结构体里根本
	// 没有字段，任何 Go 写路径都落不了值。
	IsHidden                *bool      `db:"is_hidden"`
	DateModified            *time.Time `db:"date_modified"`
	PinyinFull              *string    `db:"pinyin_full"`
	PinyinInitials          *string    `db:"pinyin_initials"`
	EnrichPriority          *int       `db:"enrich_priority"`
	EnrichFailedReschedules *int       `db:"enrich_failed_reschedules"`
	EnrichNoneReschedules   *int       `db:"enrich_none_reschedules"`
	EnrichFieldRefillDone   *bool      `db:"enrich_field_refill_done"`
}

var itemColumns []string
var itemFieldIdx []int

func init() {
	t := reflect.TypeOf(Item{})
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("db")
		if tag == "" || tag == "id" {
			continue
		}
		itemColumns = append(itemColumns, tag)
		itemFieldIdx = append(itemFieldIdx, i)
	}
}

func itemSelectCols() string {
	return "id," + strings.Join(itemColumns, ",")
}

// itemFieldValues 按 itemColumns 顺序取 Item 字段值（InsertItem 用）。
func itemFieldValues(it *Item) []any {
	v := reflect.ValueOf(it).Elem()
	vals := make([]any, len(itemFieldIdx))
	for i, idx := range itemFieldIdx {
		vals[i] = v.Field(idx).Interface()
	}
	return vals
}

// Store 是扫描器的数据访问面（可在 pool 或 tx 上执行）。
type Store struct {
	Pool *pgxpool.Pool
}

// pgxQuerier 抽象 pool 与 tx 的公共查询面。
type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func scanItemRows(ctx context.Context, rows pgx.Rows) ([]*Item, error) {
	defer rows.Close()
	var out []*Item
	for rows.Next() {
		it, err := scanOneItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func scanOneItem(row pgx.Row) (*Item, error) {
	it := &Item{}
	v := reflect.ValueOf(it).Elem()
	fields := []any{&it.ID}
	for _, fi := range itemFieldIdx {
		fields = append(fields, v.Field(fi).Addr().Interface())
	}
	if err := row.Scan(fields...); err != nil {
		return nil, err
	}
	return it, nil
}

func (s *Store) LoadLibrary(ctx context.Context, q pgxQuerier, id int64) (*Library, error) {
	row := q.QueryRow(ctx, `SELECT id, name, COALESCE(collection_type,'movies'), COALESCE(paths,''),
		COALESCE(mount_ids,''), COALESCE(scrape_policy,'missing_only'), incremental_scan,
		COALESCE(is_virtual,false), COALESCE(kind,'local'), COALESCE(platform,''), COALESCE(is_scanning,false),
		scan_status, scan_stats, scan_error, scan_progress, last_scan_at, scan_started_at,
		COALESCE(item_count,0), cover_template, cover_source, cover_refresh_mode,
		COALESCE(cover_auto_regen,false)
		FROM emby_libraries WHERE id=$1`, id)
	lib := &Library{}
	var incr *bool
	if err := row.Scan(&lib.ID, &lib.Name, &lib.CollectionType, &lib.Paths, &lib.MountIDs,
		&lib.ScrapePolicy, &incr, &lib.IsVirtual, &lib.Kind, &lib.Platform, &lib.IsScanning,
		&lib.ScanStatus, &lib.ScanStats, &lib.ScanError, &lib.ScanProgress,
		&lib.LastScanAt, &lib.ScanStartedAt, &lib.ItemCount, &lib.CoverTemplate,
		&lib.CoverSource, &lib.CoverRefreshMode, &lib.CoverAutoRegen); err != nil {
		return nil, err
	}
	lib.Incremental = incr
	return lib, nil
}

func (s *Store) LibraryExists(ctx context.Context, q pgxQuerier, id int64) (bool, error) {
	var x int
	err := q.QueryRow(ctx, `SELECT 1 FROM emby_libraries WHERE id=$1`, id).Scan(&x)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) LoadItemsByGUIDs(ctx context.Context, q pgxQuerier, guids []string) (map[string]*Item, error) {
	out := map[string]*Item{}
	for _, chunk := range chunks(guids, 200) {
		rows, err := q.Query(ctx, `SELECT `+itemSelectCols()+` FROM emby_items WHERE guid = ANY($1)`, chunk)
		if err != nil {
			return nil, err
		}
		items, err := scanItemRows(ctx, rows)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			out[it.GUID] = it
		}
	}
	return out, nil
}

func (s *Store) LoadItemByGUID(ctx context.Context, q pgxQuerier, guid string) (*Item, error) {
	row := q.QueryRow(ctx, `SELECT `+itemSelectCols()+` FROM emby_items WHERE guid=$1`, guid)
	it, err := scanOneItem(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

func (s *Store) LoadItemByID(ctx context.Context, q pgxQuerier, id int64) (*Item, error) {
	row := q.QueryRow(ctx, `SELECT `+itemSelectCols()+` FROM emby_items WHERE id=$1`, id)
	it, err := scanOneItem(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

func (s *Store) LoadItemsByIDs(ctx context.Context, q pgxQuerier, ids []int64) (map[int64]*Item, error) {
	out := map[int64]*Item{}
	for _, chunk := range chunks64(ids, 200) {
		rows, err := q.Query(ctx, `SELECT `+itemSelectCols()+` FROM emby_items WHERE id = ANY($1)`, chunk)
		if err != nil {
			return nil, err
		}
		items, err := scanItemRows(ctx, rows)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			out[it.ID] = it
		}
	}
	return out, nil
}

// ClaimGUID 对应 _claim_guid：原子占位，返回 (id, true) 表示本次插中。
// 尾部各列与 Python 侧隐含维护对齐（ORM 的 Column default、
// identity_gate flush 钩子、拼音 before_insert 钩子）：占位行无
// 任何编号、未挂 series，钩子口径下两身份标记恒 false；其余默认
// False/0 的列显式落值；date_added / date_modified 盖插入时刻，
// 拼音按 name 现算——漏盖曾令新入库条目成片落 NULL（L-050、
// MB-03/04/05/06）。
func (s *Store) ClaimGUID(ctx context.Context, q pgxQuerier, guid string, libID int64,
	itemType, name, filePath string) (int64, bool, error) {
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO emby_items (guid, library_id, item_type, name, file_path,
			genres, tags, studios, platforms, aliases, countries, languages,
			audio_languages, subtitle_languages, size, file_mtime, duration_ticks,
			metadata_runtime_ticks, bitrate, width, height, probe_priority, probe_attempts,
			identity_bound, has_identity, date_added,
			is_hidden, metadata_locked, enrich_attempts, enrich_priority,
			enrich_failed_reschedules, enrich_none_reschedules, enrich_field_refill_done,
			pinyin_full, pinyin_initials, date_modified)
		VALUES ($1,$2,$3,$4,$5,'','','','','','','','','',0,0,0,0,0,0,0,0,0,false,false,$6,
			false,false,0,0,0,0,false,$7,$8,$6)
		ON CONFLICT (guid) DO NOTHING RETURNING id`,
		guid, libID, itemType, name, filePath, time.Now(),
		pinyin.Full(name), pinyin.Initials(name)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// UpdateItemDiff 把 new 相对 old 变化的列写回（对应 ORM flush 的脏字段写回）。
func (s *Store) UpdateItemDiff(ctx context.Context, q pgxQuerier, old, new *Item) error {
	// Python 侧 onupdate / before_update 钩子的等价维护（MB-03 /
	// MB-06）：每次写回顺手刷新 date_modified，并按当前 name 重算
	// 拼音派生列；两者并入下面的 diff 一起落库。
	now := time.Now()
	new.DateModified = &now
	applyPinyinFields(new)
	ov := reflect.ValueOf(old).Elem()
	nv := reflect.ValueOf(new).Elem()
	var sets []string
	var args []any
	for i, fi := range itemFieldIdx {
		of := ov.Field(fi).Interface()
		nf := nv.Field(fi).Interface()
		if !reflect.DeepEqual(of, nf) {
			args = append(args, nf)
			sets = append(sets, fmt.Sprintf("%s=$%d", itemColumns[i], len(args)))
		}
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, new.ID)
	_, err := q.Exec(ctx, `UPDATE emby_items SET `+strings.Join(sets, ",")+
		fmt.Sprintf(" WHERE id=$%d", len(args)), args...)
	return err
}

func chunks(in []string, size int) [][]string {
	var out [][]string
	for i := 0; i < len(in); i += size {
		j := i + size
		if j > len(in) {
			j = len(in)
		}
		out = append(out, in[i:j])
	}
	return out
}

func chunks64(in []int64, size int) [][]int64 {
	var out [][]int64
	for i := 0; i < len(in); i += size {
		j := i + size
		if j > len(in) {
			j = len(in)
		}
		out = append(out, in[i:j])
	}
	return out
}

// ---------------------------------------------------------------- 目录状态

type DirState struct {
	Fingerprint string
	NextDueAt   *time.Time
}

func (s *Store) LoadDirStates(ctx context.Context, q pgxQuerier, libID int64, keys []string) (map[string]DirState, error) {
	out := map[string]DirState{}
	for _, chunk := range chunks(keys, 200) {
		rows, err := q.Query(ctx, `SELECT dir_key, fingerprint, next_due_at FROM emby_scan_dirs
			WHERE library_id=$1 AND dir_key = ANY($2)`, libID, chunk)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k, fp string
			var due *time.Time
			if err := rows.Scan(&k, &fp, &due); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = DirState{Fingerprint: fp, NextDueAt: due}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type DirStateWrite struct {
	Key         string
	Fingerprint string
	NextDueAt   *time.Time
	Decision    string
}

func (s *Store) UpsertDirStates(ctx context.Context, q pgxQuerier, libID int64, writes []DirStateWrite) error {
	for _, w := range writes {
		var err error
		if w.Fingerprint == "" {
			// 只有排期没有指纹（_store_dir_states 的双脏集口径）：只推进
			// next_due_at/last_decision，不许把既有指纹冲成空。
			// 注意：fingerprint 列 NOT NULL，INSERT 侧必须显式给 ''
			// （PG 在冲突检测前就校验 NOT NULL）；DO UPDATE 不引用
			// fingerprint，既有指纹原样保留。新行落 '' 与 Python 的
			// NULL 在该列 NOT NULL 口径下等价（Python 同样插不进 NULL）。
			_, err = q.Exec(ctx, `INSERT INTO emby_scan_dirs (library_id, dir_key, fingerprint, updated_at, next_due_at, last_decision)
				VALUES ($1,$2,'',now(),$3,$4)
				ON CONFLICT (library_id, dir_key) DO UPDATE SET
					updated_at=now(), next_due_at=EXCLUDED.next_due_at, last_decision=EXCLUDED.last_decision`,
				libID, w.Key, w.NextDueAt, w.Decision)
		} else {
			_, err = q.Exec(ctx, `INSERT INTO emby_scan_dirs (library_id, dir_key, fingerprint, updated_at, next_due_at, last_decision)
				VALUES ($1,$2,$3,now(),$4,$5)
				ON CONFLICT (library_id, dir_key) DO UPDATE SET fingerprint=EXCLUDED.fingerprint,
					updated_at=now(), next_due_at=EXCLUDED.next_due_at, last_decision=EXCLUDED.last_decision`,
				libID, w.Key, w.Fingerprint, w.NextDueAt, w.Decision)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- 按源快照

type SnapState struct {
	Fingerprint string
	EntryCount  *int
	NextDueAt   *time.Time
	SourceID    *int64
}

func (s *Store) LoadSnapshotStates(ctx context.Context, q pgxQuerier, libID int64) (map[string]SnapState, error) {
	out := map[string]SnapState{}
	rows, err := q.Query(ctx, `SELECT directory_path, listing_fingerprint, entry_count, next_due_at, library_source_id
		FROM directory_scan_snapshots WHERE library_id=$1`, libID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p, fp string
		var st SnapState
		if err := rows.Scan(&p, &fp, &st.EntryCount, &st.NextDueAt, &st.SourceID); err != nil {
			return nil, err
		}
		st.Fingerprint = fp
		out[p] = st
	}
	return out, rows.Err()
}

type SnapWrite struct {
	Path        string
	Fingerprint string
	EntryCount  int
	NextDueAt   *time.Time
	SourceID    *int64
}

func (s *Store) UpsertSnapshots(ctx context.Context, q pgxQuerier, libID int64, writes []SnapWrite) error {
	for _, w := range writes {
		_, err := q.Exec(ctx, `INSERT INTO directory_scan_snapshots
			(library_source_id, library_id, directory_path, listing_fingerprint, entry_count, last_scan_at, last_refresh_at, next_due_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,now(),now(),$6,now())
			ON CONFLICT (library_id, directory_path) DO UPDATE SET
				library_source_id=EXCLUDED.library_source_id,
				listing_fingerprint=EXCLUDED.listing_fingerprint,
				entry_count=EXCLUDED.entry_count, last_scan_at=now(),
				last_refresh_at=now(), next_due_at=EXCLUDED.next_due_at, updated_at=now()`,
			w.SourceID, libID, w.Path, w.Fingerprint, w.EntryCount, w.NextDueAt)
		if err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- 扫描流水/状态

// InsertScanRun 对应 begin_scan 的流水插入；撞单运行唯一索引时返回
// (0, true, nil) 表示 ScanInProgress。
func (s *Store) InsertScanRun(ctx context.Context, q pgxQuerier, libID int64, trigger string,
	scopeJSON *string) (int64, bool, error) {
	var id int64
	var stats, state any
	if scopeJSON != nil {
		stats = *scopeJSON
		state = *scopeJSON
	}
	err := q.QueryRow(ctx, `INSERT INTO emby_scan_runs (library_id, status, trigger_kind, started_at, stats, state_json)
		VALUES ($1,'running',$2,now(),$3,$4) RETURNING id`, libID, trigger, stats, state).Scan(&id)
	if err != nil {
		if isUniqueViolationOn(err, "uq_scan_runs_one_running") || isUniqueViolationOn(err, "emby_scan_runs") {
			return 0, true, nil
		}
		return 0, false, err
	}
	return id, false, nil
}

func isUniqueViolationOn(err error, name string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	if pgErr.Code != "23505" {
		return false
	}
	return strings.Contains(pgErr.ConstraintName, name) || strings.Contains(pgErr.Message, name)
}

func IsDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// IsUndefinedColumn 判断是否为列不存在（42703）。占位行转正
// 在 is_announced 列尚未建回的首版部署窗口会撞上，调用方按
// 此口径降级（只记日志，janitor 对账下一轮接上）。
func IsUndefinedColumn(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42703"
}

func (s *Store) FinishScanRun(ctx context.Context, q pgxQuerier, runID int64, status string,
	durationMs *int64, statsJSON *string, errText *string) error {
	_, err := q.Exec(ctx, `UPDATE emby_scan_runs SET status=$2, finished_at=now(),
		duration_ms=$3, stats=$4, error=$5 WHERE id=$1`,
		runID, status, durationMs, statsJSON, errText)
	return err
}

func (s *Store) PruneScanRuns(ctx context.Context, q pgxQuerier, libID int64, keep int) error {
	if keep <= 0 {
		return nil
	}
	_, err := q.Exec(ctx, `DELETE FROM emby_scan_runs WHERE library_id=$1 AND id NOT IN
		(SELECT id FROM emby_scan_runs WHERE library_id=$1 ORDER BY id DESC LIMIT $2)`,
		libID, keep)
	return err
}

func (s *Store) SetLibraryScanBegin(ctx context.Context, q pgxQuerier, libID int64) error {
	_, err := q.Exec(ctx, `UPDATE emby_libraries SET is_scanning=true, scan_status='running',
		scan_error=NULL, scan_started_at=now() WHERE id=$1`, libID)
	return err
}

func (s *Store) WriteLibraryScanState(ctx context.Context, q pgxQuerier, libID int64,
	status string, statsJSON *string, errText *string) error {
	_, err := q.Exec(ctx, `UPDATE emby_libraries SET is_scanning=false, last_scan_at=now(),
		scan_started_at=NULL, scan_status=$2, scan_stats=$3, scan_error=$4 WHERE id=$1`,
		libID, status, statsJSON, errText)
	return err
}

func (s *Store) SetLibraryItemCount(ctx context.Context, q pgxQuerier, libID int64, n int) error {
	_, err := q.Exec(ctx, `UPDATE emby_libraries SET item_count=$2 WHERE id=$1`, libID, n)
	return err
}

func (s *Store) SetScanProgress(ctx context.Context, q pgxQuerier, libID int64, progressJSON *string) error {
	_, err := q.Exec(ctx, `UPDATE emby_libraries SET scan_progress=$2 WHERE id=$1`, libID, progressJSON)
	return err
}

// ---------------------------------------------------------------- SystemConfig

func (s *Store) ConfigRead(ctx context.Context, q pgxQuerier, key string) (string, bool, error) {
	var v *string
	err := q.QueryRow(ctx, `SELECT value FROM system_configs WHERE key=$1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if v == nil {
		return "", true, nil
	}
	return *v, true, nil
}

func (s *Store) ConfigWrite(ctx context.Context, q pgxQuerier, key, value, desc string) error {
	_, err := q.Exec(ctx, `INSERT INTO system_configs (key, value, description) VALUES ($1,$2,$3)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, key, value, desc)
	return err
}

// ---------------------------------------------------------------- 流与演员

type StreamRow struct {
	StreamIndex   int
	StreamType    string
	Codec         *string
	Language      *string
	DisplayTitle  *string
	Title         *string
	IsDefault     bool
	IsForced      bool
	IsExternal    bool
	ExternalPath  *string
	Channels      *int
	BitRate       *int64
	FrameRate     *string
	VideoRange    *string
	Profile       *string
	Level         *string
	PixelFormat   *string
	AspectRatio   *string
	BitDepth      *int
	SampleRate    *int
	ChannelLayout *string
	SampleFormat  *string
}

func (s *Store) DeleteInternalStreams(ctx context.Context, q pgxQuerier, itemID int64) error {
	_, err := q.Exec(ctx, `DELETE FROM emby_media_streams WHERE item_id=$1 AND COALESCE(is_external,false) <> true`, itemID)
	return err
}

func (s *Store) DeleteExternalStreams(ctx context.Context, q pgxQuerier, itemID int64) error {
	_, err := q.Exec(ctx, `DELETE FROM emby_media_streams WHERE item_id=$1 AND is_external = true`, itemID)
	return err
}

func (s *Store) InsertStreams(ctx context.Context, q pgxQuerier, itemID int64, rows []StreamRow) error {
	for _, r := range rows {
		// 写前截断（MB-09）：Python models 的 before_insert 钩子对
		// MediaStream 全部字符串列按列宽截断（sanitize_stream_strings），
		// 本闸是全仓唯一截断口径 probe.SanitizeStreamText 的复用，
		// 盖住 InsertStreams 的全部调用方（含字幕合并）；先走既有
		// sanitizeStreamStr 剥 NUL 再截断。created_at 补 Python ORM
		// 默认 now（probe 写路径已显式写）。
		_, err := q.Exec(ctx, `INSERT INTO emby_media_streams
			(item_id, stream_index, stream_type, codec, language, display_title, title,
			 is_default, is_forced, is_external, external_path, channels, bit_rate,
			 frame_rate, video_range, profile, level, pixel_format, aspect_ratio,
			 bit_depth, sample_rate, channel_layout, sample_format, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)`,
			itemID, r.StreamIndex,
			probe.SanitizeStreamText("stream_type", strings.ReplaceAll(r.StreamType, "\x00", "")),
			probe.SanitizeStreamPtr("codec", sanitizeStreamStr(r.Codec)),
			probe.SanitizeStreamPtr("language", sanitizeStreamStr(r.Language)),
			probe.SanitizeStreamPtr("display_title", sanitizeStreamStr(r.DisplayTitle)),
			probe.SanitizeStreamPtr("title", sanitizeStreamStr(r.Title)),
			r.IsDefault, r.IsForced, r.IsExternal,
			probe.SanitizeStreamPtr("external_path", sanitizeStreamStr(r.ExternalPath)),
			r.Channels, r.BitRate,
			probe.SanitizeStreamPtr("frame_rate", sanitizeStreamStr(r.FrameRate)),
			probe.SanitizeStreamPtr("video_range", sanitizeStreamStr(r.VideoRange)),
			probe.SanitizeStreamPtr("profile", sanitizeStreamStr(r.Profile)),
			probe.SanitizeStreamPtr("level", sanitizeStreamStr(r.Level)),
			probe.SanitizeStreamPtr("pixel_format", sanitizeStreamStr(r.PixelFormat)),
			probe.SanitizeStreamPtr("aspect_ratio", sanitizeStreamStr(r.AspectRatio)),
			r.BitDepth, r.SampleRate,
			probe.SanitizeStreamPtr("channel_layout", sanitizeStreamStr(r.ChannelLayout)),
			probe.SanitizeStreamPtr("sample_format", sanitizeStreamStr(r.SampleFormat)),
			time.Now())
		if err != nil {
			return err
		}
	}
	return nil
}

// MaxEmbeddedStreamIndex 既有内封轨的最大 stream_index（无行返回 0）。
func (s *Store) MaxEmbeddedStreamIndex(ctx context.Context, q pgxQuerier, itemID int64) (int, error) {
	var v *int
	err := q.QueryRow(ctx, `SELECT MAX(stream_index) FROM emby_media_streams
		WHERE item_id=$1 AND is_external=false`, itemID).Scan(&v)
	if err != nil || v == nil {
		return 0, err
	}
	return *v, nil
}

func (s *Store) MaxStreamIndex(ctx context.Context, q pgxQuerier, itemID int64) (int, error) {
	var v *int
	err := q.QueryRow(ctx, `SELECT MAX(stream_index) FROM emby_media_streams WHERE item_id=$1`, itemID).Scan(&v)
	if err != nil || v == nil {
		return 0, err
	}
	return *v, nil
}

// LoadExternalSubtitles 对应 _load_external_subtitles：item_id → 外挂字幕路径集。
func (s *Store) LoadExternalSubtitles(ctx context.Context, q pgxQuerier, itemIDs []int64) (map[int64]map[string]bool, error) {
	out := map[int64]map[string]bool{}
	for _, chunk := range chunks64(itemIDs, 200) {
		rows, err := q.Query(ctx, `SELECT item_id, external_path FROM emby_media_streams
			WHERE is_external = true AND item_id = ANY($1)`, chunk)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var iid int64
			var p *string
			if err := rows.Scan(&iid, &p); err != nil {
				rows.Close()
				return nil, err
			}
			if out[iid] == nil {
				out[iid] = map[string]bool{}
			}
			if p != nil {
				out[iid][*p] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReplacePeople 对应 enrich_worker._apply_people_rows 的写面（先删后插）。
type PersonRow struct {
	Name         string
	Role         *string
	Image        *string
	SortOrder    int
	PersonTmdbID *string
}

func (s *Store) ReplacePeople(ctx context.Context, q pgxQuerier, itemID int64, people []PersonRow) error {
	if _, err := q.Exec(ctx, `DELETE FROM emby_people WHERE item_id=$1`, itemID); err != nil {
		return err
	}
	for _, p := range people {
		if _, err := q.Exec(ctx, `INSERT INTO emby_people (item_id, name, role, image, sort_order, person_tmdb_id)
			VALUES ($1,$2,$3,$4,$5,$6)`, itemID, p.Name, p.Role, p.Image, p.SortOrder, p.PersonTmdbID); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- 清理阶段

// RemovalBudget 对应 _removal_budget 的计数面。
func (s *Store) RemovalCounts(ctx context.Context, q pgxQuerier, libID int64) (totalVisible, managedCount int64, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM emby_items WHERE library_id=$1 AND deleted_at IS NULL`, libID).Scan(&totalVisible)
	if err != nil {
		return 0, 0, err
	}
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM emby_items WHERE library_id=$1 AND deleted_at IS NULL
		AND upstream_source_id IS NULL`, libID).Scan(&managedCount)
	return totalVisible, managedCount, err
}

func (s *Store) FastPathCounts(ctx context.Context, q pgxQuerier, libID int64) (fileBacked, pendingGrace, parents int64, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN missing_count > 0 THEN 1 ELSE 0 END), 0)
		FROM emby_items WHERE library_id=$1 AND item_type IN ('movie','episode')
		AND deleted_at IS NULL AND upstream_source_id IS NULL
		AND is_announced IS NOT TRUE`, libID).Scan(&fileBacked, &pendingGrace)
	if err != nil {
		return 0, 0, 0, err
	}
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM emby_items WHERE library_id=$1
		AND item_type IN ('series','season') AND deleted_at IS NULL`, libID).Scan(&parents)
	return fileBacked, pendingGrace, parents, err
}

func (s *Store) DistinctRefs(ctx context.Context, q pgxQuerier, libID int64) (seriesRefs, seasonRefs int64, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(DISTINCT series_id) FROM emby_items WHERE library_id=$1
		AND item_type IN ('episode','season') AND series_id IS NOT NULL AND deleted_at IS NULL`, libID).Scan(&seriesRefs)
	if err != nil {
		return 0, 0, err
	}
	err = q.QueryRow(ctx, `SELECT COUNT(DISTINCT parent_id) FROM emby_items WHERE library_id=$1
		AND item_type='episode' AND parent_id IS NOT NULL AND deleted_at IS NULL`, libID).Scan(&seasonRefs)
	return seriesRefs, seasonRefs, err
}

type RemovalRow struct {
	ID               int64
	GUID             string
	ItemType         string
	FilePath         *string
	DriveFileID      *string
	MissingCount     int
	UpstreamSourceID *int64
}

func (s *Store) WalkRemovalRows(ctx context.Context, q pgxQuerier, libID, afterID int64, limit int) ([]RemovalRow, error) {
	rows, err := q.Query(ctx, `SELECT id, guid, item_type, file_path, drive_file_id, missing_count, upstream_source_id
		FROM emby_items WHERE library_id=$1 AND id > $2 AND deleted_at IS NULL
		AND is_announced IS NOT TRUE ORDER BY id LIMIT $3`,
		libID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RemovalRow
	for rows.Next() {
		var r RemovalRow
		if err := rows.Scan(&r.ID, &r.GUID, &r.ItemType, &r.FilePath, &r.DriveFileID, &r.MissingCount, &r.UpstreamSourceID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MergeAnnouncedInto 是未播出集占位行转正（2026-12-09 日历 W5，
// 方案 §5.5 建后合并）：真实行 realID 刚入库后，把同（series，
// 季，集，库）的占位行合并进来（merged_into_id＋软删），并把
// 占位行的 premiere_date/tmdb_id 按 COALESCE 补给真实行（仅当
// 真实缺失时）。返回是否合并且有对。janitor 的 reconcileAnnounced
// 是同一合并的批量兜底（建行与扫描交错的竞态）。
func (s *Store) MergeAnnouncedInto(ctx context.Context, q pgxQuerier, realID int64) (bool, error) {
	rows, err := q.Query(ctx, `
		WITH real AS (
			SELECT series_id, season_number, episode_number, library_id
			FROM emby_items WHERE id = $1
		),
		pairs AS (
			SELECT ph.id AS ph_id, ph.premiere_date AS ph_prem, ph.tmdb_id AS ph_tmdb
			FROM emby_items ph, real r
			WHERE ph.is_announced IS TRUE AND ph.item_type = 'episode'
			  AND ph.deleted_at IS NULL AND ph.merged_into_id IS NULL
			  AND ph.series_id = r.series_id
			  AND ph.season_number = r.season_number
			  AND ph.episode_number = r.episode_number
			  AND ph.library_id IS NOT DISTINCT FROM r.library_id
		)
		UPDATE emby_items ph
		SET merged_into_id = $1, deleted_at = NOW()
		FROM pairs WHERE ph.id = pairs.ph_id
		RETURNING pairs.ph_prem, pairs.ph_tmdb`, realID)
	if err != nil {
		return false, err
	}
	type pair struct {
		prem   *time.Time
		tmdbID *string
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.prem, &p.tmdbID); err != nil {
			rows.Close()
			return false, err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, p := range pairs {
		var tmdbID any
		if p.tmdbID != nil {
			tmdbID = *p.tmdbID
		}
		if _, err := q.Exec(ctx, `
			UPDATE emby_items
			SET premiere_date = COALESCE(premiere_date, $2),
				tmdb_id = COALESCE(NULLIF(btrim(tmdb_id), ''), $3)
			WHERE id = $1`,
			realID, p.prem, tmdbID); err != nil {
			return false, err
		}
	}
	return len(pairs) > 0, nil
}

func (s *Store) ApplyMissingResets(ctx context.Context, q pgxQuerier, ids []int64) error {
	for _, chunk := range chunks64(ids, 200) {
		if _, err := q.Exec(ctx, `UPDATE emby_items SET missing_count=0, missing_since=NULL WHERE id = ANY($1)`, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ApplyMissingGrace(ctx context.Context, q pgxQuerier, ids []int64) error {
	for _, chunk := range chunks64(ids, 200) {
		if _, err := q.Exec(ctx, `UPDATE emby_items SET missing_count = missing_count + 1,
			missing_since = COALESCE(missing_since, now()) WHERE id = ANY($1)`, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) HasChildrenByParent(ctx context.Context, q pgxQuerier, parentID int64) (bool, error) {
	var x int
	err := q.QueryRow(ctx, `SELECT 1 FROM emby_items WHERE parent_id=$1 LIMIT 1`, parentID).Scan(&x)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) HasChildrenBySeries(ctx context.Context, q pgxQuerier, seriesID int64) (bool, error) {
	var x int
	err := q.QueryRow(ctx, `SELECT 1 FROM emby_items WHERE series_id=$1 LIMIT 1`, seriesID).Scan(&x)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// MarkSoftDeleted 对应 soft_delete.mark_soft_deleted 的主干：批量置
// deleted_at；带合并链的行先 rehome（见 rehome.go），守卫失败的行跳过。
// 返回实际标记条数。
func (s *Store) MarkSoftDeleted(ctx context.Context, q pgxQuerier, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	items, err := s.LoadItemsByIDs(ctx, q, ids)
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return 0, nil
	}
	// 被分身指向的行集合
	pointed := map[int64]bool{}
	rows, err := q.Query(ctx, `SELECT DISTINCT merged_into_id FROM emby_items WHERE merged_into_id = ANY($1)`, ids)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var v *int64
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return 0, err
		}
		if v != nil {
			pointed[*v] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var safe []int64
	var guarded []*Item
	skip := map[int64]bool{}
	for _, id := range ids {
		it := items[id]
		if it == nil || it.DeletedAt != nil {
			continue // Python 侧 ORM 全局软删过滤：已删行不在本批口径内
		}
		skip[id] = true
		if it.MergedIntoID == nil && !pointed[id] {
			safe = append(safe, id)
		} else {
			guarded = append(guarded, it)
		}
	}
	if err := s.sortByDepth(ctx, q, guarded); err != nil {
		return 0, err
	}
	for _, it := range guarded {
		if err := s.RehomeMergedChildren(ctx, q, it, skip); err != nil {
			continue // fail-closed：守卫失败跳过本行（与 Python 同口径）
		}
		safe = append(safe, it.ID)
	}
	if len(safe) == 0 {
		return 0, nil
	}
	for _, chunk := range chunks64(safe, 200) {
		if _, err := q.Exec(ctx, `UPDATE emby_items SET deleted_at=now() WHERE id = ANY($1)`, chunk); err != nil {
			return 0, err
		}
	}
	if err := s.ResyncChildrenOfSeries(ctx, q, safe); err != nil {
		return 0, err
	}
	return len(safe), nil
}

// ResyncChildrenOfSeries 对应 identity_gate.resync_children_of_series：
// 逐 series 算有效判据（seriesEffectiveRow：已绑定且未软删），有效
// 的子行 has_identity=true；无效（含已软删）的子行回落自身
// identity_bound。旧实现直接抄 series.has_identity——批量软删刚把
// series 置删、其 has_identity 还是旧值，子行会被刷成已删剧的旧
// 判据（L-050 亲审补尾）；查无此行的 id 两分区都不进（与 Python
// _fetch_series_effective 查不到按不在结果里同口径）。
func (s *Store) ResyncChildrenOfSeries(ctx context.Context, q pgxQuerier, seriesIDs []int64) error {
	if len(seriesIDs) == 0 {
		return nil
	}
	items, err := s.LoadItemsByIDs(ctx, q, seriesIDs)
	if err != nil {
		return err
	}
	var effective, fallback []int64
	for _, id := range seriesIDs {
		it, ok := items[id]
		if !ok {
			continue
		}
		if seriesEffectiveRow(it) {
			effective = append(effective, id)
		} else {
			fallback = append(fallback, id)
		}
	}
	if len(effective) > 0 {
		if _, err := q.Exec(ctx, `UPDATE emby_items SET has_identity=true
			WHERE series_id = ANY($1) AND item_type IN ('season','episode')`, effective); err != nil {
			return err
		}
	}
	if len(fallback) > 0 {
		if _, err := q.Exec(ctx, `UPDATE emby_items SET has_identity=identity_bound
			WHERE series_id = ANY($1) AND item_type IN ('season','episode')`, fallback); err != nil {
			return err
		}
	}
	return nil
}

// DetachMergedChildren 对应 soft_delete.detach_merged_children：只解开不
// 改指；待删集内部互指不解；解开的行里无自有元数据证据的 done 同步翻回
// pending（批量 SQL 口径，不查 manual_unbound——与 Python 该函数一致）。
func (s *Store) DetachMergedChildren(ctx context.Context, q pgxQuerier, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT id FROM emby_items WHERE merged_into_id = ANY($1)
		AND NOT (id = ANY($1))`, ids)
	if err != nil {
		return err
	}
	var detached []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		detached = append(detached, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(detached) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx, `UPDATE emby_items SET merged_into_id=NULL WHERE id = ANY($1)`, detached); err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
		enrich_next_retry_at=NULL WHERE id = ANY($1) AND enrich_status='done'
		AND last_scraped_at IS NULL
		AND (poster_path IS NULL OR poster_path='')
		AND (primary_image_url IS NULL OR primary_image_url='')
		AND (overview IS NULL OR overview='')
		AND (metadata_source IS NULL OR metadata_source='' OR metadata_source='none')
		AND metadata_locked IS NOT TRUE`, detached)
	return err
}

var childRowTables = []struct{ table, col string }{
	{"emby_media_streams", "item_id"},
	{"emby_user_media_data", "item_id"},
	{"emby_item_facets", "item_id"},
	{"emby_people", "item_id"},
	{"emby_playback_sessions", "item_id"},
	{"emby_series_follows", "series_item_id"},
	{"emby_media_segments", "item_id"},
	{"emby_dynamic_library_items", "item_id"},
	{"emby_danmaku_comments", "item_id"},
	{"emby_user_next_up_dismissals", "series_id"},
}

// PurgeItems 对应 _purge_items 的数据面（媒体信息 JSON 清理是文件侧副作用，
// Go 侧在 removal.go 里按 guid 删 /data/mediainfo 对应文件）。
func (s *Store) PurgeItems(ctx context.Context, q pgxQuerier, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if err := s.DetachMergedChildren(ctx, q, ids); err != nil {
		return err
	}
	for _, t := range childRowTables {
		if _, err := q.Exec(ctx, `DELETE FROM `+t.table+` WHERE `+t.col+` = ANY($1)`, ids); err != nil {
			return err
		}
	}
	_, err := q.Exec(ctx, `DELETE FROM emby_items WHERE id = ANY($1)`, ids)
	return err
}

func (s *Store) PurgeExpiredIDs(ctx context.Context, q pgxQuerier, libID int64, days int, limit int) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT id FROM emby_items WHERE deleted_at IS NOT NULL
		AND deleted_at <= now() - make_interval(days => $2) AND library_id=$1 LIMIT $3`,
		libID, days, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Store) CountVisible(ctx context.Context, q pgxQuerier, libID int64) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM emby_items WHERE library_id=$1
		AND item_type IN ('movie','series') AND deleted_at IS NULL AND merged_into_id IS NULL`, libID).Scan(&n)
	return n, err
}

func (s *Store) CountVisibleUnder(ctx context.Context, q pgxQuerier, libID int64, prefix string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM emby_items WHERE library_id=$1 AND deleted_at IS NULL
		AND file_path LIKE $2 ESCAPE '\'`, libID, escapeLike(prefix)+"%").Scan(&n)
	return n, err
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// ---------------------------------------------------------------- 去重/层级查询

type DupRow struct {
	ID   int64
	Tmdb *string
	Name string
	Year *int
	Path *string
}

func (s *Store) LoadLibraryByType(ctx context.Context, q pgxQuerier, libID int64, itemType string) ([]DupRow, error) {
	rows, err := q.Query(ctx, `SELECT id, tmdb_id, name, production_year, file_path FROM emby_items
		WHERE library_id=$1 AND item_type=$2 AND deleted_at IS NULL`, libID, itemType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DupRow
	for rows.Next() {
		var r DupRow
		if err := rows.Scan(&r.ID, &r.Tmdb, &r.Name, &r.Year, &r.Path); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FindDuplicateSeries 对应 _find_duplicate_series（返回候选 series id 升序）。
func (s *Store) FindDuplicateSeries(ctx context.Context, q pgxQuerier, libID int64,
	tmdbID, name string, year *int) ([]int64, error) {
	if strings.TrimSpace(tmdbID) != "" {
		rows, err := q.Query(ctx, `SELECT id FROM emby_items WHERE library_id=$1 AND item_type='series'
			AND deleted_at IS NULL AND merged_into_id IS NULL AND tmdb_id=$2 ORDER BY id`, libID, tmdbID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, rows.Err()
	}
	norm := tmdb.NormalizeNameDedup(name)
	if norm == "" {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT id, name, production_year FROM emby_items WHERE library_id=$1
		AND item_type='series' AND deleted_at IS NULL AND merged_into_id IS NULL ORDER BY id`, libID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		var nm string
		var yr *int
		if err := rows.Scan(&id, &nm, &yr); err != nil {
			return nil, err
		}
		if year != nil && (yr == nil || *yr < *year-1 || *yr > *year+1) {
			continue
		}
		if tmdb.NormalizeNameDedup(nm) == norm {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func (s *Store) LoadSeasonBySeriesNo(ctx context.Context, q pgxQuerier, seriesID int64, seasonNo int) (*Item, error) {
	row := q.QueryRow(ctx, `SELECT `+itemSelectCols()+` FROM emby_items
		WHERE series_id=$1 AND item_type='season' AND season_number=$2 LIMIT 1`, seriesID, seasonNo)
	it, err := scanOneItem(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

func (s *Store) GuidHeldByOther(ctx context.Context, q pgxQuerier, guid string, rowID int64) (*int64, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM emby_items WHERE guid=$1 AND id <> $2`, guid, rowID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func (s *Store) ItemVisible(ctx context.Context, q pgxQuerier, id int64) (bool, error) {
	var x int
	err := q.QueryRow(ctx, `SELECT 1 FROM emby_items WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&x)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ResolveMergedRoot 对应 _resolve_merged_series_root：沿 merged_into_id
// 跟随到存活正主（最多 8 跳，链断/成环返回链上最后一个可见行）。
func (s *Store) ResolveMergedRoot(ctx context.Context, q pgxQuerier, item *Item) (*Item, error) {
	if item == nil {
		return nil, nil
	}
	seen := map[int64]bool{item.ID: true}
	row := item
	for i := 0; i < 8; i++ {
		if row.MergedIntoID == nil || seen[*row.MergedIntoID] {
			break
		}
		seen[*row.MergedIntoID] = true
		nxt, err := s.LoadItemByID(ctx, q, *row.MergedIntoID)
		if err != nil {
			return nil, err
		}
		if nxt == nil {
			break
		}
		row = nxt
	}
	return row, nil
}
