package dbx

// ddl.go —— 启动期幂等 DDL 的目录预检与重试（2026-12-19 启动慢查询修复，
// 2026-12-30 启动期 DDL 死锁根治）。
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
//
// 2026-12-30（step179 生产 40P01 死锁）：
//   - CIC 与其它启动期 DDL 并发互抢 emby_items 锁时，CREATE INDEX
//     CONCURRENTLY 可能在 pg_index 留下 indisvalid=false 的 INVALID
//     残骸；对锁冲突类错误（40P01/55P03/57014）带抖动退避重试，
//     每次失败立即 DROP INDEX CONCURRENTLY 清残骸（最终失败也不留到
//     下次启动）。
//   - 需要真正执行 DDL 时（且传入的是连接池）先在固定连接上取会话级
//     advisory lock 串行化（见 startup_ddl.go），不再与其它进程启动期
//     的触发器 DDL 互锁。

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 可重试的锁冲突类 SQLSTATE：
//   - 40P01 deadlock_detected（死锁被 PG 裁决取消）
//   - 55P03 lock_not_available（lock_timeout 到点）
//   - 57014 query_canceled（statement_timeout 取消，含查询取消）
const (
	pgCodeDeadlock      = "40P01"
	pgCodeLockNotAvail  = "55P03"
	pgCodeQueryCanceled = "57014"
)

var (
	// ddlEnsureAttempts 是锁冲突类失败时的总尝试次数（含首次）。
	ddlEnsureAttempts = 3
	// ddlRetryBaseDelay 是首次重试的退避基准（档位 1×、2×，再叠抖动）。
	ddlRetryBaseDelay = 300 * time.Millisecond
	// ddlSleep / ddlJitter 是测试可替换的注入点：退避 = base 的
	// 50%~150% 均匀抖动，避免多进程同一时刻退避后又撞在一起。
	ddlSleep  = time.Sleep
	ddlJitter = func(base time.Duration) time.Duration {
		if base <= 0 {
			return 0
		}
		return base/2 + time.Duration(rand.Int64N(int64(base)+1))
	}
)

// isRetryableDDLErr 报告 err 是否为 DDL 可重试的锁冲突类错误。
// context 已取消/超时不算（调用方先看 ctx.Err()）。
func isRetryableDDLErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeDeadlock, pgCodeLockNotAvail, pgCodeQueryCanceled:
			return true
		}
	}
	return false
}

func ddlRetryBackoff(attempt int) time.Duration {
	base := ddlRetryBaseDelay << (attempt - 1)
	return ddlJitter(base)
}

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
//
// q 是连接池（*pgxpool.Pool）且 ctx 尚未持有启动期 DDL 锁时，执行
// ALTER TABLE 前先取会话级 advisory lock 串行化（持锁后复查目录，
// 并发启动的另一个进程已建好列就不再重复 ALTER）。
//
// 锁冲突重试（2027-01-01 D 单 P2，与 EnsureIndex 同口径）：ALTER
// 执行遇 40P01 / 55P03 / 57014 时最多尝试 ddlEnsureAttempts 次
// （带抖动退避，每次重试前复查目录）；此前无重试，启动期撞一次
// 死锁列就没建上、搜索等路径报错只能等下次重启。非可重试错误与
// ctx 取消不重试；目录预检失败不重试（与 EnsureIndex 一致）。
func EnsureColumns(ctx context.Context, q Querier, table string, cols []string, ddl string) (bool, error) {
	present, err := ColumnsPresent(ctx, q, table, cols)
	if err != nil {
		return false, fmt.Errorf("precheck columns %s: %w", table, err)
	}
	if present {
		return false, nil
	}
	if acq, ok := q.(poolAcquirer); ok {
		var ran bool
		werr := withStartupDDLLock(ctx, acq, func(ctx context.Context, conn *pgxpool.Conn) error {
			var err error
			// 复查与 ALTER 都在持锁的那条连接上执行，重试退避
			// 期间不放 advisory lock（与 EnsureIndex 同口径，
			// 避免退避间隙其它启动期 DDL 插进来再构成死锁）。
			ran, err = ensureColumnsLocked(ctx, conn, table, cols, ddl)
			return err
		})
		return ran, werr
	}
	return ensureColumnsLocked(ctx, q, table, cols, ddl)
}

