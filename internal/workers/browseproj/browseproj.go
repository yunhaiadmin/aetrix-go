// Package browseproj 是浏览投影（列表投影读模型）的写侧：四张表
// DDL、算法版本键、全量构建（staging 建好 → 覆盖校验 → 同一事
// 务内切 gen 指针 → 清旧代）、打脏入口与对账。
//
// 本单是 PR-1（影子投影，只写不对读）：不接读路径、不翻闸、不做
// 触发器与排水工人（PR-2）。代表选择与 live queryItems 逐字一
// 致：去重键＋选主的单源在 internal/dedup（MemberLess，无文件
// 因子）；候选阶段先挂货架门 identityClauseSQL；merge_same 关
// 库按 dedupPrimaryIDs 的 N4-3 门控全保留。
//
// 合并行口径（代码实证，见 ComputeRows 注释）：queryItems 的候
// 选条件 (item_type <> 'episode' OR merged_into_id IS NULL)
// 只剔合并 episode，合并 movie/series 仍进候选、dedupKeepIDs
// 不看 merged_into_id——合并行在开库里可以当选代表。本构建逐
// 字跟 live：候选不滤 merged_into_id；关库再按 N4-3 剔合并行。
// 设计 §3.3 的“未合并”成员口径与此有出入，等价测试用
// merged-wins 夹具钉死 live 语义，裁决见 PR 描述。
package browseproj

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dedup"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// BrowseProjectionDDL 是四张表的幂等 DDL，与
// deploy/migrations/20261209_browse_projection.sql 逐字一致
// （两处须同步；改一处必改另一处）。
const BrowseProjectionDDL = `
CREATE TABLE IF NOT EXISTS emby_browse_projection (
	library_id bigint NOT NULL,
	dedup_key text NOT NULL,
	item_id bigint NOT NULL,
	item_type text NOT NULL,
	title_key text NOT NULL DEFAULT '',
	year_key bigint,
	is_bound boolean NOT NULL DEFAULT false,
	is_representative boolean NOT NULL DEFAULT true,
	computed_at timestamp NOT NULL,
	gen bigint NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, dedup_key)
);
CREATE INDEX IF NOT EXISTS idx_browse_projection_lib_title
	ON emby_browse_projection (library_id, title_key, item_id);
CREATE INDEX IF NOT EXISTS idx_browse_projection_lib_year
	ON emby_browse_projection (library_id, year_key DESC NULLS LAST, item_id);
CREATE TABLE IF NOT EXISTS emby_browse_projection_dirty (
	item_id bigint PRIMARY KEY,
	library_id bigint NOT NULL,
	reason text NOT NULL DEFAULT '',
	enqueued_at timestamp NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_browse_projection_dirty_lib
	ON emby_browse_projection_dirty (library_id, enqueued_at);
CREATE TABLE IF NOT EXISTS emby_browse_projection_state (
	library_id bigint PRIMARY KEY,
	computed_at timestamp NOT NULL,
	row_count bigint NOT NULL DEFAULT 0,
	shelf_gate boolean NOT NULL DEFAULT true,
	algo_version bigint NOT NULL DEFAULT 1,
	gen bigint NOT NULL DEFAULT 0,
	dirty_depth bigint NOT NULL DEFAULT 0,
	oldest_dirty_at timestamp
);
CREATE TABLE IF NOT EXISTS emby_browse_projection_staging (
	library_id bigint NOT NULL,
	dedup_key text NOT NULL,
	item_id bigint NOT NULL,
	item_type text NOT NULL,
	title_key text NOT NULL DEFAULT '',
	year_key bigint,
	is_bound boolean NOT NULL DEFAULT false,
	is_representative boolean NOT NULL DEFAULT true,
	computed_at timestamp NOT NULL,
	gen bigint NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, dedup_key)
);
CREATE INDEX IF NOT EXISTS idx_browse_projection_staging_lib_title
	ON emby_browse_projection_staging (library_id, title_key, item_id);
CREATE INDEX IF NOT EXISTS idx_browse_projection_staging_lib_year
	ON emby_browse_projection_staging (library_id, year_key DESC NULLS LAST, item_id);`

