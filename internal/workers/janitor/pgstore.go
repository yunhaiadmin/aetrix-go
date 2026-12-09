package janitor

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// PgStore 是 janitor 的 PG 实现。SQL 逐条对齐 Python 对应函数
// （见各方法注释），时间口径与 Python 一致：naive 本地时间
// （datetime.now()），pgx 对 timestamp 列按墙钟编解码。
type PgStore struct {
	pool     *pgxpool.Pool
	syscfg   *workers.SysConfig
	imageDir string
}

// NewPgStore 建存储层。imageDir 用于引用集的 is_cached_path 判定。
func NewPgStore(pool *pgxpool.Pool, imageDir string) *PgStore {
	return &PgStore{pool: pool, syscfg: workers.NewSysConfig(pool), imageDir: imageDir}
}

// ReapStaleSessions 对齐 maintenance.reap_stale_playback_sessions：
// 心跳过期（last_update_at 为空或早于 now-分钟数）的未结束会话逐条
// 收尾。结算腿现行是空转＋幂等标记（watch_settle.settle_session_row：
// rewards_settled_at 为空才落标记、计 settled），ended_at 取该行
// last_update_at（为空取 now）；逐条一事务，与 Python 逐条提交同
// 口径（一条失败不拖累其余行——Python 的结算失败被吞、提交失败才
// 会中断，本实现把单行错误记为该行跳过，见规格偏差 D-3）。
func (s *PgStore) ReapStaleSessions(ctx context.Context, staleMinutes int) (int, int, error) {
	now := time.Now()
	cutoff := now.Add(-time.Duration(staleMinutes) * time.Minute)
	rows, err := s.pool.Query(ctx, `
		SELECT id, rewards_settled_at FROM emby_playback_sessions
		WHERE ended_at IS NULL
		  AND (last_update_at IS NULL OR last_update_at < $1)`, cutoff)
	if err != nil {
		return 0, 0, err
	}
	type stale struct {
		id      int64
		settled bool
	}
	var list []stale
	for rows.Next() {
		var id int64
		var settledAt *time.Time
		if err := rows.Scan(&id, &settledAt); err != nil {
			rows.Close()
			return 0, 0, err
		}
		list = append(list, stale{id: id, settled: settledAt != nil})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	reaped, settled := 0, 0
	for _, row := range list {
		_, err := s.pool.Exec(ctx, `
			UPDATE emby_playback_sessions
			SET rewards_settled_at = COALESCE(rewards_settled_at, $1),
			    ended_at = COALESCE(last_update_at, $1)
			WHERE id = $2`, now, row.id)
		if err != nil {
			continue
		}
		reaped++
		if !row.settled {
			settled++
		}
	}
	return reaped, settled, nil
}

// PruneSessions 对齐 maintenance.prune_playback_sessions：保留期
// <=0 直接 0（默认关）；只删已结束且 start_time 早于保留界的行。
func (s *PgStore) PruneSessions(ctx context.Context, retentionDays float64) (int, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-time.Duration(retentionDays * float64(24*time.Hour)))
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM emby_playback_sessions
		WHERE ended_at IS NOT NULL AND start_time IS NOT NULL AND start_time < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// PurgeExpiredTokens 对齐 play_sign.purge_expired_tokens：删
// expires_at 非空且已过期的 token 行。
func (s *PgStore) PurgeExpiredTokens(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM emby_api_tokens
		WHERE expires_at IS NOT NULL AND expires_at < $1`, time.Now())
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// facetValues 复刻 facets.values_of 的单列口径：逗号切分、逐片
// strip、截断 200 字符（Python 按码点切片，这里按 rune）、去空、
// 去重保序。
func facetValues(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, piece := range strings.Split(text, ",") {
		v := strings.TrimSpace(piece)
		if r := []rune(v); len(r) > 200 {
			v = string(r[:200])
		}
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

var facetKinds = []struct {
	kind string
	col  int // rows 里列序：0 genres 1 studios 2 tags 3 platforms 4 networks
}{
	{"genre", 0}, {"studio", 1}, {"tag", 2}, {"platform", 3}, {"network", 4},
}

// facetItem 是一条待同步的条目分类列快照。
type facetItem struct {
	id   int64
	cols [5]string
}

// syncFacetsTx 在 tx 内对 items 先删旧关联行、再按文本列重建
// （facets.sync_items 口径）。FacetsBackfill（id 水位）与
// FacetsResyncModified（date_modified 水位，MB-15）共用。
func syncFacetsTx(ctx context.Context, tx pgx.Tx, items []facetItem) error {
	ids := make([]int64, 0, len(items))
	var fIDs []int64
	var fKinds, fValues []string
	for _, it := range items {
		ids = append(ids, it.id)
		for _, k := range facetKinds {
			for _, v := range facetValues(it.cols[k.col]) {
				fIDs = append(fIDs, it.id)
				fKinds = append(fKinds, k.kind)
				fValues = append(fValues, v)
			}
		}
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM emby_item_facets WHERE item_id = ANY($1)`, ids); err != nil {
		return err
	}
	if len(fIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_item_facets (item_id, kind, value)
			SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[])`,
			fIDs, fKinds, fValues); err != nil {
			return err
		}
	}
	return nil
}

// FacetsBackfill 对齐 facets.ensure_backfill：按 system_configs
// 水位 item_facets_backfill_max_id 增量推进，每批（默认 2000 条）
// 先删这批条目的旧关联行再按文本列重建（sync_items 口径），水位
// 与行变更同事务提交；返回本次处理的条目数。
func (s *PgStore) FacetsBackfill(ctx context.Context, batch int) (int, error) {
	raw, err := s.syscfg.Get(ctx, "item_facets_backfill_max_id", "0")
	if err != nil {
		return 0, err
	}
	watermark, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	total := 0
	for {
		rows, err := s.pool.Query(ctx, `
			SELECT id, COALESCE(genres,''), COALESCE(studios,''),
			       COALESCE(tags,''), COALESCE(platforms,''), COALESCE(networks,'')
			FROM emby_items WHERE id > $1 AND deleted_at IS NULL ORDER BY id ASC LIMIT $2`,
			watermark, batch)
		if err != nil {
			return total, err
		}
		var items []facetItem
		for rows.Next() {
			var it facetItem
			if err := rows.Scan(&it.id, &it.cols[0], &it.cols[1], &it.cols[2], &it.cols[3], &it.cols[4]); err != nil {
				rows.Close()
				return total, err
			}
			items = append(items, it)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		if len(items) == 0 {
			break
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return total, err
		}
		if err := syncFacetsTx(ctx, tx, items); err != nil {
			tx.Rollback(ctx)
			return total, err
		}
		watermark = items[len(items)-1].id
		if err := s.syscfg.SetTx(ctx, tx, "item_facets_backfill_max_id",
			strconv.FormatInt(watermark, 10), ""); err != nil {
			tx.Rollback(ctx)
			return total, err
		}
		if err := tx.Commit(ctx); err != nil {
			return total, err
		}
		total += len(items)
		if len(items) < batch {
			break
		}
	}
	return total, nil
}

// facetsResyncKey 是 FacetsResyncModified 的 date_modified 水位键
// （存已处理的最大 date_modified，RFC3339Nano）。
const facetsResyncKey = "item_facets_resync_modified_wm"

// facetsResyncOverlap 是重扫窗口的回叠量：容忍长事务晚提交把
// date_modified 写在水位之前（写路径均为执行时刻取时，回叠只是
// 兜底）；窗口内重扫幂等（delete+reinsert），无副作用。
const facetsResyncOverlap = 10 * time.Minute

// FacetsResyncModified（MB-15）：按 date_modified 水位增量重扫
// 分类列，补 id 水位回填覆盖不到的「水位过后改分类」缺口——
// Python 侧该同步由 models 的 before_flush/after_flush 钩子在同
// 事务完成，Go 无钩子，靠本方法周期收敛。分类列的两条写路径
// （enrich SaveItem / scan UpdateItemDiff）都 bump date_modified，
// 故 date_modified 是完备的变更信号。水位缺省零值：首轮全量
// 兜底重扫一遍（一次性成本，之后每轮只处理回叠窗口＋新增修改）。
func (s *PgStore) FacetsResyncModified(ctx context.Context, batch int) (int, error) {
	raw, err := s.syscfg.Get(ctx, facetsResyncKey, "")
	if err != nil {
		return 0, err
	}
	var wm time.Time
	if strings.TrimSpace(raw) != "" {
		wm, _ = time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	}
	since := wm.Add(-facetsResyncOverlap)
	if wm.IsZero() {
		since = time.Time{}
	}
	cursorT, cursorID := since, int64(0)
	total := 0
	for {
		rows, err := s.pool.Query(ctx, `
			SELECT id, COALESCE(genres,''), COALESCE(studios,''),
			       COALESCE(tags,''), COALESCE(platforms,''), COALESCE(networks,''), date_modified
			FROM emby_items
			WHERE deleted_at IS NULL AND date_modified IS NOT NULL
			  AND (date_modified, id) > ($1, $2)
			ORDER BY date_modified ASC, id ASC LIMIT $3`,
			cursorT, cursorID, batch)
		if err != nil {
			return total, err
		}
		var items []facetItem
		var lastDM time.Time
		var lastID int64
		for rows.Next() {
			var it facetItem
			var dm time.Time
			if err := rows.Scan(&it.id, &it.cols[0], &it.cols[1], &it.cols[2], &it.cols[3], &it.cols[4], &dm); err != nil {
				rows.Close()
				return total, err
			}
			items = append(items, it)
			lastDM, lastID = dm, it.id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		if len(items) == 0 {
			break
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return total, err
		}
		if err := syncFacetsTx(ctx, tx, items); err != nil {
			tx.Rollback(ctx)
			return total, err
		}
		if err := s.syscfg.SetTx(ctx, tx, facetsResyncKey,
			lastDM.Format(time.RFC3339Nano), ""); err != nil {
			tx.Rollback(ctx)
			return total, err
		}
		if err := tx.Commit(ctx); err != nil {
			return total, err
		}
		total += len(items)
		cursorT, cursorID = lastDM, lastID
		if len(items) < batch {
			break
		}
	}
	return total, nil
}

// FacetsPruneOrphans 对齐 facets.prune_orphans：一条 NOT EXISTS
// 删指向已不存在条目的关联行；PG 下同 Python 先 SET LOCAL 30s
// 超时。Python 该函数自吞异常返回 0——Go 返回 error、由 tick 的
// 分项隔离归 0，终态一致。
func (s *PgStore) FacetsPruneOrphans(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '30s'`); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM emby_item_facets
		WHERE NOT EXISTS (SELECT 1 FROM emby_items WHERE emby_items.id = emby_item_facets.item_id)`)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// LastContentBackfill 对齐 last_content.ensure_backfill：给
// last_content_added_at 仍为 NULL 且 date_added 非空的行补齐——
// 非 series 行取自身 date_added；series 行取其未软删单集
// date_added 最大值（无集回退自身）。每批 2000、逐批提交；首行
// id 重复即停（防无进展死循环，与 Python 同兜底）。其后另有
// 陈旧 series 重算相（MB-07，见函数尾）。
func (s *PgStore) LastContentBackfill(ctx context.Context, batch int) (int, error) {
	total := 0
	var lastFirstID int64 = -1
	for {
		rows, err := s.pool.Query(ctx, `
			SELECT id, COALESCE(item_type,'') FROM emby_items
			WHERE last_content_added_at IS NULL AND date_added IS NOT NULL AND deleted_at IS NULL
			ORDER BY id ASC LIMIT $1`, batch)
		if err != nil {
			return total, err
		}
		var plain, series []int64
		var firstID int64 = -1
		count := 0
		for rows.Next() {
			var id int64
			var typ string
			if err := rows.Scan(&id, &typ); err != nil {
				rows.Close()
				return total, err
			}
			if firstID < 0 {
				firstID = id
			}
			count++
			if typ == "series" {
				series = append(series, id)
			} else {
				plain = append(plain, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		if count == 0 {
			break
		}
		if firstID == lastFirstID {
			break
		}
		lastFirstID = firstID
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return total, err
		}
		if len(plain) > 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE emby_items SET last_content_added_at = date_added
				WHERE id = ANY($1)`, plain); err != nil {
				tx.Rollback(ctx)
				return total, err
			}
		}
		if len(series) > 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE emby_items AS i
				SET last_content_added_at = COALESCE(
					(SELECT MAX(c.date_added) FROM emby_items c
					 WHERE c.series_id = i.id AND c.deleted_at IS NULL),
					i.date_added)
				WHERE i.id = ANY($1)`, series); err != nil {
				tx.Rollback(ctx)
				return total, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return total, err
		}
		total += count
		if count < batch {
			break
		}
	}
	// 陈旧 series 重算相（MB-07）：Python 的 flush 钩子在集增删改 /
	// 改属时重算所属 series 的 last_content_added_at；Go 无钩子，
	// NULL 回填覆盖不到「值非空但子行 date_added 已更新」的行。
	// 候选＝series 且存在未软删子行 date_added 大于现值；更新公式
	// 与 NULL 相的 series 分支一致，更新后自动退出候选集（防死
	// 循环守卫同主相）。
	var lastStaleFirstID int64 = -1
	for {
		rows, err := s.pool.Query(ctx, `
			SELECT i.id FROM emby_items i
			WHERE i.item_type = 'series' AND i.deleted_at IS NULL
			  AND i.last_content_added_at IS NOT NULL
			  AND EXISTS (SELECT 1 FROM emby_items c
			              WHERE c.series_id = i.id AND c.deleted_at IS NULL
			                AND c.date_added > i.last_content_added_at)
			ORDER BY i.id ASC LIMIT $1`, batch)
		if err != nil {
			return total, err
		}
		var series []int64
		var firstID int64 = -1
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return total, err
			}
			if firstID < 0 {
				firstID = id
			}
			series = append(series, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		if len(series) == 0 || firstID == lastStaleFirstID {
			break
		}
		lastStaleFirstID = firstID
		tag, err := s.pool.Exec(ctx, `
			UPDATE emby_items AS i
			SET last_content_added_at = COALESCE(
				(SELECT MAX(c.date_added) FROM emby_items c
				 WHERE c.series_id = i.id AND c.deleted_at IS NULL),
				i.date_added)
			WHERE i.id = ANY($1)`, series)
		if err != nil {
			return total, err
		}
		total += int(tag.RowsAffected())
		if len(series) < batch {
			break
		}
	}
	return total, nil
}

// PruneScanDirStates 对齐 maintenance.prune_scan_dir_states：删
// 媒体库已不存在的扫描目录指纹行。
func (s *PgStore) PruneScanDirStates(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM emby_scan_dirs
		WHERE library_id NOT IN (SELECT id FROM emby_libraries)`)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// PruneScanRuns 对齐 maintenance.prune_scan_runs：先收集要删的 id
