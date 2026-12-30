package enrich

// claim_groups.go —— 批 4（工程攻坚）：enrich 认领增量组表。
//
// 旧口径每次重建组快照都要对全部 pending 现算
// GROUP BY COALESCE(series_id,id)（含 identify 的 external_ids
// LIKE 谓词与 parentReady 子查询），台账实测约 66 分钟 DB
// CPU/天（L-012）。本文件把组聚合改为写侧增量维护：
// emby_items 上的语句级触发器在任一认领相关列变更时，按组
// （gid=COALESCE(series_id,id)）重算该组的变体聚合行；认领时
// 只查变体表排序取前 400 组，组员认领仍走 claimGroupMembers
// 实时谓词校验（功能口径不变，组表只决定「先看哪些组」）。
//
// 变体维度 = 认领时才定的三个开关：queue（""/identify/fill）
// × skip_episode × ban_hold，共 12 行/组上限。due 依赖当前
// 时刻、无法静态物化：每变体分 A 集（always-due：next_retry
// 为空或 repair 置顶）与 T 集（定时重试）两套聚合 + T 集
// min/max next_retry。查表时：T 全到期或无 T → A∪T 精确；
// T 全未到期 → A 精确（A 空则整组不可认领）；中间态
// （T 部分到期）先按 A∪T 上界排序取组，再对取到的中间态组
// 按实时谓词精确重算聚合后重排——取组上限之外的中间态组
// 排序可能与旧现算有界偏差，与现行快照 300 秒陈旧同类，
// 组员级谓词保证不误认领、不丢组（下轮快照再看）。
//
// parentReady 在重算时按当时父级状态精确求值：父级（series/
// season）与集同 gid 时其状态变更触发同组重算；跨组父级
// （season 的 series_id 与集不一致）靠 parent_id 反查补算
// 集所在组。ENRICH_CLAIM_EPISODE_PARENT_READY 关时组表口径
// 不适用，认领自动回落旧现算路径。
//
// 触发器异常一律吞掉并 RAISE WARNING，绝不阻断业务写路径；
// 代价是极端情况下组表漂移，靠 kill-switch
// ENRICH_CLAIM_GROUPS_TABLE=0 回落旧路径、
// ENRICH_CLAIM_GROUPS_REBUILD=1 强制全量重建兜底。
// TRUNCATE emby_items 不触发 DELETE 触发器（生产无此操作），
// 若发生须手动 REBUILD。

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

// claimGroupVariants 是变体维度全集（与触发器 VALUES 一致）。
var claimGroupVariants = [][3]any{
	{"", false, false}, {"", false, true}, {"", true, false}, {"", true, true},
	{QueueIdentify, false, false}, {QueueIdentify, false, true},
	{QueueIdentify, true, false}, {QueueIdentify, true, true},
	{QueueFill, false, false}, {QueueFill, false, true},
	{QueueFill, true, false}, {QueueFill, true, true},
}