// ensureColumnsLocked 在启动期 DDL 锁内（或调用方自行保证并发
// 边界时）完成建列 ensure：复查目录 → 带退避重试执行 DDL。
// 复查时列已齐（并发进程刚建好）回 ran=true，沿旧口径表示本次
// ensure 目标已达成；DDL 尝试后最终失败回 ran=false 与原错误。
func ensureColumnsLocked(ctx context.Context, q Querier, table string, cols []string, ddl string) (bool, error) {
	for attempt := 1; ; attempt++ {
		present, err := ColumnsPresent(ctx, q, table, cols)
		if err != nil {
			return false, fmt.Errorf("precheck columns %s: %w", table, err)
		}
		if present {
			return true, nil
		}
		_, execErr := q.Exec(ctx, ddl)
		if execErr == nil {
			return true, nil
		}
		if attempt >= ddlEnsureAttempts || ctx.Err() != nil || !isRetryableDDLErr(execErr) {
			return false, execErr
		}
		ddlSleep(ddlRetryBackoff(attempt))
	}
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

type indexState struct {
	present bool
	valid   bool
}

// inspectIndex 只读系统目录：索引是否存在、是否 indisvalid。
func inspectIndex(ctx context.Context, q Querier, indexName string) (indexState, error) {
	var st indexState
	err := q.QueryRow(ctx, `
SELECT to_regclass($1::text) IS NOT NULL,
       COALESCE((SELECT indisvalid FROM pg_index
                  WHERE indexrelid = to_regclass($1::text)), true)`,
		indexName).Scan(&st.present, &st.valid)
	if err != nil {
		return indexState{}, fmt.Errorf("precheck index %s: %w", indexName, err)
	}
	return st, nil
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
//
// 锁冲突重试（2026-12-30 step179 40P01 死锁）：ddl 执行遇 40P01 /
// 55P03 / 57014 时最多尝试 ddlEnsureAttempts 次（带抖动退避）；每次
// 失败都立刻清理 pg_index 里新留下的 INVALID 残骸（否则下一次
// CREATE INDEX CONCURRENTLY IF NOT EXISTS 会因同名关系已存在而跳过，
// 重试永远建不出来；最终失败也不给下次启动留残骸）。
//
// 需要真正执行 DDL 时若 q 是连接池，先在固定连接上取会话级
// advisory lock 串行化（见 WithStartupDDLLock），避免与其它进程
// 启动期的触发器 DDL 互抢 emby_items 锁再次构成死锁。
func EnsureIndex(ctx context.Context, q Querier, indexName, ddl string) (bool, error) {
	st, err := inspectIndex(ctx, q, indexName)
	if err != nil {
		return false, err
	}
	if st.present && st.valid {
		return false, nil
	}
	if acq, ok := q.(poolAcquirer); ok {
		var ran bool
		werr := withStartupDDLLock(ctx, acq, func(ctx context.Context, conn *pgxpool.Conn) error {
			var err error
			// 复查与 CIC 都在持锁的那条连接上执行（不再向池借第二条，
			// 避免等待者占满池时持锁等连接自锁）。
			ran, err = ensureIndexLocked(ctx, conn, indexName, ddl)
			return err
		})
		return ran, werr
	}
	return ensureIndexLocked(ctx, q, indexName, ddl)
}

// ensureIndexLocked 在启动期 DDL 锁内（或调用方自行保证并发边界时）
// 完成索引 ensure：复查目录 → 清 INVALID 残骸 → 带退避重试执行 DDL。
func ensureIndexLocked(ctx context.Context, q Querier, indexName, ddl string) (bool, error) {
	st, err := inspectIndex(ctx, q, indexName)
	if err != nil {
		return false, err
	}
	if st.present && st.valid {
		return false, nil
	}
	if st.present && !st.valid {
		if err := dropInvalidIndex(ctx, q, indexName); err != nil {
			return false, err
		}
	}
	for attempt := 1; ; attempt++ {
		_, execErr := q.Exec(ctx, ddl)
		if execErr == nil {
			return true, nil
		}
		// 失败（无论能否重试）立刻清掉可能留下的 INVALID 残骸：
		// 能重试时它不挡下一次 CREATE ... IF NOT EXISTS；最终失败时
		// 不给下次启动留垃圾。
		if cleanErr := dropInvalidIndexIfAny(ctx, q, indexName); cleanErr != nil {
			execErr = fmt.Errorf("%w (cleanup invalid index %s: %v)", execErr, indexName, cleanErr)
		}
		if attempt >= ddlEnsureAttempts || ctx.Err() != nil || !isRetryableDDLErr(execErr) {
			return false, execErr
		}
		ddlSleep(ddlRetryBackoff(attempt))
	}
}

// dropInvalidIndex 校验标识符白名单后 DROP INDEX CONCURRENTLY IF EXISTS。
func dropInvalidIndex(ctx context.Context, q Querier, indexName string) error {
	if !validIdent(indexName) {
		return fmt.Errorf("invalid index name %q", indexName)
	}
	if _, err := q.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS "`+indexName+`"`); err != nil {
		return fmt.Errorf("drop invalid index %s: %w", indexName, err)
	}
	return nil
}

// dropInvalidIndexIfAny 复查目录：索引存在但 indisvalid=false 才清
// 残骸（valid 的不动）；没有残骸返回 nil。
func dropInvalidIndexIfAny(ctx context.Context, q Querier, indexName string) error {
	st, err := inspectIndex(ctx, q, indexName)
	if err != nil {
		return err
	}
	if st.present && !st.valid {
		return dropInvalidIndex(ctx, q, indexName)
	}
	return nil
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
