// Package countsagg 是 /Items/Counts 的写侧物化聚合
// （2026-12-11 工程攻坚批 6b）。
//
// 旧口径每请求两次全表现算：按类型 COUNT(*)（生产实测
// 416k 行约 297ms）＋ phase3 去重计数 COUNT(DISTINCT ...)
// （约 159ms），合计约 456ms/请求。本包把两组计数改为
// emby_items 语句级触发器增量维护的两张小表：
//
//   - item_counts_agg：(library_key, item_type, is_deleted,
//     has_identity) → 行数。只收 is_hidden=false 的行；
//     library_key = COALESCE(library_id, -1)（NULL 库单独一桶，
//     scope=nil 全量时计入、scope 限定库时不计，与旧
//     library_id = ANY 口径一致）。
//   - item_counts_groups：phase3 去重组引用计数
//     (library_id, item_type, src, grp_key, is_deleted,
//     has_identity) → 行数。只收 movie/series、library_id
//     非空（旧口径 CAST(library_id AS TEXT)||'|'||key 在
//     library_id 为 NULL 时整键为 NULL、COUNT DISTINCT 不计）、
//     tmdb 优先于 imdb 的组键（与旧 CASE 口径逐项一致）。
//
// 读侧（readapi.computeCounts）按 gate/softDelete/scope
// 开关对小表求和；开关组合的语义与旧现算逐字段对拍
// （counts_agg_test.go 全组合验证）。物化表不存在或查询
// 失败时读侧回落旧现算，功能不丢。
//
// 触发器异常一律吞掉并 RAISE WARNING，绝不阻断业务写
// 路径（同批 4 claim_groups 口径）；代价是极端情况下
// 物化漂移，靠 COUNTS_AGG_REBUILD=1 强制全量重建兜底。
// TRUNCATE emby_items 不触发 DELETE 触发器（生产无此
// 操作），若发生须手动 REBUILD。
package countsagg

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// TableDDL 是两张物化表。存档见
// deploy/migrations/20261211_counts_agg.sql，两处同步。
const TableDDL = `
CREATE TABLE IF NOT EXISTS item_counts_agg (
	library_key bigint NOT NULL,
	item_type text NOT NULL,
	is_deleted boolean NOT NULL,
	has_identity boolean NOT NULL,
	n bigint NOT NULL,
	PRIMARY KEY (library_key, item_type, is_deleted, has_identity)
);
CREATE TABLE IF NOT EXISTS item_counts_groups (
	library_id bigint NOT NULL,
	item_type text NOT NULL,
	src text NOT NULL,
	grp_key text NOT NULL,
	is_deleted boolean NOT NULL,
	has_identity boolean NOT NULL,
	n bigint NOT NULL,
	PRIMARY KEY (library_id, item_type, src, grp_key, is_deleted, has_identity)
);`

// aggDelta 是单行集的 agg 增量 SELECT 体：rows 是过渡表名，
// sign 是 +1/-1。只收 is_hidden=false（旧口径恒过滤）。
func aggDelta(rows, sign string) string {
	return `SELECT COALESCE(r.library_id, -1) AS library_key,
		COALESCE(r.item_type, '') AS item_type,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, ` + sign + ` AS n
	FROM ` + rows + ` r WHERE r.is_hidden = false`
}

// groupDelta 是单行集的去重组增量 SELECT 体。组键口径与
// 旧 phase3 COUNT(DISTINCT CASE...) 逐项一致：tmdb 非空
// （TRIM 后）用 tmdb 键，否则 imdb 非空用 imdb 键。
func groupDelta(rows, sign string) string {
	return `SELECT r.library_id, r.item_type, src, grp_key,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, ` + sign + ` AS n
	FROM (
		SELECT r.*,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN 'tmdb' ELSE 'imdb' END AS src,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN TRIM(r.tmdb_id) ELSE TRIM(r.imdb_id) END AS grp_key
		FROM ` + rows + ` r
		WHERE r.is_hidden = false
		  AND r.item_type IN ('movie', 'series')
		  AND r.library_id IS NOT NULL
	) r WHERE grp_key IS NOT NULL AND grp_key <> ''`
}