// claimGroupAggSelect 是组聚合 INSERT 的 SELECT 体：memberWhere
// 限定组员范围（单组重算或全量重建），groupBy 含 gid 与
// library_id。谓词与 buildClaimPredicates 除 due 外逐项一致
// （due 拆 A/T 集；skip/ban/queue 拆变体维度）。
func claimGroupAggSelect(memberWhere string) string {
	var vals []string
	for _, v := range claimGroupVariants {
		vals = append(vals, fmt.Sprintf("('%s',%v,%v)", v[0], v[1], v[2]))
	}
	return fmt.Sprintf(`
		SELECT COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		       v.queue, v.skip_episode, v.ban_hold,
		       COUNT(*) FILTER (WHERE m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE m.always_due),
		       MAX(m.date_added) FILTER (WHERE m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE m.always_due), false),
		       COUNT(*) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE NOT m.always_due),
		       MAX(m.date_added) FILTER (WHERE NOT m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE NOT m.always_due), false),
		       MIN(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due)
		FROM (
			SELECT emby_items.*,
			       (enrich_next_retry_at IS NULL OR repair_requested_at IS NOT NULL) AS always_due,
			       item_type IN ('series','season') AS is_gate,
			       %s AS is_identify
			FROM emby_items
			WHERE %s
			  AND enrich_status='pending'
			  AND metadata_locked IS NOT TRUE
			  AND is_announced IS NOT TRUE
			  AND merged_into_id IS NULL
			  AND %s
		) m
		CROSS JOIN (VALUES %s) AS v(queue, skip_episode, ban_hold)
		WHERE (v.queue='fill' OR m.manual_unbound IS NOT TRUE)
		  AND (NOT v.skip_episode OR m.item_type<>'episode')
		  AND (NOT v.ban_hold OR m.enrich_priority<>-20)
		  AND (v.queue='' OR (v.queue='identify') = m.is_identify)
		GROUP BY COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		         v.queue, v.skip_episode, v.ban_hold`,
		identifyFilterSQL(), memberWhere, parentReadySQL, strings.Join(vals, ","))
}

const claimGroupsTableDDL = `
CREATE TABLE IF NOT EXISTS enrich_claim_groups (
	gid bigint NOT NULL,
	library_id bigint NOT NULL,
	queue text NOT NULL,
	skip_episode boolean NOT NULL,
	ban_hold boolean NOT NULL,
	a_count bigint NOT NULL,
	a_max_priority bigint,
	a_max_date_added timestamptz,
	a_gate boolean NOT NULL,
	t_count bigint NOT NULL,
	t_max_priority bigint,
	t_max_date_added timestamptz,
	t_gate boolean NOT NULL,
	min_next_retry_at timestamptz,
	max_next_retry_at timestamptz,
	-- sort_* 是 A∪T 上界排序键（静态可索引）：取组先按它索引序
	-- 取候选池，再在 Go 按 due 精确键重排截断。
	sort_prio bigint GENERATED ALWAYS AS (GREATEST(a_max_priority, t_max_priority)) STORED,
	sort_date timestamptz GENERATED ALWAYS AS (GREATEST(a_max_date_added, t_max_date_added)) STORED,
	PRIMARY KEY (gid, library_id, queue, skip_episode, ban_hold)
);
CREATE INDEX IF NOT EXISTS idx_enrich_claim_groups_variant
	ON enrich_claim_groups (queue, skip_episode, ban_hold,
		sort_prio DESC NULLS FIRST, sort_date DESC NULLS FIRST)
	INCLUDE (gid, library_id, a_count, a_max_priority, a_max_date_added,
	         a_gate, t_count, t_max_priority, t_max_date_added, t_gate,
	         min_next_retry_at, max_next_retry_at);`