// （孤儿库行＋每库按 id 倒序越过 keep 的旧行，library_id 为 NULL
// 的行自成一组，与 SQLAlchemy == None 的 IS NULL 口径一致），
// 再一次性删。
func (s *PgStore) PruneScanRuns(ctx context.Context, keep int) (int, error) {
	var stale []int64
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM emby_scan_runs
		WHERE library_id NOT IN (SELECT id FROM emby_libraries)`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		stale = append(stale, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if keep > 0 {
		groups, err := s.pool.Query(ctx,
			`SELECT DISTINCT library_id FROM emby_scan_runs`)
		if err != nil {
			return 0, err
		}
		var libs []*int64
		for groups.Next() {
			var lib *int64
			if err := groups.Scan(&lib); err != nil {
				groups.Close()
				return 0, err
			}
			libs = append(libs, lib)
		}
		groups.Close()
		if err := groups.Err(); err != nil {
			return 0, err
		}
		for _, lib := range libs {
			var ids []int64
			var err error
			if lib == nil {
				ids, err = s.scanRunIDsBeyond(ctx,
					`SELECT id FROM emby_scan_runs WHERE library_id IS NULL
					 ORDER BY id DESC OFFSET $1`, keep)
			} else {
				ids, err = s.scanRunIDsBeyond(ctx,
					`SELECT id FROM emby_scan_runs WHERE library_id = $2
					 ORDER BY id DESC OFFSET $1`, keep, *lib)
			}
			if err != nil {
				return 0, err
			}
			stale = append(stale, ids...)
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM emby_scan_runs WHERE id = ANY($1)`, stale)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (s *PgStore) scanRunIDsBeyond(ctx context.Context, sql string, args ...any) ([]int64, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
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

// PurgeByRetention 是三类事件留痕共用的保留期清理（transfer_
// decisions.purge_expired_rounds / drive_error_events 与
// play_access_events 的 purge_expired_events 同形）：保留天数读
// system_configs（非法/无行回退默认），钳 [1,365]，删 created_at
// 早于 now-天数 的行。table 只由本包以字面量调用，非外部输入。
func (s *PgStore) PurgeByRetention(ctx context.Context, table, configKey string, defDays int) (int, error) {
	days := defDays
	raw, err := s.syscfg.Get(ctx, configKey, "")
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(raw) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			days = n
		}
	}
	if days < 1 {
		days = 1
	}
	if days > 365 {
		days = 365
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM `+table+` WHERE created_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// PruneAIUsage 对齐 maintenance.prune_ai_usage：删 day 字符串
// 早于「今天-keepDays」的每日用量行（字符串比较，与 Python 同
// 口径）；keepDays 下限 1。
func (s *PgStore) PruneAIUsage(ctx context.Context, keepDays int) (int, error) {
	if keepDays < 1 {
		keepDays = 1
	}
	cutoff := time.Now().Add(-time.Duration(keepDays) * 24 * time.Hour).Format("2006-01-02")
	tag, err := s.pool.Exec(ctx, `DELETE FROM ai_usage WHERE day < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// AnyScanRunning 对齐 _idle_gc_if_quiet 的前置判断：有 status=
// running 的扫描流水即视为在扫。
func (s *PgStore) AnyScanRunning(ctx context.Context) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM emby_scan_runs WHERE status = 'running')`).Scan(&ok)
	return ok, err
}

// MaxIDs 取条目与人物的当前最大 id（引用集快照的上界）。
func (s *PgStore) MaxIDs(ctx context.Context) (int64, int64, error) {
	var itemMax, peopleMax int64
	err := s.pool.QueryRow(ctx, `
		SELECT (SELECT COALESCE(MAX(id),0) FROM emby_items),
		       (SELECT COALESCE(MAX(id),0) FROM emby_people)`).Scan(&itemMax, &peopleMax)
	return itemMax, peopleMax, err
}

// ScanReferenced 全量构建引用集（上界内分批 5000 扫），对齐
// image_store._scan_referenced_basenames。
func (s *PgStore) ScanReferenced(ctx context.Context, itemCap, peopleCap int64, into map[string]bool) error {
	if err := s.absorbItems(ctx, 0, itemCap, into); err != nil {
		return err
	}
	return s.absorbPeople(ctx, 0, peopleCap, into)
}

// MergeReferenced 增量合并水位之后的新行引用（C-05），对齐
// image_store._referenced_state 的增量段。
func (s *PgStore) MergeReferenced(ctx context.Context, itemFrom, itemCap, peopleFrom, peopleCap int64, into map[string]bool) error {
	if itemCap > itemFrom {
		if err := s.absorbItems(ctx, itemFrom, itemCap, into); err != nil {
			return err
		}
	}
	if peopleCap > peopleFrom {
		if err := s.absorbPeople(ctx, peopleFrom, peopleCap, into); err != nil {
			return err
		}
	}
	return nil
}

func (s *PgStore) absorbItems(ctx context.Context, from, cap int64, into map[string]bool) error {
	last := from
	for last < cap {
		rows, err := s.pool.Query(ctx, `
			SELECT id, poster_path, backdrop_path FROM emby_items
			WHERE id > $1 AND id <= $2 AND deleted_at IS NULL ORDER BY id ASC LIMIT 5000`, last, cap)
		if err != nil {
			return err
		}
		count := 0
		for rows.Next() {
			var id int64
			var poster, backdrop *string
			if err := rows.Scan(&id, &poster, &backdrop); err != nil {
				rows.Close()
				return err
			}
			last = id
			count++
			for _, p := range []*string{poster, backdrop} {
				if p != nil && isCachedPath(*p, s.imageDir) {
					into[filepath.Base(*p)] = true
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if count == 0 {
			break
		}
	}
	return nil
}

func (s *PgStore) absorbPeople(ctx context.Context, from, cap int64, into map[string]bool) error {
	last := from
	for last < cap {
		rows, err := s.pool.Query(ctx, `
			SELECT id, image FROM emby_people
			WHERE id > $1 AND id <= $2 ORDER BY id ASC LIMIT 5000`, last, cap)
		if err != nil {
			return err
		}
		count := 0
		for rows.Next() {
			var id int64
			var image *string
			if err := rows.Scan(&id, &image); err != nil {
				rows.Close()
				return err
			}
			last = id
			count++
			if image == nil {
				continue
			}
			lower := strings.ToLower(*image)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				digest, ext := urlDigestExt(*image)
				into[digest+ext] = true
				into[digest+".webp"] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if count == 0 {
			break
		}
	}
	return nil
}
