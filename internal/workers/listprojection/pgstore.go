package listprojection

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// libraryEarliestPredicate 是列表投影「最早入库」查询的筛选谓词
// （movie/series 且未软删），与部分索引 WHERE 逐字一致：planner
// 只有能证明查询 WHERE 蕴含索引 WHERE 时才会选中部分索引。同
// 常量也用于实时计数查询（同含 item_type IN ('movie','series')
// AND deleted_at IS NULL，可被该部分索引覆盖）。
const libraryEarliestPredicate = `item_type IN ('movie','series') AND deleted_at IS NULL`

// libraryEarliestIndexDDL 是列表投影 MIN(date_added) 的部分索引：
// 线上 emby_items 41.8 万行里 movie/series 仅约 2.6 万行，部分索引
// 只收这类未软删行，每库 MIN 从全表扫（均值 368ms）降到索引扫。
// 存档见 deploy/migrations/20261229_item_lib_type_added_index.sql，
// 两处须同步。
const libraryEarliestIndexDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_lib_type_added
  ON emby_items (library_id, item_type, date_added)
  WHERE ` + libraryEarliestPredicate

// libraryEarliestSQL 是每库最早入库时间查询（与旧写法
// `SELECT MIN(date_added) ... AND item_type IN ('movie','series') AND deleted_at IS NULL`
// 结果等价，单测用真库逐库对拍）。为什么不用 MIN 聚合：线上实测
// MIN 时 planner 常放弃部分索引、改沿 idx_item_added(date_added, item_type)
// 从最早日期起深扫再逐行过滤 library_id（影库单次 50ms、无 movie/series
// 的库 1.2–1.8s）；而 (library_id, item_type, date_added) 对每个
// item_type 各取 ORDER BY date_added LIMIT 1 是一次索引尖峰查找，
// 两分支各 <0.1ms（线上 EXPLAIN 实测 0.36ms）。
// 分支里的 item_type 用字面量 'movie'/'series' 与部分索引 WHERE 逐字
// 对齐；ORDER BY date_added ASC 默认 NULLS LAST，空库/全 NULL 得 NULL，
// 与 MIN 忽略 NULL 的口径一致。
const libraryEarliestSQL = `
		SELECT MIN(d) FROM (
			(SELECT date_added AS d FROM emby_items
				WHERE library_id = $1 AND item_type = 'movie' AND deleted_at IS NULL
				ORDER BY date_added ASC LIMIT 1)
			UNION ALL
			(SELECT date_added AS d FROM emby_items
				WHERE library_id = $1 AND item_type = 'series' AND deleted_at IS NULL
				ORDER BY date_added ASC LIMIT 1)
		) e`

// EnsureIndexes 幂等建列表投影部分索引（工人启动时调用一次；
// dbx.EnsureIndex 预检 + CONCURRENTLY，索引已存在且 valid 时不执行
// DDL；失败由调用方只记日志、不挡启动）。
func EnsureIndexes(ctx context.Context, q dbx.Querier) error {
	_, err := dbx.EnsureIndex(ctx, q, "idx_item_lib_type_added", libraryEarliestIndexDDL)
	return err
}

// sourceFingerprintSQL 是轻量变更探针：一次查询取 emby_items 与
// emby_libraries 两张源表的累计写计数（pg_stat_all_tables 的
// n_tup_ins+n_tup_upd+n_tup_del）与库级统计重置时刻。只读系统视图，
// 不取表锁、不扫源表；任一张表不可见（不存在或统计列被权限隐藏）
// 时对应列返回 NULL，由 ChangeFingerprint 报错、调用方回落整库重建。
const sourceFingerprintSQL = `
SELECT (SELECT COALESCE(EXTRACT(EPOCH FROM stats_reset)::text, '')
          FROM pg_stat_database WHERE datname = current_database()),
       (SELECT (n_tup_ins + n_tup_upd + n_tup_del)::text
          FROM pg_stat_all_tables WHERE relid = to_regclass('emby_items')),
       (SELECT (n_tup_ins + n_tup_upd + n_tup_del)::text
          FROM pg_stat_all_tables WHERE relid = to_regclass('emby_libraries'))`

// ChangeFingerprint 实现 Store.ChangeFingerprint：轻量读取源表写
// 计数指纹。任一源表统计不可得时返回错误（调用方按「疑似有变」
// 处理回落整库重建，宁可多跑不漏刷）。
func (s *PgStore) ChangeFingerprint(ctx context.Context) (string, error) {
	var reset, itemOps, libOps *string
	if err := s.pool.QueryRow(ctx, sourceFingerprintSQL).Scan(&reset, &itemOps, &libOps); err != nil {
		return "", err
	}
	if reset == nil || itemOps == nil || libOps == nil {
		return "", fmt.Errorf("pg_stat_all_tables unavailable for list_projection source tables")
	}
	return *reset + ":" + *itemOps + ":" + *libOps, nil
}

// TouchFreshness 实现 Store.TouchFreshness：无变更空转轮只把 live
// 投影表逐库行的 computed_at 推到当前时刻（~库数行），不扫
// emby_items、不重写 child_count/earliest_added/cover_tag。biz
// 健康检查按 LIST_PROJECTION_MAX_STALE_SEC 判新鲜度
// （max(computed_at)），因此照常通过。表未建立或写入失败时返回
// 错误，由 Runner 回落整库重建。
func (s *PgStore) TouchFreshness(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `UPDATE emby_library_list_projection SET computed_at = $1`, time.Now())
	return err
}

// PgStore 是 Store 的 PG 实现：整库重建一事务。
type PgStore struct {
	pool     *pgxpool.Pool
	imageDir string
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool, imageDir string) *PgStore {
	return &PgStore{pool: pool, imageDir: imageDir}
}

type targetLib struct {
	ID        int64
	ItemCount *int64
	CoverPath *string
}

// coverTag 复刻 _cover_tag：无封面 → "1"；有封面 → 文件 mtime，读不到 → "1"。
func (s *PgStore) coverTag(coverPath *string) string {
	if coverPath == nil || *coverPath == "" {
		return "1"
	}
	abs := *coverPath
	if !filepath.IsAbs(abs) {
		abs, _ = filepath.Abs(filepath.Join(s.imageDir, abs))
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "1"
	}
	return fmt.Sprintf("%d", fi.ModTime().Unix())
}

func (s *PgStore) Rebuild(ctx context.Context) (Stats, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stats{}, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT id, item_count, cover_path FROM emby_libraries
		WHERE is_enabled = TRUE AND COALESCE(is_virtual, FALSE) = FALSE
		ORDER BY id ASC`)
	if err != nil {
		return Stats{}, err
	}
	var libs []targetLib
	for rows.Next() {
		var l targetLib
		if err := rows.Scan(&l.ID, &l.ItemCount, &l.CoverPath); err != nil {
			rows.Close()
			return Stats{}, err
		}
		libs = append(libs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Stats{}, err
	}

	// build_staging：先清空 staging 再写。
	if _, err := tx.Exec(ctx, `DELETE FROM emby_library_list_projection_staging`); err != nil {
		return Stats{}, err
	}
	now := time.Now()
	type stagedRow struct {
		libraryID     int64
		childCount    int64
		earliestAdded *time.Time
		coverTag      string
	}
	var staged []stagedRow
	for _, lib := range libs {
		var childCount int64
		if lib.ItemCount != nil {
			childCount = *lib.ItemCount
		} else {
			err := tx.QueryRow(ctx, `
				SELECT COUNT(*) FROM emby_items
				WHERE library_id = $1 AND `+libraryEarliestPredicate+`
				  AND merged_into_id IS NULL`, lib.ID).Scan(&childCount)
			if err != nil {
				return Stats{}, err
			}
		}
		var earliest *time.Time
		err := tx.QueryRow(ctx, libraryEarliestSQL, lib.ID).Scan(&earliest)
		if err != nil {
			return Stats{}, err
		}
		staged = append(staged, stagedRow{
			libraryID:     lib.ID,
			childCount:    childCount,
			earliestAdded: earliest,
			coverTag:      s.coverTag(lib.CoverPath),
		})
	}
	for _, r := range staged {
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_library_list_projection_staging
			  (library_id, child_count, earliest_added, cover_tag, computed_at)
			VALUES ($1,$2,$3,$4,$5)`,
			r.libraryID, r.childCount, r.earliestAdded, r.coverTag, now); err != nil {
			return Stats{}, err
		}
	}

	// switch_to_staging：校验 staging 覆盖全部目标库。
	targetIDs := map[int64]bool{}
	for _, lib := range libs {
		targetIDs[lib.ID] = true
	}
	srows, err := tx.Query(ctx, `SELECT library_id FROM emby_library_list_projection_staging`)
	if err != nil {
		return Stats{}, err
	}
	stagedIDs := map[int64]bool{}
	for srows.Next() {
		var id int64
		if err := srows.Scan(&id); err != nil {
			srows.Close()
			return Stats{}, err
		}
		stagedIDs[id] = true
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return Stats{}, err
	}
	var missing []int64
	for id := range targetIDs {
		if !stagedIDs[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sort.Slice(missing, func(i, j int) bool { return missing[i] < missing[j] })
		return Stats{}, fmt.Errorf("列表投影 staging 覆盖不全，缺库：%v", missing)
	}
	var liveIDs []int64
	lrows, err := tx.Query(ctx, `SELECT library_id FROM emby_library_list_projection`)
	if err != nil {
		return Stats{}, err
	}
	for lrows.Next() {
		var id int64
		if err := lrows.Scan(&id); err != nil {
			lrows.Close()
			return Stats{}, err
		}
		liveIDs = append(liveIDs, id)
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return Stats{}, err
	}
	deleted := 0
	for _, id := range liveIDs {
		if !targetIDs[id] {
			deleted++
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM emby_library_list_projection`); err != nil {
		return Stats{}, err
	}
	switched := 0
	sortedTargets := make([]int64, 0, len(targetIDs))
	for id := range targetIDs {
		sortedTargets = append(sortedTargets, id)
	}
	sort.Slice(sortedTargets, func(i, j int) bool { return sortedTargets[i] < sortedTargets[j] })
	stagedByID := map[int64]stagedRow{}
	for _, r := range staged {
		stagedByID[r.libraryID] = r
	}
	for _, id := range sortedTargets {
		r := stagedByID[id]
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_library_list_projection
			  (library_id, child_count, earliest_added, cover_tag, computed_at)
			VALUES ($1,$2,$3,$4,$5)`,
			r.libraryID, r.childCount, r.earliestAdded, r.coverTag, now); err != nil {
			return Stats{}, err
		}
		switched++
	}
	if err := tx.Commit(ctx); err != nil {
		return Stats{}, err
	}
	return Stats{Libraries: len(libs), Updated: switched, Deleted: deleted}, nil
}
