package dbx

// ddl.go —— 启动期幂等 DDL 的目录预检（2026-12-19 启动慢查询修复）。
//
// 背景：各二进制启动时都会对存量库跑一遍 `ALTER TABLE ... ADD COLUMN
// IF NOT EXISTS ...` / `CREATE INDEX CONCURRENTLY IF NOT EXISTS ...`
// 幂等建回（biz/readapi/worker 各自 ensure）。即使列/索引早已存在，
// `ALTER TABLE ... IF NOT EXISTS` 仍要先对表取 ACCESS EXCLUSIVE 锁再
// 判断列是否存在：生产重启时 `ALTER TABLE emby_items ADD COLUMN IF NOT
// EXISTS tvdb_id` 实测 ~5.2s（等锁/慢查询告警），每次重启白付一遍。
//
// 这里把「先查系统目录、已存在就跳过 DDL」收成共享实现：只读
// pg_attribute / to_regclass（不取表锁），缺失时才执行原幂等 DDL。
// 各调用方仍保留原来的尽力口径（失败只记日志不挡启动）。

import (
	"context"
	"fmt"
	"strings"
)

const columnsPresentSQL = `
SELECT count(*)
  FROM pg_attribute a
  JOIN pg_class c ON c.oid = a.attrelid
 WHERE c.oid = to_regclass($1::text)
   AND a.attnum > 0
   AND NOT a.attisdropped
   AND a.attname = ANY($2::text[])`

// ColumnsPresent 报告表 table（按当前 search_path 解析，与 ALTER TABLE
// 同口径）是否已经存在 cols 里的全部列。只查系统目录 pg_attribute，
// 不对表取任何锁；cols 为空时恒 true（调用方无需建列）。
func ColumnsPresent(ctx context.Context, q Querier, table string, cols []string) (bool, error) {
	uniq := make([]string, 0, len(cols))
	seen := make(map[string]bool, len(cols))
	for _, c := range cols {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		uniq = append(uniq, c)
	}
	if len(uniq) == 0 {
		return true, nil
	}
	var n int
	if err := q.QueryRow(ctx, columnsPresentSQL, table, uniq).Scan(&n); err != nil {
		return false, err
	}
	return n == len(uniq), nil
}

// EnsureColumns 幂等建列：先经 ColumnsPresent 预检，列已全部存在时
// 直接返回 (ran=false, nil)，不执行 ddl（不取表锁、不触发 ALTER TABLE
// 慢查询）；有列缺失（或表尚不存在）才执行 ddl（ddl 自身仍带 IF NOT
// EXISTS，保持幂等），返回 (ran=true, nil)。
//
// 预检查询本身失败时返回错误、不执行 ddl：调用方原有的「ensure 失败
// 只记日志不挡启动」口径不变，DB 故障也会在预检处暴露。
func EnsureColumns(ctx context.Context, q Querier, table string, cols []string, ddl string) (bool, error) {
	present, err := ColumnsPresent(ctx, q, table, cols)
	if err != nil {
		return false, fmt.Errorf("precheck columns %s: %w", table, err)
	}
	if present {
		return false, nil
	}
	if _, err := q.Exec(ctx, ddl); err != nil {
		return false, err
	}
	return true, nil
}

// RelationPresent 报告关系（表/索引等，按当前 search_path 解析）是否
// 已存在（to_regclass，不取表锁）。
func RelationPresent(ctx context.Context, q Querier, name string) (bool, error) {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT to_regclass($1::text) IS NOT NULL`, name).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}

// EnsureIndex 幂等建索引：先查 to_regclass(indexName) 与 pg_index
// 的 indisvalid，索引已存在且 valid 时直接返回 (ran=false, nil)
// 跳过 ddl（避免启动期对表取锁/走一遍 CREATE INDEX CONCURRENTLY
// 的检查与等待）；不存在才执行 ddl。
//
// 已存在但 invalid（CREATE INDEX CONCURRENTLY 中途失败/死锁留下的
// 残骸，2026-12-27 step151 生产 idx_item_probe_counts 实证）：
// planner 不会用它，只查存在会让它永远烂在那。此时先 DROP INDEX
// CONCURRENTLY 掉残骸再执行 ddl 重建。indexName 均为仓内常量，
// 仍做标识符白名单校验后才拼进 DROP。
func EnsureIndex(ctx context.Context, q Querier, indexName, ddl string) (bool, error) {
	var present, valid bool
	err := q.QueryRow(ctx, `
SELECT to_regclass($1::text) IS NOT NULL,
       COALESCE((SELECT indisvalid FROM pg_index
                  WHERE indexrelid = to_regclass($1::text)), true)`,
		indexName).Scan(&present, &valid)
	if err != nil {
		return false, fmt.Errorf("precheck index %s: %w", indexName, err)
	}
	if present && valid {
		return false, nil
	}
	if present && !valid {
		if !validIdent(indexName) {
			return false, fmt.Errorf("invalid index name %q", indexName)
		}
		if _, err := q.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS "`+indexName+`"`); err != nil {
			return false, fmt.Errorf("drop invalid index %s: %w", indexName, err)
		}
	}
	if _, err := q.Exec(ctx, ddl); err != nil {
		return false, err
	}
	return true, nil
}

func validIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_' || (r >= 'a' && r <= 'z'):
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}
