package enrich

// 2026-12-30 启动期 DDL 死锁根治：enrich 认领组 ensureClaimGroupTable 的
// 版本哈希门与跨进程串行（真库，MB_TEST_DATABASE_URL 门控）。

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

func claimGroupsTriggerOIDs(t *testing.T, pool *pgxpool.Pool) map[string]uint32 {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
SELECT tgname, oid FROM pg_trigger
 WHERE tgrelid = to_regclass('emby_items') AND NOT tgisinternal
   AND tgname = ANY($1)`, claimGroupsDDLTriggers)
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

func sameTriggerOIDs(a, b map[string]uint32) bool {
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

// 哈希门：未变化且触发器/函数都在 → 完全跳过 DROP/CREATE TRIGGER 与
// CREATE OR REPLACE FUNCTION（触发器 OID 不变）；版本哈希变更或对象
// 被删 → 重放 DDL（OID 变化 / 对象补回）。
func TestClaimGroupsEnsureVersionGate(t *testing.T) {
	pool := claimGroupsTestPool(t)
	ctx := context.Background()

	env := claimTestEnv(pool)
	if !env.ensureClaimGroupTable(ctx) {
		t.Fatal("首次 ensureClaimGroupTable 失败")
	}
	oids1 := claimGroupsTriggerOIDs(t, pool)
	if len(oids1) != len(claimGroupsDDLTriggers) {
		t.Fatalf("首次 ensure 后触发器 = %v, want %d 个", oids1, len(claimGroupsDDLTriggers))
	}
	if ok, err := dbx.FunctionsPresent(ctx, pool, claimGroupsDDLFuncs); err != nil || !ok {
		t.Fatalf("首次 ensure 后函数应齐全：ok=%v err=%v", ok, err)
	}
	wantHash := dbx.DDLVersionHash(claimGroupsFuncDDL())
	var stored string
	if err := pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, claimGroupsDDLVersionKey).Scan(&stored); err != nil {
		t.Fatalf("读版本哈希: %v", err)
	}
	if stored != wantHash {
		t.Fatalf("system_configs 版本哈希 = %s, want %s", stored, wantHash)
	}

	// 新 Env（独立 groupsTableReady 缓存）再跑一次：哈希一致 + 目录核实
	// 都在 → 跳过 DDL，触发器 OID 不变。
	env2 := claimTestEnv(pool)
	if !env2.ensureClaimGroupTable(ctx) {
		t.Fatal("二次 ensureClaimGroupTable 失败")
	}
	if oids2 := claimGroupsTriggerOIDs(t, pool); !sameTriggerOIDs(oids1, oids2) {
		t.Fatalf("哈希未变不应重建触发器：before=%v after=%v", oids1, oids2)
	}

	// 版本哈希变更（模拟 DDL 文本改动）→ 重放 DDL，触发器 OID 变化。
	if _, err := pool.Exec(ctx,
		`UPDATE system_configs SET value = 'stale-hash' WHERE key = $1`, claimGroupsDDLVersionKey); err != nil {
		t.Fatalf("tamper version: %v", err)
	}
	env3 := claimTestEnv(pool)
	if !env3.ensureClaimGroupTable(ctx) {
		t.Fatal("DDL 变更后 ensureClaimGroupTable 失败")
	}
	if oids3 := claimGroupsTriggerOIDs(t, pool); sameTriggerOIDs(oids1, oids3) {
		t.Fatalf("哈希变更应重放触发器 DDL（OID 应变）：before=%v after=%v", oids1, oids3)
	}
	if err := pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, claimGroupsDDLVersionKey).Scan(&stored); err != nil {
		t.Fatalf("读版本哈希: %v", err)
	}
	if stored != wantHash {
		t.Fatalf("重放后版本哈希应更新为 %s, got %s", wantHash, stored)
	}

	// 哈希一致但触发器被删：存在性核实不通过 → 重放 DDL 补回。
	if _, err := pool.Exec(ctx, `DROP TRIGGER trg_enrich_claim_groups_del ON emby_items`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	env4 := claimTestEnv(pool)
	if !env4.ensureClaimGroupTable(ctx) {
		t.Fatal("缺触发器后 ensureClaimGroupTable 失败")
	}
	if oids4 := claimGroupsTriggerOIDs(t, pool); len(oids4) != len(claimGroupsDDLTriggers) {
		t.Fatalf("缺触发器时应重放 DDL 补回，got %v", oids4)
	}
}

// 多个 Env（模拟多个 worker 进程/协程）同时 ensure：经会话级 advisory
// lock 串行，全部成功，最终触发器恰好一套，锁释放。
func TestClaimGroupsEnsureConcurrentSerializes(t *testing.T) {
	pool := claimGroupsTestPool(t)
	ctx := context.Background()

	const workers = 4
	var wg sync.WaitGroup
	failCh := make(chan string, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			env := claimTestEnv(pool)
			if !env.ensureClaimGroupTable(ctx) {
				failCh <- "ensureClaimGroupTable returned false"
			}
		}()
	}
	close(start)
	wg.Wait()
	close(failCh)
	for msg := range failCh {
		t.Fatal(msg)
	}
	if oids := claimGroupsTriggerOIDs(t, pool); len(oids) != len(claimGroupsDDLTriggers) {
		t.Fatalf("并发 ensure 后触发器 = %v, want %d 个", oids, len(claimGroupsDDLTriggers))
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
		t.Fatal("并发 ensure 全部返回后启动期 DDL 锁未释放")
	}
	if _, err := conn.Exec(ctx,
		`SELECT pg_advisory_unlock(hashtextextended('aetrix:startup_ddl', 0))`); err != nil {
		t.Fatalf("unlock: %v", err)
	}
}