// applyDelta 生成「增量 CTE → upsert 两表 → 清零组行」的
// 函数体片段。deltaAgg/deltaGroups 是 UNION ALL 后的增量
// SELECT（列序与 aggDelta/groupDelta 一致）。
func applyDelta(deltaAgg, deltaGroups string) string {
	return `
	WITH d AS (` + deltaAgg + `),
	g AS (SELECT library_key, item_type, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4)
	INSERT INTO item_counts_agg (library_key, item_type, is_deleted, has_identity, n)
	SELECT library_key, item_type, is_deleted, has_identity, dn FROM g WHERE dn <> 0
	ON CONFLICT (library_key, item_type, is_deleted, has_identity)
	DO UPDATE SET n = item_counts_agg.n + EXCLUDED.n;
	WITH d AS (` + deltaGroups + `),
	g AS (SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4, 5, 6),
	u AS (INSERT INTO item_counts_groups
		(library_id, item_type, src, grp_key, is_deleted, has_identity, n)
		SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, dn
		FROM g WHERE dn <> 0
		ON CONFLICT (library_id, item_type, src, grp_key, is_deleted, has_identity)
		DO UPDATE SET n = item_counts_groups.n + EXCLUDED.n
		RETURNING library_id, item_type, src, grp_key, is_deleted, has_identity)
	DELETE FROM item_counts_groups t USING u
	WHERE t.library_id = u.library_id AND t.item_type = u.item_type
	  AND t.src = u.src AND t.grp_key = u.grp_key
	  AND t.is_deleted = u.is_deleted AND t.has_identity = u.has_identity
	  AND t.n <= 0;`
}

func syncFunc(name, body string) string {
	return `
CREATE OR REPLACE FUNCTION ` + name + `() RETURNS trigger AS $fn$
BEGIN
	BEGIN
` + body + `
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'item counts agg sync failed: %', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;`
}

// FuncDDL 生成同步函数/重建函数/触发器 DDL。
func FuncDDL() string {
	// UPDATE 只处理相关列真变更的行：无关列更新（probe、
	// 播放进度等高频写）不引发增量。过渡表不许与
	// UPDATE OF 列清单同用，函数内按 IS DISTINCT FROM 过滤。
	cols := []string{"item_type", "library_id", "is_hidden",
		"deleted_at", "has_identity", "tmdb_id", "imdb_id"}
	var distinct []string
	for _, c := range cols {
		distinct = append(distinct, "o."+c+" IS DISTINCT FROM n."+c)
	}
	changed := "(" + strings.Join(distinct, " OR ") + ")"
	updOld := `(SELECT o.* FROM old_rows o LEFT JOIN new_rows n ON n.id = o.id
		WHERE n.id IS NULL OR ` + changed + `)`
	updNew := `(SELECT n.* FROM new_rows n LEFT JOIN old_rows o ON o.id = n.id
		WHERE o.id IS NULL OR ` + changed + `)`

	ins := applyDelta(aggDelta("new_rows", "1"), groupDelta("new_rows", "1"))
	del := applyDelta(aggDelta("old_rows", "-1"), groupDelta("old_rows", "-1"))
	upd := applyDelta(
		aggDelta(updOld, "-1")+" UNION ALL "+aggDelta(updNew, "1"),
		groupDelta(updOld, "-1")+" UNION ALL "+groupDelta(updNew, "1"))

	rebuild := `
CREATE OR REPLACE FUNCTION item_counts_rebuild() RETURNS void AS $fn$
BEGIN
	DELETE FROM item_counts_agg;
	DELETE FROM item_counts_groups;
	INSERT INTO item_counts_agg (library_key, item_type, is_deleted, has_identity, n)
	SELECT library_key, item_type, is_deleted, has_identity, COUNT(*)
	FROM (` + aggDelta("emby_items", "1") + `) s
	GROUP BY 1, 2, 3, 4;
	INSERT INTO item_counts_groups
		(library_id, item_type, src, grp_key, is_deleted, has_identity, n)
	SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, COUNT(*)
	FROM (` + groupDelta("emby_items", "1") + `) s
	GROUP BY 1, 2, 3, 4, 5, 6;
END;
$fn$ LANGUAGE plpgsql;`

	return syncFunc("item_counts_sync_ins", ins) +
		syncFunc("item_counts_sync_upd", upd) +
		syncFunc("item_counts_sync_del", del) +
		rebuild + `
DROP TRIGGER IF EXISTS trg_item_counts_ins ON emby_items;
DROP TRIGGER IF EXISTS trg_item_counts_upd ON emby_items;
DROP TRIGGER IF EXISTS trg_item_counts_del ON emby_items;
CREATE TRIGGER trg_item_counts_ins
	AFTER INSERT ON emby_items
	REFERENCING NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION item_counts_sync_ins();
CREATE TRIGGER trg_item_counts_upd
	AFTER UPDATE ON emby_items
	REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION item_counts_sync_upd();
CREATE TRIGGER trg_item_counts_del
	AFTER DELETE ON emby_items
	REFERENCING OLD TABLE AS old_rows
	FOR EACH STATEMENT EXECUTE FUNCTION item_counts_sync_del();`
}

