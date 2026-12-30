package countsagg

// 2026-12-30 启动期 DDL 死锁根治：countsagg.Ensure 的版本哈希门与
// 跨进程串行（真库，MB_TEST_DATABASE_URL 门控）。

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

const countsAggFixtureDDL = `
DROP TABLE IF EXISTS item_counts_agg, item_counts_groups CASCADE;
DROP FUNCTION IF EXISTS item_counts_sync_ins(), item_counts_sync_upd(),
	item_counts_sync_del(), item_counts_rebuild() CASCADE;
DROP TABLE IF EXISTS emby_items CASCADE;
DROP TABLE IF EXISTS system_configs CASCADE;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, item_type text, library_id bigint,
	is_hidden boolean NOT NULL DEFAULT false, deleted_at timestamptz,
	has_identity boolean, tmdb_id text, imdb_id text);
INSERT INTO emby_items (id, item_type, library_id, is_hidden, deleted_at, has_identity, tmdb_id, imdb_id) VALUES
	(1, 'movie',  10, false, NULL, true, '100', NULL),
	(2, 'movie',  10, false, NULL, true, '100', NULL),
	(3, 'series', 20, false, NULL, true, '200', NULL);`

func aggTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, countsAggFixtureDDL); err != nil {
		t.Fatalf("setup fixture: %v", err)
	}
	return pool
}

func triggerOIDs(t *testing.T, pool *pgxpool.Pool) map[string]uint32 {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
SELECT tgname, oid FROM pg_trigger
 WHERE tgrelid = to_regclass('emby_items') AND NOT tgisinternal
   AND tgname = ANY($1)`, ddlTriggerNames)
	if err != nil {
		t.Fatalf("query trigger oids: %v", err)
	}
	defer rows.Close()
	out := map[string]uint32{}
	for rows.Next() {
		var name string
		var oid uint32
		if err := rows.Scan(&name, &oid); err != nil {
			t.Fatalf("scan trigger oid: %v", err)
		}
		out[name] = oid
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("trigger rows: %v", err)
	}
	return out
}

// funcFingerprints 返回函数「OID:xmin」指纹：CREATE OR REPLACE FUNCTION
// 保留 OID 但会产生新行版本（xmin 变），据此可判断函数 DDL 是否被重放。
func funcFingerprints(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
SELECT name, p.oid::text || ':' || p.xmin::text
  FROM unnest($1::text[]) AS name
  JOIN pg_proc p ON p.oid = to_regprocedure(name)`, ddlFuncNames)
	if err != nil {
		t.Fatalf("query func fingerprints: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, fp string
		if err := rows.Scan(&name, &fp); err != nil {
			t.Fatalf("scan func fingerprint: %v", err)
		}
		out[name] = fp
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("func rows: %v", err)
	}
	return out
}

func sameOIDs(a, b map[string]uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v || v == 0 {
			return false
		}
	}
	return true
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v || v == "" {
			return false
		}
	}
	return true
}

func storedVersion(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var v string
	if err := pool.QueryRow(context.Background(),
		`SELECT value FROM system_configs WHERE key = $1`, DDLVersionKey).Scan(&v); err != nil {
		t.Fatalf("read stored ddl version: %v", err)
	}
	return v
}

