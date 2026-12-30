package dbx

// startup_ddl.go —— 启动期 DDL 的跨进程串行锁与版本哈希门
// （2026-12-30 step179 生产 40P01 死锁根治）。
//
// 事件：step179 部署时 biz Bootstrap 在 listen 之前同步跑
// ensureEnrichCountsIndex（CREATE INDEX CONCURRENTLY）与
// countsagg.Ensure（无条件 DROP/CREATE TRIGGER，事务内对 emby_items
// 取 AccessExclusiveLock），worker enrich 的 ensureClaimGroupTable 又
// 在事务内无条件跑 claimGroupsFuncDDL()（同样 3×DROP + 3×CREATE
// TRIGGER）——两者互抢 emby_items 锁，SQLSTATE 40P01 死锁，biz 启动
// 被拖慢 34 秒，nginx 4×502，并留下 INVALID 索引残骸。
//
// 本文件提供两件共享能力：
//  1. WithStartupDDLLock：会话级 pg_advisory_lock 串行化各进程启动期
//     DDL（CIC 不能在事务内，所以锁必须由一条固定连接在会话级持有，
//     完成即解锁并确保归还连接前已解锁）。
//  2. DDL 版本哈希门：对触发器/函数 DDL 文本做 SHA256，与
//     system_configs 里记录的已应用版本比对，并轻量核实函数/触发器
//     确实还在——未变化则完全跳过 DROP/CREATE TRIGGER 与
//     CREATE OR REPLACE FUNCTION。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// startupDDLLockName 是启动期 DDL 的全局 advisory lock 名：
// pg_advisory_lock(hashtextextended('aetrix:startup_ddl', 0))。
const startupDDLLockName = "aetrix:startup_ddl"

// poolAcquirer 是 *pgxpool.Pool 的能力子集：EnsureIndex / EnsureColumns
// 传入连接池时据此在固定连接上取会话级 advisory lock。
type poolAcquirer interface {
	Acquire(ctx context.Context) (*pgxpool.Conn, error)
}

type startupDDLLockKey struct{}

// startupDDLLockConnFrom 取回 ctx 里已持有的锁连接（未持锁返回 nil）。
func startupDDLLockConnFrom(ctx context.Context) *pgxpool.Conn {
	conn, _ := ctx.Value(startupDDLLockKey{}).(*pgxpool.Conn)
	return conn
}

// StartupDDLLockHeld 报告 ctx 是否已处于 WithStartupDDLLock 临界区内。
// 同进程嵌套调用据此跳过重复抢锁（否则第二条连接会等第一条连接
// 释放，自己把自己锁死）。
func StartupDDLLockHeld(ctx context.Context) bool {
	return startupDDLLockConnFrom(ctx) != nil
}

// WithStartupDDLLock 用会话级 advisory lock 串行化各进程启动期的 DDL
// ensure（CIC 不能在事务里跑，锁必须由一条固定连接在会话级持有）：
//
//   - 从池里取一条连接，SELECT pg_advisory_lock(hashtextextended(
//     'aetrix:startup_ddl', 0))；
//   - 回调拿到带「已持锁」标记的 ctx：其内再调 EnsureIndex /
//     EnsureColumns / WithStartupDDLLock 不会重复抢锁，并复用这条
//     持锁连接执行 DDL；
//   - 结束（含 fn 返回错误或 panic 展开）后在同一连接上
//     pg_advisory_unlock 再归还池；解锁失败时 Hijack + Close 丢弃该
//     连接，绝不把仍持锁的会话还进池里复用。
//
// 需要自己开事务的调用方（例如 countsagg.Ensure）用 WithStartupDDLLockConn
// 拿到这条持锁连接，事务必须跑在它上面。
func WithStartupDDLLock(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context) error) error {
	if pool == nil {
		return fn(ctx)
	}
	return withStartupDDLLock(ctx, pool, func(ctx context.Context, _ *pgxpool.Conn) error {
		return fn(ctx)
	})
}

// WithStartupDDLLockConn 同 WithStartupDDLLock，但把持锁的固定连接交给
// 回调：回调里的 DDL / 事务必须跑在这条连接上，不得再向池借第二条
// 连接——否则并发等待者若先占满连接池（都在等 advisory lock），持锁者
// 等不到事务连接就自己饿死了（池上限以内才安全，实测多协程会死锁）。
func WithStartupDDLLockConn(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, conn *pgxpool.Conn) error) error {
	if pool == nil {
		return fn(ctx, nil)
	}
	return withStartupDDLLock(ctx, pool, fn)
}

