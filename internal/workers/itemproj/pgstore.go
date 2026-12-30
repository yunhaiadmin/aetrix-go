package itemproj

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// episodeCandidatePredicate 是剧集排序投影候选部分索引的谓词，与
// rebuildEpisodes 候选 SELECT 的 WHERE 条件逐字一致：planner 只有
// 能证明查询 WHERE 蕴含索引 WHERE 时才会选中部分索引，表达式写法
// 与大小写必须一致（两处共用本常量防漂移）。
const episodeCandidatePredicate = `item_type = 'episode'
			  AND merged_into_id IS NULL AND is_hidden = FALSE
			  AND deleted_at IS NULL AND is_announced IS NOT TRUE`

// episodeCandidateIndexDDL 是剧集排序投影候选的部分索引（只收
// 未合并/未隐藏/未软删/非未播出占位行的 episode），按
// (library_id, id) 顺序覆盖逐库候选扫描，线上约 41.8 万行
// emby_items 里大量已合并副本/占位行不再进索引。存档见
// deploy/migrations/20261229_item_episode_proj_cand_index.sql，
// 两处须同步。
const episodeCandidateIndexDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_episode_proj_cand
  ON emby_items (library_id, id)
  WHERE ` + episodeCandidatePredicate

// EnsureIndexes 幂等建 item_sort_projection 的剧集候选部分索引
// （工人启动时调用一次；dbx.EnsureIndex 预检 + CONCURRENTLY，索引
// 已存在且 valid 时不执行 DDL；失败由调用方只记日志、不挡启动）。
func EnsureIndexes(ctx context.Context, q dbx.Querier) error {
	_, err := dbx.EnsureIndex(ctx, q, "idx_item_episode_proj_cand", episodeCandidateIndexDDL)
	return err
}

// sourceFingerprintSQL 是轻量变更探针：一次查询取 emby_items 与
// emby_libraries 两张源表的累计写计数（pg_stat_all_tables 的
// n_tup_ins+n_tup_upd+n_tup_del）与库级统计重置时刻。只读系统视图，
// 不取表锁、不扫源表；任一张表不可见（不存在或统计列被权限隐藏）
// 时对应列返回 NULL，由 ChangeFingerprint 报错、调用方回落整轮重建。
const sourceFingerprintSQL = `
SELECT (SELECT COALESCE(EXTRACT(EPOCH FROM stats_reset)::text, '')
          FROM pg_stat_database WHERE datname = current_database()),
       (SELECT (n_tup_ins + n_tup_upd + n_tup_del)::text
          FROM pg_stat_all_tables WHERE relid = to_regclass('emby_items')),
       (SELECT (n_tup_ins + n_tup_upd + n_tup_del)::text
          FROM pg_stat_all_tables WHERE relid = to_regclass('emby_libraries'))`

// ChangeFingerprint 实现 Store.ChangeFingerprint：轻量读取源表写
// 计数指纹。任一源表统计不可得时返回错误（调用方按「疑似有变」
// 处理回落整轮重建，宁可多跑不漏刷）。
func (s *PgStore) ChangeFingerprint(ctx context.Context) (string, error) {
	var reset, itemOps, libOps *string
	if err := s.pool.QueryRow(ctx, sourceFingerprintSQL).Scan(&reset, &itemOps, &libOps); err != nil {
		return "", err
	}
	if reset == nil || itemOps == nil || libOps == nil {
		return "", fmt.Errorf("pg_stat_all_tables unavailable for item_sort_projection source tables")
	}
	return *reset + ":" + *itemOps + ":" + *libOps, nil
}

// TouchFreshness 实现 Store.TouchFreshness：无变更空转轮只把两套
// 投影状态行（每库 1 行）的 computed_at 推到当前时刻，不扫源表、
// 不重写投影行。readapi 与 biz 的新鲜度门（ITEM_SORT_PROJECTION_
// MAX_STALE_SEC）因此照常通过。状态表尚未建立或写入失败时返回
// 错误，由 Runner 回落整轮重建。
func (s *PgStore) TouchFreshness(ctx context.Context) error {
	now := time.Now()
	if _, err := s.pool.Exec(ctx, `UPDATE emby_episode_projection_state SET computed_at = $1`, now); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE emby_movie_series_projection_state SET computed_at = $1`, now); err != nil {
		return err
	}
	return nil
}