// 哈希门：未变化且对象都在 → 完全跳过 DROP/CREATE TRIGGER 与
// CREATE OR REPLACE FUNCTION（触发器/函数 OID 不变）；版本哈希
// 变更或对象缺失 → 重放 DDL（OID 变化 / 对象补回）。
func TestEnsureVersionGateSkipsUnchangedAndReappliesOnChange(t *testing.T) {
	pool := aggTestPool(t)
	ctx := context.Background()

	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("首次 Ensure: %v", err)
	}
	oids1 := triggerOIDs(t, pool)
	if len(oids1) != len(ddlTriggerNames) {
		t.Fatalf("首次 Ensure 后触发器 = %v, want %d 个", oids1, len(ddlTriggerNames))
	}
	foids1 := funcFingerprints(t, pool)
	if len(foids1) != len(ddlFuncNames) {
		t.Fatalf("首次 Ensure 后函数 = %v, want %d 个", foids1, len(ddlFuncNames))
	}
	wantHash := dbx.DDLVersionHash(FuncDDL())
	if got := storedVersion(t, pool); got != wantHash {
		t.Fatalf("system_configs 版本哈希 = %s, want %s", got, wantHash)
	}

	// 第二次：哈希一致 + 目录核实都在 → 跳过，OID 全不变。
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("二次 Ensure: %v", err)
	}
	if oids2 := triggerOIDs(t, pool); !sameOIDs(oids1, oids2) {
		t.Fatalf("哈希未变不应重建触发器：before=%v after=%v", oids1, oids2)
	}
	if foids2 := funcFingerprints(t, pool); !sameMap(foids1, foids2) {
		t.Fatalf("哈希未变不应 CREATE OR REPLACE FUNCTION：before=%v after=%v", foids1, foids2)
	}

	// 版本哈希变更（模拟 DDL 文本改动 / 旧版本记录）→ 重放 DDL，OID 变化。
	if _, err := pool.Exec(ctx,
		`UPDATE system_configs SET value = 'stale-hash' WHERE key = $1`, DDLVersionKey); err != nil {
		t.Fatalf("tamper version: %v", err)
	}
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("DDL 变更后 Ensure: %v", err)
	}
	if oids3 := triggerOIDs(t, pool); sameOIDs(oids1, oids3) {
		t.Fatalf("哈希变更应重放触发器 DDL（OID 应变）：before=%v after=%v", oids1, oids3)
	}
	if foids3 := funcFingerprints(t, pool); sameMap(foids1, foids3) {
		t.Fatalf("哈希变更应重放函数 DDL（函数行版本应更新）：before=%v after=%v", foids1, foids3)
	}
	if got := storedVersion(t, pool); got != wantHash {
		t.Fatalf("重放后版本哈希应更新为 %s, got %s", wantHash, got)
	}

	// 哈希一致但触发器被删：存在性核实不通过 → 重放 DDL 补回。
	if _, err := pool.Exec(ctx, `DROP TRIGGER trg_item_counts_del ON emby_items`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("缺触发器后 Ensure: %v", err)
	}
	if oids4 := triggerOIDs(t, pool); len(oids4) != len(ddlTriggerNames) {
		t.Fatalf("缺触发器时应重放 DDL 补回，got %v", oids4)
	}

	// 哈希一致但函数被删：同样核实不通过 → 重放 DDL 补回。
	if _, err := pool.Exec(ctx, `DROP FUNCTION item_counts_rebuild()`); err != nil {
		t.Fatalf("drop function: %v", err)
	}
	if ok, err := dbx.FunctionsPresent(ctx, pool, ddlFuncNames); err != nil || ok {
		t.Fatalf("夹具应已删掉函数：ok=%v err=%v", ok, err)
	}
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("缺函数后 Ensure: %v", err)
	}
	if ok, err := dbx.FunctionsPresent(ctx, pool, ddlFuncNames); err != nil || !ok {
		t.Fatalf("缺函数时应重放 DDL 补回：ok=%v err=%v", ok, err)
	}
}