// claimGroupsFuncDDL 生成重算/同步函数与触发器 DDL。
func claimGroupsFuncDDL() string {
	recomputeOne := claimGroupAggSelect(
		`(series_id = p_gid OR (series_id IS NULL AND id = p_gid))`)
	rebuildAll := claimGroupAggSelect(`TRUE`)
	cols := `enrich_status, metadata_locked, is_announced, manual_unbound,
		merged_into_id, deleted_at, item_type, series_id, parent_id,
		library_id, tmdb_id, imdb_id, external_ids, enrich_priority,
		enrich_next_retry_at, repair_requested_at, date_added`
	syncFn := func(name, collect string) string {
		return fmt.Sprintf(`
CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS $fn$
DECLARE
	gids bigint[];
	g bigint;
BEGIN
	BEGIN
		%s
		IF gids IS NOT NULL THEN
			FOREACH g IN ARRAY gids LOOP
				PERFORM pg_advisory_xact_lock(hashtextextended('enrich_claim_group:' || g::text, 0));
				DELETE FROM enrich_claim_groups WHERE gid = g;
				INSERT INTO enrich_claim_groups %s;
			END LOOP;
		END IF;
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'enrich claim groups sync failed: %%', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;`, name, collect,
			strings.Replace(recomputeOne, "p_gid", "g", -1))
	}
	collectNew := `
		SELECT ARRAY(SELECT DISTINCT gg FROM (
			SELECT COALESCE(series_id, id) AS gg FROM new_rows
			UNION
			SELECT COALESCE(e.series_id, e.id) FROM emby_items e
			WHERE e.parent_id IN (SELECT id FROM new_rows)
		) s ORDER BY gg) INTO gids;`
	collectOld := `
		SELECT ARRAY(SELECT DISTINCT gg FROM (
			SELECT COALESCE(series_id, id) AS gg FROM old_rows
			UNION
			SELECT COALESCE(e.series_id, e.id) FROM emby_items e
			WHERE e.parent_id IN (SELECT id FROM old_rows)
		) s ORDER BY gg) INTO gids;`
	// transition table 不许与 UPDATE OF 列清单同用：全 UPDATE
	// 触发，函数内按相关列 IS DISTINCT FROM 过滤真变更行，
	// 无关列更新（如 probe）不引发重算。
	colList := strings.ReplaceAll(cols, "\n", " ")
	collectBoth := fmt.Sprintf(`
		WITH changed AS (
			SELECT n.id, COALESCE(n.series_id, n.id) AS gg
			FROM new_rows n LEFT JOIN old_rows o ON o.id = n.id
			WHERE o.id IS NULL OR (o.%s) IS DISTINCT FROM (n.%s)
			UNION
			SELECT o.id, COALESCE(o.series_id, o.id)
			FROM old_rows o LEFT JOIN new_rows n ON n.id = o.id
			WHERE n.id IS NULL OR (o.%s) IS DISTINCT FROM (n.%s)
		)
		SELECT ARRAY(SELECT DISTINCT gg FROM (
			SELECT gg FROM changed
			UNION
			SELECT COALESCE(e.series_id, e.id) FROM emby_items e
			WHERE e.parent_id IN (SELECT id FROM changed)
		) s ORDER BY gg) INTO gids;`,
		strings.ReplaceAll(colList, ",", ", o."),
		strings.ReplaceAll(colList, ",", ", n."),
		strings.ReplaceAll(colList, ",", ", o."),
		strings.ReplaceAll(colList, ",", ", n."))
	return syncFn("enrich_claim_groups_sync_ins", collectNew) +
		syncFn("enrich_claim_groups_sync_upd", collectBoth) +
		syncFn("enrich_claim_groups_sync_del", collectOld) + fmt.Sprintf(`
CREATE OR REPLACE FUNCTION enrich_claim_groups_rebuild() RETURNS void AS $fn$
BEGIN
	DELETE FROM enrich_claim_groups;
	INSERT INTO enrich_claim_groups %s;
END;
$fn$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_enrich_claim_groups_ins ON emby_items;
DROP TRIGGER IF EXISTS trg_enrich_claim_groups_upd ON emby_items;
DROP TRIGGER IF EXISTS trg_enrich_claim_groups_del ON emby_items;
CREATE TRIGGER trg_enrich_claim_groups_ins
	AFTER INSERT ON emby_items
	REFERENCING NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION enrich_claim_groups_sync_ins();
CREATE TRIGGER trg_enrich_claim_groups_upd
	AFTER UPDATE ON emby_items
	REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION enrich_claim_groups_sync_upd();
CREATE TRIGGER trg_enrich_claim_groups_del
	AFTER DELETE ON emby_items
	REFERENCING OLD TABLE AS old_rows
	FOR EACH STATEMENT EXECUTE FUNCTION enrich_claim_groups_sync_del();`,
		rebuildAll)
}