// PgStore 是 Store 的 PG 实现：增量重建一事务。
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

func (s *PgStore) Rebuild(ctx context.Context, shelfGate bool) (Stats, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stats{}, err
	}
	defer tx.Rollback(ctx)

	if err := ensureEpisodeTables(ctx, tx); err != nil {
		return Stats{}, err
	}
	if err := ensureMovieSeriesTables(ctx, tx); err != nil {
		return Stats{}, err
	}

	rows, err := tx.Query(ctx, `
		SELECT id, merge_same FROM emby_libraries
		WHERE is_enabled = TRUE AND COALESCE(is_virtual, FALSE) = FALSE
		ORDER BY id ASC`)
	if err != nil {
		return Stats{}, err
	}
	var libIDs []int64
	libMergeSame := map[int64]bool{}
	for rows.Next() {
		var id int64
		var mergeSame *bool
		if err := rows.Scan(&id, &mergeSame); err != nil {
			rows.Close()
			return Stats{}, err
		}
		libIDs = append(libIDs, id)
		// merge_same 空按开（与 readapi librarySwitches 同口径）。
		libMergeSame[id] = mergeSame == nil || *mergeSame
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Stats{}, err
	}
	targetIDs := map[int64]bool{}
	for _, id := range libIDs {
		targetIDs[id] = true
	}

	erows, err := tx.Query(ctx, `
		SELECT item_id, library_id, title_key, year_key
		FROM emby_item_sort_projection`)
	if err != nil {
		return Stats{}, err
	}
	existing := map[int64]ExistingRow{}
	for erows.Next() {
		var r ExistingRow
		if err := erows.Scan(&r.ItemID, &r.LibraryID, &r.TitleKey, &r.YearKey); err != nil {
			erows.Close()
			return Stats{}, err
		}
		existing[r.ItemID] = r
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return Stats{}, err
	}

	now := time.Now()
	updated := 0
	liveIDs := map[int64]map[int64]bool{}
	for _, libID := range libIDs {
		liveIDs[libID] = map[int64]bool{}
		irows, err := tx.Query(ctx, `
			SELECT id, name, production_year FROM emby_items
			WHERE library_id = $1 AND item_type IN ('movie','series')
			  AND merged_into_id IS NULL AND is_hidden = FALSE
			  AND deleted_at IS NULL
			ORDER BY id ASC`, libID)
		if err != nil {
			return Stats{}, err
		}
		var items []LiveItem
		for irows.Next() {
			var it LiveItem
			var name *string
			if err := irows.Scan(&it.ID, &name, &it.ProductionYear); err != nil {
				irows.Close()
				return Stats{}, err
			}
			if name != nil {
				it.Name = *name
			}
			it.LibraryID = libID
			items = append(items, it)
		}
		irows.Close()
		if err := irows.Err(); err != nil {
			return Stats{}, err
		}
		for _, item := range items {
			liveIDs[libID][item.ID] = true
			titleKey, yearKey := ComputeKeys(item)
			row, ok := existing[item.ID]
			if !ok {
				if _, err := tx.Exec(ctx, `
					INSERT INTO emby_item_sort_projection
					  (item_id, library_id, title_key, year_key, computed_at)
					VALUES ($1,$2,$3,$4,$5)`,
					item.ID, libID, titleKey, yearKey, now); err != nil {
					return Stats{}, err
				}
				existing[item.ID] = ExistingRow{
					ItemID: item.ID, LibraryID: libID,
					TitleKey: titleKey, YearKey: yearKey,
				}
				updated++
				continue
			}
			// 脏检查只认键比较（MediaItem 无 updated_at）。
			if row.LibraryID != libID || row.TitleKey != titleKey ||
				!intPtrEqual(row.YearKey, yearKey) {
				if _, err := tx.Exec(ctx, `
					UPDATE emby_item_sort_projection
					SET library_id = $2, title_key = $3, year_key = $4, computed_at = $5
					WHERE item_id = $1`,
					item.ID, libID, titleKey, yearKey, now); err != nil {
					return Stats{}, err
				}
				existing[item.ID] = ExistingRow{
					ItemID: item.ID, LibraryID: libID,
					TitleKey: titleKey, YearKey: yearKey,
				}
				updated++
			}
		}
	}

	deleted := 0
	for itemID, row := range existing {
		if !targetIDs[row.LibraryID] || !liveIDs[row.LibraryID][itemID] {
			if _, err := tx.Exec(ctx, `
				DELETE FROM emby_item_sort_projection WHERE item_id = $1`, itemID); err != nil {
				return Stats{}, err
			}
			deleted++
		}
	}

	epUpdated, epDeleted, err := s.rebuildEpisodes(ctx, tx, libIDs, libMergeSame, shelfGate, now)
	if err != nil {
		return Stats{}, err
	}
	msUpdated, msDeleted, err := s.rebuildMovieSeries(ctx, tx, libIDs, libMergeSame, shelfGate, now)
	if err != nil {
		return Stats{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Stats{}, err
	}
	return Stats{
		Libraries: len(libIDs), Updated: updated, Deleted: deleted,
		EpisodesUpdated: epUpdated, EpisodesDeleted: epDeleted,
		MovieSeriesUpdated: msUpdated, MovieSeriesDeleted: msDeleted,
	}, nil
}