// DDLVersionKey 是函数/触发器 DDL（FuncDDL）在 system_configs 里记录
// 的已应用版本哈希键（SHA256，见 dbx.DDLVersionHash）。
const DDLVersionKey = "startup_ddl_hash:countsagg_funcs"

// FuncDDL 建出的对象名：版本哈希未变时用来轻量核实它们确实还在
// （被手工删掉/回滚后仍会重放 DDL 而不是盲信哈希）。
var (
	ddlTriggerNames = []string{"trg_item_counts_ins", "trg_item_counts_upd", "trg_item_counts_del"}
	ddlFuncNames    = []string{"item_counts_sync_ins()", "item_counts_sync_upd()", "item_counts_sync_del()", "item_counts_rebuild()"}
)

// Ensure 幂等建表/函数/触发器；表新建或
// COUNTS_AGG_REBUILD=1 时全量重建。重建在事务内先锁
// emby_items 写（SHARE ROW EXCLUSIVE）再回填，避免回填
// 窗口内的并发写被触发器与回填双计/漏计；回填量级为
// 一次全表聚合（生产约 0.5 秒），只在首次建表/强制
// 重建时发生。失败返回错误，调用方只记日志（读侧回落
// 旧现算）。
//
// 2026-12-30 启动期 DDL 死锁根治：
//   - 整个 ensure 包在 dbx.WithStartupDDLLockConn 的会话级 advisory lock
//     里跨进程串行，不再与 enrich 认领组的触发器 DDL 互抢
//     emby_items 锁（step179 生产 40P01）；事务就开在这条持锁连接
//     上（不另向池借第二条连接，避免等待者占满池时自锁）；
//   - FuncDDL 的文本哈希记在 system_configs（DDLVersionKey）：哈希
//     未变且函数/触发器经系统目录核实都在时，完全跳过 DROP/CREATE
//     TRIGGER 与 CREATE OR REPLACE FUNCTION（旧实现每次启动无条件
//     执行，事务内对 emby_items 取 AccessExclusiveLock，是新旧镜像
//     滚动重启时抢锁死锁的根源）。
func Ensure(ctx context.Context, pool *pgxpool.Pool) error {
	return dbx.WithStartupDDLLockConn(ctx, pool, func(ctx context.Context, conn *pgxpool.Conn) error {
		if conn == nil {
			return errors.New("countsagg: nil pool")
		}
		return ensureLocked(ctx, conn)
	})
}

func ensureLocked(ctx context.Context, conn *pgxpool.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('item_counts_agg_ensure', 0))`); err != nil {
		return err
	}
	var existed bool
	if err := tx.QueryRow(ctx,
		`SELECT to_regclass('item_counts_agg') IS NOT NULL
		    AND to_regclass('item_counts_groups') IS NOT NULL`).Scan(&existed); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, TableDDL); err != nil {
		return err
	}
	funcDDL := FuncDDL()
	hash := dbx.DDLVersionHash(funcDDL)
	if !dbx.DDLVersionApplied(ctx, tx, DDLVersionKey, hash, func(ctx context.Context, q dbx.Querier) (bool, error) {
		trgOK, err := dbx.TriggersPresent(ctx, q, "emby_items", ddlTriggerNames)
		if err != nil || !trgOK {
			return false, err
		}
		return dbx.FunctionsPresent(ctx, q, ddlFuncNames)
	}) {
		if _, err := tx.Exec(ctx, funcDDL); err != nil {
			return err
		}
		if err := dbx.SaveDDLVersion(ctx, tx, DDLVersionKey, hash); err != nil {
			return err
		}
	}
	if !existed || os.Getenv("COUNTS_AGG_REBUILD") == "1" {
		if _, err := tx.Exec(ctx,
			`LOCK TABLE emby_items IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT item_counts_rebuild()`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `ANALYZE item_counts_agg`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `ANALYZE item_counts_groups`); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