// 多进程/多协程同时启动 Ensure：经会话级 advisory lock 串行，全部
// 成功且最终触发器恰好一套、同步逻辑有效。
func TestEnsureConcurrentStartupsSerialize(t *testing.T) {
	pool := aggTestPool(t)
	ctx := context.Background()

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := Ensure(ctx, pool); err != nil {
				errCh <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发 Ensure 失败: %v", err)
	}
	if oids := triggerOIDs(t, pool); len(oids) != len(ddlTriggerNames) {
		t.Fatalf("并发 Ensure 后触发器 = %v, want %d 个", oids, len(ddlTriggerNames))
	}
	// 锁已释放：新会话可立即 try-lock。
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock(hashtextextended('aetrix:startup_ddl', 0))`).Scan(&got); err != nil {
		t.Fatalf("try lock: %v", err)
	}
	if !got {
		t.Fatal("并发 Ensure 全部返回后启动期 DDL 锁未释放")
	}
	if _, err := conn.Exec(ctx,
		`SELECT pg_advisory_unlock(hashtextextended('aetrix:startup_ddl', 0))`); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	// 触发器同步生效：插入一行后 movie 计数 +1。
	if _, err := pool.Exec(ctx,
		`INSERT INTO emby_items (id, item_type, library_id, has_identity, tmdb_id) VALUES (4, 'movie', 10, true, '300')`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var n int64
	if err := pool.QueryRow(ctx, `
SELECT n FROM item_counts_agg
 WHERE library_key = 10 AND item_type = 'movie' AND is_deleted = false AND has_identity = true`).Scan(&n); err != nil {
		t.Fatalf("read agg: %v", err)
	}
	if n != 3 {
		t.Fatalf("触发器同步后 movie 计数 = %d, want 3", n)
	}
}

// 没有 system_configs 表的库（如 readapi 既有夹具库）：Ensure 仍应
// 成功（版本门保守回落为每次重放 DDL，不因为记账表缺失而报错）。
func TestEnsureWorksWithoutSystemConfigsTable(t *testing.T) {
	pool := aggTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE system_configs`); err != nil {
		t.Fatalf("drop system_configs: %v", err)
	}
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("无 system_configs 时首次 Ensure: %v", err)
	}
	if oids := triggerOIDs(t, pool); len(oids) != len(ddlTriggerNames) {
		t.Fatalf("触发器 = %v, want %d 个", oids, len(ddlTriggerNames))
	}
	// 第二次仍成功（无版本记录 → 重放 DDL，不报错）。
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("无 system_configs 时二次 Ensure: %v", err)
	}
	if oids := triggerOIDs(t, pool); len(oids) != len(ddlTriggerNames) {
		t.Fatalf("二次后触发器 = %v, want %d 个", oids, len(ddlTriggerNames))
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO emby_items (id, item_type, library_id, has_identity, tmdb_id) VALUES (5, 'movie', 10, true, '500')`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var n int64
	if err := pool.QueryRow(ctx, `
SELECT COALESCE(SUM(n), 0) FROM item_counts_agg
 WHERE library_key = 10 AND item_type = 'movie' AND is_deleted = false AND has_identity = true`).Scan(&n); err != nil {
		t.Fatalf("read agg: %v", err)
	}
	if n != 3 {
		t.Fatalf("触发器同步后 movie 计数 = %d, want 3", n)
	}
}

// 只有 (key, value) 两列的极简 system_configs（readapi 等既有夹具库
// 的真实形态）：SaveDDLVersion 不能假定 description 等列存在，版本门
// 照样生效。
func TestEnsureWorksWithMinimalSystemConfigs(t *testing.T) {
	pool := aggTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
DROP TABLE system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text);`); err != nil {
		t.Fatalf("recreate minimal system_configs: %v", err)
	}
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("极简 system_configs 时首次 Ensure: %v", err)
	}
	wantHash := dbx.DDLVersionHash(FuncDDL())
	if got := storedVersion(t, pool); got != wantHash {
		t.Fatalf("极简 system_configs 版本哈希 = %s, want %s", got, wantHash)
	}
	oids1 := triggerOIDs(t, pool)
	if err := Ensure(ctx, pool); err != nil {
		t.Fatalf("极简 system_configs 时二次 Ensure: %v", err)
	}
	if oids2 := triggerOIDs(t, pool); !sameOIDs(oids1, oids2) {
		t.Fatalf("哈希未变应跳过触发器 DDL：before=%v after=%v", oids1, oids2)
	}
}