// episodeTablesDDL 源于 deploy/migrations/20261205_episode_sort_
// projection.sql（幂等建表）；之后的列增量由 ensureEpisodeTables
// 幂等补齐：emby_episode_projection_state.merge_same（P2-5，
// 可空，老表由 ALTER 补列后旧行为 NULL，readapi 门按不一致安全回落，
// 直到下一轮重建 upsert 写入构建模式）。
const episodeTablesDDL = `
CREATE TABLE IF NOT EXISTS emby_episode_sort_projection (
	item_id bigint PRIMARY KEY,
	library_id bigint NOT NULL,
	series_id bigint,
	series_key text NOT NULL DEFAULT '',
	series_title_key text NOT NULL DEFAULT '',
	season_number bigint,
	episode_number bigint,
	sort_name text,
	computed_at timestamp NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_episode_sort_projection_lib_order
	ON emby_episode_sort_projection (library_id, sort_name, item_id);
CREATE TABLE IF NOT EXISTS emby_episode_projection_state (
	library_id bigint PRIMARY KEY,
	computed_at timestamp NOT NULL,
	row_count bigint NOT NULL DEFAULT 0,
	shelf_gate boolean NOT NULL DEFAULT true,
	merge_same boolean
);`

func ensureEpisodeTables(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, episodeTablesDDL); err != nil {
		return err
	}
	// emby_episode_projection_state.merge_same（P2-5）：老表幂等补列。
	// 先查 pg_attribute、缺列才 ALTER——ALTER TABLE ... ADD COLUMN IF
	// NOT EXISTS 即使列已存在也会取一次 AccessExclusiveLock，工人每轮
	// 重建都跑一遍会无谓地阻塞 readapi 投影门读这张状态表。列保持
	// 可空：补列后旧状态行是 NULL，readapi 门按「NULL 即不一致」
	// 安全回落 live，直到本轮重建 upsert 写入构建模式。
	var has bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM pg_attribute
		 WHERE attrelid = to_regclass('emby_episode_projection_state')
		   AND attname = 'merge_same' AND NOT attisdropped)`).Scan(&has); err != nil {
		return err
	}
	if !has {
		if _, err := tx.Exec(ctx, `ALTER TABLE emby_episode_projection_state
			ADD COLUMN IF NOT EXISTS merge_same boolean`); err != nil {
			return err
		}
	}
	return nil
}

// rebuildEpisodes 在同一事务里增量重建剧集投影：逐库取候选
// （未合并/未隐藏/未软删；货架门开时再滤 has_identity），按
// live 去重口径算主记录行，与现存行做脏检查 diff（新增批量
// CopyFrom、变更逐行更新、失效批量删），最后逐库刷新状态行
// （整轮时刻＋主记录数＋本轮货架门/merge_same 模式）。首次全量约 39 万条
// 候选、主记录约 25 万行：候选只取窄列、写侧 CopyFrom 分批，
// 不逐行往返；后续轮次只写 diff。
func (s *PgStore) rebuildEpisodes(ctx context.Context, tx pgx.Tx, libIDs []int64, libMergeSame map[int64]bool, shelfGate bool, now time.Time) (updated, deleted int, err error) {
	erows, err := tx.Query(ctx, `
		SELECT item_id, library_id, series_id, series_key, series_title_key,
		       season_number, episode_number, sort_name
		FROM emby_episode_sort_projection`)
	if err != nil {
		return 0, 0, err
	}
	existing := map[int64]episodeProjRow{}
	for erows.Next() {
		var r episodeProjRow
		if err := erows.Scan(&r.ItemID, &r.LibraryID, &r.SeriesID, &r.SeriesKey,
			&r.SeriesTitleKey, &r.SeasonNumber, &r.EpisodeNumber, &r.SortName); err != nil {
			erows.Close()
			return 0, 0, err
		}
		existing[r.ItemID] = r
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return 0, 0, err
	}

	// 逐库候选（窄行）＋全局收集 series id 集。
	perLib := map[int64][]episodeCand{}
	seriesIDs := map[int64]bool{}
	for _, libID := range libIDs {
		crows, err := tx.Query(ctx, `
			SELECT id, series_id, season_number, episode_number, sort_name,
			       poster_path, primary_image_url, tmdb_id,
			       (overview IS NOT NULL AND overview ~ '\S') AS has_overview,
			       COALESCE(has_identity, FALSE)
			FROM emby_items
			WHERE library_id = $1 AND `+episodeCandidatePredicate+`
			ORDER BY id ASC`, libID)
		if err != nil {
			return 0, 0, err
		}
		var cands []episodeCand
		for crows.Next() {
			var c episodeCand
			var posterPath, primaryImageURL, tmdbID *string
			if err := crows.Scan(&c.ID, &c.SeriesID, &c.SeasonNumber, &c.EpisodeNumber,
				&c.SortName, &posterPath, &primaryImageURL, &tmdbID,
				&c.HasOverview, &c.HasIdentity); err != nil {
				crows.Close()
				return 0, 0, err
			}
			c.LibraryID = libID
			// 优选标记口径与 readapi candRow 逐字一致（见
			// episodeCand 注释）；货架门在此按模式过滤候选集，
			// 与 live 的 identity 子句同位（去重之前）。
			c.HasPoster = strPtrVal(posterPath) != "" || strPtrVal(primaryImageURL) != ""
			c.HasTmdb = strings.TrimSpace(strPtrVal(tmdbID)) != ""
			if shelfGate && !c.HasIdentity {
				continue
			}
			cands = append(cands, c)
			if c.SeriesID != nil {
				seriesIDs[*c.SeriesID] = true
			}
		}
		crows.Close()
		if err := crows.Err(); err != nil {
			return 0, 0, err
		}
		perLib[libID] = cands
	}

	// series 窄行（取法对齐 readapi seriesKeyMap：按 id 直查、
	// 不带软删/隐藏过滤，软删剧的键仍参与分组）。
	seriesKeys := map[int64]string{}
	seriesTitleKeys := map[int64]string{}
	if len(seriesIDs) > 0 {
		ids := make([]int64, 0, len(seriesIDs))
		for id := range seriesIDs {
			ids = append(ids, id)
		}
		srows, err := tx.Query(ctx, `
			SELECT id, library_id, tmdb_id, name, production_year
			FROM emby_items WHERE id = ANY($1)`, ids)
		if err != nil {
			return 0, 0, err
		}
		found := map[int64]bool{}
		for srows.Next() {
			var sr seriesRow
			var year *int64
			if err := srows.Scan(&sr.ID, &sr.LibraryID, &sr.TmdbID, &sr.Name, &year); err != nil {
				srows.Close()
				return 0, 0, err
			}
			sr.ProductionYear = year
			found[sr.ID] = true
			seriesKeys[sr.ID] = seriesDedupKey(&sr, sr.ID)
			seriesTitleKeys[sr.ID] = seriesTitleKey(&sr)
		}
		srows.Close()
		if err := srows.Err(); err != nil {
			return 0, 0, err
		}
		for id := range seriesIDs {
			if !found[id] {
				seriesKeys[id] = seriesDedupKey(nil, id)
				seriesTitleKeys[id] = ""
			}
		}
	}

	// 逐库算主记录行并汇总。
	newRows := map[int64]episodeProjRow{}
	libCounts := map[int64]int{}
	for _, libID := range libIDs {
		rows := computeEpisodeRows(perLib[libID], seriesKeys, seriesTitleKeys, libMergeSame[libID])
		libCounts[libID] = len(rows)
		for _, r := range rows {
			newRows[r.ItemID] = r
		}
	}

	// diff：新增 CopyFrom 分批、变更逐行更新、失效批量删。
	var inserts []episodeProjRow
	for _, r := range newRows {
		old, ok := existing[r.ItemID]
		if !ok {
			inserts = append(inserts, r)
			continue
		}
		if !equalEpisodeRow(old, r) {
			if _, err := tx.Exec(ctx, `
				UPDATE emby_episode_sort_projection
				SET library_id = $2, series_id = $3, series_key = $4,
				    series_title_key = $5, season_number = $6,
				    episode_number = $7, sort_name = $8, computed_at = $9
				WHERE item_id = $1`,
				r.ItemID, r.LibraryID, r.SeriesID, r.SeriesKey, r.SeriesTitleKey,
				r.SeasonNumber, r.EpisodeNumber, r.SortName, now); err != nil {
				return 0, 0, err
			}
			updated++
		}
	}
	if len(inserts) > 0 {
		sort.Slice(inserts, func(i, j int) bool { return inserts[i].ItemID < inserts[j].ItemID })
		src := pgx.CopyFromSlice(len(inserts), func(i int) ([]any, error) {
			r := inserts[i]
			return []any{r.ItemID, r.LibraryID, r.SeriesID, r.SeriesKey,
				r.SeriesTitleKey, r.SeasonNumber, r.EpisodeNumber, r.SortName, now}, nil
		})
		if _, err := tx.CopyFrom(ctx,
			pgx.Identifier{"emby_episode_sort_projection"},
			[]string{"item_id", "library_id", "series_id", "series_key",
				"series_title_key", "season_number", "episode_number",
				"sort_name", "computed_at"}, src); err != nil {
			return 0, 0, err
		}
		updated += len(inserts)
	}
	var delIDs []int64
	for itemID := range existing {
		if _, ok := newRows[itemID]; !ok {
			delIDs = append(delIDs, itemID)
		}
	}
	if len(delIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM emby_episode_sort_projection WHERE item_id = ANY($1)`, delIDs); err != nil {
			return 0, 0, err
		}
		deleted = len(delIDs)
	}

	// 状态行：目标库逐库 upsert（整轮时刻＋行数＋货架门/merge_same
	// 构建模式）；非目标库的旧状态行删掉，避免 readapi 误判新鲜。
	for _, libID := range libIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_episode_projection_state
			  (library_id, computed_at, row_count, shelf_gate, merge_same)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (library_id) DO UPDATE
			SET computed_at = EXCLUDED.computed_at,
			    row_count = EXCLUDED.row_count,
			    shelf_gate = EXCLUDED.shelf_gate,
			    merge_same = EXCLUDED.merge_same`,
			libID, now, libCounts[libID], shelfGate, libMergeSame[libID]); err != nil {
			return 0, 0, err
		}
	}
	if len(libIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM emby_episode_projection_state
			WHERE library_id <> ALL($1)`, libIDs); err != nil {
			return 0, 0, err
		}
	} else {
		if _, err := tx.Exec(ctx, `DELETE FROM emby_episode_projection_state`); err != nil {
			return 0, 0, err
		}
	}
	return updated, deleted, nil
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// movieSeriesTablesDDL 与 deploy/migrations/20261214_movie_series_
// sort_projection.sql 逐字一致（幂等建表，存档与代码两处须同步）。
const movieSeriesTablesDDL = `
CREATE TABLE IF NOT EXISTS emby_movie_series_sort_projection (
	item_id bigint PRIMARY KEY,
	library_id bigint NOT NULL,
	dedup_key text NOT NULL DEFAULT '',
	item_type text NOT NULL,
	sort_name text,
	tmdb_id text,
	imdb_id text,
	tvdb_id text,
	has_poster boolean NOT NULL DEFAULT false,
	has_tmdb boolean NOT NULL DEFAULT false,
	has_overview boolean NOT NULL DEFAULT false,
	has_identity boolean NOT NULL DEFAULT false,
	is_winner boolean NOT NULL DEFAULT false,
	computed_at timestamp NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_order
	ON emby_movie_series_sort_projection (sort_name, item_id);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_lib
	ON emby_movie_series_sort_projection (library_id, sort_name, item_id);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_dedup
	ON emby_movie_series_sort_projection (dedup_key);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_tmdb
	ON emby_movie_series_sort_projection (tmdb_id) WHERE tmdb_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_imdb
	ON emby_movie_series_sort_projection (imdb_id) WHERE imdb_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_tvdb
	ON emby_movie_series_sort_projection (tvdb_id) WHERE tvdb_id IS NOT NULL;
CREATE TABLE IF NOT EXISTS emby_movie_series_projection_state (
	library_id bigint PRIMARY KEY,
	computed_at timestamp NOT NULL,
	row_count bigint NOT NULL DEFAULT 0,
	winner_count bigint NOT NULL DEFAULT 0,
	shelf_gate boolean NOT NULL DEFAULT true,
	merge_same boolean NOT NULL DEFAULT true
);`