// AlgoVersionKey 是投影算法版本键（system_configs）。
const AlgoVersionKey = "browse_projection_algo_version"

// DefaultAlgoVersion 是算法版本缺省值（键缺失/非法时回落）。
const DefaultAlgoVersion = 1

// EnsureTables 幂等建四张表（失败返回错误，调用方只记日志不挡启动）。
func EnsureTables(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, BrowseProjectionDDL)
	return err
}

// EnsureAlgoVersion 补种算法版本键（只补缺失行、永不改写存量）。
func EnsureAlgoVersion(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES ($1, $2)
		 ON CONFLICT (key) DO NOTHING`,
		AlgoVersionKey, strconv.Itoa(DefaultAlgoVersion))
	return err
}

// ReadAlgoVersion 读算法版本：键缺失/非法回 DefaultAlgoVersion。
func ReadAlgoVersion(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var raw *string
	err := pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, AlgoVersionKey).Scan(&raw)
	if err != nil {
		// 无行（sql.ErrNoRows）与查询失败都回缺省，不挡构建；
		// 调用方在日志里可见缺省回落。
		return DefaultAlgoVersion, nil
	}
	if raw == nil {
		return DefaultAlgoVersion, nil
	}
	if v, err := strconv.Atoi(strings.TrimSpace(*raw)); err == nil && v >= 1 {
		return v, nil
	}
	return DefaultAlgoVersion, nil
}

// Candidate 是一条构建候选窄行（movie/series；live 口径：
// 未隐藏/未软删/非占位行；货架门在 SQL 侧过滤，不在此处）。
// 注意：不取 file_path——live 选主无文件因子，取了就是误导。
type Candidate struct {
	ID              int64
	LibraryID       int64
	ItemType        string
	Name            *string
	ProductionYear  *int64
	TmdbID          *string
	ImdbID          *string
	ExternalIDs     *string
	PosterPath      *string
	PrimaryImageURL *string
	HasOverview     bool
	HasIdentity     bool
	MergedIntoID    *int64
}

// Member 返回本候选的选主四元组。
func (c Candidate) Member() dedup.Member {
	return dedup.Member{
		ID:       c.ID,
		Poster:   strVal(c.PosterPath) != "" || strVal(c.PrimaryImageURL) != "",
		Tmdb:     strings.TrimSpace(strVal(c.TmdbID)) != "",
		Overview: c.HasOverview,
	}
}

// ProjectionRow 是一行浏览投影（代表行）。
type ProjectionRow struct {
	LibraryID        int64
	DedupKey         string
	ItemID           int64
	ItemType         string
	TitleKey         string
	YearKey          *int64
	IsBound          bool
	IsRepresentative bool
}

// computeGrouped 是 ComputeRows 的全实现：分组＋选主，另返回组内
// 成员（对账打脏要组内全部成员 id；与 ComputeRows 同一函数出，
// 不许另写第二份分组逻辑）。
func computeGrouped(cands []Candidate, mergeSame bool) ([]ProjectionRow, map[string][]Candidate) {
	groups := map[string][]Candidate{}
	if !mergeSame {
		for _, c := range cands {
			if c.MergedIntoID != nil {
				continue
			}
			k := dedup.RawKey(c.ID)
			groups[k] = append(groups[k], c)
		}
		rows := make([]ProjectionRow, 0, len(groups))
		for _, members := range groups {
			rows = append(rows, toRow(members[0], dedup.RawKey(members[0].ID)))
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].ItemID < rows[j].ItemID })
		return rows, groups
	}
	var order []string
	for _, c := range cands {
		k, ok := dedup.KeyFor(ptrInt64(c.LibraryID), c.ItemType, c.TmdbID, c.Name, c.ProductionYear)
		if !ok {
			k = dedup.RawKey(c.ID)
		}
		if _, hit := groups[k]; !hit {
			order = append(order, k)
		}
		groups[k] = append(groups[k], c)
	}
	rows := make([]ProjectionRow, 0, len(order))
	for _, k := range order {
		members := groups[k]
		best := members[0]
		for _, m := range members[1:] {
			if dedup.MemberLess(m.Member(), best.Member()) {
				best = m
			}
		}
		rows = append(rows, toRow(best, k))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ItemID < rows[j].ItemID })
	return rows, groups
}

// ComputeRows 是选主纯函数（不带库）：把一库候选集算成投影行。
// mergeSame=true（开库）：按去重键分组、MemberLess 选主，一组一行；
// mergeSame=false（关库）：按 dedupPrimaryIDs 的 N4-3 门控——已合
// 并行剔除、未合并行全保留、不做归一；因主键是 (library_id,
// dedup_key)，关库的全保留行以 __raw__|<item_id> 为键落库（键只
// 是行身份，不参与分组），代表 id 全集与 live 逐字相等。
// 输出按 item_id 升序（写库确定性；展示序由读侧 ORDER BY 决定）。
func ComputeRows(cands []Candidate, mergeSame bool) []ProjectionRow {
	rows, _ := computeGrouped(cands, mergeSame)
	return rows
}

func toRow(c Candidate, key string) ProjectionRow {
	return ProjectionRow{
		LibraryID:        c.LibraryID,
		DedupKey:         key,
		ItemID:           c.ID,
		ItemType:         c.ItemType,
		TitleKey:         pinyin.Full(strVal(c.Name)),
		YearKey:          c.ProductionYear,
		IsBound:          c.HasIdentity,
		IsRepresentative: true,
	}
}

// LibraryBuildStat 是一库的构建统计。
type LibraryBuildStat struct {
	LibraryID int64
	Rows      int
	Gen       int64
}

// BuildStats 是全量构建统计。
type BuildStats struct {
	Libraries  int
	Rows       int
	PerLibrary []LibraryBuildStat
}

// BuildFull 全量构建：staging 建好 → 覆盖校验 → 同一事务内切
// gen 指针 → 清旧代。任一步失败回滚、live 投影原样保留
// （fail-closed）。重复跑代表行集一致（gen 依设计每轮 +1）。
func BuildFull(ctx context.Context, pool *pgxpool.Pool, shelfGate bool) (BuildStats, error) {
	var stats BuildStats
	if err := EnsureTables(ctx, pool); err != nil {
		return stats, fmt.Errorf("browseproj ensure tables: %w", err)
	}
	algoVersion, err := ReadAlgoVersion(ctx, pool)
	if err != nil {
		return stats, fmt.Errorf("browseproj read algo version: %w", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback(ctx)

	// 目标库：启用非虚拟库（与 itemproj 同口径）；merge_same 空按开。
	libRows, err := tx.Query(ctx, `
		SELECT id, merge_same FROM emby_libraries
		WHERE is_enabled = TRUE AND COALESCE(is_virtual, FALSE) = FALSE
		ORDER BY id ASC`)
	if err != nil {
		return stats, err
	}
	var libIDs []int64
	libMergeSame := map[int64]bool{}
	for libRows.Next() {
		var id int64
		var mergeSame *bool
		if err := libRows.Scan(&id, &mergeSame); err != nil {
			libRows.Close()
			return stats, err
		}
		libIDs = append(libIDs, id)
		libMergeSame[id] = mergeSame == nil || *mergeSame
	}
	libRows.Close()
	if err := libRows.Err(); err != nil {
		return stats, err
	}

	// 现存 state 的 gen（新代 = 旧代 +1，首建为 1）。
	genByLib := map[int64]int64{}
	if len(libIDs) > 0 {
		grows, err := tx.Query(ctx, `
			SELECT library_id, gen FROM emby_browse_projection_state
			WHERE library_id = ANY($1)`, libIDs)
		if err != nil {
			return stats, err
		}
		for grows.Next() {
			var id, g int64
			if err := grows.Scan(&id, &g); err != nil {
				grows.Close()
				return stats, err
			}
			genByLib[id] = g
		}
		grows.Close()
		if err := grows.Err(); err != nil {
			return stats, err
		}
	}

	// 逐库取候选、算行。
	now := time.Now()
	allRows := map[int64][]ProjectionRow{}
	newGen := map[int64]int64{}
	for _, libID := range libIDs {
		cands, err := fetchCandidates(ctx, tx, libID, shelfGate)
		if err != nil {
			return stats, err
		}
		rows := ComputeRows(cands, libMergeSame[libID])
		allRows[libID] = rows
		newGen[libID] = genByLib[libID] + 1
		stats.PerLibrary = append(stats.PerLibrary, LibraryBuildStat{
			LibraryID: libID, Rows: len(rows), Gen: newGen[libID],
		})
		stats.Rows += len(rows)
	}
	stats.Libraries = len(libIDs)

	// staging 建好（先清本轮旧内容）。
	if _, err := tx.Exec(ctx, `TRUNCATE emby_browse_projection_staging`); err != nil {
		return stats, err
	}
	var flat []ProjectionRow
	for _, libID := range libIDs {
		flat = append(flat, allRows[libID]...)
	}
	if len(flat) > 0 {
		src := pgx.CopyFromSlice(len(flat), func(i int) ([]any, error) {
			r := flat[i]
			return []any{r.LibraryID, r.DedupKey, r.ItemID, r.ItemType,
				r.TitleKey, r.YearKey, r.IsBound, true, now, newGen[r.LibraryID]}, nil
		})
		if _, err := tx.CopyFrom(ctx,
			pgx.Identifier{"emby_browse_projection_staging"},
			[]string{"library_id", "dedup_key", "item_id", "item_type",
				"title_key", "year_key", "is_bound", "is_representative",
				"computed_at", "gen"}, src); err != nil {
			return stats, err
		}
	}

	// 覆盖校验：staging 行数（逐库）＝ live 代表组数，否则抛错、
	// live 原样保留（本事务回滚）。
	if err := checkCoverage(ctx, tx, allRows); err != nil {
		return stats, err
	}

	// 切 gen：先清本库旧代行（主键是 (library_id, dedup_key)，
	// 新代行与旧代行同键，先插后删会撞主键），再把新代行从
	// staging 推进投影表。
	for _, libID := range libIDs {
		if _, err := tx.Exec(ctx, `
			DELETE FROM emby_browse_projection
			WHERE library_id = $1 AND gen <> $2`, libID, newGen[libID]); err != nil {
			return stats, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_browse_projection
			  (library_id, dedup_key, item_id, item_type, title_key,
			   year_key, is_bound, is_representative, computed_at, gen)
			SELECT library_id, dedup_key, item_id, item_type, title_key,
			       year_key, is_bound, is_representative, computed_at, gen
			FROM emby_browse_projection_staging
			WHERE library_id = $1`, libID); err != nil {
			return stats, err
		}
	}
	// 非目标库的投影行与状态行清掉（与 itemproj 同口径）。
	if len(libIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM emby_browse_projection WHERE library_id <> ALL($1)`, libIDs); err != nil {
			return stats, err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM emby_browse_projection_state WHERE library_id <> ALL($1)`, libIDs); err != nil {
			return stats, err
		}
	} else {
		if _, err := tx.Exec(ctx, `DELETE FROM emby_browse_projection`); err != nil {
			return stats, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM emby_browse_projection_state`); err != nil {
			return stats, err
		}
	}

	// 状态行：逐库 upsert（整轮时刻＋行数＋货架门模式＋算法版本＋
	// 新代＋脏队水位）。脏队水位直接读 dirty 表（PR-1 不排水，
	// 水位即当前积压；PR-2 排水后水位随之下降）。
	for _, libID := range libIDs {
		var dirtyDepth int64
		var oldestDirty *time.Time
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*), MIN(enqueued_at)
			FROM emby_browse_projection_dirty WHERE library_id = $1`,
			libID).Scan(&dirtyDepth, &oldestDirty); err != nil {
			return stats, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_browse_projection_state
			  (library_id, computed_at, row_count, shelf_gate,
			   algo_version, gen, dirty_depth, oldest_dirty_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (library_id) DO UPDATE
			SET computed_at = EXCLUDED.computed_at,
			    row_count = EXCLUDED.row_count,
			    shelf_gate = EXCLUDED.shelf_gate,
			    algo_version = EXCLUDED.algo_version,
			    gen = EXCLUDED.gen,
			    dirty_depth = EXCLUDED.dirty_depth,
			    oldest_dirty_at = EXCLUDED.oldest_dirty_at`,
			libID, now, len(allRows[libID]), shelfGate,
			algoVersion, newGen[libID], dirtyDepth, oldestDirty); err != nil {
			return stats, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return stats, err
	}
	return stats, nil
}

// checkCoverage 比对 staging 实际行数与 live 代表组数（逐库＋
// 总数）。不等即错——调用方回滚，live 原样保留。
func checkCoverage(ctx context.Context, tx pgx.Tx, expected map[int64][]ProjectionRow) error {
	rows, err := tx.Query(ctx, `
		SELECT library_id, COUNT(*) FROM emby_browse_projection_staging
		GROUP BY library_id`)
	if err != nil {
		return err
	}
	got := map[int64]int64{}
	var total int64
	for rows.Next() {
		var libID, n int64
		if err := rows.Scan(&libID, &n); err != nil {
			rows.Close()
			return err
		}
		got[libID] = n
		total += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var wantTotal int
	for libID, want := range expected {
		if got[libID] != int64(len(want)) {
			return fmt.Errorf("browseproj coverage mismatch: library %d staging=%d want=%d",
				libID, got[libID], len(want))
		}
		wantTotal += len(want)
	}
	if total != int64(wantTotal) {
		return fmt.Errorf("browseproj coverage mismatch: staging total=%d want=%d", total, wantTotal)
	}
	return nil
}

// querier 是 tx 与 pool 共用的查询面（候选查询只写一份）。
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// fetchCandidates 取一库候选窄行：movie/series、未隐藏/未软删/
// 非占位行；货架门开时先挂 identityClauseSQL（与 queryItems
// 同位：去重之前过滤）。ORDER BY id ASC（与 live 一期候选同序）。
func fetchCandidates(ctx context.Context, q querier, libID int64, shelfGate bool) ([]Candidate, error) {
	gate := ""
	if shelfGate {
		gate = " AND " + dedup.IdentityClauseSQL
	}
	rows, err := q.Query(ctx, `
		SELECT id, library_id, item_type, name, production_year,
		       tmdb_id, imdb_id, external_ids, poster_path,
		       primary_image_url,
		       (overview IS NOT NULL AND overview ~ '\S') AS has_overview,
		       COALESCE(has_identity, FALSE) AS has_identity,
		       merged_into_id
		FROM emby_items
		WHERE library_id = $1 AND item_type IN ('movie','series')
		  AND is_hidden = false AND deleted_at IS NULL
		  AND is_announced IS NOT TRUE`+gate+`
		ORDER BY id ASC`, libID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.ID, &c.LibraryID, &c.ItemType, &c.Name,
			&c.ProductionYear, &c.TmdbID, &c.ImdbID, &c.ExternalIDs,
			&c.PosterPath, &c.PrimaryImageURL, &c.HasOverview,
			&c.HasIdentity, &c.MergedIntoID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkDirty 把一批条目打脏（INSERT ... SELECT 取所属库；
// ON CONFLICT DO NOTHING，脏行已在时零写）。返回新入队数。
func MarkDirty(ctx context.Context, pool *pgxpool.Pool, itemIDs []int64, reason string) (int64, error) {
	if len(itemIDs) == 0 {
		return 0, nil
	}
	tag, err := pool.Exec(ctx, `
		INSERT INTO emby_browse_projection_dirty
		  (item_id, library_id, reason, enqueued_at)
		SELECT id, library_id, $2, NOW() FROM emby_items WHERE id = ANY($1)
		ON CONFLICT (item_id) DO NOTHING`, itemIDs, reason)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// MarkDirtyInLibrary 把一批条目按指定库打脏（条目已不在
// emby_items 时仍可记脏——供对账处理投影多余行）。
func MarkDirtyInLibrary(ctx context.Context, pool *pgxpool.Pool, libID int64, itemIDs []int64, reason string) (int64, error) {
	if len(itemIDs) == 0 {
		return 0, nil
	}
	tag, err := pool.Exec(ctx, `
		INSERT INTO emby_browse_projection_dirty
		  (item_id, library_id, reason, enqueued_at)
		SELECT unnest($2::bigint[]), $1, $3, NOW()
		ON CONFLICT (item_id) DO NOTHING`, libID, itemIDs, reason)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// StateRow 是一库的投影状态行。
type StateRow struct {
	LibraryID     int64
	ComputedAt    time.Time
	RowCount      int64
	ShelfGate     bool
	AlgoVersion   int64
	Gen           int64
	DirtyDepth    int64
	OldestDirtyAt *time.Time
}

// ReadState 读一库状态行（无行回 ok=false；其余错误原样返回，
// 不许把真 DB 错当成“无状态行”——调用方会据此把整库报缺失）。
func ReadState(ctx context.Context, pool *pgxpool.Pool, libID int64) (StateRow, bool, error) {
	var st StateRow
	err := pool.QueryRow(ctx, `
		SELECT library_id, computed_at, row_count, shelf_gate,
		       algo_version, gen, dirty_depth, oldest_dirty_at
		FROM emby_browse_projection_state WHERE library_id = $1`,
		libID).Scan(&st.LibraryID, &st.ComputedAt, &st.RowCount,
		&st.ShelfGate, &st.AlgoVersion, &st.Gen, &st.DirtyDepth,
		&st.OldestDirtyAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return st, false, nil
		}
		return st, false, err
	}
	return st, true, nil
}

// ReadProjectionRows 读一库 active gen 的投影行（按 item_id 升序）。
func ReadProjectionRows(ctx context.Context, pool *pgxpool.Pool, libID int64, gen int64) ([]ProjectionRow, error) {
	rows, err := pool.Query(ctx, `
		SELECT library_id, dedup_key, item_id, item_type, title_key,
		       year_key, is_bound
		FROM emby_browse_projection
		WHERE library_id = $1 AND gen = $2
		ORDER BY item_id ASC`, libID, gen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectionRow
	for rows.Next() {
		var r ProjectionRow
		if err := rows.Scan(&r.LibraryID, &r.DedupKey, &r.ItemID,
			&r.ItemType, &r.TitleKey, &r.YearKey, &r.IsBound); err != nil {
			return nil, err
		}
		r.IsRepresentative = true
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReconcileReport 是一库对账结果。
type ReconcileReport struct {
	LibraryID        int64
	ShelfGate        bool
	LiveCount        int
	ProjCount        int
	MissingIDs       []int64 // live 有、投影缺或代表不同
	ExtraIDs         []int64 // 投影有、live 无
	SampleMismatches int     // 抽样行键比对不符数
	MarkedDirty      int64
}

// ReconcileLibrary 抽一库做覆盖比对（设计 §3.2 兜底口径）：投影
// 行数 vs live 代表组数、抽样行键比对；对不上把差异组打脏
// （reason=reconcile）。markDirty=false 时只出报告、不写脏队。
// 抽样：按 item_id 取前 sampleSize 个两边共有的代表行，比对
// title_key/year_key/is_bound。
func ReconcileLibrary(ctx context.Context, pool *pgxpool.Pool, libID int64, shelfGate bool, sampleSize int, markDirty bool) (ReconcileReport, error) {
	var rep ReconcileReport
	rep.LibraryID = libID
	rep.ShelfGate = shelfGate
	if err := EnsureTables(ctx, pool); err != nil {
		return rep, err
	}
	// 本库 merge_same（缺库行按开）。
	mergeSame := true
	var ms *bool
	if err := pool.QueryRow(ctx,
		`SELECT merge_same FROM emby_libraries WHERE id = $1`, libID).Scan(&ms); err == nil && ms != nil {
		mergeSame = *ms
	}
	// live 侧：候选＋算行（与 BuildFull 同一路径；computeGrouped
	// 另给组内成员，打脏用）。
	cands, err := fetchCandidates(ctx, pool, libID, shelfGate)
	if err != nil {
		return rep, err
	}
	liveRows, groups := computeGrouped(cands, mergeSame)
	rep.LiveCount = len(liveRows)
	// 投影侧：active gen 行。
	st, ok, err := ReadState(ctx, pool, libID)
	if err != nil {
		return rep, err
	}
	var projRows []ProjectionRow
	if ok {
		projRows, err = ReadProjectionRows(ctx, pool, libID, st.Gen)
		if err != nil {
			return rep, err
		}
	}
	rep.ProjCount = len(projRows)
	// 比对：按 dedup_key 对齐代表 id；键在才比抽样字段。
	liveByKey := map[string]ProjectionRow{}
	liveMembers := map[string][]int64{}
	for _, r := range liveRows {
		liveByKey[r.DedupKey] = r
	}
	for k, members := range groups {
		ids := make([]int64, 0, len(members))
		for _, m := range members {
			ids = append(ids, m.ID)
		}
		liveMembers[k] = ids
	}
	projByKey := map[string]ProjectionRow{}
	for _, r := range projRows {
		projByKey[r.DedupKey] = r
	}
	var dirtyIDs []int64
	for k, lr := range liveByKey {
		pr, hit := projByKey[k]
		if !hit || pr.ItemID != lr.ItemID {
			rep.MissingIDs = append(rep.MissingIDs, lr.ItemID)
			dirtyIDs = append(dirtyIDs, liveMembers[k]...)
		}
	}
	for k, pr := range projByKey {
		if _, hit := liveByKey[k]; !hit {
			rep.ExtraIDs = append(rep.ExtraIDs, pr.ItemID)
			dirtyIDs = append(dirtyIDs, pr.ItemID)
		}
	}
	sort.Slice(rep.MissingIDs, func(i, j int) bool { return rep.MissingIDs[i] < rep.MissingIDs[j] })
	sort.Slice(rep.ExtraIDs, func(i, j int) bool { return rep.ExtraIDs[i] < rep.ExtraIDs[j] })
	// 抽样行键比对：两边共有的代表行，按 item_id 取前 N 个。
	var common []ProjectionRow
	for k, lr := range liveByKey {
		if pr, hit := projByKey[k]; hit && pr.ItemID == lr.ItemID {
			common = append(common, lr)
		}
	}
	sort.Slice(common, func(i, j int) bool { return common[i].ItemID < common[j].ItemID })
	if sampleSize > 0 && len(common) > sampleSize {
		common = common[:sampleSize]
	}
	for _, lr := range common {
		pr := projByKey[lr.DedupKey]
		if pr.TitleKey != lr.TitleKey || !int64PtrEqual(pr.YearKey, lr.YearKey) || pr.IsBound != lr.IsBound {
			rep.SampleMismatches++
			dirtyIDs = append(dirtyIDs, liveMembers[lr.DedupKey]...)
		}
	}
	if markDirty && len(dirtyIDs) > 0 {
		// 去重后打脏（库内口径）。
		seen := map[int64]bool{}
		var uniq []int64
		for _, id := range dirtyIDs {
			if !seen[id] {
				seen[id] = true
				uniq = append(uniq, id)
			}
		}
		n, err := MarkDirtyInLibrary(ctx, pool, libID, uniq, "reconcile")
		if err != nil {
			return rep, err
		}
		rep.MarkedDirty = n
	}
	return rep, nil
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func ptrInt64(v int64) *int64 { return &v }

func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
