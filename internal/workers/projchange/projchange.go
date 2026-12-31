// Package projchange 是列表投影（listprojection）与条目排序投影
// （itemproj）共用的源表变更指纹：只认与投影内容相关的列写入。
//
// 背景（2026-12-31 生产量测）：两工人原先用 pg_stat_all_tables 的
// 整表写计数（n_tup_ins+upd+del）作指纹判空转。emby_items /
// emby_libraries 上任何一列的写入都会打变指纹——probe_status、
// 播放进度、scan_progress、动态库 next_refresh_at 等与投影无关的
// 高频写让空转跳过频繁失效：item_sort_projection 119 轮只跳过
// 45 轮，其余每轮整表重建（逐库拉约 31.9 万 episode 候选＋
// 30 万现存投影行进 Go 做 diff，轮时长约 5 秒），而绝大多数轮次
// updated=0。list_projection 同理 299 轮只跳过 186 轮。
//
// 改法：语句级触发器只盯投影相关列（UPDATE OF 列清单），相关
// 写入时对一条序列 nextval；指纹 = 序列当前值。无关列写入零
// 触发、零逐行开销（语句级，不物化过渡表）；序列 nextval 不取
// 行锁，批量写不串行化。INSERT/DELETE/TRUNCATE 一律推进（新行
// 可能进候选集；season 等无关类型插入会多触发一轮重建，扫描期
// 本来就要重建，可接受）。
//
// 触发器/序列未就绪（ensure 失败或尚未跑）时 Fingerprint 回落
// 旧 pg_stat 整表写计数口径，行为与改版前一致，宁可多跑不漏刷。
// 兜底强制重刷窗口（两工人各自的 idleForceRefreshWindow）不变。
package projchange

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// SequenceName 是相关变更版本号序列。
const SequenceName = "proj_source_version_seq"

// itemColumns 是 emby_items 上与两套投影内容相关的列（并集）：
//   - listprojection：library_id/item_type/merged_into_id/
//     deleted_at/date_added（child_count 与 earliest_added）；
//   - itemproj：library_id/item_type/name/production_year/
//     merged_into_id/is_hidden/deleted_at/is_announced/series_id/
//     season_number/episode_number/sort_name/poster_path/
//     primary_image_url/tmdb_id/imdb_id/tvdb_id/overview/
//     has_identity（候选集、排序键与选主标记）。
//
// 新增投影读列时必须同步补进本清单，否则该列变化要等兜底窗口
// 才反映（最迟 idleForceRefreshWindow）。
var itemColumns = []string{
	"library_id", "item_type", "name", "production_year",
	"merged_into_id", "is_hidden", "deleted_at", "is_announced",
	"series_id", "season_number", "episode_number", "sort_name",
	"poster_path", "primary_image_url", "tmdb_id", "imdb_id",
	"tvdb_id", "overview", "has_identity", "date_added",
}

// libraryColumns 是 emby_libraries 上与两套投影相关的列（并集）：
// 目标库判定（is_enabled/is_virtual）、merge_same、listprojection
// 的 item_count 与 cover_path（cover_tag）。
var libraryColumns = []string{
	"is_enabled", "is_virtual", "merge_same", "item_count", "cover_path",
}

// FuncDDL 生成序列/触发函数/触发器 DDL。存档见
// deploy/migrations/20261231_proj_source_version.sql，两处须同步
// （单测逐字核对）。
func FuncDDL() string {
	return `
CREATE SEQUENCE IF NOT EXISTS ` + SequenceName + `;
CREATE OR REPLACE FUNCTION proj_source_bump() RETURNS trigger AS $fn$
BEGIN
	PERFORM nextval('` + SequenceName + `');
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_proj_source_items_ins ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_items_upd ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_items_del ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_items_trunc ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_libs_ins ON emby_libraries;
DROP TRIGGER IF EXISTS trg_proj_source_libs_upd ON emby_libraries;
DROP TRIGGER IF EXISTS trg_proj_source_libs_del ON emby_libraries;
DROP TRIGGER IF EXISTS trg_proj_source_libs_trunc ON emby_libraries;
CREATE TRIGGER trg_proj_source_items_ins
	AFTER INSERT ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_items_upd
	AFTER UPDATE OF ` + strings.Join(itemColumns, ", ") + ` ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_items_del
	AFTER DELETE ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_items_trunc
	AFTER TRUNCATE ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_ins
	AFTER INSERT ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_upd
	AFTER UPDATE OF ` + strings.Join(libraryColumns, ", ") + ` ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_del
	AFTER DELETE ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_trunc
	AFTER TRUNCATE ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();`
}