func ensureMovieSeriesTables(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, movieSeriesTablesDDL)
	return err
}

// rebuildMovieSeries 在同一事务里增量重建 movie/series 全库
// SortName 序投影（C1 写侧影子，只写不对读）：逐库取候选
// （movie/series、未合并/未隐藏/未软删/非占位；货架门不在
// 构建时过滤，has_identity 随行落库），算成员行与现存行做
// 脏检查 diff（新增批量 CopyFrom、变更逐行更新、失效批量
// 删），最后逐库刷新状态行（整轮时刻＋成员行数＋赢家数＋
// 本轮货架门模式）。候选量级约 2.6 万窄行，首轮全量与后续
// diff 都在同一事务里完成，失败整轮回滚、旧行原样保留。
func (s *PgStore) rebuildMovieSeries(ctx context.Context, tx pgx.Tx, libIDs []int64, libMergeSame map[int64]bool, shelfGate bool, now time.Time) (updated, deleted int, err error) {
	erows, err := tx.Query(ctx, `
		SELECT item_id, library_id, dedup_key, item_type, sort_name,
		       tmdb_id, imdb_id, tvdb_id, has_poster, has_tmdb,
		       has_overview, has_identity, is_winner
		FROM emby_movie_series_sort_projection`)
	if err != nil {
		return 0, 0, err
	}
	existing := map[int64]movieSeriesRow{}
	for erows.Next() {
		var r movieSeriesRow
		if err := erows.Scan(&r.ItemID, &r.LibraryID, &r.DedupKey, &r.ItemType,
			&r.SortName, &r.TmdbID, &r.ImdbID, &r.TvdbID, &r.HasPoster,
			&r.HasTmdb, &r.HasOverview, &r.HasIdentity, &r.IsWinner); err != nil {
			erows.Close()
			return 0, 0, err
		}
		existing[r.ItemID] = r
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return 0, 0, err
	}

	newRows := map[int64]movieSeriesRow{}
	libCounts := map[int64]int{}
	libWinners := map[int64]int{}
	for _, libID := range libIDs {
		crows, err := tx.Query(ctx, `
			SELECT id, item_type, name, production_year, sort_name,
			       tmdb_id, imdb_id, tvdb_id, poster_path,
			       primary_image_url,
			       (overview IS NOT NULL AND overview ~ '\S') AS has_overview,
			       COALESCE(has_identity, FALSE)
			FROM emby_items
			WHERE library_id = $1 AND item_type IN ('movie','series')
			  AND merged_into_id IS NULL AND is_hidden = FALSE
			  AND deleted_at IS NULL AND is_announced IS NOT TRUE
			ORDER BY id ASC`, libID)
		if err != nil {
			return 0, 0, err
		}
		var cands []movieSeriesCand
		for crows.Next() {
			var c movieSeriesCand
			var posterPath, primaryImageURL *string
			if err := crows.Scan(&c.ID, &c.ItemType, &c.Name, &c.ProductionYear,
				&c.SortName, &c.TmdbID, &c.ImdbID, &c.TvdbID, &posterPath,
				&primaryImageURL, &c.HasOverview, &c.HasIdentity); err != nil {
				crows.Close()
				return 0, 0, err
			}
			c.LibraryID = libID
			// 优选标记口径与 readapi candRow 逐字一致（见
			// movieSeriesCand 注释）。
			c.HasPoster = strPtrVal(posterPath) != "" || strPtrVal(primaryImageURL) != ""
			c.HasTmdb = strings.TrimSpace(strPtrVal(c.TmdbID)) != ""
			cands = append(cands, c)
		}
		crows.Close()
		if err := crows.Err(); err != nil {
			return 0, 0, err
		}
		rows := computeMovieSeriesRows(cands, libMergeSame[libID], shelfGate)
		libCounts[libID] = len(rows)
		for _, r := range rows {
			if r.IsWinner {
				libWinners[libID]++
			}
			newRows[r.ItemID] = r
		}
	}

	// diff：新增 CopyFrom 分批、变更逐行更新、失效批量删。
	var inserts []movieSeriesRow
	for _, r := range newRows {
		old, ok := existing[r.ItemID]
		if !ok {
			inserts = append(inserts, r)
			continue
		}
		if !equalMovieSeriesRow(old, r) {
			if _, err := tx.Exec(ctx, `
				UPDATE emby_movie_series_sort_projection
				SET library_id = $2, dedup_key = $3, item_type = $4,
				    sort_name = $5, tmdb_id = $6, imdb_id = $7,
				    tvdb_id = $8, has_poster = $9, has_tmdb = $10,
				    has_overview = $11, has_identity = $12,
				    is_winner = $13, computed_at = $14
				WHERE item_id = $1`,
				r.ItemID, r.LibraryID, r.DedupKey, r.ItemType, r.SortName,
				r.TmdbID, r.ImdbID, r.TvdbID, r.HasPoster, r.HasTmdb,
				r.HasOverview, r.HasIdentity, r.IsWinner, now); err != nil {
				return 0, 0, err
			}
			updated++
		}
	}
	if len(inserts) > 0 {
		sort.Slice(inserts, func(i, j int) bool { return inserts[i].ItemID < inserts[j].ItemID })
		src := pgx.CopyFromSlice(len(inserts), func(i int) ([]any, error) {
			r := inserts[i]
			return []any{r.ItemID, r.LibraryID, r.DedupKey, r.ItemType,
				r.SortName, r.TmdbID, r.ImdbID, r.TvdbID, r.HasPoster,
				r.HasTmdb, r.HasOverview, r.HasIdentity, r.IsWinner, now}, nil
		})
		if _, err := tx.CopyFrom(ctx,
			pgx.Identifier{"emby_movie_series_sort_projection"},
			[]string{"item_id", "library_id", "dedup_key", "item_type",
				"sort_name", "tmdb_id", "imdb_id", "tvdb_id", "has_poster",
				"has_tmdb", "has_overview", "has_identity", "is_winner",
				"computed_at"}, src); err != nil {
			return 0, 0, err
		}
		updated += len(inserts)
	}
	var delIDs []int64
	for itemID := range existing {
		if _, ok := newRows[itemID]; !ok {
			delIDs = append(delIDs, itemID)
		}
	}
	if len(delIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM emby_movie_series_sort_projection WHERE item_id = ANY($1)`, delIDs); err != nil {
			return 0, 0, err
		}
		deleted = len(delIDs)
	}

	// 状态行：目标库逐库 upsert（整轮时刻＋成员数＋赢家数＋
	// 货架门/merge_same 构建模式）；非目标库的旧状态行删掉，
	// 避免读侧误判新鲜。
	for _, libID := range libIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_movie_series_projection_state
			  (library_id, computed_at, row_count, winner_count, shelf_gate, merge_same)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (library_id) DO UPDATE
			SET computed_at = EXCLUDED.computed_at,
			    row_count = EXCLUDED.row_count,
			    winner_count = EXCLUDED.winner_count,
			    shelf_gate = EXCLUDED.shelf_gate,
			    merge_same = EXCLUDED.merge_same`,
			libID, now, libCounts[libID], libWinners[libID], shelfGate, libMergeSame[libID]); err != nil {
			return 0, 0, err
		}
	}
	if len(libIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM emby_movie_series_projection_state
			WHERE library_id <> ALL($1)`, libIDs); err != nil {
			return 0, 0, err
		}
	} else {
		if _, err := tx.Exec(ctx, `DELETE FROM emby_movie_series_projection_state`); err != nil {
			return 0, 0, err
		}
	}
	return updated, deleted, nil
}