// claimGroupsDDLVersionKey 是认领组函数/触发器 DDL 在 system_configs
// 里记录的已应用版本哈希键（SHA256，见 dbx.DDLVersionHash）。
const claimGroupsDDLVersionKey = "startup_ddl_hash:enrich_claim_groups_funcs"

// claimGroupsFuncDDL 建出的对象名：版本哈希未变时用来轻量核实它们
// 确实还在（被删后仍会重放 DDL 而不是盲信哈希）。
var (
	claimGroupsDDLTriggers = []string{
		"trg_enrich_claim_groups_ins", "trg_enrich_claim_groups_upd", "trg_enrich_claim_groups_del",
	}
	claimGroupsDDLFuncs = []string{
		"enrich_claim_groups_sync_ins()", "enrich_claim_groups_sync_upd()",
		"enrich_claim_groups_sync_del()", "enrich_claim_groups_rebuild()",
	}
)

// ensureClaimGroupTable 幂等建表/函数/触发器；表新建或
// ENRICH_CLAIM_GROUPS_REBUILD=1 时全量重建。失败返回 false，
// 认领回落旧现算路径且下轮重试（不缓存失败）。
//
// 2026-12-30 启动期 DDL 死锁根治：
//   - 整个 ensure 包在 dbx.WithStartupDDLLock 的会话级 advisory lock
//     里跨进程串行（step179：旧实现在事务内无条件 DROP/CREATE
//     TRIGGER 对 emby_items 取 AccessExclusiveLock，与 biz 启动期的
//     CIC / countsagg 触发器 DDL 互抢锁，40P01 死锁拖慢 biz 34 秒）；
//   - 函数/触发器 DDL（claimGroupsFuncDDL）按文本 SHA256 做版本门：
//     哈希未变且触发器/函数经系统目录核实都在时，完全跳过
//     DROP/CREATE TRIGGER 与 CREATE OR REPLACE FUNCTION。
func (e *Env) ensureClaimGroupTable(ctx context.Context) bool {
	cs := e.claimsState()
	cs.mu.Lock()
	if cs.groupsTableReady {
		cs.mu.Unlock()
		return true
	}
	cs.mu.Unlock()

	if err := dbx.WithStartupDDLLockConn(ctx, e.Pool, func(ctx context.Context, conn *pgxpool.Conn) error {
		if conn == nil {
			return fmt.Errorf("nil pool")
		}
		return e.ensureClaimGroupTableTx(ctx, conn)
	}); err != nil {
		e.Log.Warn("enrich claim groups ensure failed", slog.Any("err", err))
		return false
	}
	cs.mu.Lock()
	cs.groupsTableReady = true
	cs.mu.Unlock()
	return true
}