func withStartupDDLLock(ctx context.Context, acq poolAcquirer, fn func(ctx context.Context, conn *pgxpool.Conn) error) (err error) {
	if held := startupDDLLockConnFrom(ctx); held != nil {
		return fn(ctx, held)
	}
	conn, err := acq.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("startup ddl lock acquire conn: %w", err)
	}
	locked := false
	released := false
	defer func() {
		if released {
			return
		}
		if !locked {
			conn.Release()
			return
		}
		unlocked, uerr := unlockStartupDDL(ctx, conn)
		if uerr != nil || !unlocked {
			// 会话可能仍持锁：这条连接不能再还池复用（否则后续复用
			// 它的会话莫名其妙持有全局 DDL 锁）。Hijack 移出池再关闭。
			if raw := conn.Hijack(); raw != nil {
				cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = raw.Close(cctx)
				cancel()
			}
			if err == nil && uerr != nil {
				err = fmt.Errorf("startup ddl lock unlock: %w", uerr)
			}
			return
		}
		released = true
		conn.Release()
	}()
	if _, err = conn.Exec(ctx,
		`SELECT pg_advisory_lock(hashtextextended('`+startupDDLLockName+`', 0))`); err != nil {
		return fmt.Errorf("startup ddl lock: %w", err)
	}
	locked = true
	return fn(context.WithValue(ctx, startupDDLLockKey{}, conn), conn)
}

// unlockStartupDDL 用与加锁无关的独立超时 ctx 解锁（调用方 ctx 可能
// 已取消，不能因为 ctx 死了就把会话留在持锁状态）。
func unlockStartupDDL(ctx context.Context, conn *pgxpool.Conn) (bool, error) {
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var ok bool
	if err := conn.QueryRow(uctx,
		`SELECT pg_advisory_unlock(hashtextextended('`+startupDDLLockName+`', 0))`).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}

// DDLVersionHash 返回 DDL 文本的 SHA256 十六进制摘要：作为已应用版本
// 记在 system_configs 里，DDL 文本任何改动都会改变哈希从而重新应用。
func DDLVersionHash(ddl string) string {
	sum := sha256.Sum256([]byte(ddl))
	return hex.EncodeToString(sum[:])
}

// DDLVersionApplied 报告 system_configs 里 key 记录的版本哈希是否等于
// hash，且 verify（函数/触发器存在性的轻量目录核实）也通过。任何一步
// 读不到 / 对不上 / 核实失败都返回 false（保守：重放 DDL，幂等）。
//
// 先查 to_regclass('system_configs') 再读行：避免在调用方事务内因该
// 表不存在触发 42P01 把整个事务打挂（测试夹具库可能没有此表）。
func DDLVersionApplied(ctx context.Context, q Querier, key, hash string, verify func(context.Context, Querier) (bool, error)) bool {
	var hasTable bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('system_configs') IS NOT NULL`).Scan(&hasTable); err != nil || !hasTable {
		return false
	}
	var v *string
	if err := q.QueryRow(ctx, `SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v); err != nil || v == nil || *v != hash {
		return false
	}
	if verify != nil {
		ok, err := verify(ctx, q)
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// SaveDDLVersion 把已应用的 DDL 版本哈希写进 system_configs（同键
// upsert，已有行只改 value）。只写 key/value 两列，不假定是否存在
// description 等其它列（各测试夹具/历史库的 system_configs 列集不完全
// 一致）；system_configs 表不存在时直接跳过返回 nil（不挡测试夹具等无
// 此表的库）。其它写失败原样返回，由调用方决定是否吞掉。
func SaveDDLVersion(ctx context.Context, q Querier, key, hash string) error {
	var hasTable bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('system_configs') IS NOT NULL`).Scan(&hasTable); err != nil {
		return err
	}
	if !hasTable {
		return nil
	}
	_, err := q.Exec(ctx, `
INSERT INTO system_configs (key, value)
VALUES ($1, $2)
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, hash)
	return err
}

// TriggersPresent 报告 table（按 search_path 解析）上是否已存在 names
// 里的全部非内部触发器（查 pg_trigger，不取表锁）。
func TriggersPresent(ctx context.Context, q Querier, table string, names []string) (bool, error) {
	if len(names) == 0 {
		return true, nil
	}
	var n int
	err := q.QueryRow(ctx, `
SELECT count(*)
  FROM pg_trigger t
 WHERE t.tgrelid = to_regclass($1::text)
   AND NOT t.tgisinternal
   AND t.tgname = ANY($2::text[])`, table, names).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == len(names), nil
}

// FunctionsPresent 报告 names（带参数表的签名文本，如 "foo()"）里的
// 函数是否都存在于当前 search_path（to_regprocedure 解析，不取表锁）。
func FunctionsPresent(ctx context.Context, q Querier, names []string) (bool, error) {
	if len(names) == 0 {
		return true, nil
	}
	var n int
	err := q.QueryRow(ctx, `
SELECT count(*)
  FROM unnest($1::text[]) AS name
 WHERE to_regprocedure(name) IS NOT NULL`, names).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == len(names), nil
}