// DDLVersionKey 是 FuncDDL 在 system_configs 里记录的已应用版本
// 哈希键（与 countsagg 同口径：哈希未变且对象经目录核实都在时
// 完全跳过 DROP/CREATE TRIGGER，避免启动期抢 emby_items 锁）。
const DDLVersionKey = "startup_ddl_hash:projchange_funcs"

var (
	ddlItemTriggers = []string{
		"trg_proj_source_items_ins", "trg_proj_source_items_upd",
		"trg_proj_source_items_del", "trg_proj_source_items_trunc",
	}
	ddlLibTriggers = []string{
		"trg_proj_source_libs_ins", "trg_proj_source_libs_upd",
		"trg_proj_source_libs_del", "trg_proj_source_libs_trunc",
	}
	ddlFuncNames = []string{"proj_source_bump()"}
)

// Ensure 幂等建序列/函数/触发器（worker 启动时调用；失败返回
// 错误，调用方只记日志——Fingerprint 会回落 pg_stat 口径）。
// 与 countsagg.Ensure 同口径：会话级 advisory lock 跨进程串行、
// DDL 哈希门跳过无变化重放。
func Ensure(ctx context.Context, pool *pgxpool.Pool) error {
	return dbx.WithStartupDDLLockConn(ctx, pool, func(ctx context.Context, conn *pgxpool.Conn) error {
		if conn == nil {
			return errors.New("projchange: nil pool")
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('proj_source_version_ensure', 0))`); err != nil {
			return err
		}
		ddl := FuncDDL()
		hash := dbx.DDLVersionHash(ddl)
		if !dbx.DDLVersionApplied(ctx, tx, DDLVersionKey, hash, func(ctx context.Context, q dbx.Querier) (bool, error) {
			ok, err := dbx.TriggersPresent(ctx, q, "emby_items", ddlItemTriggers)
			if err != nil || !ok {
				return false, err
			}
			ok, err = dbx.TriggersPresent(ctx, q, "emby_libraries", ddlLibTriggers)
			if err != nil || !ok {
				return false, err
			}
			return dbx.FunctionsPresent(ctx, q, ddlFuncNames)
		}) {
			if _, err := tx.Exec(ctx, ddl); err != nil {
				return err
			}
			if err := dbx.SaveDDLVersion(ctx, tx, DDLVersionKey, hash); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	})
}

// statFingerprintSQL 是回落口径：两张源表的整表累计写计数＋统计
// 重置时刻（改版前两工人的 sourceFingerprintSQL，逐字保留）。
const statFingerprintSQL = `
SELECT (SELECT COALESCE(EXTRACT(EPOCH FROM stats_reset)::text, '')
          FROM pg_stat_database WHERE datname = current_database()),
       (SELECT (n_tup_ins + n_tup_upd + n_tup_del)::text
          FROM pg_stat_all_tables WHERE relid = to_regclass('emby_items')),
       (SELECT (n_tup_ins + n_tup_upd + n_tup_del)::text
          FROM pg_stat_all_tables WHERE relid = to_regclass('emby_libraries'))`

// Fingerprint 返回当前源表变更指纹：触发器序列就绪时为
// "seq:<值>"（只随相关列写入推进）；序列不可读（未 ensure）时
// 回落 "stat:<重置时刻>:<items 写计数>:<libraries 写计数>"。
// 两口径前缀不同，口径切换必然触发一轮重建后重新立基线。
// 任一口径都读不到时返回错误，调用方按「疑似有变」整轮重建。
func Fingerprint(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var lastValue int64
	var isCalled bool
	err := pool.QueryRow(ctx,
		`SELECT last_value, is_called FROM `+SequenceName).Scan(&lastValue, &isCalled)
	if err == nil {
		if !isCalled {
			lastValue = 0
		}
		return fmt.Sprintf("seq:%d", lastValue), nil
	}
	var reset, itemOps, libOps *string
	if err := pool.QueryRow(ctx, statFingerprintSQL).Scan(&reset, &itemOps, &libOps); err != nil {
		return "", err
	}
	if reset == nil || itemOps == nil || libOps == nil {
		return "", fmt.Errorf("pg_stat_all_tables unavailable for projection source tables")
	}
	return "stat:" + *reset + ":" + *itemOps + ":" + *libOps, nil
}