// ensureClaimGroupTableTx 在启动期 DDL 锁的持锁连接上完成建表/函数/
// 触发器/回填的事务（调用方负责 advisory lock）。
func (e *Env) ensureClaimGroupTableTx(ctx context.Context, conn *pgxpool.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	var existed bool
	if err := tx.QueryRow(ctx,
		`SELECT to_regclass('enrich_claim_groups') IS NOT NULL`).Scan(&existed); err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	if _, err := tx.Exec(ctx, claimGroupsTableDDL); err != nil {
		return fmt.Errorf("table: %w", err)
	}
	funcDDL := claimGroupsFuncDDL()
	hash := dbx.DDLVersionHash(funcDDL)
	if !dbx.DDLVersionApplied(ctx, tx, claimGroupsDDLVersionKey, hash, func(ctx context.Context, q dbx.Querier) (bool, error) {
		trgOK, err := dbx.TriggersPresent(ctx, q, "emby_items", claimGroupsDDLTriggers)
		if err != nil || !trgOK {
			return false, err
		}
		return dbx.FunctionsPresent(ctx, q, claimGroupsDDLFuncs)
	}) {
		if _, err := tx.Exec(ctx, funcDDL); err != nil {
			return fmt.Errorf("func: %w", err)
		}
		if err := dbx.SaveDDLVersion(ctx, tx, claimGroupsDDLVersionKey, hash); err != nil {
			return fmt.Errorf("record ddl version: %w", err)
		}
	}
	if !existed || envx.FlagZeroOnly(os.Getenv("ENRICH_CLAIM_GROUPS_REBUILD"), false) {
		if _, err := tx.Exec(ctx, `SELECT enrich_claim_groups_rebuild()`); err != nil {
			return fmt.Errorf("rebuild: %w", err)
		}
		// 回填后立即 ANALYZE：否则统计信息陈旧时规划器可能弃
		// 索引序扫描改全表排序，冷启动取组退化。
		if _, err := tx.Exec(ctx, `ANALYZE enrich_claim_groups`); err != nil {
			return fmt.Errorf("analyze: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// claimGroupRow 是查表取组的一行（含中间态标记与排序键）。
type claimGroupRow struct {
	claimGroup
	prio   *int64
	middle bool
}

// fetchClaimGroupsFromTable 查变体表取组：先按 sort_* 上界键
// 索引序取候选池（fetchLimit+400），再按 due 精确键在 Go
// 重排截断；中间态组按实时谓词精确重算聚合。排序键与旧现算
// GROUP BY 的 ORDER BY 逐项一致。ok=false 表示查表失败，
// 调用方回落旧路径。
func (e *Env) fetchClaimGroupsFromTable(ctx context.Context, pred claimPredicates,
	queue string, skipEp, ban bool, now time.Time, fetchLimit int) ([]claimGroup, bool) {
	freshCutoff := time.Time{}
	hasFresh := false
	if hours := envx.IntPlain(os.Getenv("ENRICH_FRESH_FIRST_HOURS"), 48); hours > 0 {
		hasFresh = true
		freshCutoff = now.Add(-time.Duration(hours) * time.Hour)
	}
	turn := e.libraryTurn()
	fairness := envx.FlagZeroOnly(os.Getenv("ENRICH_LIBRARY_FAIRNESS"), true)
	rows, err := e.Pool.Query(ctx, `
		SELECT gid, library_id,
		       a_count, a_max_priority, a_max_date_added, a_gate,
		       t_count, t_max_priority, t_max_date_added, t_gate,
		       min_next_retry_at, max_next_retry_at
		FROM enrich_claim_groups
		WHERE queue=$1 AND skip_episode=$2 AND ban_hold=$3
		  AND (a_count>0 OR min_next_retry_at<=$4)
		ORDER BY sort_prio DESC NULLS FIRST, sort_date DESC NULLS FIRST
		LIMIT $5`, queue, skipEp, ban, now, fetchLimit+400)
	if err != nil {
		e.Log.Warn("enrich claim groups table query failed", slog.Any("err", err))
		return nil, false
	}
	defer rows.Close()
	var out []claimGroupRow
	for rows.Next() {
		var r claimGroupRow
		var aCount, tCount int64
		var aPrio, tPrio *int64
		var aDate, tDate, minRetry, maxRetry *time.Time
		var aGate, tGate bool
		if err := rows.Scan(&r.GID, &r.Lib,
			&aCount, &aPrio, &aDate, &aGate,
			&tCount, &tPrio, &tDate, &tGate,
			&minRetry, &maxRetry); err != nil {
			e.Log.Warn("enrich claim groups table scan failed", slog.Any("err", err))
			return nil, false
		}
		// due 精确键：T 全未到期 → A 集；其余先按 A∪T，
		// 中间态（T 部分到期）随后精确重算。
		if aCount > 0 && minRetry != nil && minRetry.After(now) {
			r.prio, r.Gate = aPrio, aGate
			if aDate != nil {
				r.Latest = *aDate
			}
		} else {
			r.prio = claimMaxI64p(aPrio, tPrio)
			r.Gate = aGate || tGate
			if d := claimMaxTimep(aDate, tDate); d != nil {
				r.Latest = *d
			}
			r.middle = tCount > 0 && minRetry != nil && !minRetry.After(now) &&
				maxRetry != nil && maxRetry.After(now)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		e.Log.Warn("enrich claim groups table rows failed", slog.Any("err", err))
		return nil, false
	}

	// 中间态组：按实时谓词精确重算聚合，消失的组剔除。
	for i := range out {
		if !out[i].middle {
			continue
		}
		prio, latest, gate, ok := e.exactGroupAgg(ctx, pred, out[i].GID, out[i].Lib)
		if !ok {
			out[i].GID = -1
			continue
		}
		out[i].prio = prio
		out[i].Latest = latest
		out[i].Gate = gate
	}
	sort.SliceStable(out, func(i, j int) bool {
		return claimGroupLess(out[i], out[j], hasFresh, freshCutoff, fairness, turn)
	})
	groups := make([]claimGroup, 0, fetchLimit)
	for _, r := range out {
		if r.GID < 0 {
			continue
		}
		groups = append(groups, r.claimGroup)
		if len(groups) >= fetchLimit {
			break
		}
	}
	return groups, true
}

// exactGroupAgg 按实时认领谓词重算单组聚合（中间态校正）。
func (e *Env) exactGroupAgg(ctx context.Context, pred claimPredicates, gid, lib int64) (*int64, time.Time, bool, bool) {
	args := append([]any{}, pred.args...)
	args = append(args, gid, lib)
	q := fmt.Sprintf(`
		SELECT COUNT(*), MAX(enrich_priority), MAX(date_added),
		       COALESCE(MAX(CASE WHEN item_type IN ('series','season') THEN 1 ELSE 0 END), 0)
		FROM emby_items
		WHERE %s AND COALESCE(series_id, id)=$%d AND COALESCE(library_id, 0)=$%d`,
		pred.where, len(args)-1, len(args))
	var count int64
	var prio *int64
	var latest *time.Time
	var gate int
	if err := e.Pool.QueryRow(ctx, q, args...).Scan(&count, &prio, &latest, &gate); err != nil || count == 0 {
		return nil, time.Time{}, false, false
	}
	var latestT time.Time
	if latest != nil {
		latestT = *latest
	}
	return prio, latestT, gate == 1, true
}

// claimGroupLess 复刻旧 ORDER BY：优先级 DESC（NULL 最前）、
// 新鲜桶、库轮转桶、最新日期 DESC（NULL 最前）。
func claimGroupLess(a, b claimGroupRow, hasFresh bool, freshCutoff time.Time, fairness bool, turn *int64) bool {
	if (a.prio == nil) != (b.prio == nil) {
		return a.prio == nil
	}
	if a.prio != nil && *a.prio != *b.prio {
		return *a.prio > *b.prio
	}
	if hasFresh {
		fa, fb := freshBucket(a.Latest, freshCutoff), freshBucket(b.Latest, freshCutoff)
		if fa != fb {
			return fa < fb
		}
	}
	if fairness && turn != nil {
		la, lb := 0, 0
		if a.Lib == *turn {
			la = 1
		}
		if b.Lib == *turn {
			lb = 1
		}
		if la != lb {
			return la < lb
		}
	}
	// Latest 零值代表 MAX(date_added) 为 NULL，旧口径 DESC 时最前。
	az, bz := a.Latest.IsZero(), b.Latest.IsZero()
	if az != bz {
		return az
	}
	return a.Latest.After(b.Latest)
}

func freshBucket(latest, cutoff time.Time) int {
	if !latest.IsZero() && !latest.Before(cutoff) {
		return 0
	}
	return 1
}

func claimMaxI64p(a, b *int64) *int64 {
	if a == nil {
		return b
	}
	if b == nil || *a >= *b {
		return a
	}
	return b
}

func claimMaxTimep(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil || !a.Before(*b) {
		return a
	}
	return b
}
